---
title: Commands
---

# Commands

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
