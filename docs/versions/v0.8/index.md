---
title: packmule documentation
range: v0.8.0-v0.8.1
---

# packmule documentation

> Covers packmule **v0.8.0** through **v0.8.1** (this page describes v0.8.1).

packmule turns spare Macs and Linux hosts into VM pools using [Incus](https://linuxcontainers.org/incus/) on Linux and [Lima](https://lima-vm.io) on macOS (Lima also works as a secondary backend on Linux):

- **GitHub Actions runners:** single-use JIT runners that scale with queued jobs.
- **Build boxes:** `packmule run -- CMD` runs a command on a Git snapshot in a VM.

New work pauses when the host is busy. See [Benchmarks](benchmarks.md) for Incus and Lima measurements on Linux and macOS.

> **Trusted code only.** VMs mount no host files and block LAN traffic, but still run code on your hardware. Use only for trusted people and private repos ([Security](security.md)).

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

Each pool clones VMs (`packmule-<pool>-1`, `-2`, …) from one stopped base (`packmule-<pool>-base`), which shows in `packmule status` as `building` while provisioning, `ready` when stopped and valid, or `incomplete` / `leftover` if an interrupted build left it behind. Every base writes CI sysctls to `/etc/sysctl.d/60-packmule.conf` (`vm.overcommit_memory = 1`, `fs.inotify.max_user_watches = 655360`, `max_user_instances = 1280`). Override them in `provision` with a file sorting later, like `/etc/sysctl.d/70-local.conf`.

When base settings or a packmule upgrade change, the agent rebuilds the base in the background while existing VMs keep taking jobs. It replaces idle VMs once ready (or replaces idle VMs first if memory is tight; stopped VMs always replace). Builds start only while the host accepts work and retry after 10m on failure. With `recycle: vm`, an old VM runs one more job before waiting. VM and slot counts apply immediately.

Each VM has *slots* for parallel jobs. Runner slots are Linux users (`runner1`, `runner2`, …) wiped after one JIT job (or the whole VM with `recycle: vm`). Build boxes expose SSH for `builder` and run `packmule run` jobs in slot worktrees.

The agent checks host load, VMs, and GitHub every 15s, running slow VM work in the background. Without it, `packmule up` and `packmule scale` run once in the foreground.
