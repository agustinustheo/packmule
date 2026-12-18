package incus

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
	"gopkg.in/yaml.v3"
)

const (
	// defaultImagesServer is the Linux Containers SimpleStreams image server.
	defaultImagesServer = "https://images.linuxcontainers.org"
	// balloonQEMUConf enables virtio-balloon free-page-reporting on Incus 6.0+
	// QEMU VMs so guest page-cache reclaim returns memory to the host.
	balloonQEMUConf = "[device \"qemu_balloon\"]\nfree-page-reporting = \"on\"\n"
	// bootScriptVersion bumps the base spec hash when the Incus boot wrapper
	// or network config changes.
	bootScriptVersion = "v2"
)

var shortImageRe = regexp.MustCompile(`^([a-z]+)-([a-z0-9.]+)$`)

// ImageRef describes a resolved Incus VM image source.
type ImageRef struct {
	Server string // SimpleStreams URL, empty when Local is true
	Alias  string // image alias on Server or in local Incus image store
	Local  bool
}

// ResolveImage maps a pool template / incus.image name to an Incus image
// source. Short names like "ubuntu-24.04" or "debian-12" map to
// "images:<distro>/<release>/cloud" on images.linuxcontainers.org.
func ResolveImage(ref string) ImageRef {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "ubuntu-24.04"
	}
	if alias, ok := strings.CutPrefix(ref, "local:"); ok {
		return ImageRef{Alias: alias, Local: true}
	}
	if alias, ok := strings.CutPrefix(ref, "images:"); ok {
		return ImageRef{Server: defaultImagesServer, Alias: alias}
	}
	if strings.Contains(ref, "/") {
		return ImageRef{Server: defaultImagesServer, Alias: ref}
	}
	if m := shortImageRe.FindStringSubmatch(ref); m != nil {
		return ImageRef{Server: defaultImagesServer, Alias: m[1] + "/" + m[2] + "/cloud"}
	}
	return ImageRef{Server: defaultImagesServer, Alias: ref}
}

const bootWrapperScript = `#!/bin/bash
set -Eeuo pipefail
mkdir -p /run/packmule /var/lib/packmule /etc/packmule
rm -f /run/packmule/ready /run/packmule/failed

on_exit() {
  local rc=$?
  if [ "$rc" -ne 0 ] && [ ! -f /run/packmule/ready ] && [ ! -f /run/packmule/failed ]; then
    printf "packmule boot failed (exit %s)\n" "$rc" > /run/packmule/failed
  fi
}
trap on_exit EXIT

if [ -f /etc/packmule/env ]; then
  set -a
  # shellcheck disable=SC1091
  . /etc/packmule/env
  set +a
fi

if [ -f /etc/systemd/resolved.conf.d/60-packmule.conf ] && systemctl is-active --quiet systemd-resolved 2>/dev/null; then
  systemctl restart systemd-resolved >/dev/null 2>&1 || true
fi

cache_disk="${PARAM_PackmuleCacheDisk:-}"
if [ -n "$cache_disk" ]; then
  case $cache_disk in
    *[!a-z0-9-]*|-*) echo "packmule: cache disk name '$cache_disk' is not valid" >&2; exit 1 ;;
  esac
  cache_mnt="/mnt/lima-${cache_disk}"
  mkdir -p "$cache_mnt"
  if ! mountpoint -q "$cache_mnt"; then
    dev=""
    for _ in $(seq 1 30); do
      for cand in /dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_incus_cache /dev/disk/by-id/virtio-incus_cache; do
        if [ -b "$cand" ]; then
          dev="$cand"
          break
        fi
      done
      [ -n "$dev" ] && break
      sleep 0.5
    done
    if [ -z "$dev" ]; then
      echo "packmule: cache disk device for incus_cache did not appear" >&2
      exit 1
    fi
    rc=0
    fstype=$(blkid -p -o value -s TYPE "$dev" 2>/dev/null) || rc=$?
    if [ "$rc" -eq 2 ]; then
      mkfs.ext4 -F -L "lima-${cache_disk}" "$dev"
    elif [ "$rc" -ne 0 ]; then
      echo "packmule: blkid failed on $dev (exit $rc); refusing to format" >&2
      exit 1
    elif [ "$fstype" = "ext4" ]; then
      # Replay journal and repair minor inconsistencies only if dirty.
      fsck_rc=0
      e2fsck -p "$dev" >/dev/null 2>&1 || fsck_rc=$?
      if [ "$fsck_rc" -ge 4 ]; then
        echo "packmule: e2fsck failed on $dev (exit $fsck_rc)" >&2
        exit 1
      fi
    fi
    mount -o noatime,commit=30 "$dev" "$cache_mnt"
    # Grow ext4 online if the custom block volume was resized.
    if [ "$rc" -eq 0 ] && [ "$fstype" = "ext4" ]; then
      resize2fs "$dev" >/dev/null 2>&1 || true
    fi
  fi
fi

/etc/packmule/provision.sh

# Reset machine-id on the base image after provisioning so each clone gets its
# own unique machine-id (and DHCP DUID) on first boot.
if [ "${PARAM_PackmuleBase:-}" = "1" ]; then
  truncate -s 0 /etc/machine-id 2>/dev/null || true
  rm -f /var/lib/dbus/machine-id
fi
`

