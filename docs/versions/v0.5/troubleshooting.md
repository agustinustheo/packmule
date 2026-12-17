---
title: Troubleshooting
---

# Troubleshooting

| Symptom | What to do |
| --- | --- |
| `packmule doctor` says KVM is not usable | Run `sudo usermod -aG kvm $USER`, then log out and log back in. |
| The base image fails to build | Read the provisioning log tail included in the error and fix `packages` or `provision`. The agent retries after 10 minutes; `packmule up` retries right away. |
| `packmule status` shows "running, not answering" | Open a shell with `packmule shell VM` and check `sudo journalctl -b`. packmule never stops an unresponsive VM on its own because it may still be running a job. |
| `packmule status` shows "running, port closed" | Lima runs the build box, but its forwarded SSH port (`buildbox.listen`, port `buildbox.port` + VM number - 1) refuses connections, so `packmule run` clients get "connection refused". This happens after an interrupted `limactl start`, when Lima's host agent never opens the forward. The agent checks the port of each running build box on every pass. When it refuses connections for 3 minutes and the VM's status shows no job, the agent restarts the VM, which opens the forward again. The VM keeps its place in the pool meanwhile, so no second VM replaces it. A timeout does not count, and a VM whose status cannot be read is left alone. An idle VM the pool does not need, as after `packmule down`, is stopped instead, or deleted under `scale_down: delete`. While the host takes no new work, `stop_vms_when_busy` stops an idle closed VM too. |
| The agent log says a guest "stopped booting" | While a VM starts, the agent reads the new output of its serial log (`serial*.log` in the VM's Lima folder) for `(initramfs)`, `RUN fsck MANUALLY`, `Kernel panic - not syncing` and emergency mode. When it sees one, it ends the start at once instead of waiting for `lima.start_timeout`, saves the Lima logs in `broken/` and stops the VM, as for a Broken VM. If the VM stops booting again before it has worked, the agent deletes it and makes a new one from the base image. Read `serial*.log` in `broken/` to find which disk failed. |
| The agent log says a VM "is broken in Lima" | Lima can report a VM as Broken for a moment when the host is low on memory or the disk stalls. The agent checks again after a minute, then stops the VM, so its next start uses its own disk. (`packmule up` and `packmule scale` act at once.) Only if it is Broken again before it has worked does the agent delete and replace it. Before that, it saves the VM's Lima logs in the `broken/` folder of the fleet's state directory (`packmule doctor` prints it), keeping the last 5; read `ha.stderr.log` and `serial*.log` there to find the cause. |
| The host is slow while VMs build: programs wait for the disk | Set `host.disk_io` caps and, on Linux, `priority: low` (see [When the host is busy](busy-host.md), "A slow disk"). Then run `packmule doctor` and apply the fixes it prints. `packmule status` shows the caps each VM has and the disk pressure. |
| The owner's programs run low on memory while VMs build | Set `host.max_vm_memory` so the VMs leave enough memory, and check `packmule doctor` for other VMs (such as Incus) that take memory (see [When the host is busy](busy-host.md), "Memory for the owner"). |
| A pool does not start a VM and the log says "not enough memory for another VM" | The VM's `memory` does not fit: either `host.reserve_memory` would not stay available after it, or `host.max_vm_memory` is used up. The message says which. |
| `packmule status` shows `no caps (not QEMU)` | The VM runs on vz or krunkit, which cannot cap disks. Set `lima.vm_type: qemu`; VMs made after that get the caps. |
| A runner slot keeps restarting | Run `packmule logs VM SLOT`. The usual cause is a runner group or label that the token cannot use. |
| `packmule run` says "no build box is free" | The `build boxes:` line before it names the cause for each build box. "all N slots busy": add VMs (`packmule scale build=2`) or slots (`packmule scale build=1x4`). "host takes no new work: CAUSE": that host is paused, for example for memory pressure or while its owner uses it (see [When the host is busy](busy-host.md)). "cannot connect (connection refused)": nothing listens on the build box port; run `packmule status` on that host, which may show "running, port closed". |
| `packmule run` cannot reach a remote target | Check `listen` on the server, firewalls between the machines, and that this machine's `packmule key` is in the server's `authorized_keys`. |
| VMs remain from an old pool name | `packmule status` lists them. Run `LIMA_HOME=/path/to/home limactl delete NAME` using the Lima home printed by `packmule doctor`. |

The agent writes logs to the systemd journal on Linux
(`journalctl --user -u packmule-agent -f`) and to
`~/Library/Logs/packmule-agent.log` on macOS.
