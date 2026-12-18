---
title: "Step 4: Share build boxes between machines"
step: 4
---

# Step 4: Share build boxes between machines

Run `packmule run` from a **client** (such as your laptop) on build boxes hosted on a **server**.

1. **Client:** print its SSH key (`packmule init` first if needed):

   ```sh
   packmule key
   ```

2. **Server:** bind `buildbox.listen` to a reachable IP and authorize the client key in `packmule.yaml`:

   ```yaml
   buildbox:
     listen: 192.0.2.20        # LAN, Tailscale, or WireGuard IP
     port: 2222
     authorized_keys:
       - ssh-ed25519 AAAA... packmule client
   ```

3. **Server:** apply the config and print client targets:

   ```sh
   packmule up        # skipped automatically if agent is running
   packmule targets
   ```

4. **Client:** paste the output into `remote.targets` in `packmule.yaml` (if it exists, paste only the `- name:` items). Each entry pins the VM's SSH host key, which persists across VM replacements.

5. **Client:** test by box name or `host:` alias (you can rename `host:` freely). A host's own build box also matches `host.name` and its short name without a leading `packmule-`, so the same `--target` command works on every machine:

   ```sh
   packmule run --target host2-packmule-build-1 --fallback fail -- hostname
   packmule run --target host2 --fallback fail -- hostname
   ```

## Multiple servers and SSH tunnels

Merge targets from multiple servers into one `remote.targets` list with unique `name` values. Set `remote.local: false` on clients with no local boxes.

To keep `buildbox.listen: 127.0.0.1` on the server, tunnel one local port per VM and set the client `address` to `127.0.0.1:12222` (keeping the server's `host_key`):

```sh
ssh -N -L 127.0.0.1:12222:127.0.0.1:2222 server
```
