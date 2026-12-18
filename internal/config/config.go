// Package config reads and checks packmule.yaml.
package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Pool kinds.
const (
	KindRunner   = "runner"
	KindBuildbox = "buildbox"
)

// Recycle modes for runner pools.
const (
	RecycleSlot = "slot"
	RecycleVM   = "vm"
)

// Scale-down actions.
const (
	ScaleDownStop   = "stop"
	ScaleDownDelete = "delete"
)

// Egress modes.
const (
	EgressInternet = "internet"
	EgressOpen     = "open"
)

// VM backends.
const (
	BackendLima  = "lima"
	BackendIncus = "incus"
)

// hostOS is runtime.GOOS; tests override it to verify cross-OS validation.
var hostOS = runtime.GOOS

// Config is the whole packmule.yaml file.
type Config struct {
	// ID changes on init, including when a deleted config is recreated.
	ID          string      `yaml:"id"`
	Host        Host        `yaml:"host"`
	Lima        Lima        `yaml:"lima"`
	Incus       Incus       `yaml:"incus"`
	GitHub      GitHub      `yaml:"github"`
	Coordinator Coordinator `yaml:"coordinator"`
	Pools       []Pool      `yaml:"pools"`
	Remote      Remote      `yaml:"remote"`

	// Path is the file the config was read from.
	Path string `yaml:"-"`
	// Owner uniquely identifies this config's fleet across VM backends.
	Owner string `yaml:"-"`
}

// Host describes this machine and when it accepts new work.
type Host struct {
	// Name goes into VM runner names. Defaults to the short host name.
	Name string `yaml:"name"`
	// Backend selects the VM backend: "incus" (recommended on Linux) or
	// "lima" (required on macOS; secondary on Linux). Empty defaults to
	// "lima" so existing configs keep their running fleet on upgrade.
	Backend string `yaml:"backend"`
	// ReserveMemory is the memory the host keeps for its owner. A VM starts
	// only if this much stays available after its own memory, and no new work
	// starts below it unless min_available_memory sets a separate job limit.
	ReserveMemory Size `yaml:"reserve_memory"`
	// MinAvailableMemory is the lowest available host memory at which runner
	// and build-box pools still accept new jobs. 0 uses reserve_memory.
	MinAvailableMemory Size `yaml:"min_available_memory"`
	// MaxMemoryPSI is the highest Linux memory PSI "some avg10" (in percent)
	// at which new jobs still start. 0 uses 10%. Ignored outside Linux.
	MaxMemoryPSI float64 `yaml:"max_memory_psi"`
	// MaxVMMemory is the most memory all packmule VMs of this host may have
	// together, counted by their configured memory. 0: no limit.
	MaxVMMemory Size `yaml:"max_vm_memory"`
	// MaxCPUPercent is the highest host CPU use, outside packmule VMs, at which
	// new work still starts.
	MaxCPUPercent float64 `yaml:"max_cpu_percent"`
	// IdleSeconds makes new work wait until nobody used the keyboard or mouse
	// for this many seconds. macOS only. 0 turns the check off.
	IdleSeconds int `yaml:"idle_seconds"`
	// StopVMsWhenBusy stops VMs that run no job while the host refuses work,
	// so the owner gets the memory back.
	StopVMsWhenBusy bool `yaml:"stop_vms_when_busy"`
	// AWDLOffWhileBusy turns the AirDrop interface awdl0 off while a job runs
	// on this host and on again afterwards, because AWDL makes Wi-Fi latency
	// jump. macOS only. It needs a sudoers rule that allows
	// `/sbin/ifconfig awdl0 down` and `/sbin/ifconfig awdl0 up` without a
	// password.
	AWDLOffWhileBusy bool `yaml:"awdl_off_while_busy"`
	// Interval is the time between two agent passes.
	Interval Duration `yaml:"interval"`
	// StateDir holds keys, overrides and logs.
	StateDir string `yaml:"state_dir"`
	// DiskIO limits the disk use of each VM, so a slow disk stays usable
	// for the owner. Pools can override it.
	DiskIO DiskIO `yaml:"disk_io"`
}

// DiskIO caps the disk use of one VM. 0 leaves a value without a cap.
type DiskIO struct {
	// ReadBandwidth and WriteBandwidth are bytes per second, such as 60M.
	ReadBandwidth  Size `yaml:"read_bandwidth"`
	WriteBandwidth Size `yaml:"write_bandwidth"`
	ReadIOPS       int  `yaml:"read_iops"`
	WriteIOPS      int  `yaml:"write_iops"`
	// Priority is normal (the default), low or idle: the disk priority of the
	// VM against the owner's programs. Linux only.
	Priority string `yaml:"priority"`
}

// Capped reports whether d sets a bandwidth or IOPS cap.
func (d DiskIO) Capped() bool {
	return d.ReadBandwidth > 0 || d.WriteBandwidth > 0 || d.ReadIOPS > 0 || d.WriteIOPS > 0
}

// DiskIOOverride is a pool's disk_io. Each field it sets, 0 included,
// replaces the one in host.disk_io.
type DiskIOOverride struct {
	ReadBandwidth  *Size  `yaml:"read_bandwidth"`
	WriteBandwidth *Size  `yaml:"write_bandwidth"`
	ReadIOPS       *int   `yaml:"read_iops"`
	WriteIOPS      *int   `yaml:"write_iops"`
	Priority       string `yaml:"priority"`
}

