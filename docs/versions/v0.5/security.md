---
title: Security
---

# Security

These VMs run code from pull requests and build commands. packmule's defaults
treat that code as untrusted.

- **No host directories.** VMs mount nothing from the host.
- **No LAN access.** With `egress: internet` (the default), each VM's firewall blocks private IP ranges, link-local addresses, the Tailscale range, and the Lima host gateway. The VM reaches the public internet and nothing else. DNS queries go to public resolvers, not to the host.
- **No open ports.** VMs forward no ports to the host except the builder SSH port on a build box. That port accepts only the `builder` user with listed keys, with no port forwarding or tunnels.
- **Public repositories are refused.** Anyone can open a pull request on a public repository and target your runner. packmule refuses public repositories unless you set `allow_public_repos: true`. If you opt in, enable "Require approval for all outside collaborators" in the repository's Actions settings.
- **Fresh runners.** Each runner registration is single-use. Each job runs as an empty slot user, and slot users cannot see each other's processes. Enabling Docker or `sudo` gives a job root inside its VM, which breaks slot isolation. If you need either and do not trust every job, set `slots: 1` with `recycle: vm`. With `runner.keep_cache: true`, a job can change the `_work` folder, tool cache or pnpm store that the next job in its slot uses, so turn it on only for repositories you trust.
- **Secrets stay on the host.** Your GitHub token never enters a VM. Each VM receives only a single-use runner registration.
