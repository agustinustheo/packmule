---
title: Config reference
---

# Config reference

Default path: `~/.config/packmule/packmule.yaml` (`$PACKMULE_CONFIG` or `--config`). Unknown fields fail validation. The agent hot-reloads before each pass and keeps the last valid config on error. Keep top-level `id` unchanged to keep the same fleet.

## `host`

| Field | Default | Effect |
| --- | --- | --- |
| `name` | short hostname | Runner name prefix; must be unique per repo. |
| `backend` | `lima` (`init` sets `incus` on Linux) | VM backend: `incus` (recommended on Linux) or `lima` (macOS, or secondary on Linux). |
| `preference` | `0` | Coordinator host priority; higher wins before warm slots. Set a negative value on slower overflow hosts. |
| `reserve_memory` | `2GiB` | Min free memory after starting another VM (and default job floor). |
| `min_available_memory` | `reserve_memory` | Min available host memory to admit any new runner or build-box job. |
| `max_memory_psi` | `10` | Linux only: max memory PSI `some avg10` (%) to admit new jobs. |
| `max_vm_memory` | `0` (no limit) | Max combined configured `memory` of all running packmule VMs. |
| `max_cpu_percent` | `75` | Max non-VM host CPU to accept work. |
| `idle_seconds` | `0` | macOS: required idle seconds (`init` sets `600`). |
| `stop_vms_when_busy` | `false` | Stop idle VMs while busy ([details](busy-host.md)). |
| `awdl_off_while_busy` | `false` | macOS: turn `awdl0` off during jobs (needs `sudoers`). |
| `interval` | `15s` | Time between agent passes. |
| `state_dir` | `~/.local/state/packmule` | Root for per-fleet state and broken VM logs. |
| `disk_io.read_bandwidth` / `write_bandwidth` | `0` (no cap) | Per-VM bytes/sec cap (e.g. `60M`, `30M`). Usually enough on slow disks. |
| `disk_io.read_iops` / `write_iops` | `0` (no cap) | Per-VM IOPS cap; heavily slows pnpm and Docker workloads ([details](busy-host.md)). |
| `disk_io.priority` | `normal` | Linux only: `normal`, `low`, or `idle` ([details](busy-host.md)). |

## `incus`, `lima`, `github`, and `coordinator`

| Field | Default | Effect |
| --- | --- | --- |
| `incus.socket` | `$INCUS_SOCKET` or `/var/lib/incus/unix.socket` | Local `incusd` Unix socket path. |
| `incus.project` | `default` | Incus project holding this fleet's VMs and cache volumes. |
| `incus.storage_pool` | default profile pool | Incus storage pool for VM disks and cache volumes. |
| `incus.network` | default profile network | Incus bridge network for VMs (typically `incusbr0`). |
| `incus.image` | `ubuntu-24.04` | Default VM image (`ubuntu-24.04`, `debian-12`, `images:ubuntu/24.04/cloud`, or `local:<alias>`). |
| `incus.dns` | `[1.1.1.1, 8.8.8.8]` | Public DNS resolvers inside Incus VMs. |
| `incus.start_timeout` | `30m` | Timeout to create and provision one Incus VM. |
| `lima.limactl` | `limactl` | Path or name of Lima CLI. |
| `lima.template` | `ubuntu-24.04` | Default Lima image (e.g. `debian-12`, `ubuntu-26.04`). |
| `lima.vm_type` | `""` | `vz`, `qemu`, or `krunkit` (empty = Lima default). |
| `lima.dns` | `[1.1.1.1, 8.8.8.8]` | Public DNS resolvers inside VMs. |
| `lima.start_timeout` | `30m` | Timeout to create and provision one VM. |
| `github.api_url` | `https://api.github.com` | Override for GitHub Enterprise Server. |
| `github.token_env` | `GITHUB_TOKEN` | Env var for GitHub token. |
| `github.token_command` | `[gh, auth, token]` | Fallback command printing the GitHub token. |
| `coordinator.url` | none | Coordinator URL (`http://` private or `https://`). |
| `coordinator.token_env` | `PACKMULE_COORDINATOR_AGENT_TOKEN` | Env var for coordinator agent token. |
| `coordinator.token_command` | none | Fallback command printing the agent token. |

## `pools`

Each pool sets `kind: runner` (with `runner:`) or `kind: buildbox` (with `buildbox:`):

