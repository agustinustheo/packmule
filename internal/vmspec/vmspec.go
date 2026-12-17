// Package vmspec turns a pool into a Lima template and names its VMs.
package vmspec

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"text/template"

	"github.com/agustinustheo/packmule/internal/config"
	"gopkg.in/yaml.v3"
)

// Prefix starts the name of every VM packmule manages.
const Prefix = "packmule-"

// Template parameters stored in each Lima instance.
const (
	ParamOwner     = "PackmuleOwner"
	ParamPool      = "PackmulePool"
	ParamKind      = "PackmuleKind"
	ParamSpec      = "PackmuleSpec"
	ParamCacheDisk = "PackmuleCacheDisk"
)

// BuilderGuestPort is the guest SSH port of build boxes.
const BuilderGuestPort = 2222

//go:embed provision.sh.tmpl
var provisionTemplate string

var provisionTmpl = template.Must(template.New("provision").Parse(provisionTemplate))

// BaseName is the name of the base image VM of a pool.
func BaseName(pool string) string { return Prefix + pool + "-base" }

// VMName is the name of VM number n of a pool, counting from 1.
func VMName(pool string, n int) string { return Prefix + pool + "-" + strconv.Itoa(n) }

// CacheDiskName returns the Lima disk name for VM n of pool. The name is at
// most 11 characters so Lima 2.0-2.2's ext4 filesystem label ("lima-" + name,
// 16-byte limit) never truncates and never reformats the disk on reboot.
func CacheDiskName(pool string, n int) string {
	return cacheDiskPrefix(pool) + strconv.Itoa(n)
}

func cacheDiskPrefix(pool string) string {
	if len(pool) <= 8 {
		return pool + "-"
	}
	sum := sha256.Sum256([]byte(pool))
	// Pool names contain no dashes, so "d-<6hex>-" (two dashes) cannot collide
	// with "<pool>-" (one dash). With n <= 50, total length is at most 11.
	return fmt.Sprintf("d-%x-", sum[:3])
}

// CacheDiskFor returns the cache disk name for VM n of pool, or "" when the
// pool does not use a persistent cache disk.
func CacheDiskFor(p *config.Pool, n int) string {
	if p == nil || p.Kind != config.KindRunner || p.Runner == nil || p.Runner.CacheDisk <= 0 {
		return ""
	}
	return CacheDiskName(p.Name, n)
}

// CacheDiskBelongsToPool reports whether diskName is a packmule cache disk of pool.
func CacheDiskBelongsToPool(diskName, pool string) bool {
	prefix := cacheDiskPrefix(pool)
	if len(diskName) <= len(prefix) || diskName[:len(prefix)] != prefix {
		return false
	}
	n, err := strconv.Atoi(diskName[len(prefix):])
	return err == nil && n >= 1 && n <= 99 && strconv.Itoa(n) == diskName[len(prefix):]
}

var vmNameRe = regexp.MustCompile(`^packmule-([a-z][a-z0-9]{0,15})-([1-9][0-9]*)$`)

// ParseVMName returns the pool and number of a pool VM name.
func ParseVMName(name string) (pool string, n int, ok bool) {
	m := vmNameRe.FindStringSubmatch(name)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], n, true
}

type provisionData struct {
	Packages      []string
	Docker        bool
	Runner        bool
	RunnerVersion string
	Buildbox      bool
	LockEgress    bool
	UserScriptB64 string
}

// ProvisionScript returns the root provisioning script of a pool.
func ProvisionScript(p *config.Pool) (string, error) {
	d := provisionData{
		Packages:   p.Packages,
		Docker:     p.Docker,
		Runner:     p.Kind == config.KindRunner,
		Buildbox:   p.Kind == config.KindBuildbox,
		LockEgress: p.Egress == config.EgressInternet,
	}
	if p.Runner != nil {
		d.RunnerVersion = p.Runner.Version
	}
	if p.Provision != "" {
		d.UserScriptB64 = base64.StdEncoding.EncodeToString([]byte(p.Provision))
	}
	var b bytes.Buffer
	if err := provisionTmpl.Execute(&b, d); err != nil {
		return "", err
	}
	return b.String(), nil
}

const readinessScript = `#!/bin/bash
for _ in $(seq 1 1200); do
  if [ -f /run/packmule/failed ]; then
    cat /run/packmule/failed >&2
    exit 1
  fi
  if [ -f /run/packmule/ready ]; then
    exit 0
  fi
  sleep 3
done
echo "packmule provisioning did not finish within an hour" >&2
exit 1
`

type portForward struct {
	GuestIP           string `yaml:"guestIP,omitempty" json:"guestIP,omitempty"`
	GuestIPMustBeZero *bool  `yaml:"guestIPMustBeZero,omitempty" json:"guestIPMustBeZero,omitempty"`
	GuestPort         int    `yaml:"guestPort,omitempty" json:"guestPort,omitempty"`
	GuestPortRange    []int  `yaml:"guestPortRange,omitempty" json:"guestPortRange,omitempty"`
	HostIP            string `yaml:"hostIP,omitempty" json:"hostIP,omitempty"`
	HostPort          int    `yaml:"hostPort,omitempty" json:"hostPort,omitempty"`
	Proto             string `yaml:"proto,omitempty" json:"proto,omitempty"`
	Ignore            bool   `yaml:"ignore,omitempty" json:"ignore,omitempty"`
}

