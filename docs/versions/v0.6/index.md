---
title: packmule documentation
range: v0.6.0-v0.6.2
---

# packmule documentation

> Covers packmule **v0.6.0** through **v0.6.2** (this page describes v0.6.2).

packmule is a Go CLI that turns a spare Mac or Linux machine into pools of
Lima VMs for two jobs:

- **GitHub Actions runners.** Single-use (JIT) runners start when jobs wait and exit after one job.
- **Build boxes.** `packmule run -- make test` runs a command in a VM on a snapshot of your Git checkout, on this machine or another host.

packmule pauses new work when the host is busy, so your machine stays usable.

## Follow the steps

1. [Install packmule](install.md): install Lima, install the binary, and verify the install.
2. [Run your first build box](first-build-box.md): create one VM and run a command with `packmule run`.
3. [Add GitHub runners](github-runners.md): run CI jobs on your own machine.
4. [Share build boxes between machines](share-build-boxes.md): send builds from your laptop to another host.
5. [Route CI across machines](coordinator.md): add an optional coordinator with cloud overflow.

Steps 1 and 2 are enough for local build boxes. Steps 3 to 5 cover CI and multi-machine setups.

## Is packmule right for you?

> **Caution.**
> **Only run packmule for people and repositories you trust on your own hardware.**
>
> packmule runs jobs inside Lima VMs with no host mounts and blocks LAN traffic by default. Even so, those VMs execute arbitrary code on your laptop, home server, or private network. They share your hypervisor boundary and your outbound internet connection.

- **Public repositories: do not use packmule.** Anyone can open a pull request with arbitrary workflow code. packmule refuses public repositories by default (`allow_public_repos: false`). Use hosted runners (GitHub Actions or Blacksmith) for open-source repos.
- **Private repositories: use only with a high-trust team.** Anyone who can push a branch or open a PR in a connected repo can run code inside a VM on your machine. This fits solo developers and small, high-trust teams. It does not fit large company repos where any coworker's branch runs on your personal laptop at home.
- **Personal devices vs. shared infra.** To pool compute for a larger organization, run packmule on dedicated servers in an isolated network segment instead of personal laptops on a home LAN. For untrusted workloads or jobs that need a strict cloud boundary, route them with `policy: blacksmith-only`.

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

- **Pools.** A pool is a set of identical VMs: `packmule-<pool>-1`, `packmule-<pool>-2`, and so on. Each VM has *slots*, which set how many jobs it runs at once.
- **Base image.** packmule provisions one VM per pool, `packmule-<pool>-base`, and stops it. While it builds, the base VM holds its memory, and `packmule status` shows the base image as `building`. New VMs are `limactl clone` copies of that base, so they boot ready to work. Every base sets the kernel settings that CI jobs written for GitHub-hosted runners expect: `vm.overcommit_memory = 1`, because the VMs have far less memory and no swap, and the inotify limits of GitHub-hosted runners (`fs.inotify.max_user_watches = 655360`, `max_user_instances = 1280`), in `/etc/sysctl.d/60-packmule.conf`. With overcommit, a job that uses more memory than its VM has is stopped by the guest's OOM killer instead of getting an allocation error. To change a value, write it in `provision` to a file that sorts after that one, such as `/etc/sysctl.d/70-local.conf`. When you change anything in the base (template, CPUs, memory, disk, packages, or provision script), or a packmule upgrade changes it, the agent builds the new base in the background while the running VMs of the old config keep taking jobs, and replaces idle VMs once the new base is ready. It starts the build only while the host takes new work. If the host has no memory to build the base next to them, it replaces idle VMs first; stopped old VMs are always replaced. If the build fails, the old VMs keep working and the agent tries again after 10 minutes. With `runner.recycle: vm`, an old VM takes one more job and its replacement then waits for the build. Slot and VM counts are not part of the base, so they change right away.
- **Runner slots.** Each slot is a Linux user (`runner1`, `runner2`, ...) inside the VM. For each slot, packmule requests a just-in-time runner registration from GitHub and starts the runner. A JIT runner takes one job and exits. packmule then wipes the slot user and registers a fresh runner (`runner.keep_cache` keeps the CI caches). With `recycle: vm`, packmule deletes the whole VM after each job instead.
- **Build box slots.** A build box has a `builder` user and an SSH port forwarded to the host. `packmule run` pushes a snapshot commit to a Git mirror in the VM, checks it out in a worktree for its slot, and runs your command there.
- **The agent.** The agent runs one pass every 15 seconds: measure the host, inspect each VM, read the GitHub queue, decide, and act. Slow work like creating a VM runs in the background, so one slow VM does not block the others. When no agent is running, `packmule up` and `packmule scale` run those passes in the foreground until every pool matches the config.
