---
title: Security
---

# Security

These VMs run code from pull requests and from your build commands. packmule's
defaults assume that code may be hostile.

- **No host directories.** VMs mount nothing from the host.
- **No LAN.** With `egress: internet` (the default), each VM's firewall rejects traffic to private ranges, link-local addresses, the Tailscale range and the Lima host gateway. The VM reaches the internet and nothing else. DNS goes to public resolvers, not to the host.
- **No open ports.** VMs forward no ports to the host, except the builder SSH port of a build box. That port accepts only the `builder` user with listed keys, and no forwarding or tunnels.
- **Public repositories are refused.** Anyone can open a pull request on a public repository, and a workflow in that pull request could ask for your runner. packmule starts no runners for a public repository unless you set `allow_public_repos: true`. If you do, also set "Require approval for all outside collaborators" in the repository's Actions settings.
- **Fresh runners.** Each runner registration is single use. Each job gets an empty slot user, and job users cannot see each other's processes. Docker and `sudo` give a job root in its VM, which defeats slot isolation. If you need either and do not trust every job, use `slots: 1` with `recycle: vm`.
- **Secrets stay on the host.** The GitHub token never enters a VM; the VM only gets a single-use runner registration.
