# corral

corral keeps a herd of [Lima](https://lima-vm.io) VMs on your own machines and
puts them to work:

- **GitHub Actions runners.** One-shot (JIT) runners that scale with your job
  queue. When jobs wait, VMs start. When the queue is empty, they stop.
- **Build boxes.** `corral run -- make test` sends a snapshot of your checkout,
  with uncommitted changes, to a free VM and streams the output back. Use the
  build boxes of this machine or of any other machine that runs corral.

Both kinds back off when the host is busy, so a laptop stays usable while its
owner works on it.

```console
$ corral scale build=3 runner=2x4
Pool build: 3 VMs with 2 slots each, until `corral scale build=auto`.
Pool runner: 2 VMs with 4 slots each, until `corral scale runner=auto`.

$ corral run -- make test
corral: sending the job to corral-build-1
corral: running on lima-corral-build-1, slot 1.
...
```

corral is one Go binary. It drives `limactl`, so it runs where Lima runs:
macOS (Apple Silicon or Intel) and Linux with KVM.

## Contents

- [Install](#install)
- [Quick start](#quick-start)
- [How it works](#how-it-works)
- [Commands](#commands)
- [Config](#config)
- [GitHub runners](#github-runners)
- [Build boxes](#build-boxes)
- [Sharing build boxes between machines](#sharing-build-boxes-between-machines)
- [When the host is busy](#when-the-host-is-busy)
- [Security](#security)
- [Troubleshooting](#troubleshooting)
- [Limits](#limits)

## Install

You need:

- [Lima](https://lima-vm.io/docs/installation/) 2.0 or newer (`brew install lima`, or the release tarball on Linux).
- On Linux: QEMU (`sudo apt install qemu-system-x86 ovmf` or the arm64 packages) and access to `/dev/kvm` (`sudo usermod -aG kvm $USER`).
- `git`, `ssh` and `ssh-keygen`.
- A GitHub token with admin rights on the repository or organization, for runner pools. corral uses `$GITHUB_TOKEN`, or else `gh auth token`.

From this checkout with Go 1.27.5 or newer, run:

```sh
make build
export PATH="$PWD/bin:$PATH"
```

For a persistent install, use `go install ./cmd/corral` and put your Go bin
directory on PATH. Install ShellCheck to run `make lint`.

## Quick start

For a trusted private repository, use `corral init --repo you/app` in place
of `corral init` to also configure GitHub runners. Review the resource limits
and runner settings in the generated config before starting VMs.

```sh
corral init                     # writes ~/.config/corral/corral.yaml with one build box pool
corral doctor                   # checks Lima, KVM, keys, ports and GitHub access
corral up                       # builds the base image and starts the minimum VMs
corral status
```

The first `corral up` downloads an OS image and installs packages into a base
image. That takes a few minutes. Later VMs are copies of the base image and
can still take several minutes to clone and boot.

Run something in a build box from any Git checkout:

```sh
cd ~/src/app
corral run -- hostname
```

Keep the pools right all the time with the agent. It scales runners with the
job queue, replaces VMs after a config change, and pauses work when the host is
busy:

```sh
corral service install          # systemd user service on Linux, launchd agent on macOS
```

## How it works

```mermaid
flowchart LR
  subgraph host["Your machine"]
    agent["corral agent"] -->|limactl| base["corral-runner-base (stopped)"]
    base -.clone.-> r1["corral-runner-1"]
    base -.clone.-> r2["corral-runner-2"]
    agent -->|limactl| b1["corral-build-1"]
  end
  gh["GitHub Actions"] <-->|JIT runner per slot| r1
  gh <--> r2
  laptop["corral run (any machine)"] -->|ssh + git push| b1
  agent -->|queue, register, prune| gh
```

- **Pools.** A pool is a set of identical VMs: `corral-<pool>-1`, `corral-<pool>-2` and so on. Each VM has *slots*: the number of jobs it runs at once.
- **Base image.** corral provisions one VM per pool, `corral-<pool>-base`, and stops it. New VMs are `limactl clone` copies of it, so they boot ready. When you change anything the base is built from (template, CPUs, memory, disk, packages, provision script), corral builds a new base and replaces idle VMs one by one. Slot and VM counts are not part of the base; they change at once.
- **Runner slots.** Each slot is a Linux user (`runner1`, `runner2`, ...) in the VM. For each slot, corral asks GitHub for a just-in-time runner registration and starts the runner. A JIT runner takes one job and exits. corral then wipes the slot user and registers a fresh runner. With `recycle: vm`, corral throws the whole VM away after each job instead.
- **Build box slots.** A build box has a `builder` user and an SSH port forwarded to the host. `corral run` pushes a snapshot commit to a Git mirror in the VM, checks it out in a worktree for its slot, and runs your command there.
- **The agent** runs one pass every 15 seconds: measure the host, look at each VM, read the GitHub queue, decide, act. Slow work such as creating a VM runs in the background, so one slow VM does not hold up the others. `corral up` and `corral scale` run the same passes once, in the foreground, when no agent runs.

## Commands

| Command | What it does |
| --- | --- |
| `corral init [--repo owner/name] [--force]` | Write a starting config. `--force` starts a separate fleet and leaves old VMs in place. |
| `corral doctor` | Check Lima, KVM or Virtualization, tools, ports, keys and GitHub access. |
| `corral up` | Make each pool match the config once, then show the status. |
| `corral agent` | Do that forever, and scale with the queue and the host load. |
| `corral scale POOL=SPEC...` | `build=3` keeps 3 VMs. `runner=2x4` keeps 2 VMs with 4 slots. `runner=0-4` scales between 0 and 4. `runner=auto` goes back to the config. |
| `corral down [POOL...]` | Scale to 0 and stay there. |
| `corral destroy [--yes] [POOL...]` | Delete the VMs and base images. Runner registrations are removed first. |
| `corral run [--target NAME] [--fallback local\|fail] [--timeout 10m] -- CMD...` | Run a command in a build box. |
| `corral status [--json]` | Pools, VMs, jobs, and whether the host takes work. |
| `corral targets [--address HOST]` | Print this host's build boxes as `remote.targets` entries for another machine. |
| `corral key` | Print the public key this machine uses to reach build boxes. |
| `corral shell VM [CMD...]` | Open a shell in a VM. |
| `corral logs VM [SLOT]` | Show the GitHub runner log of a slot. |
| `corral service install\|uninstall\|status` | Manage the agent as a login service. |

Every command takes `--config FILE`. The default is `$CORRAL_CONFIG` or
`~/.config/corral/corral.yaml`.

## Config

A full example with every field:

```yaml
# id: ...                   # keep the value written by corral init
host:
  name: host1                 # goes into runner names. Default: the short host name
  reserve_memory: 3GiB       # no new work while less memory than this is free. Default 2GiB
  max_cpu_percent: 75        # no new work while CPU use outside corral VMs is this high. Default 75
  idle_seconds: 0            # macOS only: no new work until nobody touched the Mac for this long
  stop_vms_when_busy: false  # stop VMs that run no job while the host takes no work
  interval: 15s              # time between agent passes
  state_dir: ~/.local/state/corral  # root for per-config state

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
      labels: [corral]       # self-hosted, linux and x64/arm64 are added
      group: 1               # runner group ID; 1 is the default group
      version: latest        # or a fixed actions/runner version such as 2.330.0
      recycle: slot          # slot, or vm for a fresh VM after every job (needs slots: 1)
      sudo: false            # passwordless sudo for job users
      allow_public_repos: false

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
        - ~/.ssh/laptop-corral.pub

remote:
  local: true                # use this host's build boxes first
  fallback: fail             # or local: run here when no build box takes the job
  timeout: 10m               # how long corral run waits for a free slot
  targets:                   # build boxes of other machines, from `corral targets` there
    - name: host2-build-1
      address: 192.0.2.20:2222
      # key: ~/.ssh/custom_key   # defaults to this config's corral key
      host_key: ssh-ed25519 AAAA... corral build
```

Unknown fields are errors, so a typo does not silently do nothing. The agent
reads the config again before each pass; a broken edit is logged and the old
config stays in use.

### Keeping fleets separate

Each config gets its own Lima home under `~/.corral/` and its own subdirectory
of `host.state_dir` for keys, locks and scaling overrides. Run `corral doctor`
to see both paths. Corral ignores the calling shell's `LIMA_HOME` and leaves
VMs from older versions in their original Lima home. It refuses to manage
a fleet if a VM there has a missing or mismatched ownership tag.

Corral derives these paths from the resolved config filename, the state
directory root and the optional `id` generated by `corral init`. Editing the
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
    runs-on: [self-hosted, corral]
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
hold for 5 minutes. `corral logs VM SLOT` shows why.

The agent keeps the runner binary current once a day when `version: latest`.
GitHub refuses runners that are too old, so leave it on `latest` unless you
have a reason.

## Build boxes

`corral run` works from any directory in a Git checkout:

1. It records the working tree as a commit on top of `HEAD`, with uncommitted and untracked files and without ignored ones. Your checkout and index do not change.
2. It does the same for each initialized submodule.
3. It pushes those commits to a mirror in the build box. Only new objects travel, because the last base commit stays in the mirror.
4. The build box checks the snapshot out in a worktree for this checkout and slot, then runs `bash -lc '<your command>'` in the same subdirectory you ran `corral run` from. Your changes show up as staged changes, so `git diff --cached` shows them.
5. Output streams back, and `corral run` exits with the command's exit code.

Worktrees persist between jobs, so build caches such as `node_modules` and
`target/` survive. Files that are not in the snapshot are cleaned out first, so
nothing leaks from one job into the next except ignored files.

If you stop `corral run` (Ctrl-C), the build box stops the job too.

`corral run` tries the build boxes of this host first, then `remote.targets` in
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
    - ssh-ed25519 AAAA... corral client   # output of `corral key` on the laptop
```

Then run `corral up` (or let the agent pick it up) and print the targets:

```sh
corral targets
```

Paste the output into `remote.targets` in the laptop's config. Each target
pins the build box's SSH host key, so the laptop refuses a machine that
pretends to be the server. The host key stays the same when corral replaces a
VM.

## When the host is busy

Before it starts anything new, corral measures the host:

- **Memory.** Free memory must stay above `host.reserve_memory`. On macOS, memory pressure must be normal.
- **CPU.** CPU use *outside* corral VMs must be below `host.max_cpu_percent`. Your own CI jobs do not count against you.
- **Owner idle (macOS).** With `host.idle_seconds`, nobody may have touched the keyboard or mouse for that long.

While the host refuses work:

- no VM starts and no runner registers;
- build boxes are paused, and `corral run` moves on to the next build box;
- running jobs keep running;
- with `stop_vms_when_busy: true`, VMs that run no job stop, so the owner gets the memory back.

## Security

These VMs run code from pull requests and from your build commands. corral's
defaults assume that code may be hostile.

- **No host directories.** VMs mount nothing from the host.
- **No LAN.** With `egress: internet` (the default), each VM's firewall rejects traffic to private ranges, link-local addresses, the Tailscale range and the Lima host gateway. The VM reaches the internet and nothing else. DNS goes to public resolvers, not to the host.
- **No open ports.** VMs forward no ports to the host, except the builder SSH port of a build box. That port accepts only the `builder` user with listed keys, and no forwarding or tunnels.
- **Public repositories are refused.** Anyone can open a pull request on a public repository, and a workflow in that pull request could ask for your runner. corral starts no runners for a public repository unless you set `allow_public_repos: true`. If you do, also set "Require approval for all outside collaborators" in the repository's Actions settings.
- **Fresh runners.** Each runner registration is single use. Each job gets an empty slot user, and job users cannot see each other's processes. Docker and `sudo` give a job root in its VM, which defeats slot isolation. If you need either and do not trust every job, use `slots: 1` with `recycle: vm`.
- **Secrets stay on the host.** The GitHub token never enters a VM; the VM only gets a single-use runner registration.

## Troubleshooting

| Symptom | What to do |
| --- | --- |
| `corral doctor` says KVM is not usable | `sudo usermod -aG kvm $USER`, then log in again. |
| The base image fails to build | The error includes the end of the provisioning log. Fix `packages` or `provision`. The agent tries again after 10 minutes; `corral up` tries at once. |
| `status` shows "running, not answering" | Open a shell with `corral shell VM` and look at `sudo journalctl -b`. corral never stops such a VM on its own, because it may run a job. |
| A runner slot keeps restarting | `corral logs VM SLOT`. The usual cause is a runner group or label the token may not use. |
| `corral run` says the build box is busy | All slots are taken. Add VMs (`corral scale build=2`) or slots (`build=1x4`). |
| `corral run` cannot reach a remote target | Check `listen` on the server, firewalls between the machines, and that this machine's `corral key` is in the server's `authorized_keys`. |
| VMs from an old pool name | `corral status` lists them. Use the Lima home printed by `corral doctor` with `LIMA_HOME=/path/to/home limactl delete NAME`. |

The agent logs to the journal on Linux (`journalctl --user -u corral-agent -f`)
and to `~/Library/Logs/corral-agent.log` on macOS.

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

The guest side is two shell scripts in `internal/guest`: `corral-guest` (root,
manages slots and settings) and `corral-worker` (runs build jobs). corral
installs them into each VM and updates them when they change.

## License

Apache License 2.0. See [LICENSE](LICENSE).
