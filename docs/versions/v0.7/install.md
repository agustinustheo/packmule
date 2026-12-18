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
go install github.com/agustinustheo/packmule/cmd/packmule@v0.7.2

# Or from a checkout (install shellcheck for `make lint`)
make build && export PATH="$PWD/bin:$PATH"
```

Prebuilt macOS/Linux (`amd64`/`arm64`) binaries and `checksums.txt` are on the [v0.7.2 release](https://github.com/agustinustheo/packmule/releases/tag/v0.7.2). Verify with `packmule version`.

## Upgrade

Install the new binary the same way. If the agent runs as a service, rerun `packmule service install` (passing the same `--config FILE` if non-default) to update the service file.

`packmule service install` writes a minimal `PATH` from the directories of the tools packmule invokes (`packmule`, `limactl`, `gh` or `token_command[0]`, `ssh`, `git`, and QEMU on Linux) plus system directories, instead of copying your shell's full `PATH`. Re-running `service install` keeps an existing unit's `PATH` and warns if it has problems. Pass `--path auto` once when upgrading from `v0.7.0` or earlier to replace an old session `PATH` with the minimal one, or pass `--path DIR:...` if a wrapper `token_command` (such as `sh -c "op read ..."`) invokes a tool outside system directories. `packmule doctor` warns if an installed unit's `PATH` has missing, duplicate, or unneeded entries.

On Linux, run `systemctl --user restart packmule-agent`. On macOS, `service install` waits for the old launch agent to unload before bootstrapping the new one. Running VMs stay up during the restart.
