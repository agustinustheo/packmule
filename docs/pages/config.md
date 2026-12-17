---
title: Config reference
---

# Config reference

A full example with every field:

```yaml
# id: ...                   # keep the value written by packmule init
host:
  name: host1                 # goes into runner names. Default: the short host name
  reserve_memory: 3GiB       # no new work while less memory than this is free, and a VM starts only if this stays free after it. Default 2GiB
  max_vm_memory: 8GiB        # most memory all packmule VMs of this host may have together. Default 0: no limit
  max_cpu_percent: 75        # no new work while CPU use outside packmule VMs is this high. Default 75
  idle_seconds: 0            # macOS only: no new work until nobody used the Mac (input, video or call) for this long
  stop_vms_when_busy: false  # stop VMs that run no job while the host takes no work
  awdl_off_while_busy: false # macOS only: AirDrop (awdl0) off while a job runs; needs a sudoers rule
  interval: 15s              # time between agent passes
  state_dir: ~/.local/state/packmule  # root for per-config state
  disk_io:                   # caps for EACH VM's disks, so a slow disk stays usable. Default: none
    read_bandwidth: 60M      # bytes per second; 0 or unset: no cap
    write_bandwidth: 30M
    read_iops: 1500
    write_iops: 600
    priority: low            # Linux only: normal (default), low or idle; orders the VMs inside the agent's cgroup, see busy-host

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
    slots: 2                 # jobs per VM at once. Default 1
    cpus: 4                  # default 2
    memory: 8GiB             # default 4GiB
    disk: 60GiB              # default 40GiB
    template: ubuntu-24.04   # overrides lima.template
    egress: internet         # internet (no LAN, no host) or open
    docker: true             # install Docker Engine and let job users use it
    packages: [build-essential, python3, unzip, zip]
    provision: |             # root script, runs once when the base image is built
      curl -fsSL https://deb.nodesource.com/setup_22.x | bash -
      apt-get install -y nodejs
    idle_timeout: 15m        # how long an extra VM may sit idle before it scales down. Default 10m
    scale_down: stop         # stop keeps the disk for a fast start; delete frees the disk
    disk_io: {write_bandwidth: 50M, read_iops: 0}  # each field set here, 0 too, replaces host.disk_io's
    runner:
      repo: you/app          # or org: your-org with repos: [app, lib]
      labels: [packmule]       # self-hosted, linux and x64/arm64 are added
      group: 1               # runner group ID; 1 is the default group
      version: latest        # or a fixed actions/runner version such as 2.330.0
      recycle: slot          # slot, or vm for a fresh VM after every job (needs slots: 1)
      sudo: false            # passwordless sudo for job users
      keep_cache: false      # keep _work, the tool cache and the pnpm store between jobs (trusted repos only)
      allow_public_repos: false
      coordinated: false     # true opts into coordinator reservations instead of queue polling

  - name: build
    kind: buildbox
    vms: {min: 1, max: 2}
    slots: 3
    slots_when_active: 1     # jobs per VM while the owner uses the host (idle_seconds); also for runner pools. Default 0: none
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
  keep_local:                # more untracked files that packmule run never sends
    - "secrets/**"
    - "!secrets/README.md"   # "!" sends matching files after all
  targets:                   # build boxes of other machines, from `packmule targets` there
    - name: host2-packmule-build-1
      host: host2              # optional short name; `packmule run --target host2` accepts it
      address: 192.0.2.20:2222
      # user: builder            # SSH user. Default builder
      # key: ~/.ssh/custom_key   # defaults to this config's packmule key
      host_key: ssh-ed25519 AAAA... packmule build
```

Unknown fields cause an error, so a typo never fails silently. The agent reloads
the config before each pass. If an edit is invalid, the agent logs the error and
keeps using the previous valid config.

## Keeping fleets separate

Each config gets its own Lima home under `~/.packmule/` and its own subdirectory
under `host.state_dir` for keys, locks, and scaling overrides. Run
`packmule doctor` to print both paths. packmule ignores the shell's `LIMA_HOME`
and leaves VMs from older versions in their original Lima home. It refuses to
manage a fleet if any VM there has a missing or mismatched ownership tag.

packmule derives these paths from the resolved config filename, the state
directory root, and the optional `id` generated by `packmule init`. Editing pool
settings keeps the same fleet. Copying or moving the config file, changing
`host.state_dir`, or running `packmule init --force` creates a new fleet and
leaves old VMs and keys in place. To keep access to an existing fleet, save the
original config and restore it at its original path. Stop the old agent before
switching fleets.

Host ports are shared across fleets. Give simultaneous build box pools separate
port ranges even when they live in different configs. When multiple fleets serve
runners for the same repository, give each fleet a distinct `host.name`.