| Field | Default | Effect |
| --- | --- | --- |
| `name` | required | Pool name (`[a-z][a-z0-9]{0,15}`). |
| `kind` | required | `runner` or `buildbox`. |
| `vms` | required | `{min: N, max: M}` VM bounds. |
| `slots` | `1` | Parallel jobs per VM. |
| `slots_when_active` | `0` | Jobs/VM allowed when only user activity pauses host. |
| `min_vms_when_idle` | `vms.min` | `vms.min` while nobody uses the host (needs `host.idle_seconds`). With `0`, an unused VM stops after `idle_timeout` while the owner is away, so another pool gets its memory. |
| `cpus` / `memory` / `disk` | `2` / `4GiB` / `40GiB` | Per-VM resources. |
| `template` | `incus.image` or `lima.template` | Per-pool OS image override. |
| `egress` | `internet` | `internet` (blocks LAN, Tailscale, host) or `open`. |
| `docker` | `false` | Install Docker Engine for job users. |
| `packages` | `[]` | Extra apt packages in base image. |
| `provision` | `""` | Root shell script run once on base image build. |
| `idle_timeout` | `10m` | Idle time before scaling down extra VMs. |
| `scale_down` | `stop` | `stop` (fast restart) or `delete` (free disk). |
| `disk_io` | `host.disk_io` | Overrides any `host.disk_io` field (`0` removes a cap). |
| `runner.repo` | none | `owner/name` repo (or `runner.org` + `runner.repos`). |
| `runner.labels` | `[]` | Custom labels (`self-hosted`, `linux`, arch added). |
| `runner.group` | `1` | GitHub runner group ID. |
| `runner.version` | `latest` | `actions/runner` version (e.g. `2.330.0`) or `latest`. |
| `runner.recycle` | `slot` | `slot` (wipe user) or `vm` (delete VM; needs `slots: 1`). |
| `runner.sudo` | `false` | Passwordless `sudo` inside the VM. |
| `runner.keep_cache` | `false` | Keep `_work`, tool cache, pnpm store (trusted repos only). |
| `runner.cache_disk` | `0` (off) | Persistent cache volume size per VM (Incus custom block volume or sparse raw Lima disk; min `1GiB`, `recycle: slot`, private repos). |
| `runner.warm.script` | none | Bash script that fills the kept caches of each idle slot (needs `keep_cache` and `coordinated`). See [GitHub runners](github-runners.md). |
| `runner.warm.files` | `[]` | Repository files the script gets from the default branch. A change of one warms the slots again. |
| `runner.warm.repo` | `runner.repo` | Repository of `warm.files` (required for org pools). |
| `runner.allow_public_repos` | `false` | Allow public repositories. |
| `runner.coordinated` | `false` | Use coordinator reservations instead of polling. |
| `buildbox.listen` | `127.0.0.1` | Host IP for SSH port (LAN/VPN IP to share; on Incus, `127.0.0.1` uses the VM bridge directly, `0.0.0.0` is not allowed, and shared listeners must be IPv4). |
| `buildbox.port` | `2222` | Starting host port (VM `n` uses `port + n - 1`). |
| `buildbox.authorized_keys` | `[]` | Extra client public keys or `.pub` paths. |
| `buildbox.job_memory` | `0` (no limit) | Default per-job cgroup memory limit (min `64MiB`, max pool `memory`). All jobs together also leave 640 MiB of the VM free, or a quarter in a VM under 2.5 GiB. |
| `buildbox.cache_disk` | `0` (off) | Persistent volume per VM for the builder's mirrors, worktrees and pnpm store (min `1GiB`). |

## `remote`

| Field | Default | Effect |
| --- | --- | --- |
| `local` | `true` | Try local build boxes before `targets`. |
| `fallback` | `fail` | `fail`, or `local` to run locally when no box is free. |
| `timeout` | `10m` | Wait limit for a free slot. |
| `keep_local` | `[]` | Extra untracked globs to skip (`!` forces send). |
| `targets[].name` | `address` | Unique target name from `packmule targets`. |
| `targets[].host` | none | Short alias for `packmule run --target`. |
| `targets[].address` | required | Remote `host:port`. |
| `targets[].user` | `builder` | SSH user. |
| `targets[].key` | config key | SSH private key path. |
| `targets[].host_key` | required | Pinned SSH host key from `packmule targets`. |

## Keeping fleets separate

Each config gets a unique owner hash and state directory (`<state_dir>/<hash>`), derived from the resolved config path, `host.state_dir`, and `id` (printed by `packmule doctor`).

With Lima, each config gets an isolated Lima home (`~/.packmule/<hash>`), ignores `$LIMA_HOME`, and refuses VMs with missing or mismatched ownership tags. With Incus, packmule tags every VM and custom block volume with `user.packmule.owner` and ignores other Incus instances on the same host; set distinct `incus.project` values if two configs share pool names.

Editing pools keeps the same fleet. Moving or copying the config, changing `host.state_dir`, or running `init --force` creates a new fleet and leaves old VMs behind. Restore the original config at its original path to regain access, and stop the old agent first.

Host ports are shared across fleets, so keep `buildbox.port` ranges disjoint and give fleets sharing a repo distinct `host.name` values.