const bootServiceUnit = `[Unit]
Description=packmule VM boot provisioning
After=cloud-config.service network-online.target
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/packmule-boot.sh

[Install]
WantedBy=multi-user.target
`

type cloudWriteFile struct {
	Path        string `yaml:"path"`
	Permissions string `yaml:"permissions"`
	Owner       string `yaml:"owner,omitempty"`
	Content     string `yaml:"content"`
}

type cloudConfig struct {
	WriteFiles []cloudWriteFile `yaml:"write_files"`
	RunCmd     [][]string       `yaml:"runcmd"`
}

// renderEnv formats /etc/packmule/env with safely single-quoted values.
func renderEnv(meta map[string]string, base bool) string {
	keys := []string{vm.MetaOwner, vm.MetaPool, vm.MetaKind, vm.MetaSpec, vm.MetaCacheDisk}
	var b strings.Builder
	for _, k := range keys {
		v := meta[k]
		if v == "" {
			continue
		}
		quoted := "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
		fmt.Fprintf(&b, "PARAM_%s=%s\n", k, quoted)
	}
	if base {
		b.WriteString("PARAM_PackmuleBase='1'\n")
	}
	return b.String()
}

func renderResolvedDropIn(dns []string) string {
	if len(dns) == 0 {
		return ""
	}
	return "[Resolve]\nDNS=" + strings.Join(dns, " ") + "\nFallbackDNS=\n"
}

type netplanConfig struct {
	Version   int                       `yaml:"version"`
	Ethernets map[string]netplanEthSpec `yaml:"ethernets"`
}

type netplanEthSpec struct {
	Match          map[string]string      `yaml:"match"`
	DHCP4          bool                   `yaml:"dhcp4"`
	DHCPIdentifier string                 `yaml:"dhcp-identifier,omitempty"`
	DHCP4Overrides map[string]bool        `yaml:"dhcp4-overrides,omitempty"`
	Nameservers    *netplanNameserverSpec `yaml:"nameservers,omitempty"`
}

type netplanNameserverSpec struct {
	Addresses []string `yaml:"addresses"`
}

