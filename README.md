<h1 align="center">packmule</h1>

<p align="center">
  <img src="assets/packmule-hero.png" width="600" alt="A cart overloaded with CI, build and VM servers tips backward, lifting the harnessed mule off the ground.">
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue" alt="License: Apache 2.0"></a>
  <img src="https://img.shields.io/badge/platform-macOS%20%7C%20Linux-black" alt="macOS and Linux">
  <img src="https://img.shields.io/badge/powered%20by-Lima%202.0%2B-00ADD8" alt="Powered by Lima 2.0+">
</p>

<p align="center"><a href="https://docs.packmule.run">docs.packmule.run</a> · AI agents: <a href="https://docs.packmule.run/llms.txt">llms.txt</a></p>

<p align="center"><b>Put your spare home and agent machines to work. Dynamic Lima VM pools for GitHub Actions and remote builds—no Kubernetes required.</b></p>

Already have a spare Mac, Linux box, or home machine sitting around for AI coding agents and side projects? **packmule** turns that excess compute into isolated, ephemeral [Lima](https://lima-vm.io) VMs for two jobs at once:

- **GitHub Actions runners.** One-shot (JIT) runners that scale from zero with your job queue, and overflow cleanly to cloud runners (like Blacksmith) when your local machines are full or asleep.
- **Remote build boxes.** `packmule run -- make test` snapshots your checkout—including uncommitted and untracked files—runs it in a free VM on this machine or another host on your network, and streams output back.

Both back off automatically when the host is busy, so your laptop stays responsive while you or your local agents work on it.

```console
$ packmule scale build=3 runner=2x4
Pool build: 3 VMs with 2 slots each, until `packmule scale build=auto`.
Pool runner: 2 VMs with 4 slots each, until `packmule scale runner=auto`.

$ packmule run -- make test
packmule: sending the job to packmule-build-1
packmule: running on lima-packmule-build-1, slot 1.
...
```

## Features

- **Use the hardware you already own—without ruining your laptop.** Before starting new work, packmule checks free memory, non-packmule CPU load, and (on macOS) keyboard/mouse idle time. When the host is busy, new jobs pause or move to another machine while running jobs finish safely.
- **Two workflows, one VM fleet.** Manage ephemeral GitHub Actions JIT runners and interactive `packmule run` build boxes with the same single Go binary and config file.
- **Local-first CI with cloud overflow.** With the optional coordinator and `route/action.yml`, `packmule-preferred` runs CI on your free local machines first and overflows immediately to Blacksmith or GitHub-hosted runners when your fleet is full, busy, or offline.
- **No Kubernetes, no public webhooks.** Standalone runner pools poll GitHub directly, so they work behind home Wi-Fi and NAT on both macOS (Apple Silicon or Intel) and Linux with KVM.
- **Isolated by default.** VMs mount no host directories, block LAN and host-gateway traffic (`egress: internet`), and use single-use GitHub JIT registrations so your GitHub token never enters a VM.
- **Multi-host ready.** Share build boxes across machines with pinned SSH host keys (`packmule targets`), or coordinate runner pools across multiple hosts without duplicate provisioning.

## Contents

- [Features](#features)
- [When to use packmule (and when not to)](#when-to-use-packmule-and-when-not-to)
- [Install](#install)
- [Quick start](#quick-start)
- [How it works](#how-it-works)
- [Commands](#commands)
- [Config](#config)
- [GitHub runners](#github-runners)
- [Coordinated runner pools and routing](#coordinated-runner-pools-and-routing)
- [Build boxes](#build-boxes)
- [Sharing build boxes between machines](#sharing-build-boxes-between-machines)
- [Optional macOS sharing restrictions](#optional-macos-sharing-restrictions)
- [When the host is busy](#when-the-host-is-busy)
- [Security](#security)
- [Troubleshooting](#troubleshooting)
- [Limits](#limits)
- [FAQ](#faq)
- [Development](#development)

## When to use packmule (and when not to)

> [!CAUTION]
> **Only run packmule for people and repositories you trust on your own hardware.**
>
> Even though packmule runs jobs inside Lima VMs with no host mounts and LAN traffic blocked by default, those VMs still execute arbitrary code on your laptop, home server, or private network—sharing your hypervisor boundary and outbound internet connection.

- **Public repositories: don't.** Anyone can open a pull request containing arbitrary workflow code. packmule refuses public repositories by default (`allow_public_repos: false`). Use hosted runners (GitHub Actions, Blacksmith, etc.) for open-source repos.
- **Private repositories: only within a high-trust circle.** Anyone who can push a branch or open a PR in a connected repo can run code inside a VM on your machine. That is a great fit for solo developers and small, high-trust teams—not for large company repositories where a random coworker's branch ends up executing on your personal laptop at home.
- **Personal devices vs. shared infra.** If you want to pool compute for a larger organization, run packmule on dedicated servers in an isolated network segment rather than on personal laptops sitting on your home LAN. For untrusted workloads or jobs that need a strict cloud boundary, route them with `policy: blacksmith-only`.

## Install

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

## Quick start

For a trusted private repository, use `packmule init --repo you/app` in place
of `packmule init` to also configure GitHub runners. Review the resource limits
and runner settings in the generated config before starting VMs.

```sh
packmule init                     # writes ~/.config/packmule/packmule.yaml with one build box pool
packmule doctor                   # checks Lima, KVM, keys, ports and GitHub access
packmule up                       # builds the base image and starts the minimum VMs
packmule status
```

The first `packmule up` downloads an OS image and installs packages into a base
image. That takes a few minutes. Later VMs are copies of the base image and
can still take several minutes to clone and boot.

Run something in a build box from any Git checkout:

```sh
cd ~/src/app
packmule run -- hostname
```

Keep the pools right all the time with the agent. It scales runners with the
job queue, replaces VMs after a config change, and pauses work when the host is
busy:

```sh
packmule service install          # systemd user service on Linux, launchd agent on macOS
```

## How it works

```mermaid
flowchart LR
  subgraph host["Your machine"]
    agent["packmule agent"] -->|limactl| base["packmule-runner-base (stopped)"]
    base -.clone.-> r1["packmule-runner-1"]
    base -.clone.-> r2["packmule-runner-2"]
    agent -->|limactl| b1["packmule-build-1"]
  end
  gh["GitHub Actions"] <-->|JIT runner per slot| r1
  gh <--> r2
  laptop["packmule run (any machine)"] -->|ssh + git push| b1
  agent -->|queue, register, prune| gh
```

- **Pools.** A pool is a set of identical VMs: `packmule-<pool>-1`, `packmule-<pool>-2` and so on. Each VM has *slots*: the number of jobs it runs at once.
- **Base image.** packmule provisions one VM per pool, `packmule-<pool>-base`, and stops it. New VMs are `limactl clone` copies of it, so they boot ready. When you change anything the base is built from (template, CPUs, memory, disk, packages, provision script), packmule builds a new base and replaces idle VMs one by one. Slot and VM counts are not part of the base; they change at once.
- **Runner slots.** Each slot is a Linux user (`runner1`, `runner2`, ...) in the VM. For each slot, packmule asks GitHub for a just-in-time runner registration and starts the runner. A JIT runner takes one job and exits. packmule then wipes the slot user and registers a fresh runner. With `recycle: vm`, packmule throws the whole VM away after each job instead.
- **Build box slots.** A build box has a `builder` user and an SSH port forwarded to the host. `packmule run` pushes a snapshot commit to a Git mirror in the VM, checks it out in a worktree for its slot, and runs your command there.
- **The agent** runs one pass every 15 seconds: measure the host, look at each VM, read the GitHub queue, decide, act. Slow work such as creating a VM runs in the background, so one slow VM does not hold up the others. `packmule up` and `packmule scale` run the same passes once, in the foreground, when no agent runs.

## Commands

| Command | What it does |
| --- | --- |
| `packmule init [--repo owner/name] [--force]` | Write a starting config. `--force` starts a separate fleet and leaves old VMs in place. |
| `packmule disable-sharing [--print]` | Open a macOS profile to disable Handoff, Universal Control and AirDrop. |
| `packmule doctor` | Check Lima, KVM or Virtualization, tools, ports, keys and GitHub access. |
| `packmule up` | Make each pool match the config once, then show the status. |
| `packmule agent` | Do that forever, and scale with the queue and the host load. |
| `packmule coordinator [--listen 127.0.0.1:8787]` | Run the opt-in HTTP coordinator for routed runner pools. |
| `packmule scale POOL=SPEC...` | `build=3` keeps 3 VMs. `runner=2x4` keeps 2 VMs with 4 slots. `runner=0-4` scales between 0 and 4. `runner=auto` goes back to the config. |
| `packmule down [POOL...]` | Scale to 0 and stay there. |
| `packmule destroy [--yes] [POOL...]` | Delete the VMs and base images. Runner registrations are removed first. |
| `packmule run [--target NAME] [--fallback local\|fail] [--timeout 10m] -- CMD...` | Run a command in a build box. |
| `packmule status [--json]` | Pools, VMs, jobs, and whether the host takes work. |
| `packmule targets [--address HOST]` | Print this host's build boxes as `remote.targets` entries for another machine. |
| `packmule key` | Print the public key this machine uses to reach build boxes. |
| `packmule shell VM [CMD...]` | Open a shell in a VM. |
| `packmule logs VM [SLOT]` | Show the GitHub runner log of a slot. |
| `packmule service install\|uninstall\|status` | Manage the agent as a login service. |

Every command takes `--config FILE`. The default is `$PACKMULE_CONFIG` or
`~/.config/packmule/packmule.yaml`.

## Config

A full example with every field:

```yaml
# id: ...                   # keep the value written by packmule init
host:
  name: host1                 # goes into runner names. Default: the short host name
  reserve_memory: 3GiB       # no new work while less memory than this is free. Default 2GiB
  max_cpu_percent: 75        # no new work while CPU use outside packmule VMs is this high. Default 75
  idle_seconds: 0            # macOS only: no new work until nobody touched the Mac for this long
  stop_vms_when_busy: false  # stop VMs that run no job while the host takes no work
  interval: 15s              # time between agent passes
  state_dir: ~/.local/state/packmule  # root for per-config state

lima:
  limactl: limactl
  template: ubuntu-24.04     # any Lima image template: debian-12, ubuntu-26.04, ...
  vm_type: ""                # vz, qemu or krunkit. Empty lets Lima choose
  dns: [1.1.1.1, 8.8.8.8]
  start_timeout: 30m

github:
  api_url: https://api.github.com   # change for GitHub Enterprise Server
  token_env: GITHUB_TOKEN
  token_command: [gh, auth, token]

# Optional: only needed when a runner pool sets runner.coordinated: true.
coordinator:
  url: http://100.64.0.1:8787       # private network (Tailscale/WireGuard/LAN) or HTTPS URL
  token_env: PACKMULE_COORDINATOR_AGENT_TOKEN
  # token_command: [...]            # optional command printing the agent token

pools:
  - name: runner             # lowercase letters and digits
    kind: runner
    vms: {min: 0, max: 3}
    slots: 2                 # jobs per VM at once
    cpus: 4
    memory: 8GiB
    disk: 60GiB
    template: ubuntu-24.04   # overrides lima.template
    egress: internet         # internet (no LAN, no host) or open
    docker: true             # install Docker Engine and let job users use it
    packages: [build-essential, python3, unzip, zip]
    provision: |             # root script, runs once when the base image is built
      curl -fsSL https://deb.nodesource.com/setup_22.x | bash -
      apt-get install -y nodejs
    idle_timeout: 15m        # how long an extra VM may sit idle before it scales down
    scale_down: stop         # stop keeps the disk for a fast start; delete frees the disk
    runner:
      repo: you/app          # or org: your-org with repos: [app, lib]
      labels: [packmule]       # self-hosted, linux and x64/arm64 are added
      group: 1               # runner group ID; 1 is the default group
      version: latest        # or a fixed actions/runner version such as 2.330.0
      recycle: slot          # slot, or vm for a fresh VM after every job (needs slots: 1)
      sudo: false            # passwordless sudo for job users
      allow_public_repos: false
      coordinated: false     # true opts into coordinator reservations instead of queue polling

  - name: build
    kind: buildbox
    vms: {min: 1, max: 2}
    slots: 3
    cpus: 6
    memory: 12GiB
    disk: 80GiB
    packages: [build-essential, python3]
    provision: |
      su - builder -c 'curl -fsSL https://raw.githubusercontent.com/nvm-sh/nvm/v0.40.3/install.sh | bash'
    buildbox:
      listen: 127.0.0.1      # host address of the SSH port; a LAN or Tailscale IP shares it
      port: 2222             # VM n listens on port + n - 1
      authorized_keys:       # keys or key files of other machines that may run jobs
        - ~/.ssh/laptop-packmule.pub

remote:
  local: true                # use this host's build boxes first
  fallback: fail             # or local: run here when no build box takes the job
  timeout: 10m               # how long packmule run waits for a free slot
  targets:                   # build boxes of other machines, from `packmule targets` there
    - name: host2-build-1
      address: 192.0.2.20:2222
      # key: ~/.ssh/custom_key   # defaults to this config's packmule key
      host_key: ssh-ed25519 AAAA... packmule build
```

Unknown fields are errors, so a typo does not silently do nothing. The agent
reads the config again before each pass; a broken edit is logged and the old
config stays in use.

### Keeping fleets separate

Each config gets its own Lima home under `~/.packmule/` and its own subdirectory
of `host.state_dir` for keys, locks and scaling overrides. Run `packmule doctor`
to see both paths. Packmule ignores the calling shell's `LIMA_HOME` and leaves
VMs from older versions in their original Lima home. It refuses to manage
a fleet if a VM there has a missing or mismatched ownership tag.

Packmule derives these paths from the resolved config filename, the state
directory root and the optional `id` generated by `packmule init`. Editing the
pools keeps the fleet. Copying or moving the file, changing the state root,
or running `init --force` selects a new fleet and leaves the old VMs and keys
in place. To keep access, save the original config and restore it at its
original path. Stop the old agent before switching fleets.

Host ports are shared. Give simultaneous build box pools separate port ranges
even when they use different configs. For runners on the same repository,
use distinct `host.name` values across fleets.

## GitHub runners

Point a pool at a repository (or an organization and its repositories) and use
its labels in your workflow:

```yaml
jobs:
  test:
    runs-on: [self-hosted, packmule]
```

How the agent scales a runner pool:

1. It counts the jobs that wait for a runner and whose labels all appear in the pool's labels. It looks at queued runs and at running runs, because a run with one finished job is "in progress" while its next job waits.
2. It wants enough VMs for the running jobs plus the waiting ones, between `vms.min` and `vms.max`.
3. It starts stopped VMs first, then clones new ones from the base image.
4. It fills each empty slot with a fresh JIT runner.
5. A VM above the minimum that ran no job for `idle_timeout` is stopped (or deleted). Its waiting runners are removed from GitHub first, so no job lands on a runner that is about to go away. A VM with a running job is never stopped.

Runners are named `<host>-<pool>-<vm>-<slot>-<unix time>`. The agent removes
offline runners with this host's prefix that are older than 10 minutes, so
VMs that died do not leave ghosts behind. Give each host its own `host.name`
when several hosts serve the same repository.

A runner that exits within 90 seconds without taking a job puts its slot on
hold for 5 minutes. `packmule logs VM SLOT` shows why.

The agent keeps the runner binary current once a day when `version: latest`.
GitHub refuses runners that are too old, so leave it on `latest` unless you
have a reason.

## Coordinated runner pools and routing

Standalone runner pools poll GitHub's job queue independently. When you run
multiple hosts or want immediate overflow to external runners (such as
Blacksmith) when your local fleet is full or offline, opt in to a **coordinated
runner pool** plus the composite routing action in [route/action.yml](route/action.yml).

Standalone pools (`coordinated: false`, the default) are unaffected and can
coexist on the same host alongside coordinated pools.

### How coordinated routing works

An agent reports capacity and active reservations to one coordinator. For a
coordinated pool, reservations replace queue polling. The coordinator assigns
one slot per request, preferring an idle slot on a running VM. Requests with
the same repository, run, attempt and job key share one reservation.

Pool labels select a host. The agent asks GitHub for a JIT runner with just
the unique reservation label. Once GitHub reports the runner online, the
action returns that label as JSON. GitHub assigns the downstream job. The
lease timer starts again at readiness so a slow boot leaves time for dispatch.
The agent removes idle registrations after cancellation or expiry and protects
running jobs.

### 1. Run the coordinator

Generate two **distinct** random tokens, one for `packmule agent` hosts and one for
GitHub Actions routing jobs (`packmule coordinator` refuses to start if they are
missing or identical):

```sh
export PACKMULE_COORDINATOR_AGENT_TOKEN="$(openssl rand -hex 32)"
export PACKMULE_COORDINATOR_ROUTER_TOKEN="$(openssl rand -hex 32)"

# Defaults to loopback (127.0.0.1:8787). Bind a Tailscale/WireGuard/LAN IP or
# pass --tls-cert / --tls-key when serving remote hosts and GitHub Actions.
packmule coordinator \
  --listen 127.0.0.1:8787 \
  --allow-repo owner/app \
  --host-ttl 45s \
  --reservation-ttl 10m
```

You can also pass `--agent-token-file` and `--router-token-file` to read tokens
from permission-restricted files instead of environment variables.

### 2. Opt a runner pool in on each agent host

```yaml
coordinator:
  url: https://packmule-coord.example.ts.net   # or private network / reverse proxy URL
  token_env: PACKMULE_COORDINATOR_AGENT_TOKEN

pools:
  - name: runner
    kind: runner
    vms: {min: 0, max: 3}
    slots: 2
    idle_timeout: 15m
    runner:
      repo: owner/app
      labels: [packmule]
      coordinated: true
```

Give each host a unique `host.name`. Export `PACKMULE_COORDINATOR_AGENT_TOKEN` on the agent host, verify with
`packmule doctor`, and run `packmule agent`.

### 3. Route jobs in GitHub Actions

Store the **router** token (never the agent token) in repository secrets as
`PACKMULE_ROUTER_TOKEN` and the coordinator URL in repository variables as
`PACKMULE_COORDINATOR_URL`. The routing job needs Python 3 and network access
to that URL. For a private endpoint, connect the routing job to your private
network first. Loopback on a GitHub-hosted runner cannot reach your server.

Replace `COMMIT_SHA` below with a trusted revision containing the action.
Keep the routing job independent of pull request code. Grant the router
token only to trusted repositories. Never make it an unrestricted organization
secret. The caller supplies the repository name, so the allowlist cannot
authenticate a workflow. Restrict organization runner groups separately.

```yaml
jobs:
  route:
    runs-on: ubuntu-latest
    outputs:
      runner: ${{ steps.pick.outputs.runner }}
      target: ${{ steps.pick.outputs.target }}
    steps:
      - id: pick
        uses: agustinustheo/packmule/route@COMMIT_SHA
        with:
          policy: packmule-preferred
          coordinator_url: ${{ vars.PACKMULE_COORDINATOR_URL }}
          coordinator_token: ${{ secrets.PACKMULE_ROUTER_TOKEN }}
          labels: self-hosted,packmule
          fallback_runner: blacksmith-4vcpu-ubuntu-2404
          provision_timeout_seconds: "90"

  test:
    needs: route
    runs-on: ${{ fromJSON(needs.route.outputs.runner) }}
    steps:
      - uses: actions/checkout@v4
      - run: make test
```

Request one reservation per downstream job. For a matrix, put the route
and build pair in a reusable workflow and pass a distinct `job_key` for
each leg. Sharing one output across multiple builds leaves all but one
waiting for a single-use runner.

### Routing policies

The `policy` input controls fallback and retry behavior. Unknown values are
rejected immediately with a non-zero exit code.

| Policy | Behavior |
| --- | --- |
| `packmule-preferred` *(default)* | Reserves a Packmule slot and waits up to `provision_timeout_seconds` for it to come online on GitHub. Immediately overflows to `fallback_runner` (no retry delay) when Packmule is full, unreachable, or unconfigured, and cancels + overflows if provisioning times out. |
| `packmule-only` | Retries for local Packmule capacity until `provision_timeout_seconds` elapses. Fails explicitly with a non-zero exit code if unavailable, misconfigured, or timed out—never routes to an external runner. |
| `blacksmith-only` | Immediately outputs `fallback_runner` as JSON. Makes no network calls and requires no coordinator URL or token secret. |

### Deployment limits

- Use `packmule-preferred` for ordinary CI. Choose `packmule-only` when work must
  stay local and `blacksmith-only` for jobs that need external capacity.
  The policy applies to the build. The routing job itself runs on the
  runner you specify, even for `packmule-only`.
- Use TLS or an encrypted private network. Keep tokens separate. Each router
  token grants access to every repository served by that coordinator. Use
  separate coordinators across trust boundaries and restrict `--allow-repo`.
- Run one coordinator. Its reservations are in memory. Restarting it loses
  assignments. Agents report capacity again and clean up idle registrations.
  Running jobs continue. An agent is stale after 45 seconds by default.
- Cold boots can exceed the default 90-second routing wait. Set `vms.min: 1`
  to keep a VM warm or increase `provision_timeout_seconds` and
  `reservation_ttl_seconds` together. The action requests a 300-second
  lease by default. The coordinator clamps requests to 30–900 seconds
  unless configured otherwise. For latency-sensitive jobs, set
  `warm_only: "true"` with `packmule-preferred` to go straight to Blacksmith
  when no running VM has an idle slot.
- Fallback happens before the build is queued. If the chosen runner disappears
  after routing, GitHub cannot switch that job to Blacksmith. Rerun the
  routing job along with the build to obtain a new reservation.

## Build boxes

`packmule run` works from any directory in a Git checkout:

1. It records the working tree as a commit on top of `HEAD`, with uncommitted and untracked files and without ignored ones. Your checkout and index do not change.
2. It does the same for each initialized submodule.
3. It pushes those commits to a mirror in the build box. Only new objects travel, because the last base commit stays in the mirror.
4. The build box checks the snapshot out in a worktree for this checkout and slot, then runs `bash -lc '<your command>'` in the same subdirectory you ran `packmule run` from. Your changes show up as staged changes, so `git diff --cached` shows them.
5. Output streams back, and `packmule run` exits with the command's exit code.

Worktrees persist between jobs, so build caches such as `node_modules` and
`target/` survive. Files that are not in the snapshot are cleaned out first, so
nothing leaks from one job into the next except ignored files.

If you stop `packmule run` (Ctrl-C), the build box stops the job too.

`packmule run` tries the build boxes of this host first, then `remote.targets` in
order. A full or paused build box answers at once, so the next one gets the
job. When none is free, it tries again every 10 seconds until `remote.timeout`.
With `fallback: local` it runs the command here instead.

Set up the build environment with `packages` and `provision`. `provision` runs
as root once, when the base image is built, so put tool installs there (Node,
Rust, Go, browsers for UI tests).

## Sharing build boxes between machines

On the machine with the build boxes (the server), listen on an address the
other machine can reach:

```yaml
buildbox:
  listen: 192.0.2.20        # replace with this machine’s LAN or VPN address
  port: 2222
  authorized_keys:
    - ssh-ed25519 AAAA... packmule client   # output of `packmule key` on the laptop
```

Then run `packmule up` (or let the agent pick it up) and print the targets:

```sh
packmule targets
```

Paste the output into `remote.targets` in the laptop's config. Each target
pins the build box's SSH host key, so the laptop refuses a machine that
pretends to be the server. The host key stays the same when packmule replaces a
VM.

For multiple servers, put all the entries under one `remote.targets` list.
Give each target a unique name. Packmule tries them in order, checking each
server's SSH host key separately. Add `remote.local: false` on a client that
only uses remote boxes. Test a particular target from a Git checkout with
`packmule run --target host2-build-1 --fallback fail -- hostname`.

To keep a server on loopback, run `ssh -N -L 127.0.0.1:12222:127.0.0.1:2222 server`
on the client. Use `127.0.0.1:12222` as the target address and keep the host
key printed by the server. Use a separate local port for each forwarded VM.

## Optional macOS sharing restrictions

On macOS 13 or later, `packmule disable-sharing` opens a configuration profile.
Review and install **Packmule Sharing Restrictions** in System Settings →
General → Device Management. It disables Handoff, Universal Control and AirDrop
for all users of the Mac. Remove the profile there to lift these restrictions.
The settings persist across agent stops and restarts. Packmule never opens
the profile automatically. Use `packmule disable-sharing --print` to inspect
the XML without opening System Settings.

## When the host is busy

Before it starts anything new, packmule measures the host:

- **Memory.** Free memory must stay above `host.reserve_memory`. On macOS, memory pressure must be normal.
- **CPU.** CPU use *outside* packmule VMs must be below `host.max_cpu_percent`. Your own CI jobs do not count against you.
- **Owner idle (macOS).** With `host.idle_seconds`, nobody may have touched the keyboard or mouse for that long.

While the host refuses work:

- no VM starts and no runner registers;
- build boxes are paused, and `packmule run` moves on to the next build box;
- running jobs keep running;
- with `stop_vms_when_busy: true`, VMs that run no job stop, so the owner gets the memory back.

## Security

These VMs run code from pull requests and from your build commands. packmule's
defaults assume that code may be hostile.

- **No host directories.** VMs mount nothing from the host.
- **No LAN.** With `egress: internet` (the default), each VM's firewall rejects traffic to private ranges, link-local addresses, the Tailscale range and the Lima host gateway. The VM reaches the internet and nothing else. DNS goes to public resolvers, not to the host.
- **No open ports.** VMs forward no ports to the host, except the builder SSH port of a build box. That port accepts only the `builder` user with listed keys, and no forwarding or tunnels.
- **Public repositories are refused.** Anyone can open a pull request on a public repository, and a workflow in that pull request could ask for your runner. packmule starts no runners for a public repository unless you set `allow_public_repos: true`. If you do, also set "Require approval for all outside collaborators" in the repository's Actions settings.
- **Fresh runners.** Each runner registration is single use. Each job gets an empty slot user, and job users cannot see each other's processes. Docker and `sudo` give a job root in its VM, which defeats slot isolation. If you need either and do not trust every job, use `slots: 1` with `recycle: vm`.
- **Secrets stay on the host.** The GitHub token never enters a VM; the VM only gets a single-use runner registration.

## Troubleshooting

| Symptom | What to do |
| --- | --- |
| `packmule doctor` says KVM is not usable | `sudo usermod -aG kvm $USER`, then log in again. |
| The base image fails to build | The error includes the end of the provisioning log. Fix `packages` or `provision`. The agent tries again after 10 minutes; `packmule up` tries at once. |
| `status` shows "running, not answering" | Open a shell with `packmule shell VM` and look at `sudo journalctl -b`. packmule never stops such a VM on its own, because it may run a job. |
| A runner slot keeps restarting | `packmule logs VM SLOT`. The usual cause is a runner group or label the token may not use. |
| `packmule run` says the build box is busy | All slots are taken. Add VMs (`packmule scale build=2`) or slots (`build=1x4`). |
| `packmule run` cannot reach a remote target | Check `listen` on the server, firewalls between the machines, and that this machine's `packmule key` is in the server's `authorized_keys`. |
| VMs from an old pool name | `packmule status` lists them. Use the Lima home printed by `packmule doctor` with `LIMA_HOME=/path/to/home limactl delete NAME`. |

The agent logs to the journal on Linux (`journalctl --user -u packmule-agent -f`)
and to `~/Library/Logs/packmule-agent.log` on macOS.

## Limits

- Runner VMs are Linux. macOS and Windows runners are out of scope for now.
- Scaling polls the GitHub API; it does not use webhooks. A new job waits up to one interval plus the VM start time.
- On Linux hosts, `limactl clone` copies the whole base disk, so a new VM takes a minute or two. On macOS, APFS makes the copy almost free.
- Build box worktrees hold one checkout per slot, so disk use grows with slots and repositories.
- The owner idle check works only on macOS.

## Development

```sh
make test        # unit tests, including a fake build box that runs the real worker script
make lint        # go vet and shellcheck
make build
make smoke       # opt-in end-to-end test with a real Lima build box
```

Run `make smoke` from the checkout root on a host that meets the install
requirements and has Python 3. It needs internet access, two virtual CPUs,
2 GiB of VM memory and space for a 12 GiB disk and its clone. Allow several
minutes for provisioning. The test uses a temporary home, a loopback port
and a disposable Git checkout. It checks that a job runs inside the VM,
receives modified and untracked files, skips ignored files, leaves the
local index intact and returns the correct output and exit code.

The test removes its VMs and temporary files on exit. It prints the temporary
directory at startup and recovery instructions if cleanup fails. Lima can
reuse cached OS downloads. No GitHub credentials or runner registrations
are needed.

The guest side is two shell scripts in `internal/guest`: `packmule-guest` (root,
manages slots and settings) and `packmule-worker` (runs build jobs). packmule
installs them into each VM and updates them when they change.

The docs site at [docs.packmule.run](https://docs.packmule.run) is a static
Cloudflare Worker. `docs/` holds the HTML page, `llms.txt` and the images.
`scripts/build-docs.sh` copies them to `site/public` and adds `index.md` and
`llms-full.txt` from this README. Keep the README snapshot in
`docs/index.html` and `docs/assets` in step by hand. To deploy, run
`npm install` and `npm run deploy` in `site/`, logged in with `cf auth login`.

## FAQ

**Will this slow down my laptop while I'm working or running coding agents?**
No. Before starting new VMs or accepting new jobs, packmule checks free memory, CPU usage outside packmule VMs, and (on macOS) whether you have touched the keyboard or mouse recently. With `stop_vms_when_busy: true`, idle VMs stop automatically to give memory back.

**What happens to my CI if my machines are full, busy, or asleep?**
Use a coordinated pool with `policy: packmule-preferred` (the default in [route/action.yml](route/action.yml)). Jobs use your local machines whenever capacity is available and overflow immediately to Blacksmith or GitHub-hosted runners when your fleet is full or unreachable.

**Do I need Kubernetes, a public IP, or webhooks?**
No. packmule is a single Go binary driving Lima. Standalone runner pools poll the GitHub API directly, so they work behind home Wi-Fi and NAT with zero inbound ports.

**Are my secrets and home network safe from CI jobs?**
By default, VMs mount no host directories, block LAN/Tailscale/host-gateway egress, refuse public repositories, and receive only single-use GitHub JIT runner registrations—your GitHub token stays on the host. See [Security](#security) for details.

**Can I run macOS or Windows CI runners?**
Not yet. Runner VMs are Linux (x86_64 or arm64) running inside Lima on macOS or Linux hosts.

## License

Apache License 2.0. See [LICENSE](LICENSE).
