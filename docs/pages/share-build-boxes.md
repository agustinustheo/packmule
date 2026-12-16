---
title: Step 4: Share build boxes between machines
step: 4
---

# Step 4: Share build boxes between machines

On the machine with the build boxes (the server), listen on an address the
other machine can reach:

```yaml
buildbox:
  listen: 192.0.2.20        # replace with this machine’s LAN or VPN address
  port: 2222
  authorized_keys:
    - ssh-ed25519 AAAA... packmule client   # output of `packmule key` on the laptop
```

Then run `packmule up` (or let the agent pick it up) and print the targets:

```sh
packmule targets
```

Paste the output into `remote.targets` in the laptop's config. Each target
pins the build box's SSH host key, so the laptop refuses a machine that
pretends to be the server. The host key stays the same when packmule replaces a
VM.

For multiple servers, put all the entries under one `remote.targets` list.
Give each target a unique name. Packmule tries them in order, checking each
server's SSH host key separately. Add `remote.local: false` on a client that
only uses remote boxes. Test a particular target from a Git checkout with
`packmule run --target host2-build-1 --fallback fail -- hostname`.

To keep a server on loopback, run `ssh -N -L 127.0.0.1:12222:127.0.0.1:2222 server`
on the client. Use `127.0.0.1:12222` as the target address and keep the host
key printed by the server. Use a separate local port for each forwarded VM.

Next, [route CI across machines](coordinator.md).