// PoolDiskIO returns the disk limits of the pool's VMs: host.disk_io, with
// each value that the pool's disk_io sets in its place.
func (c *Config) PoolDiskIO(p *Pool) DiskIO {
	d := c.Host.DiskIO
	if o := p.DiskIO; o != nil {
		set := func(dst *Size, v *Size) {
			if v != nil {
				*dst = *v
			}
		}
		set(&d.ReadBandwidth, o.ReadBandwidth)
		set(&d.WriteBandwidth, o.WriteBandwidth)
		if o.ReadIOPS != nil {
			d.ReadIOPS = *o.ReadIOPS
		}
		if o.WriteIOPS != nil {
			d.WriteIOPS = *o.WriteIOPS
		}
		if o.Priority != "" {
			d.Priority = o.Priority
		}
	}
	if d.Priority == "" {
		d.Priority = "normal"
	}
	return d
}

// DiskLimits reports whether any pool's VMs get a disk cap, and the disk
// priority whose scheduler need is the strictest: low (needs BFQ) before
// idle (BFQ or mq-deadline) before normal.
func (c *Config) DiskLimits() (capped bool, priority string) {
	rank := map[string]int{"normal": 0, "idle": 1, "low": 2}
	priority = "normal"
	for i := range c.Pools {
		d := c.PoolDiskIO(&c.Pools[i])
		capped = capped || d.Capped()
		if rank[d.Priority] > rank[priority] {
			priority = d.Priority
		}
	}
	return capped, priority
}

// Lima settings shared by all pools.
type Lima struct {
	Home    string `yaml:"-"`
	Owner   string `yaml:"-"`
	Limactl string `yaml:"limactl"`
	// Template is a Lima image template, such as ubuntu-24.04 or debian-12.
	Template string `yaml:"template"`
	// VMType is vz, qemu or krunkit. Empty lets Lima choose.
	VMType string   `yaml:"vm_type"`
	DNS    []string `yaml:"dns"`
	// StartTimeout bounds how long creating and provisioning one VM may take.
	StartTimeout Duration `yaml:"start_timeout"`
}

// Incus settings shared by all pools when host.backend is "incus".
type Incus struct {
	// Socket is the path to the local incusd Unix socket. Empty uses
	// $INCUS_SOCKET or Incus's default (/var/lib/incus/unix.socket).
	Socket string `yaml:"socket"`
	// Project is the Incus project holding this fleet's VMs and cache volumes.
	// Defaults to "default".
	Project string `yaml:"project"`
	// StoragePool is the Incus storage pool for VM disks and cache volumes.
	// Empty uses the pool from the project's default profile root disk.
	StoragePool string `yaml:"storage_pool"`
	// Network is the Incus bridge network for VMs. Empty uses the network
	// from the project's default profile.
	Network string `yaml:"network"`
	// Image is the default Incus VM image (for example "ubuntu-24.04",
	// "debian-12", or a SimpleStreams alias such as "images:ubuntu/24.04/cloud").
	// Defaults to "ubuntu-24.04".
	Image string `yaml:"image"`
	// DNS is the list of public DNS resolvers configured inside VMs.
	// Defaults to [1.1.1.1, 8.8.8.8].
	DNS []string `yaml:"dns"`
	// StartTimeout bounds how long creating and provisioning one VM may take.
	// Defaults to 30m.
	StartTimeout Duration `yaml:"start_timeout"`
}

// GitHub API access.
type GitHub struct {
	APIURL       string   `yaml:"api_url"`
	TokenEnv     string   `yaml:"token_env"`
	TokenCommand []string `yaml:"token_command"`
}

// Coordinator configures opt-in coordinated runner pools on this host.
type Coordinator struct {
	// URL is the coordinator base URL (http:// or https://).
	URL string `yaml:"url"`
	// TokenEnv is the environment variable holding the agent bearer token.
	TokenEnv string `yaml:"token_env"`
	// TokenCommand is an optional command that prints the agent bearer token.
	TokenCommand []string `yaml:"token_command"`
}

// VMRange is the number of VMs a pool may run.
type VMRange struct {
	Min int `yaml:"min"`
	Max int `yaml:"max"`
}

// Pool is a group of identical VMs with one job.
type Pool struct {
	Name string  `yaml:"name"`
	Kind string  `yaml:"kind"`
	VMs  VMRange `yaml:"vms"`
	// Slots is the number of jobs one VM runs at the same time.
	Slots int `yaml:"slots"`
	// SlotsWhenActive lets a pool keep taking jobs while the owner uses the
	// host (see host.idle_seconds), with at most this many jobs per VM. 0, the
	// default, takes no new jobs then.
	SlotsWhenActive int `yaml:"slots_when_active"`
	// MinVMsWhenIdle replaces vms.min while nobody uses the host (see
	// host.idle_seconds). With 0, an unused VM of the pool stops after
	// idle_timeout while the owner is away, so another pool gets its memory.
	// nil keeps vms.min at all times.
	MinVMsWhenIdle *int `yaml:"min_vms_when_idle"`
	CPUs           int  `yaml:"cpus"`
	Memory         Size `yaml:"memory"`
	Disk           Size `yaml:"disk"`
	// Template overrides lima.template for this pool.
	Template string `yaml:"template"`
	// Egress is "internet" (the default: the VM reaches the internet but not
	// the LAN, the host or private ranges) or "open".
	Egress   string   `yaml:"egress"`
	Packages []string `yaml:"packages"`
	// Docker installs Docker Engine and lets job users run it.
	Docker bool `yaml:"docker"`
	// Provision is a root shell script that runs once when the base image is
	// built.
	Provision string `yaml:"provision"`
	// IdleTimeout is how long a VM above the minimum may sit without jobs
	// before it scales down.
	IdleTimeout Duration `yaml:"idle_timeout"`
	ScaleDown   string   `yaml:"scale_down"`

	// DiskIO overrides host.disk_io for the VMs of this pool.
	DiskIO *DiskIOOverride `yaml:"disk_io"`

	Runner   *RunnerSpec   `yaml:"runner"`
	Buildbox *BuildboxSpec `yaml:"buildbox"`
}

