---
title: Commands
---

# Commands

| Command | What it does |
| --- | --- |
| `packmule init [--repo owner/name] [--force]` | Write a starter config. `--force` starts a separate fleet and leaves old VMs in place. |
| `packmule disable-sharing [--print]` | Open a macOS profile to disable Handoff, Universal Control, and AirDrop. |
| `packmule doctor` | Check Lima, KVM or Virtualization, tools, ports, keys, GitHub access, memory for VMs, and with `disk_io` the host's disk settings. |
| `packmule up [--verbose]` | Match each pool to the config once, then print status. |
| `packmule agent [--verbose]` | Run continuously, scaling pools with the job queue and host load. |
| `packmule coordinator [--listen 127.0.0.1:8787]` | Run the opt-in HTTP coordinator for routed runner pools. |
| `packmule scale POOL=SPEC...` | `build=3` keeps 3 VMs. `runner=2x4` keeps 2 VMs with 4 slots. `runner=0-4` scales between 0 and 4. `runner=auto` restores the config values. |
| `packmule down [POOL...]` | Scale pools to 0 VMs and hold them there. |
| `packmule destroy [--yes] [POOL...]` | Remove runner registrations, then delete the VMs and base images. |
| `packmule run [--target NAME] [--fallback local\|fail] [--timeout 10m] [--staged] [--no-setup] -- CMD...` | Run a command in a build box. `--target` takes a build box name or a host name (`remote.targets[].host`, or this host's name for its own boxes). `--staged` sends only the staged changes; `--no-setup` skips the dependency setup. |
| `packmule status [--json]` | Show pools, VMs, jobs, memory, disk caps and disk pressure, and whether the host accepts work. A build box whose forwarded SSH port refuses connections shows as "running, port closed" (`"PortClosed": true` in `--json`), or as "running, not answering" when its status cannot be read. |
| `packmule targets [--address HOST]` | Print this host's build boxes as `remote.targets` entries for another machine. |
| `packmule key` | Print the public key this machine uses to reach build boxes. |
| `packmule shell VM [CMD...]` | Open a shell in a VM. |
| `packmule logs VM [SLOT]` | Show the last 300 lines of the GitHub runner log for a slot (default slot 1). |
| `packmule service install\|uninstall\|status` | Manage the agent as a login service. |
| `packmule version` | Print the packmule version (same as `packmule --version`). |

Pass `--config FILE` (or `-c FILE`) before the command:
`packmule --config FILE status`. The default is `$PACKMULE_CONFIG`, then
`$XDG_CONFIG_HOME/packmule/packmule.yaml`, then `~/.config/packmule/packmule.yaml`.
