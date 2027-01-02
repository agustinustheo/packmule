---
title: Security
---

# Security

VMs run arbitrary code on your hardware, sharing your hypervisor and outbound internet. Use packmule only for trusted people and private repos (solo devs and small, high-trust teams). Public repos are refused by default (`allow_public_repos: false`). For larger organizations, use dedicated servers on an isolated network rather than personal laptops, and route untrusted jobs with `policy: blacksmith-only`.

## Default isolation

- **No host mounts:** VMs cannot read host directories.
- **Internet-only egress:** `egress: internet` blocks private IPs, link-local, Tailscale (`100.64.0.0/10`), and the host gateway, using public DNS.
- **Single build box port:** only the `builder` SSH port is exposed, restricted to listed keys with port forwarding and tunnels disabled. Incus uses the host-only bridge for local boxes and a kernel NAT proxy for shared boxes; Lima forwards the port over SSH.
- **Host-only secrets:** your GitHub token never enters a VM; slots receive single-use JIT registrations.
- **Isolated slot users:** each runner job runs as a separate Linux user (`runner1`, `runner2`, …), hidden from other slots and wiped after exit. With `docker`, slots can see each other's processes, because the runner needs `/proc/1/cgroup` to start a job's `services:` containers.

## Options that weaken isolation

| Option | Risk | Mitigation |
| --- | --- | --- |
| `docker` / `runner.sudo` | Grants root inside the VM, breaking slot isolation. | Set `slots: 1` and `recycle: vm`. |
| `runner.keep_cache` | Persists `_work`, tool cache, and pnpm store across jobs. | Trusted repos only. |
| `runner.allow_public_repos` | Lets external PRs target your runners. | Require approval for outside collaborators in GitHub. |
| `egress: open` | Removes the firewall blocking LAN, Tailscale, and host. | Use only when private network access is required. |