// RunnerSpec configures GitHub Actions runners.
type RunnerSpec struct {
	// Repo is owner/name. Runners register to it and its queue drives scaling.
	Repo string `yaml:"repo"`
	// Org registers runners at the organization. Repos lists the repositories
	// whose queues drive scaling.
	Org   string   `yaml:"org"`
	Repos []string `yaml:"repos"`
	// Labels a job must ask for. self-hosted, linux and the CPU architecture
	// are added when missing.
	Labels []string `yaml:"labels"`
	Group  int      `yaml:"group"`
	// Version of actions/runner, or "latest".
	Version string `yaml:"version"`
	// Recycle is "slot" (wipe the slot user after each job) or "vm" (throw
	// away the whole VM after each job; needs slots: 1).
	Recycle string `yaml:"recycle"`
	// Sudo gives job users passwordless sudo inside the VM.
	Sudo bool `yaml:"sudo"`
	// KeepCache keeps the job work folder (_work), the tool cache and the
	// pnpm store of a slot user between jobs, so CI does not download them
	// again. Everything else in the home folder is still deleted. A job can
	// change these folders for the next job, so use it only for trusted
	// repositories.
	KeepCache bool `yaml:"keep_cache"`
	// CacheDisk is the size of a persistent Lima disk attached to each VM of
	// the pool (one per VM number). It holds Docker's data root (when docker
	// is set) and the slot homes (keeping _work, toolcache and pnpm-store
	// when keep_cache is set) so caches survive base-image updates and VM
	// replacements. 0 disables it.
	CacheDisk Size `yaml:"cache_disk"`
	// AllowPublicRepos lets runners serve public repositories. Anyone can open
	// a pull request there, so it is off by default.
	AllowPublicRepos bool `yaml:"allow_public_repos"`
	// Coordinated replaces independent GitHub queue polling with coordinator
	// reservations and heartbeat capacity reporting.
	Coordinated bool `yaml:"coordinated"`
	// Warm fills the kept caches of each idle slot, and fills them again
	// after the warm files change. Jobs go to warm slots first. Needs
	// keep_cache and coordinated.
	Warm *WarmSpec `yaml:"warm"`
}

// WarmSpec configures the warm-up of runner slot caches.
type WarmSpec struct {
	// Repo is the repository whose default branch holds Files. The default
	// is runner.repo; org pools must set it.
	Repo string `yaml:"repo"`
	// Files are paths in the repository, such as lockfiles. The agent reads
	// them from the default branch through the GitHub API and copies them
	// into the folder where Script runs. A change of one of them warms the
	// slots again.
	Files []string `yaml:"files"`
	// Script is a bash script that runs as the slot user, with the slot's
	// HOME and runner environment (RUNNER_TOOL_CACHE, the pnpm store), in a
	// folder that holds Files.
	Script string `yaml:"script"`
}

// WarmRepo is the repository whose files the warm-up reads.
func (r *RunnerSpec) WarmRepo() string {
	if r == nil || r.Warm == nil {
		return ""
	}
	if r.Warm.Repo != "" {
		return r.Warm.Repo
	}
	return r.Repo
}

// BuildboxSpec configures SSH build boxes for `packmule run`.
type BuildboxSpec struct {
	// Listen is the host address of the builder SSH port. 127.0.0.1 keeps it
	// on this machine; use a LAN or Tailscale address to share it.
	Listen string `yaml:"listen"`
	// Port is the host port of the first VM. VM n uses Port+n-1.
	Port int `yaml:"port"`
	// AuthorizedKeys are public keys, or files holding them, that may run
	// jobs. The packmule client key of this host is always allowed.
	AuthorizedKeys []string `yaml:"authorized_keys"`
	// JobMemory is an optional per-job cgroup memory limit (e.g. 4GiB) enforced
	// on each build-box job so one OOM kills only that job. 0: no per-job limit.
	JobMemory Size `yaml:"job_memory"`
	// CacheDisk is the size of a persistent disk attached to each build box
	// (one per VM number). It holds the builder's mirrors, worktrees and pnpm
	// store, so a new VM or base image keeps them. 0 disables it.
	CacheDisk Size `yaml:"cache_disk"`
}

// CacheDiskSize is the size of the persistent cache disk of each VM of the
// pool, or 0 without one.
func (p *Pool) CacheDiskSize() Size {
	switch {
	case p == nil:
		return 0
	case p.Kind == KindRunner && p.Runner != nil:
		return p.Runner.CacheDisk
	case p.Kind == KindBuildbox && p.Buildbox != nil:
		return p.Buildbox.CacheDisk
	}
	return 0
}

// MinVMs is vms.min, or min_vms_when_idle while nobody uses the host.
func (p *Pool) MinVMs(userActive bool) int {
	if p.MinVMsWhenIdle != nil && !userActive {
		return *p.MinVMsWhenIdle
	}
	return p.VMs.Min
}

// Remote lists build boxes on other machines for `packmule run`.
type Remote struct {
	Targets []Target `yaml:"targets"`
	// Local adds the build boxes of this host before the targets. Default true.
	Local *bool `yaml:"local"`
	// Fallback is "fail" (the default) or "local": run here when no build box
	// takes the job.
	Fallback string   `yaml:"fallback"`
	Timeout  Duration `yaml:"timeout"`
	// KeepLocal lists more globs of untracked files that packmule run never
	// sends, on top of its built-in list of secret files. A leading "!" sends
	// matching files after all.
	KeepLocal []string `yaml:"keep_local"`
}

// Target is one build box SSH endpoint.
type Target struct {
	Name string `yaml:"name"`
	// Host is an optional short name of the machine, such as mbp. `packmule
	// run --target` accepts it as well as the full name.
	Host string `yaml:"host"`
	// Address is host:port.
	Address string `yaml:"address"`
	User    string `yaml:"user"`
	Key     string `yaml:"key"`
	// HostKey is the public SSH host key, from `packmule targets` on that host.
	HostKey string `yaml:"host_key"`
}

