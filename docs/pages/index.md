---
title: packmule documentation
---

# packmule documentation

packmule turns a spare Mac or Linux machine into a small fleet of Lima VMs. It
does two jobs with the same VMs:

- **GitHub Actions runners.** Single-use (JIT) runners that start when jobs wait and go away after one job.
- **Build boxes.** `packmule run -- make test` runs a command in a VM on a snapshot of your checkout, on this machine or another one.

Both pause when the machine is busy, so your laptop stays usable.

## Follow the steps

1. [Install packmule](install.md): Lima, the binary, and a check.
2. [Run your first build box](first-build-box.md): one VM and `packmule run`.
3. [Add GitHub runners](github-runners.md): CI jobs on your own machine.
4. [Share build boxes between machines](share-build-boxes.md): send builds to another host.
5. [Route CI across machines](coordinator.md): optional coordinator with cloud overflow.

Steps 1 and 2 are enough for remote builds. Steps 3 to 5 are for CI.

## Is packmule right for you?

> **Caution.**
> **Only run packmule for people and repositories you trust on your own hardware.**
>
> Even though packmule runs jobs inside Lima VMs with no host mounts and LAN traffic blocked by default, those VMs still execute arbitrary code on your laptop, home server, or private network—sharing your hypervisor boundary and outbound internet connection.

- **Public repositories: don't.** Anyone can open a pull request containing arbitrary workflow code. packmule refuses public repositories by default (`allow_public_repos: false`). Use hosted runners (GitHub Actions, Blacksmith, etc.) for open-source repos.
- **Private repositories: only within a high-trust circle.** Anyone who can push a branch or open a PR in a connected repo can run code inside a VM on your machine. That is a great fit for solo developers and small, high-trust teams—not for large company repositories where a random coworker's branch ends up executing on your personal laptop at home.
- **Personal devices vs. shared infra.** If you want to pool compute for a larger organization, run packmule on dedicated servers in an isolated network segment rather than on personal laptops sitting on your home LAN. For untrusted workloads or jobs that need a strict cloud boundary, route them with `policy: blacksmith-only`.

## How it works

```text
              your machine
 ┌──────────────────────────────────────────┐
 │ packmule agent ──limactl──▶ base VM (off) │
 │        │            clone ▼               │
 │        │   runner-1  runner-2  build-1    │
 └────────┼───────▲─────────▲────────▲───────┘
          │       │ JIT     │ JIT    │ ssh + git push
          ▼       │         │        │
   GitHub Actions ┴─────────┘   packmule run (any machine)
```

- **Pools.** A pool is a set of identical VMs: `packmule-<pool>-1`, `packmule-<pool>-2` and so on. Each VM has *slots*: the number of jobs it runs at once.
- **Base image.** packmule provisions one VM per pool, `packmule-<pool>-base`, and stops it. New VMs are `limactl clone` copies of it, so they boot ready. When you change anything the base is built from (template, CPUs, memory, disk, packages, provision script), packmule builds a new base and replaces idle VMs one by one. Slot and VM counts are not part of the base; they change at once.
- **Runner slots.** Each slot is a Linux user (`runner1`, `runner2`, ...) in the VM. For each slot, packmule asks GitHub for a just-in-time runner registration and starts the runner. A JIT runner takes one job and exits. packmule then wipes the slot user and registers a fresh runner. With `recycle: vm`, packmule throws the whole VM away after each job instead.
- **Build box slots.** A build box has a `builder` user and an SSH port forwarded to the host. `packmule run` pushes a snapshot commit to a Git mirror in the VM, checks it out in a worktree for its slot, and runs your command there.
- **The agent** runs one pass every 15 seconds: measure the host, look at each VM, read the GitHub queue, decide, act. Slow work such as creating a VM runs in the background, so one slow VM does not hold up the others. `packmule up` and `packmule scale` run the same passes once, in the foreground, when no agent runs.
