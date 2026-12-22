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
	defaultImagesServer = "https://images.linuxcontainers.org"
	balloonQEMUConf     = "[device \"qemu_balloon\"]\nfree-page-reporting = \"on\"\n"
	bootScriptVersion   = "v2"
)

var shortImageRe = regexp.MustCompile(`^([a-z]+)-([a-z0-9.]+)$`)

// ImageRef describes a resolved Incus VM image source.
type ImageRef struct {
	Server string
	Alias  string
	Local  bool
}

// ResolveImage maps a pool template / incus.image name to an Incus image source.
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
        [ -b "$cand" ] && { dev="$cand"; break; }
      done
      [ -n "$dev" ] && break
      sleep 0.5
    done
    [ -n "$dev" ] || { echo "packmule: cache disk device for incus_cache did not appear" >&2; exit 1; }
    rc=0
    fstype=$(blkid -p -o value -s TYPE "$dev" 2>/dev/null) || rc=$?
    if [ "$rc" -eq 2 ]; then
      if command -v mkfs.xfs >/dev/null 2>&1; then
        mkfs.xfs -f -m reflink=1,crc=1 -L "lima-${cache_disk}" "$dev"
        fstype=xfs
      else
        mkfs.ext4 -F -L "lima-${cache_disk}" "$dev"
        fstype=ext4
      fi
    elif [ "$rc" -ne 0 ]; then
      echo "packmule: blkid failed on $dev (exit $rc); refusing to format" >&2
      exit 1
    elif [ "$fstype" = "ext4" ]; then
      fsck_rc=0
      e2fsck -p "$dev" >/dev/null 2>&1 || fsck_rc=$?
      [ "$fsck_rc" -lt 4 ] || { echo "packmule: e2fsck failed on $dev (exit $fsck_rc)" >&2; exit 1; }
    fi
    if [ "$fstype" = "xfs" ]; then
      mount -o noatime "$dev" "$cache_mnt"
      [ "$rc" -eq 0 ] && xfs_growfs "$cache_mnt" >/dev/null 2>&1 || true
    else
      mount -o noatime,commit=30 "$dev" "$cache_mnt"
      [ "$rc" -eq 0 ] && [ "$fstype" = "ext4" ] && resize2fs "$dev" >/dev/null 2>&1 || true
    fi
  fi
fi

/etc/packmule/provision.sh

if [ "${PARAM_PackmuleBase:-}" = "1" ]; then
  truncate -s 0 /etc/machine-id 2>/dev/null || true
  rm -f /var/lib/dbus/machine-id
fi
`

const bootServiceUnit = `[Unit]
Description=packmule VM boot provisioning
After=cloud-config.service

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
	Content     string `yaml:"content"`
}

func renderEnv(meta map[string]string, base bool) string {
	var b strings.Builder
	for _, k := range []string{vm.MetaOwner, vm.MetaPool, vm.MetaKind, vm.MetaSpec, vm.MetaCacheDisk} {
		if v := meta[k]; v != "" {
			fmt.Fprintf(&b, "PARAM_%s='%s'\n", k, strings.ReplaceAll(v, "'", `'\''`))
		}
	}
	if base {
		b.WriteString("PARAM_PackmuleBase='1'\n")
	}
	return b.String()
}

// RenderNetworkConfig builds cloud-init.network-config with MAC-keyed DHCPv4.
// critical keeps the address when a lease renewal fails in a stalled guest.
func RenderNetworkConfig(dns []string) (string, error) {
	eth := map[string]any{
		"match":           map[string]string{"driver": "virtio_net"},
		"dhcp4":           true,
		"dhcp-identifier": "mac",
		"critical":        true,
	}
	if len(dns) > 0 {
		eth["dhcp4-overrides"] = map[string]bool{"use-dns": false}
		eth["nameservers"] = map[string][]string{"addresses": dns}
	}
	b, err := yaml.Marshal(map[string]any{"version": 2, "ethernets": map[string]any{"eth0": eth}})
	return string(b), err
}

// RenderCloudInit builds cloud-init.user-data for an Incus VM (base or clone).
func RenderCloudInit(cfg *config.Config, pool *config.Pool, meta map[string]string, base bool) (string, error) {
	files := []cloudWriteFile{{Path: "/etc/packmule/env", Permissions: "0600", Content: renderEnv(meta, base)}}
	if base {
		script, err := vmspec.ProvisionScript(pool)
		if err != nil {
			return "", err
		}
		files = append(files,
			cloudWriteFile{Path: "/etc/packmule/provision.sh", Permissions: "0700", Content: script},
			cloudWriteFile{Path: "/usr/local/sbin/packmule-boot.sh", Permissions: "0700", Content: bootWrapperScript},
			cloudWriteFile{Path: "/etc/systemd/system/packmule-boot.service", Permissions: "0644", Content: bootServiceUnit},
		)
		if len(cfg.Incus.DNS) > 0 {
			files = append(files, cloudWriteFile{
				Path:        "/etc/systemd/resolved.conf.d/60-packmule.conf",
				Permissions: "0644",
				Content:     "[Resolve]\nDNS=" + strings.Join(cfg.Incus.DNS, " ") + "\nFallbackDNS=\n",
			})
		}
	}
	body, err := yaml.Marshal(map[string]any{
		"write_files": files,
		"runcmd": [][]string{
			{"systemctl", "daemon-reload"},
			{"systemctl", "enable", "--no-block", "packmule-boot.service"},
			{"systemctl", "start", "--no-block", "packmule-boot.service"},
		},
	})
	if err != nil {
		return "", err
	}
	return "#cloud-config\n" + string(body), nil
}

// ComputeSpecHash returns the deterministic 16-hex spec hash for an Incus pool.
func ComputeSpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	script, err := vmspec.ProvisionScript(pool)
	if err != nil {
		return "", err
	}
	fp := struct {
		Backend, BootVersion string
		Image                ImageRef
		CPUs                 int
		MemoryMiB, DiskMiB   int64
		StoragePool, Network string
		DNS                  []string
		Balloon, Pool, Kind  string
		BuildboxListen       string `json:",omitempty"`
		BuildboxPort         int    `json:",omitempty"`
		Provision            string
	}{
		Backend: config.BackendIncus, BootVersion: bootScriptVersion, Image: ResolveImage(pool.Template),
		CPUs: pool.CPUs, MemoryMiB: pool.Memory.MiB(), DiskMiB: pool.Disk.MiB(),
		StoragePool: cfg.Incus.StoragePool, Network: cfg.Incus.Network, DNS: cfg.Incus.DNS,
		Balloon: balloonQEMUConf, Pool: pool.Name, Kind: pool.Kind, Provision: script,
	}
	if pool.Kind == config.KindBuildbox && pool.Buildbox != nil {
		fp.BuildboxListen, fp.BuildboxPort = pool.Buildbox.Listen, pool.Buildbox.Port
	}
	b, err := json.Marshal(fp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16], nil
}
