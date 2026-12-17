---
title: Step 1: Install packmule
step: 1
---

# Step 1: Install packmule

This step checks the requirements, installs the `packmule` binary, and checks that it runs.

## Requirements

- [Lima](https://lima-vm.io/docs/installation/) 2.0 or newer (`brew install lima` on macOS, or the release tarball on Linux).
- On Linux: QEMU (`sudo apt install qemu-system-x86 ovmf`, or the arm64 packages) and access to `/dev/kvm` (`sudo usermod -aG kvm $USER`).
- `git`, `ssh`, and `ssh-keygen`.
- Go 1.27.5 or newer (only needed for `go install` or building from source).
- For runner pools only: a GitHub token with admin rights on the repository or organization. packmule reads `$GITHUB_TOKEN`, or falls back to `gh auth token`.

## Actions

1. Install the binary. Pick one way:

   - **With Go**, from the v0.6.1 release:

     ```sh
     go install github.com/agustinustheo/packmule/cmd/packmule@v0.6.1
     ```

     Add your Go bin directory (`$(go env GOPATH)/bin`) to `PATH`.

   - **Prebuilt**, for macOS or Linux on amd64 or arm64: download the archive for
     your platform from the
     [v0.6.1 release](https://github.com/agustinustheo/packmule/releases/tag/v0.6.1),
     check it against `checksums.txt`, unpack it, and put `packmule` on `PATH`.

   - **From a checkout**, to work on packmule itself:

     ```sh
     make build
     export PATH="$PWD/bin:$PATH"
     ```

     Install ShellCheck if you also plan to run `make lint`.

2. Verify the binary:

   ```sh
   packmule version
   ```

## What you should see

`packmule version` prints the version string and exits with code 0.

## Upgrade

Install the new binary the same way. If the agent runs as a service, run
`packmule service install` again, because it writes the service file for the
new version. If you installed it with a config file other than the default,
name the same file again (`packmule --config FILE service install`): the
service runs with the config you name here. Once
the install succeeds, restart the agent on Linux with
`systemctl --user restart packmule-agent`. On macOS, `packmule service install`
restarts it. The VMs keep running while the agent restarts.

Next, [run your first build box](first-build-box.md).
