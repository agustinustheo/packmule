---
title: Step 4: Share build boxes between machines
step: 4
---

# Step 4: Share build boxes between machines

This step lets one machine (such as your laptop) run `packmule run` against
build boxes hosted on another machine (the server).

## Actions

1. On the client machine, print its packmule public key. Run `packmule init`
   first if the client has no config yet.

   ```sh
   packmule key
   ```

2. On the server hosting the build boxes, configure `buildbox` in
   `~/.config/packmule/packmule.yaml` to listen on an address the client can
   reach, and add the client's public key:

   ```yaml
   buildbox:
     listen: 192.0.2.20        # replace with this machine's LAN or VPN address
     port: 2222
     authorized_keys:
       - ssh-ed25519 AAAA... packmule client   # output of `packmule key` on the laptop
   ```

3. Apply the config on the server and print its target entries:

   ```sh
   packmule up
   packmule targets
   ```

   If the agent is already running on the server, it applies the config change
   automatically.

4. Paste the `packmule targets` output into the client's
   `~/.config/packmule/packmule.yaml`. If the client already has a
   `remote.targets` list, paste only the `- name:` entries into it.

   Each target pins the build box's SSH host key, so the client refuses any
   machine pretending to be the server. The host key stays the same when
   packmule replaces a VM.

5. Test the remote target from a Git checkout on the client. Use a target name
   from the `packmule targets` output:

   ```sh
   packmule run --target host2-packmule-build-1 --fallback fail -- hostname
   ```

   `--target` also accepts the `host:` of the entries, so `--target host2` uses
   any free build box of that server. You can change `host:` to a shorter name.

## What you should see

`packmule run` connects to the remote build box and prints that VM's hostname.

## Multiple servers and SSH tunnels

- **Multiple servers.** Put all target entries in one `remote.targets` list and give each target a unique name. packmule tries targets in order and checks each server's SSH host key separately. Set `remote.local: false` on a client that only uses remote build boxes.
- **Keep the server on loopback.** Run `ssh -N -L 127.0.0.1:12222:127.0.0.1:2222 server` on the client. Set `127.0.0.1:12222` as the target address and keep the host key printed by the server. Use a separate local port for each forwarded VM.

Next, [route CI across machines](coordinator.md).
