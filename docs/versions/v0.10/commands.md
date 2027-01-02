---
title: Commands
---

# Commands

Pass `--config FILE` (`-c FILE`) before the command. Default lookup: `$PACKMULE_CONFIG` → `$XDG_CONFIG_HOME/packmule/packmule.yaml` → `~/.config/packmule/packmule.yaml`.

| Command | Action |
| --- | --- |
| `init [--repo owner/name] [--backend incus\|lima] [--force]` | Write starter config (`incus` by default on Linux, `lima` on macOS; `--force` starts a new fleet). |
| `doctor` | Check Incus or Lima, virtualization, firewall, tools, ports, keys, service `PATH`, the Incus socket group of the agent service, leftover base VMs, GitHub, memory budget, and `disk_io`. |
| `service install [--path PATH\|auto]\|uninstall\|status` | Manage `packmule agent` as a login service (systemd or launchd). |
| `disable-sharing [--print]` | Open macOS profile disabling Handoff, Universal Control, and AirDrop. |
| `up [--verbose]` | Match pools to config once in the foreground and print status. |
| `agent [--verbose]` | Run continuously, scaling pools with queues and host load. |
| `coordinator [--listen 127.0.0.1:8787]` | Run the HTTP coordinator for routed runner pools. |
| `scale POOL=SPEC...` | Override VM/slot counts: `build=3`, `runner=2x4`, `runner=0-4`, `runner=auto`. |
| `down [POOL...]` | Scale all or named pools to `0` VMs and hold them there. |
| `destroy [--yes] [POOL...]` | Unregister runners, then delete VMs, base images, and pool cache disks. |
| `run [flags] -- CMD...` | Run `CMD`, or a job of a workflow with `--workflow`, in a build box on a Git checkout snapshot. |
| `status [--json]` | Show pools, VMs, slots, jobs, memory, leftover base VMs, stray VMs and disks, disk caps/pressure, and host capacity (`"PortClosed": true` when SSH cannot be reached). |
| `targets [--address HOST]` | Print `remote.targets` YAML for other machines. |
| `key` | Print this machine's build box SSH public key. |
| `shell VM [CMD...]` | Open a shell or run a command inside a VM. |
| `logs VM [SLOT]` | Show last 300 lines of a runner slot log (default `1`). |
| `version` | Print version (same as `--version`). |

`packmule run` flags:

- `--target NAME`: box name or host alias (`remote.targets[].host`, local `host.name`, or its short name without `packmule-`)
- `--memory SIZE`: per-job memory limit (e.g. `4GiB`; capped at `buildbox.job_memory` if the box sets one)
- `--fallback local|fail`: override `remote.fallback`
- `--timeout 10m`: override `remote.timeout`
- `--staged`: snapshot only the Git index
- `--no-setup`: skip dependency setup once
- `--workflow FILE`: run a [GitHub Actions job](first-build-box.md#run-a-ci-job-before-you-push) instead of `CMD`
- `--job NAME`: the job of `--workflow`; not needed when the workflow has only one
- `--matrix KEY=VALUE`: choose the leg of the job's matrix; repeat it for more keys
