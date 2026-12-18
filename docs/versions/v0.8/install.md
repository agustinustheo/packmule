---
title: "Step 1: Install packmule"
step: 1
---

# Step 1: Install packmule

## Requirements

- **Linux (recommended: Incus):** [Incus](https://linuxcontainers.org/incus/docs/main/installing/) 6.0+, QEMU, UEFI firmware, and a storage pool. Use LVM thin, ZFS, or Btrfs on a real partition or block device for instant copy-on-write clones. Avoid small loop-backed Btrfs image files on slow SATA SSDs: a full thin pool pauses running VMs, and loop-over-ext4 adds write overhead. Size any loop pool larger than your configured VM disks and cache volumes. On Ubuntu 24.04, Linux Mint 22, or Debian, install the upstream Zabbly `lts-6.0` package. It bundles QEMU and UEFI firmware and avoids a `cowsql` daemon crash in Ubuntu 24.04's unpatched `6.0.0` package:

  ```sh
  sudo mkdir -p /etc/apt/keyrings
  sudo curl -fsSL https://pkgs.zabbly.com/key.asc -o /etc/apt/keyrings/zabbly.asc
  sudo tee /etc/apt/sources.list.d/zabbly-incus-lts-6.0.sources >/dev/null <<'EOF'
  Enabled: yes
  Types: deb
  URIs: https://pkgs.zabbly.com/incus/lts-6.0
  Suites: noble
  Components: main
  Architectures: amd64
  Signed-By: /etc/apt/keyrings/zabbly.asc
  EOF
  sudo apt update && sudo apt install -y incus btrfs-progs
  sudo usermod -aG incus-admin "$USER"                       # then log out and back in
  sudo incus admin init                                      # pick lvm thin, zfs, or btrfs + incusbr0
  incus config set images.auto_update_cached false           # optional: skip 6h image re-downloads on slow disks
  ```

  Change `Suites:` and `Architectures:` above if you run Debian or `arm64`. If UFW is enabled on the host, allow DHCP and forwarding on the Incus bridge (limiting host input to DHCP port 67):

  ```sh
  sudo ufw allow in on incusbr0 to any port 67 proto udp
  sudo ufw route allow in on incusbr0
  sudo ufw route allow out on incusbr0
  ```

  If Docker or `firewalld` is also installed on the host, make sure forwarding on `incusbr0` is allowed.

- **macOS (Lima):** [Lima](https://lima-vm.io/docs/installation/) 2.0+ (`brew install lima`). Lima is the only macOS backend. Lima also works as a secondary backend on Linux (`packmule init --backend lima`), though it copies full disks on clone and runs a host agent and SSH forwarder per VM. See [Benchmarks](benchmarks.md) for Linux and macOS measurements.
- **Linux with Lima:** QEMU (`sudo apt install qemu-system-x86 ovmf`, or arm64) and `/dev/kvm` (`sudo usermod -aG kvm $USER`).
- `git`, `ssh`, `ssh-keygen`
- Go 1.27.5+ (only for `go install` or source builds)
- **Runners:** repo/org admin token in `$GITHUB_TOKEN` or `gh auth token`

## Install

```sh
# With Go (add $(go env GOPATH)/bin to PATH)
go install github.com/agustinustheo/packmule/cmd/packmule@v0.8.1

# Or from a checkout (install shellcheck for `make lint`)
make build && export PATH="$PWD/bin:$PATH"
```

Prebuilt macOS/Linux (`amd64`/`arm64`) binaries and `checksums.txt` are on the [v0.8.1 release](https://github.com/agustinustheo/packmule/releases/tag/v0.8.1). Verify with `packmule version`.

## Upgrade

Install the new binary the same way. Existing Linux configs that omit `host.backend` keep using Lima so running fleets upgrade in place without interruption.

To move a Linux host from Lima to Incus, stop and delete the old Lima fleet (`packmule down`, then `packmule destroy --yes`). Next, install and initialize Incus, set `host.backend: incus`, and replace any `lima:` settings with `incus:`. Run `packmule doctor`, then bring the pools up again.

If the agent runs as a service, rerun `packmule service install` (passing the same `--config FILE` if non-default) to update the service file.

`packmule service install` writes a minimal `PATH` from the directories of the tools packmule invokes (`packmule`, `gh` or `token_command[0]`, `ssh`, `git`, plus `limactl` and Linux QEMU when using Lima) and system directories, instead of copying your shell's full `PATH`. Re-running `service install` keeps an existing unit's `PATH` and warns if it has problems. Pass `--path auto` once when upgrading from `v0.7.0` or earlier, or after switching backends, to write a clean minimal `PATH`, or pass `--path DIR:...` if a wrapper `token_command` (such as `sh -c "op read ..."`) invokes a tool outside system directories. `packmule doctor` warns if an installed unit's `PATH` has missing, duplicate, or unneeded entries.

On Linux, run `systemctl --user restart packmule-agent`. On macOS, `service install` waits for the old launch agent to unload before bootstrapping the new one. Running VMs stay up during the restart.
