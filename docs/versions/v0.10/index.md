---
title: packmule documentation
range: v0.10.0-v0.10.1
---

# packmule documentation

> Covers packmule **v0.10.0** through **v0.10.1** (this page describes v0.10.1).

packmule turns spare Macs and Linux hosts into VM pools. It uses [Incus](https://linuxcontainers.org/incus/) on Linux and [Lima](https://lima-vm.io) on macOS. Lima also works as a secondary backend on Linux.

A pool does one of two jobs:

- **GitHub Actions runners:** single-use JIT runners that scale with queued jobs.
- **Build boxes:** `packmule run -- CMD` runs a command on a Git snapshot in a VM.

New work pauses when the host is busy. See [Benchmarks](/benchmarks) for Incus and Lima measurements on Linux and macOS.

> **Trusted code only.** VMs mount no host files and block LAN traffic, but they still run code on your hardware. Use packmule only for trusted people and private repos. See [Security](security.md).

## Setup

1. [Install packmule](install.md)
2. [Run your first build box](first-build-box.md)
3. [Add GitHub runners](github-runners.md)
4. [Share build boxes between machines](share-build-boxes.md)
5. [Route CI across machines](coordinator.md)

## How it works

```text
              your machine
 ┌────────────────────────────────────────────┐
 │ packmule agent ──Incus/Lima──▶ base VM     │
 │        │               clone ▼  (off)      │
 │        │   runner-1  runner-2  build-1     │
 └────────┼───────▲─────────▲────────▲────────┘
          │       │ JIT     │ JIT    │ ssh + git push
          ▼       │         │        │
   GitHub Actions ┴─────────┘   packmule run (any machine)
```

Each pool clones its VMs from one stopped base VM, `packmule-<pool>-base`. The clones are named `packmule-<pool>-1`, `-2`, and so on.

`packmule status` shows the base in one of these states:

- `building`: packmule is provisioning it.
- `ready`: it is stopped and valid.
- `incomplete` or `leftover`: an interrupted build left it behind.

Every base writes these CI sysctls to `/etc/sysctl.d/60-packmule.conf`:

```text
vm.overcommit_memory = 1
fs.inotify.max_user_watches = 655360
fs.inotify.max_user_instances = 1280
```

To override one, use `provision` to add a file that sorts later, such as `/etc/sysctl.d/70-local.conf`.

### When the base changes

The agent rebuilds the base in the background when base settings change or packmule is upgraded. Existing VMs keep taking jobs during the build.

When the new base is ready, the agent replaces idle VMs. Two cases do not wait for the new base:

- If memory is too tight to build next to the old VMs, the agent deletes idle VMs first so the base build fits.
- Stopped outdated VMs are deleted at once and cloned from the new base only when the pool needs them.

With `recycle: vm`, an old VM runs one more job before it waits.

A build starts only while the host accepts work. A failed build retries after 10m. Changes to VM and slot counts apply immediately.

### Slots and the agent

Each VM has *slots* for parallel jobs:

- **Runner slots** are Linux users: `runner1`, `runner2`, and so on. packmule wipes a slot after one JIT job. With `recycle: vm`, it deletes the whole VM instead.
- **Build boxes** expose SSH for the user `builder`. They run `packmule run` jobs in slot worktrees.

The agent checks host load, VMs, and GitHub every 15s. It runs slow VM work in the background. Without the agent, `packmule up` and `packmule scale` run once in the foreground.
