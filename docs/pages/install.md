---
title: Step 1: Install packmule
step: 1
---

# Step 1: Install packmule

You need:

- [Lima](https://lima-vm.io/docs/installation/) 2.0 or newer (`brew install lima`, or the release tarball on Linux).
- On Linux: QEMU (`sudo apt install qemu-system-x86 ovmf` or the arm64 packages) and access to `/dev/kvm` (`sudo usermod -aG kvm $USER`).
- `git`, `ssh` and `ssh-keygen`.
- A GitHub token with admin rights on the repository or organization, for runner pools. packmule uses `$GITHUB_TOKEN`, or else `gh auth token`.

From this checkout with Go 1.27.5 or newer, run:

```sh
make build
export PATH="$PWD/bin:$PATH"
```

For a persistent install, use `go install ./cmd/packmule` and put your Go bin
directory on PATH. Install ShellCheck to run `make lint`.

Check the result:

```sh
packmule version
```

Next, [run your first build box](first-build-box.md).
