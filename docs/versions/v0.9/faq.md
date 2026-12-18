---
title: FAQ and limits
---

# FAQ and limits

**Will this slow down my laptop?**
No. packmule checks free memory, non-VM CPU, and (on macOS) recent input or display-awake apps before accepting work. `stop_vms_when_busy: true` stops idle VMs to free memory ([When the host is busy](busy-host.md)).

**What if my machines are full, busy, or asleep?**
Use a coordinated pool with `policy: packmule-preferred` ([Route CI across machines](coordinator.md)). Jobs overflow immediately to Blacksmith or GitHub-hosted runners.

**Do I need Kubernetes, a public IP, or webhooks?**
No. Standalone pools poll GitHub from one Go binary behind NAT with no open inbound ports.

**Are secrets and my LAN isolated?**
By default, VMs mount no host files, block LAN/Tailscale/host traffic, refuse public repos, and never see your GitHub token ([Security](security.md)).

## Limits

- Linux VMs only (`x86_64` or `arm64`); macOS and Windows guests are not supported yet.
- Standalone pools poll GitHub instead of using webhooks, adding up to one poll interval plus VM startup time.
- On Linux with Incus on Btrfs, ZFS, or LVM thin (and on macOS APFS with Lima), cloning a VM from its base image takes less than a second. On Linux with Lima or an Incus `dir` pool, cloning copies the whole base disk.
- Build box worktrees persist per repo and slot, so disk use grows with repos and slots.
- `host.idle_seconds` works on macOS only.