type provision struct {
	Mode   string `yaml:"mode"`
	Script string `yaml:"script"`
}

type probe struct {
	Mode        string `yaml:"mode"`
	Description string `yaml:"description"`
	Script      string `yaml:"script"`
	Hint        string `yaml:"hint"`
}

type limaTemplate struct {
	MinimumLimaVersion string            `yaml:"minimumLimaVersion"`
	Base               []string          `yaml:"base"`
	VMType             string            `yaml:"vmType,omitempty"`
	CPUs               int               `yaml:"cpus"`
	Memory             string            `yaml:"memory"`
	Disk               string            `yaml:"disk"`
	Mounts             []any             `yaml:"mounts"`
	Containerd         map[string]bool   `yaml:"containerd"`
	HostResolver       map[string]bool   `yaml:"hostResolver"`
	DNS                []string          `yaml:"dns"`
	PortForwards       []portForward     `yaml:"portForwards"`
	Provision          []provision       `yaml:"provision"`
	Probes             []probe           `yaml:"probes"`
	Param              map[string]string `yaml:"param"`
}

var no = false

// closedPorts makes Lima forward no guest port, TCP or UDP, on any guest
// address to the host. Lima's own SSH port is not affected.
var closedPorts = portForward{GuestIP: "0.0.0.0", GuestIPMustBeZero: &no, GuestPortRange: []int{1, 65535}, Proto: "any", Ignore: true}

// Base renders the Lima template of the base image VM of a pool and returns
// it with its spec hash. The hash changes when anything that the VM is built
// from changes, so old VMs can be replaced.
func Base(cfg *config.Config, p *config.Pool) ([]byte, string, error) {
	script, err := ProvisionScript(p)
	if err != nil {
		return nil, "", err
	}
	t := limaTemplate{
		MinimumLimaVersion: "2.0.0",
		Base:               []string{"template:_images/" + p.Template},
		VMType:             cfg.Lima.VMType,
		CPUs:               p.CPUs,
		Memory:             fmt.Sprintf("%dMiB", p.Memory.MiB()),
		Disk:               fmt.Sprintf("%dMiB", p.Disk.MiB()),
		Mounts:             []any{},
		Containerd:         map[string]bool{"system": false, "user": false},
		HostResolver:       map[string]bool{"enabled": false},
		DNS:                cfg.Lima.DNS,
		PortForwards:       []portForward{closedPorts},
		Provision:          []provision{{Mode: "system", Script: script}},
		Probes: []probe{{
			Mode:        "readiness",
			Description: "packmule provisioning to finish",
			Script:      readinessScript,
			Hint:        "See /run/packmule/failed and `sudo journalctl -u cloud-final` in the VM.",
		}},
		Param: map[string]string{ParamPool: p.Name, ParamKind: p.Kind},
	}
	body, err := yaml.Marshal(t)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])[:16]
	t.Param[ParamSpec] = hash
	if cfg.Lima.Owner != "" {
		t.Param[ParamOwner] = cfg.Lima.Owner
	}
	out, err := yaml.Marshal(t)
	if err != nil {
		return nil, "", err
	}
	header := []byte("# Written by packmule. Changes here are lost when packmule rebuilds the VM.\n")
	return append(header, out...), hash, nil
}

type additionalDisk struct {
	Name   string `json:"name"`
	Format bool   `json:"format"`
	FSType string `json:"fsType"`
}

// CloneSets returns the limactl --set expressions that turn a copy of the base
// VM into VM number n of the pool.
func CloneSets(p *config.Pool, n int) ([]string, error) {
	var sets []string
	if p.Kind == config.KindBuildbox {
		forwards := []portForward{
			{GuestPort: BuilderGuestPort, HostIP: p.Buildbox.Listen, HostPort: BuilderPort(p, n)},
			closedPorts,
		}
		js, err := json.Marshal(forwards)
		if err != nil {
			return nil, err
		}
		sets = append(sets, ".portForwards = "+string(js))
	}
	if disk := CacheDiskFor(p, n); disk != "" {
		disks := []additionalDisk{{Name: disk, Format: true, FSType: "ext4"}}
		js, err := json.Marshal(disks)
		if err != nil {
			return nil, err
		}
		nameJS, err := json.Marshal(disk)
		if err != nil {
			return nil, err
		}
		sets = append(sets, ".additionalDisks = "+string(js), ".param."+ParamCacheDisk+" = "+string(nameJS))
	}
	return sets, nil
}

// BuilderPort is the host port of the builder SSH server of VM n.
func BuilderPort(p *config.Pool, n int) int { return p.Buildbox.Port + n - 1 }
