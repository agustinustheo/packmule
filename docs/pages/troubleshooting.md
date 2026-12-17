---
title: Troubleshooting
---

# Troubleshooting

| Symptom | What to do |
| --- | --- |
| `packmule doctor` says KVM is not usable | Run `sudo usermod -aG kvm $USER`, then log out and log back in. |
| The base image fails to build | Read the provisioning log tail included in the error and fix `packages` or `provision`. The agent retries after 10 minutes; `packmule up` retries right away. |
| `packmule status` shows "running, not answering" | Open a shell with `packmule shell VM` and check `sudo journalctl -b`. packmule never stops an unresponsive VM on its own because it may still be running a job. |
| The agent log says a VM "is broken in Lima" | Lima can report a VM as Broken for a moment when the host is low on memory or the disk stalls. The agent checks again after a minute, then stops the VM, so its next start uses its own disk. (`packmule up` and `packmule scale` act at once.) Only if it is Broken again before it has worked does the agent delete and replace it. Before that, it saves the VM's Lima logs in the `broken/` folder of the fleet's state directory (`packmule doctor` prints it), keeping the last 5; read `ha.stderr.log` and `serial*.log` there to find the cause. |
| A runner slot keeps restarting | Run `packmule logs VM SLOT`. The usual cause is a runner group or label that the token cannot use. |
| `packmule run` says the build box is busy | All slots are in use. Add VMs (`packmule scale build=2`) or slots (`packmule scale build=1x4`). |
| `packmule run` cannot reach a remote target | Check `listen` on the server, firewalls between the machines, and that this machine's `packmule key` is in the server's `authorized_keys`. |
| VMs remain from an old pool name | `packmule status` lists them. Run `LIMA_HOME=/path/to/home limactl delete NAME` using the Lima home printed by `packmule doctor`. |

The agent writes logs to the systemd journal on Linux
(`journalctl --user -u packmule-agent -f`) and to
`~/Library/Logs/packmule-agent.log` on macOS.