var (
	poolName          = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	hostName          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,30}$`)
	nonHostChar       = regexp.MustCompile(`[^a-z0-9-]`)
	repoName          = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	ownerName         = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	labelName         = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	versionNum        = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	templateRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	incusImageRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*$`)
	incusShortImageRe = regexp.MustCompile(`^[a-z]+-[a-z0-9.]+$`)
	incusNameRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	packageRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9+.:=~-]*$`)
)

func validIncusImage(s string) bool {
	if !incusImageRe.MatchString(s) || strings.Contains(s, "..") {
		return false
	}
	if strings.HasSuffix(s, "/") || strings.HasSuffix(s, ":") {
		return false
	}
	if alias, ok := strings.CutPrefix(s, "local:"); ok {
		return alias != "" && !strings.HasPrefix(alias, "/")
	}
	if alias, ok := strings.CutPrefix(s, "images:"); ok {
		return strings.HasSuffix(alias, "/cloud") && strings.Count(alias, "/") >= 2
	}
	if strings.Contains(s, "/") {
		return strings.HasSuffix(s, "/cloud") && strings.Count(s, "/") >= 2
	}
	if s == "ubuntu-lts" {
		return false
	}
	return incusShortImageRe.MatchString(s)
}

// DefaultPath is where packmule looks for its config.
func DefaultPath() string {
	if p := os.Getenv("PACKMULE_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(xdgHome("XDG_CONFIG_HOME", ".config"), "packmule", "packmule.yaml")
}

func xdgHome(env string, fallback ...string) string {
	if d := os.Getenv(env); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(append([]string{home}, fallback...)...)
}

// Load reads, fills in defaults and checks a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no config at %s. Run `packmule init` to write one, or pass --config", path)
		}
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Resolve aliases, but keep copies of the same YAML independent. Include
	// the state root so switching keys and locks cannot adopt an old fleet.
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cfg.Path, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	root := cfg.Host.StateDir
	if !filepath.IsAbs(root) {
		root = filepath.Join(filepath.Dir(cfg.Path), root)
	}
	root = filepath.Clean(root)
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(cfg.Path + "\x00" + root + "\x00" + cfg.ID))
	cfg.Owner = fmt.Sprintf("%x", sum)
	cfg.Lima.Owner = cfg.Owner
	short := cfg.Owner[:16]
	cfg.Host.StateDir = filepath.Join(root, short)
	// Lima puts Unix sockets below the instance directory. Keep paths short
	// even when the state root is deep. Always derive it as part of the fleet
	// identity; the Incus driver never creates or reads this directory.
	cfg.Lima.Home = filepath.Join(home, ".packmule", short)
	return cfg, nil
}

// Parse reads a config from YAML, fills in defaults and checks it.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// GuestArch is the CPU architecture of VMs on this host, in GitHub runner terms.
func GuestArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "x64"
}

func (c *Config) applyDefaults() {
	if c.Host.Name == "" {
		h, _ := os.Hostname()
		h = strings.ToLower(strings.SplitN(h, ".", 2)[0])
		h = nonHostChar.ReplaceAllString(h, "-")
		h = strings.Trim(h, "-")
		if len(h) > 31 {
			h = h[:31]
		}
		if h == "" {
			h = "host"
		}
		c.Host.Name = h
	}
	if c.Host.Backend == "" {
		c.Host.Backend = BackendLima
	}
	if c.Host.ReserveMemory == 0 {
		c.Host.ReserveMemory = 2 * GiB
	}
	if c.Host.MaxCPUPercent == 0 {
		c.Host.MaxCPUPercent = 75
	}
	if c.Host.Interval == 0 {
		c.Host.Interval = Duration(15 * time.Second)
	}
	if c.Host.StateDir == "" {
		c.Host.StateDir = filepath.Join(xdgHome("XDG_STATE_HOME", ".local", "state"), "packmule")
	}
	c.Host.StateDir = ExpandHome(c.Host.StateDir)
	if c.Lima.Limactl == "" {
		c.Lima.Limactl = "limactl"
	}
	if c.Lima.Template == "" {
		c.Lima.Template = "ubuntu-24.04"
	}
	if len(c.Lima.DNS) == 0 {
		c.Lima.DNS = []string{"1.1.1.1", "8.8.8.8"}
	}
	if c.Lima.StartTimeout == 0 {
		c.Lima.StartTimeout = Duration(30 * time.Minute)
	}
	if c.Incus.Project == "" {
		c.Incus.Project = "default"
	}
	if c.Incus.Image == "" {
		c.Incus.Image = "ubuntu-24.04"
	}
	if len(c.Incus.DNS) == 0 {
		c.Incus.DNS = []string{"1.1.1.1", "8.8.8.8"}
	}
	if c.Incus.StartTimeout == 0 {
		c.Incus.StartTimeout = Duration(30 * time.Minute)
	}
	c.Incus.Socket = ExpandHome(c.Incus.Socket)
	if c.GitHub.APIURL == "" {
		c.GitHub.APIURL = "https://api.github.com"
	}
	c.GitHub.APIURL = strings.TrimRight(c.GitHub.APIURL, "/")
	if c.GitHub.TokenEnv == "" {
		c.GitHub.TokenEnv = "GITHUB_TOKEN"
	}
	if len(c.GitHub.TokenCommand) == 0 {
		c.GitHub.TokenCommand = []string{"gh", "auth", "token"}
	}
	c.Coordinator.URL = strings.TrimRight(strings.TrimSpace(c.Coordinator.URL), "/")
	if c.Coordinator.TokenEnv == "" {
		c.Coordinator.TokenEnv = "PACKMULE_COORDINATOR_AGENT_TOKEN"
	}
	for i := range c.Pools {
		p := &c.Pools[i]
		if p.Slots == 0 {
			p.Slots = 1
		}
		if p.CPUs == 0 {
			p.CPUs = 2
		}
		if p.Memory == 0 {
			p.Memory = 4 * GiB
		}
		if p.Disk == 0 {
			p.Disk = 40 * GiB
		}
		if p.Template == "" {
			if c.IsIncus() {
				p.Template = c.Incus.Image
			} else {
				p.Template = c.Lima.Template
			}
		}
		if p.Egress == "" {
			p.Egress = EgressInternet
		}
		if p.IdleTimeout == 0 {
			p.IdleTimeout = Duration(10 * time.Minute)
		}
		if p.ScaleDown == "" {
			p.ScaleDown = ScaleDownStop
		}
		if p.Kind == KindRunner && p.Runner != nil {
			if p.Runner.Group == 0 {
				p.Runner.Group = 1
			}
			if p.Runner.Version == "" {
				p.Runner.Version = "latest"
			}
			if p.Runner.Recycle == "" {
				p.Runner.Recycle = RecycleSlot
			}
			p.Runner.Labels = withDefaultLabels(p.Runner.Labels)
		}
		if p.Kind == KindBuildbox {
			if p.Buildbox == nil {
				p.Buildbox = &BuildboxSpec{}
			}
			if p.Buildbox.Listen == "" {
				p.Buildbox.Listen = "127.0.0.1"
			}
			if p.Buildbox.Port == 0 {
				p.Buildbox.Port = 2222
			}
		}
	}
	if c.Remote.Local == nil {
		t := true
		c.Remote.Local = &t
	}
	if c.Remote.Fallback == "" {
		c.Remote.Fallback = "fail"
	}
	if c.Remote.Timeout == 0 {
		c.Remote.Timeout = Duration(10 * time.Minute)
	}
	for i := range c.Remote.Targets {
		t := &c.Remote.Targets[i]
		if t.User == "" {
			t.User = "builder"
		}
		if t.Name == "" {
			t.Name = t.Address
		}
	}
}

func withDefaultLabels(labels []string) []string {
	want := []string{"self-hosted", "linux", GuestArch()}
	have := map[string]bool{}
	for _, l := range labels {
		have[strings.ToLower(l)] = true
	}
	out := []string{}
	for _, l := range want {
		if !have[l] {
			out = append(out, l)
		}
	}
	return append(out, labels...)
}

func validateDiskIO(where string, d DiskIO, isIncus bool, add func(string, ...any)) {
	if d.ReadIOPS < 0 || d.WriteIOPS < 0 {
		add("%s: read_iops and write_iops must not be negative", where)
	}
	if isIncus {
		if d.ReadBandwidth > 0 && d.ReadIOPS > 0 {
			add("%s: Incus supports either read_bandwidth or read_iops, not both; prefer read_bandwidth", where)
		}
		if d.WriteBandwidth > 0 && d.WriteIOPS > 0 {
			add("%s: Incus supports either write_bandwidth or write_iops, not both; prefer write_bandwidth", where)
		}
	}
	switch d.Priority {
	case "", "normal", "low", "idle":
	default:
		add("%s: priority must be normal, low or idle, not %q", where, d.Priority)
	}
	if d.Priority != "" && d.Priority != "normal" && hostOS != "linux" {
		add("%s: priority works only on Linux; remove it on %s", where, hostOS)
	}
}

// Validate checks the config and names every problem it finds.
func (c *Config) Validate() error {
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	if !hostName.MatchString(c.Host.Name) {
		add("host.name %q must be letters, digits and dashes, at most 31 characters", c.Host.Name)
	}
	switch c.Host.Backend {
	case BackendLima:
	case BackendIncus:
		if hostOS != "linux" {
			add("host.backend %q works only on Linux; use %q on %s", c.Host.Backend, BackendLima, hostOS)
		}
	default:
		add("host.backend must be %s or %s, not %q", BackendIncus, BackendLima, c.Host.Backend)
	}
	if c.Host.MaxCPUPercent < 0 || c.Host.MaxCPUPercent > 100 {
		add("host.max_cpu_percent must be between 0 and 100")
	}
	if math.IsNaN(c.Host.MaxMemoryPSI) || math.IsInf(c.Host.MaxMemoryPSI, 0) || c.Host.MaxMemoryPSI < 0 || c.Host.MaxMemoryPSI > 100 {
		add("host.max_memory_psi must be between 0 and 100")
	}
	if c.Host.MinAvailableMemory > 0 && c.Host.MinAvailableMemory < c.Host.ReserveMemory {
		add("host.min_available_memory must be at least host.reserve_memory")
	}
	if c.Host.IdleSeconds < 0 {
		add("host.idle_seconds must not be negative")
	}
	if c.Host.IdleSeconds > 0 && hostOS != "darwin" {
		add("host.idle_seconds works only on macOS; set it to 0 on %s", hostOS)
	}
	if c.Host.AWDLOffWhileBusy && hostOS != "darwin" {
		add("host.awdl_off_while_busy works only on macOS; remove it on %s", hostOS)
	}
	if c.Host.Interval.D() < 5*time.Second {
		add("host.interval must be at least 5s")
	}
	validateDiskIO("host.disk_io", c.Host.DiskIO, c.IsIncus(), add)
	if !templateRe.MatchString(c.Lima.Template) {
		add("lima.template %q is not a Lima template name such as ubuntu-24.04", c.Lima.Template)
	}
	switch c.Lima.VMType {
	case "", "vz", "qemu", "krunkit":
	default:
		add("lima.vm_type must be vz, qemu, krunkit or empty, not %q", c.Lima.VMType)
	}
	for _, d := range c.Lima.DNS {
		if net.ParseIP(d) == nil {
			add("lima.dns entry %q is not an IP address", d)
		}
	}
	if !incusNameRe.MatchString(c.Incus.Project) {
		add("incus.project %q is not a valid Incus project name", c.Incus.Project)
	}
	if c.Incus.StoragePool != "" && !incusNameRe.MatchString(c.Incus.StoragePool) {
		add("incus.storage_pool %q is not a valid Incus storage pool name", c.Incus.StoragePool)
	}
	if c.Incus.Network != "" && !incusNameRe.MatchString(c.Incus.Network) {
		add("incus.network %q is not a valid Incus network name", c.Incus.Network)
	}
	if !validIncusImage(c.Incus.Image) {
		add("incus.image %q is not a valid Incus image name such as ubuntu-24.04 or images:ubuntu/24.04/cloud", c.Incus.Image)
	}
	for _, d := range c.Incus.DNS {
		if net.ParseIP(d) == nil {
			add("incus.dns entry %q is not an IP address", d)
		}
	}
	if c.Coordinator.URL != "" {
		u, err := url.Parse(c.Coordinator.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			add("coordinator.url %q must be an http:// or https:// URL with a host", c.Coordinator.URL)
		}
	}

	seen := map[string]bool{}
	cachePrefixes := map[string]string{}
	ports := map[string]string{}
	for i, p := range c.Pools {
		where := fmt.Sprintf("pools[%d]", i)
		if p.Name != "" {
			where = fmt.Sprintf("pool %q", p.Name)
		}
		if !poolName.MatchString(p.Name) {
			add("%s: name must start with a letter and use only lowercase letters and digits, at most 16", where)
		}
		if seen[p.Name] {
			add("%s: two pools have this name", where)
		}
		seen[p.Name] = true
		if p.VMs.Min < 0 || p.VMs.Max < p.VMs.Min {
			add("%s: vms.min must be 0 or more and vms.max at least vms.min", where)
		}
		if p.VMs.Max > 50 {
			add("%s: vms.max above 50 is not supported", where)
		}
		if p.Slots < 1 || p.Slots > 32 {
			add("%s: slots must be between 1 and 32", where)
		}
		if o := p.DiskIO; o != nil {
			d := DiskIO{Priority: o.Priority}
			if o.ReadIOPS != nil {
				d.ReadIOPS = *o.ReadIOPS
			}
			if o.WriteIOPS != nil {
				d.WriteIOPS = *o.WriteIOPS
			}
			validateDiskIO(where+": disk_io", d, false, add)
		}
		if c.IsIncus() && p.DiskIO != nil {
			eff := c.PoolDiskIO(&p)
			if eff.ReadBandwidth > 0 && eff.ReadIOPS > 0 {
				add("%s: disk_io: Incus supports either read_bandwidth or read_iops, not both; prefer read_bandwidth", where)
			}
			if eff.WriteBandwidth > 0 && eff.WriteIOPS > 0 {
				add("%s: disk_io: Incus supports either write_bandwidth or write_iops, not both; prefer write_bandwidth", where)
			}
		}
		if p.SlotsWhenActive < 0 || p.SlotsWhenActive > p.Slots {
			add("%s: slots_when_active must be between 0 and slots", where)
		}
		if n := p.MinVMsWhenIdle; n != nil {
			if *n < 0 || *n > p.VMs.Max {
				add("%s: min_vms_when_idle must be between 0 and vms.max", where)
			}
			if c.Host.IdleSeconds <= 0 {
				add("%s: min_vms_when_idle needs host.idle_seconds, which tells packmule whether the owner uses the host", where)
			}
		}
		if p.CPUs < 1 {
			add("%s: cpus must be at least 1", where)
		}
		if p.Memory < 1*GiB {
			add("%s: memory must be at least 1GiB", where)
		}
		if max := c.Host.MaxVMMemory; max > 0 && p.Memory > max {
			add("%s: memory %s is more than host.max_vm_memory %s, so its VMs could never start", where, p.Memory, max)
		}
		if p.Disk < 10*GiB {
			add("%s: disk must be at least 10GiB", where)
		}
		if c.IsIncus() {
			if !validIncusImage(p.Template) {
				add("%s: template %q is not a valid Incus image name", where, p.Template)
			}
		} else if !templateRe.MatchString(p.Template) {
			add("%s: template %q is not a Lima template name", where, p.Template)
		}
		if p.Egress != EgressInternet && p.Egress != EgressOpen {
			add("%s: egress must be internet or open", where)
		}
		if p.ScaleDown != ScaleDownStop && p.ScaleDown != ScaleDownDelete {
			add("%s: scale_down must be stop or delete", where)
		}
		for _, pkg := range p.Packages {
			if !packageRe.MatchString(pkg) {
				add("%s: package %q is not a valid package name", where, pkg)
			}
		}
		if p.Name != "" && p.CacheDiskSize() > 0 {
			pfx := CacheDiskPrefix(p.Name)
			if other, dup := cachePrefixes[pfx]; dup && other != p.Name {
				add("%s: cache disk prefix %q collides with pool %q", where, pfx, other)
			}
			cachePrefixes[pfx] = p.Name
		}
		switch p.Kind {
		case KindRunner:
			if p.Buildbox != nil {
				add("%s: a runner pool must not have a buildbox section", where)
			}
			if p.Runner == nil {
				add("%s: a runner pool needs a runner section with repo or org", where)
				continue
			}
			r := p.Runner
			if (r.Repo == "") == (r.Org == "") {
				add("%s: runner needs exactly one of repo or org", where)
			}
			if r.Repo != "" && !repoName.MatchString(r.Repo) {
				add("%s: runner.repo %q must be owner/name", where, r.Repo)
			}
			if r.Org != "" && !ownerName.MatchString(r.Org) {
				add("%s: runner.org %q is not a GitHub organization name", where, r.Org)
			}
			if r.Org != "" && len(r.Repos) == 0 {
				add("%s: runner.repos must list the repositories whose jobs this pool serves", where)
			}
			if r.Repo != "" && len(r.Repos) > 0 {
				add("%s: runner.repos is only for org pools", where)
			}
			for _, rp := range r.Repos {
				full := rp
				if !strings.Contains(rp, "/") {
					full = r.Org + "/" + rp
				}
				if !repoName.MatchString(full) {
					add("%s: runner.repos entry %q is not a repository name", where, rp)
				}
			}
			for _, l := range r.Labels {
				if !labelName.MatchString(l) {
					add("%s: label %q may use only letters, digits and _.:-", where, l)
				}
			}
			if len(r.Labels) > 100 {
				add("%s: GitHub allows at most 100 labels", where)
			}
			if r.Version != "latest" && !versionNum.MatchString(r.Version) {
				add("%s: runner.version must be latest or a version such as 2.330.0", where)
			}
			if r.Recycle != RecycleSlot && r.Recycle != RecycleVM {
				add("%s: runner.recycle must be slot or vm", where)
			}
			if r.Recycle == RecycleVM && p.Slots != 1 {
				add("%s: runner.recycle vm throws the VM away after each job, so slots must be 1", where)
			}
			if r.Group < 1 {
				add("%s: runner.group must be a runner group ID, 1 is the default group", where)
			}
			if r.Coordinated && c.Coordinator.URL == "" {
				add("%s: runner.coordinated requires coordinator.url", where)
			}
			if r.CacheDisk > 0 {
				if r.CacheDisk < 1*GiB {
					add("%s: runner.cache_disk must be at least 1GiB", where)
				}
				if !r.KeepCache && !p.Docker {
					add("%s: runner.cache_disk needs runner.keep_cache or docker", where)
				}
				if r.Recycle == RecycleVM {
					add("%s: runner.cache_disk keeps caches across VM replacements and cannot be used with runner.recycle vm", where)
				}
				if r.AllowPublicRepos {
					add("%s: runner.cache_disk keeps caches across jobs and cannot be used with runner.allow_public_repos", where)
				}
			}
			if w := r.Warm; w != nil {
				if !r.KeepCache {
					add("%s: runner.warm fills the kept caches and needs runner.keep_cache", where)
				}
				if r.Recycle == RecycleVM {
					add("%s: runner.warm cannot be used with runner.recycle vm: each job gets a new VM with cold caches", where)
				}
				if !r.Coordinated {
					add("%s: runner.warm needs runner.coordinated: true, so that the coordinator sends jobs to warm slots first", where)
				}
				if strings.TrimSpace(w.Script) == "" {
					add("%s: runner.warm.script must not be empty", where)
				}
				if w.Repo != "" && !repoName.MatchString(w.Repo) {
					add("%s: runner.warm.repo %q must be owner/name", where, w.Repo)
				}
				if r.WarmRepo() == "" {
					add("%s: runner.warm.repo is required for org pools", where)
				}
				if len(w.Files) > 20 {
					add("%s: runner.warm.files lists more than 20 files", where)
				}
				for _, f := range w.Files {
					if !validWarmFile(f) {
						add("%s: runner.warm.files entry %q must be a relative path in the repository", where, f)
					}
				}
			}
		case KindBuildbox:
			if p.Runner != nil {
				add("%s: a buildbox pool must not have a runner section", where)
			}
			b := p.Buildbox
			if ip := net.ParseIP(b.Listen); ip == nil {
				add("%s: buildbox.listen %q must be an IP address", where, b.Listen)
			} else if c.IsIncus() && ip.IsUnspecified() {
				add("%s: buildbox.listen %q cannot be a wildcard address with host.backend incus; use 127.0.0.1 for local-only access or a specific host LAN/Tailscale IP", where, b.Listen)
			} else if c.IsIncus() && !ip.IsLoopback() && ip.To4() == nil {
				add("%s: buildbox.listen %q must be an IPv4 address (or ::1 for local-only access) with host.backend incus; Incus NAT proxy forwarding uses IPv4", where, b.Listen)
			}
			if b.Port < 1024 || b.Port+p.VMs.Max > 65535 {
				add("%s: buildbox.port must leave room for one port per VM between 1024 and 65535", where)
			}
			for n := 0; n < max(p.VMs.Max, 1); n++ {
				key := b.Listen + ":" + strconv.Itoa(b.Port+n)
				if other, ok := ports[key]; ok && other != p.Name {
					add("%s: port %s is also used by pool %q", where, key, other)
				}
				ports[key] = p.Name
			}
			if b.JobMemory > 0 {
				if b.JobMemory < 64*MiB {
					add("%s: buildbox.job_memory must be at least 64MiB", where)
				}
				if b.JobMemory > p.Memory {
					add("%s: buildbox.job_memory %s is more than pool memory %s", where, b.JobMemory, p.Memory)
				}
			}
			if b.CacheDisk > 0 && b.CacheDisk < 1*GiB {
				add("%s: buildbox.cache_disk must be at least 1GiB", where)
			}
		default:
			add("%s: kind must be runner or buildbox, not %q", where, p.Kind)
		}
	}
	if c.Remote.Fallback != "fail" && c.Remote.Fallback != "local" {
		add("remote.fallback must be fail or local")
	}
	for i, g := range c.Remote.KeepLocal {
		if strings.TrimPrefix(g, "!") == "" || strings.ContainsAny(g, "\n\x00") {
			add("remote.keep_local[%d]: %q is not a glob", i, g)
		}
	}
	targetNames := map[string]bool{}
	for i, t := range c.Remote.Targets {
		if targetNames[t.Name] {
			add("duplicate remote target name %q", t.Name)
		}
		targetNames[t.Name] = true
		host, port, err := net.SplitHostPort(t.Address)
		n, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || host == "" || portErr != nil || n == 0 {
			add("remote.targets[%d]: address %q must be host:port", i, t.Address)
		}
		if t.HostKey == "" {
			add("remote.targets[%d]: host_key is required; copy it from `packmule targets` on that host", i)
		}
		if t.Host != "" && !hostName.MatchString(t.Host) {
			add("remote.targets[%d]: host %q must be letters, digits and dashes", i, t.Host)
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return errors.New("config is not valid:\n  - " + strings.Join(errs, "\n  - "))
	}
	return nil
}

// Backend returns the effective VM backend ("lima" or "incus").
func (c *Config) Backend() string {
	if c.Host.Backend == "" {
		return BackendLima
	}
	return c.Host.Backend
}

// IsIncus reports whether this config uses the Incus VM backend.
func (c *Config) IsIncus() bool { return c.Backend() == BackendIncus }

// FleetOwner returns the unique owner hash identifying this config's fleet.
func (c *Config) FleetOwner() string {
	if c.Owner != "" {
		return c.Owner
	}
	return c.Lima.Owner
}

// StartTimeout returns the configured VM creation and provisioning timeout for
// the active backend.
func (c *Config) StartTimeout() time.Duration {
	if c.IsIncus() {
		return c.Incus.StartTimeout.D()
	}
	return c.Lima.StartTimeout.D()
}

// Pool returns the pool with this name.
func (c *Config) Pool(name string) (*Pool, bool) {
	for i := range c.Pools {
		if c.Pools[i].Name == name {
			return &c.Pools[i], true
		}
	}
	return nil, false
}

// HasRunnerPools reports whether any pool runs GitHub Actions runners.
func (c *Config) HasRunnerPools() bool {
	for i := range c.Pools {
		if c.Pools[i].Kind == KindRunner {
			return true
		}
	}
	return false
}

// HasCoordinatedPools reports whether any pool uses coordinator reservations.
func (c *Config) HasCoordinatedPools() bool {
	for i := range c.Pools {
		if c.Pools[i].IsCoordinatedRunner() {
			return true
		}
	}
	return false
}

// ExpandHome replaces a leading ~/ with the home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

// Scope returns where runners of this pool register: "repos/o/r" or "orgs/o".
func (r *RunnerSpec) Scope() string {
	if r.Org != "" {
		return "orgs/" + r.Org
	}
	return "repos/" + r.Repo
}

// QueueRepos returns the owner/name repositories whose queues drive scaling.
func (r *RunnerSpec) QueueRepos() []string {
	if r.Repo != "" {
		return []string{r.Repo}
	}
	out := make([]string, 0, len(r.Repos))
	for _, rp := range r.Repos {
		if !strings.Contains(rp, "/") {
			rp = r.Org + "/" + rp
		}
		out = append(out, rp)
	}
	return out
}

// IsCoordinatedRunner reports whether this pool uses coordinator reservations
// instead of independent GitHub queue polling.
func (p *Pool) IsCoordinatedRunner() bool {
	return p.Kind == KindRunner && p.Runner != nil && p.Runner.Coordinated
}

// JobMemoryFloor returns the minimum available host memory required to admit
// a new job: min_available_memory when set, else reserve_memory.
func (h Host) JobMemoryFloor() Size {
	if h.MinAvailableMemory > 0 {
		return h.MinAvailableMemory
	}
	return h.ReserveMemory
}

// EffectiveMaxMemoryPSI returns the Linux memory PSI "some avg10" percentage
// ceiling above which no new job starts (default 10%).
func (h Host) EffectiveMaxMemoryPSI() float64 {
	if h.MaxMemoryPSI > 0 {
		return h.MaxMemoryPSI
	}
	return 10
}

// ReclaimThreshold returns the host available memory threshold below which
// idle QEMU VMs shorten their guest page-cache reclaim delay (1 GiB above the
// job admission floor).
func (h Host) ReclaimThreshold() Size {
	return h.JobMemoryFloor() + 1*GiB
}

// HasIOPSCaps reports whether the host or any pool sets read_iops or write_iops.
func (c *Config) HasIOPSCaps() bool {
	if len(c.Pools) == 0 {
		return c.Host.DiskIO.ReadIOPS > 0 || c.Host.DiskIO.WriteIOPS > 0
	}
	for i := range c.Pools {
		d := c.PoolDiskIO(&c.Pools[i])
		if d.ReadIOPS > 0 || d.WriteIOPS > 0 {
			return true
		}
	}
	return false
}

// ValidHostName reports whether s is a valid Packmule host name.
func ValidHostName(s string) bool { return hostName.MatchString(s) }

// ValidPoolName reports whether s is a valid Packmule pool name.
func ValidPoolName(s string) bool { return poolName.MatchString(s) }

// ValidRepoName reports whether s is a valid GitHub owner/name repository.
func ValidRepoName(s string) bool { return repoName.MatchString(s) }

// ValidLabelName reports whether s is a valid GitHub runner label.
func ValidLabelName(s string) bool { return labelName.MatchString(s) }

// validWarmFile reports whether f is a clean relative path in a repository.
func validWarmFile(f string) bool {
	if f == "" || strings.HasPrefix(f, "/") || strings.ContainsAny(f, "\\\x00\n") {
		return false
	}
	for _, part := range strings.Split(f, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// CacheDiskPrefix returns the Lima disk name prefix for a pool's cache disks.
// Keeping prefixes at most 9 characters ensures "<prefix><n>" (n <= 50) stays
// within 11 characters so Lima 2.0-2.2's 16-byte ext4 label ("lima-" + name)
// never truncates and never reformats on reboot.
func CacheDiskPrefix(pool string) string {
	if len(pool) <= 8 {
		return pool + "-"
	}
	sum := sha256.Sum256([]byte(pool))
	return fmt.Sprintf("d-%x-", sum[:3])
}
