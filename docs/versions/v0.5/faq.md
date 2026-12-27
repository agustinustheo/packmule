---
title: FAQ and limits
---

# FAQ and limits

**Will this slow down my laptop while I work or run coding agents?**
No. Before starting new VMs or accepting new jobs, packmule checks free memory, CPU usage outside packmule VMs, and (on macOS) recent keyboard or mouse activity or an app keeping the display awake. With `stop_vms_when_busy: true`, idle VMs stop to hand memory back.

**What happens to my CI if my machines are full, busy, or asleep?**
Use a coordinated pool with `policy: packmule-preferred` (the default in [route/action.yml](https://github.com/agustinustheo/packmule/blob/v0.5.1/route/action.yml)). Jobs use your local machines when slots are free and overflow immediately to Blacksmith or GitHub-hosted runners when your fleet is full or unreachable.

**Do I need Kubernetes, a public IP, or webhooks?**
No. packmule is a single Go binary driving Lima. Standalone runner pools poll the GitHub API directly, so they work behind home Wi-Fi and NAT with zero inbound ports.

**Are my secrets and home network safe from CI jobs?**
By default, VMs mount no host directories, block LAN, Tailscale, and host-gateway traffic, and refuse public repositories. Your GitHub token stays on the host; each VM receives only a single-use GitHub JIT runner registration. See [Security](security.md) for details.

**Can I run macOS or Windows CI runners?**
Not yet. Runner VMs are Linux (`x86_64` or `arm64`) running inside Lima on macOS or Linux hosts.

## Limits

- Runner VMs are Linux only. macOS and Windows runners are out of scope for now.
- Standalone scaling polls the GitHub API instead of using webhooks. A new job waits up to one poll interval plus VM start time.
- On Linux hosts, `limactl clone` copies the whole base disk, so a new VM takes a minute or two. On macOS, APFS clones are nearly instant.
- Build box worktrees store one checkout per slot, so disk usage grows with slots and repositories.
- The owner idle check works only on macOS.
