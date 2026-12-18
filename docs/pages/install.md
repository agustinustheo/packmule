---
title: "Step 1: Install packmule"
step: 1
---

# Step 1: Install packmule

## Requirements

- [Lima](https://lima-vm.io/docs/installation/) 2.0+ (`brew install lima` on macOS, or Linux tarball)
- **Linux:** QEMU (`sudo apt install qemu-system-x86 ovmf`, or arm64) and `/dev/kvm` (`sudo usermod -aG kvm $USER`)
- `git`, `ssh`, `ssh-keygen`
- Go 1.27.5+ (only for `go install` or source builds)
- **Runners:** repo/org admin token in `$GITHUB_TOKEN` or `gh auth token`

## Install

```sh
# With Go (add $(go env GOPATH)/bin to PATH)
go install github.com/agustinustheo/packmule/cmd/packmule@latest

# Or from a checkout (install shellcheck for `make lint`)
make build && export PATH="$PWD/bin:$PATH"
```

Prebuilt macOS/Linux (`amd64`/`arm64`) binaries and `checksums.txt` are on the [latest release](https://github.com/agustinustheo/packmule/releases/latest). Verify with `packmule version`.

## Upgrade

Install the new binary the same way. If the agent runs as a service, rerun `packmule service install` (passing the same `--config FILE` if non-default) to update the service file.

`packmule service install` writes a minimal `PATH` built from the directories of the tools packmule uses (`packmule`, `limactl`, `gh` or your token command, `ssh`, `git`, and QEMU on Linux) plus system directories, instead of copying your shell's full `PATH`. Re-running `service install` preserves an existing unit's `PATH`; pass `--path auto` to regenerate the minimal `PATH`, or `--path DIR:...` to set one explicitly. `packmule doctor` warns if an installed unit's `PATH` has missing, duplicate, or unneeded entries.

On Linux, run `systemctl --user restart packmule-agent`. On macOS, `service install` waits for the old launch agent to unload before bootstrapping the new one. Running VMs stay up during the restart.