// RenderNetworkConfig builds cloud-init.network-config so the VM's VirtIO NIC
// uses DHCPv4 keyed by MAC address (preventing DUID collisions across clones)
// while sending DNS queries directly to cfg.Incus.DNS.
func RenderNetworkConfig(dns []string) (string, error) {
	spec := netplanEthSpec{
		Match:          map[string]string{"driver": "virtio_net"},
		DHCP4:          true,
		DHCPIdentifier: "mac",
	}
	if len(dns) > 0 {
		spec.DHCP4Overrides = map[string]bool{"use-dns": false}
		spec.Nameservers = &netplanNameserverSpec{Addresses: dns}
	}
	nc := netplanConfig{
		Version:   2,
		Ethernets: map[string]netplanEthSpec{"eth0": spec},
	}
	b, err := yaml.Marshal(nc)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// RenderCloudInit builds cloud-init.user-data for an Incus VM (base or clone).
// When base is true, it writes the full provisioning script, boot wrapper,
// resolved drop-in, and systemd unit. On clones, it updates /etc/packmule/env
// (for example PARAM_PackmuleCacheDisk) while keeping the provisioned scripts.
func RenderCloudInit(cfg *config.Config, pool *config.Pool, meta map[string]string, base bool) (string, error) {
	files := []cloudWriteFile{
		{
			Path:        "/etc/packmule/env",
			Permissions: "0600",
			Content:     renderEnv(meta, base),
		},
	}
	if base {
		script, err := vmspec.ProvisionScript(pool)
		if err != nil {
			return "", err
		}
		files = append(files,
			cloudWriteFile{
				Path:        "/etc/packmule/provision.sh",
				Permissions: "0700",
				Content:     script,
			},
			cloudWriteFile{
				Path:        "/usr/local/sbin/packmule-boot.sh",
				Permissions: "0700",
				Content:     bootWrapperScript,
			},
			cloudWriteFile{
				Path:        "/etc/systemd/system/packmule-boot.service",
				Permissions: "0644",
				Content:     bootServiceUnit,
			},
		)
		if dropIn := renderResolvedDropIn(cfg.Incus.DNS); dropIn != "" {
			files = append(files, cloudWriteFile{
				Path:        "/etc/systemd/resolved.conf.d/60-packmule.conf",
				Permissions: "0644",
				Content:     dropIn,
			})
		}
	}
	cc := cloudConfig{
		WriteFiles: files,
		RunCmd: [][]string{
			{"systemctl", "daemon-reload"},
			{"systemctl", "enable", "--no-block", "packmule-boot.service"},
			{"systemctl", "start", "--no-block", "packmule-boot.service"},
		},
	}
	body, err := yaml.Marshal(cc)
	if err != nil {
		return "", err
	}
	return "#cloud-config\n" + string(body), nil
}

type specFingerprint struct {
	Backend        string   `json:"backend"`
	BootVersion    string   `json:"boot_version"`
	Image          ImageRef `json:"image"`
	CPUs           int      `json:"cpus"`
	MemoryMiB      int64    `json:"memory_mib"`
	DiskMiB        int64    `json:"disk_mib"`
	StoragePool    string   `json:"storage_pool,omitempty"`
	Network        string   `json:"network,omitempty"`
	DNS            []string `json:"dns"`
	Balloon        string   `json:"balloon"`
	Pool           string   `json:"pool"`
	Kind           string   `json:"kind"`
	BuildboxListen string   `json:"buildbox_listen,omitempty"`
	BuildboxPort   int      `json:"buildbox_port,omitempty"`
	Provision      string   `json:"provision"`
}

// ComputeSpecHash returns the deterministic 16-hex spec hash for an Incus pool
// base image. Changes to any base-image input alter the hash so existing VMs
// are replaced cleanly.
func ComputeSpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	script, err := vmspec.ProvisionScript(pool)
	if err != nil {
		return "", err
	}
	fp := specFingerprint{
		Backend:     config.BackendIncus,
		BootVersion: bootScriptVersion,
		Image:       ResolveImage(pool.Template),
		CPUs:        pool.CPUs,
		MemoryMiB:   pool.Memory.MiB(),
		DiskMiB:     pool.Disk.MiB(),
		StoragePool: cfg.Incus.StoragePool,
		Network:     cfg.Incus.Network,
		DNS:         cfg.Incus.DNS,
		Balloon:     balloonQEMUConf,
		Pool:        pool.Name,
		Kind:        pool.Kind,
		Provision:   script,
	}
	if pool.Kind == config.KindBuildbox && pool.Buildbox != nil {
		fp.BuildboxListen = pool.Buildbox.Listen
		fp.BuildboxPort = pool.Buildbox.Port
	}
	b, err := json.Marshal(fp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16], nil
}
