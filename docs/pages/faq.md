---
title: FAQ and limits
---

# FAQ and limits

**Will this slow down my laptop while I'm working or running coding agents?**
No. Before starting new VMs or accepting new jobs, packmule checks free memory, CPU usage outside packmule VMs, and (on macOS) whether you have touched the keyboard or mouse recently. With `stop_vms_when_busy: true`, idle VMs stop automatically to give memory back.

**What happens to my CI if my machines are full, busy, or asleep?**
Use a coordinated pool with `policy: packmule-preferred` (the default in [route/action.yml](https://github.com/agustinustheo/packmule/blob/main/route/action.yml)). Jobs use your local machines whenever capacity is available and overflow immediately to Blacksmith or GitHub-hosted runners when your fleet is full or unreachable.

**Do I need Kubernetes, a public IP, or webhooks?**
No. packmule is a single Go binary driving Lima. Standalone runner pools poll the GitHub API directly, so they work behind home Wi-Fi and NAT with zero inbound ports.

**Are my secrets and home network safe from CI jobs?**
By default, VMs mount no host directories, block LAN/Tailscale/host-gateway egress, refuse public repositories, and receive only single-use GitHub JIT runner registrations—your GitHub token stays on the host. See [Security](security.md) for details.

**Can I run macOS or Windows CI runners?**
Not yet. Runner VMs are Linux (x86_64 or arm64) running inside Lima on macOS or Linux hosts.

## Limits

- Runner VMs are Linux. macOS and Windows runners are out of scope for now.
- Scaling polls the GitHub API; it does not use webhooks. A new job waits up to one interval plus the VM start time.
- On Linux hosts, `limactl clone` copies the whole base disk, so a new VM takes a minute or two. On macOS, APFS makes the copy almost free.
- Build box worktrees hold one checkout per slot, so disk use grows with slots and repositories.
- The owner idle check works only on macOS.
