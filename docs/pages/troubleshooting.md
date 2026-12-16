---
title: Troubleshooting
---

# Troubleshooting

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
