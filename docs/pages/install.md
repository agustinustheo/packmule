---
title: Step 1: Install packmule
step: 1
---

# Step 1: Install packmule

This step checks the requirements, builds the `packmule` binary, and checks that it runs.

## Requirements

- [Lima](https://lima-vm.io/docs/installation/) 2.0 or newer (`brew install lima` on macOS, or the release tarball on Linux).
- On Linux: QEMU (`sudo apt install qemu-system-x86 ovmf`, or the arm64 packages) and access to `/dev/kvm` (`sudo usermod -aG kvm $USER`).
- `git`, `ssh`, and `ssh-keygen`.
- Go 1.27.5 or newer.
- For runner pools only: a GitHub token with admin rights on the repository or organization. packmule reads `$GITHUB_TOKEN`, or falls back to `gh auth token`.

## Actions

1. Build the binary from the packmule checkout and add it to `PATH`:

   ```sh
   make build
   export PATH="$PWD/bin:$PATH"
   ```

   For a persistent install, run `go install ./cmd/packmule` and add your Go bin directory to `PATH`. Install ShellCheck if you also plan to run `make lint`.

2. Verify the binary:

   ```sh
   packmule version
   ```

## What you should see

`packmule version` prints the version string and exits with code 0.

Next, [run your first build box](first-build-box.md).
