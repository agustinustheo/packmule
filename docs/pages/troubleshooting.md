---
title: Troubleshooting
---

# Troubleshooting

```sh
packmule status                           # pools, VMs, slots, memory, disk caps/pressure
packmule doctor                           # check Incus/Lima, keys, ports, GitHub, memory, disk_io
packmule logs VM [SLOT]                   # last 300 lines of runner slot log
packmule shell VM                         # inspect VM (`sudo journalctl -b`)
journalctl --user -u packmule-agent -f    # agent logs (Linux)
tail -f ~/Library/Logs/packmule-agent.log # agent logs (macOS)
```

## Common problems

- **KVM or Incus permission denied:** for Incus, run `sudo usermod -aG incus-admin $USER`; for Lima on Linux, run `sudo usermod -aG kvm $USER`. Then log out and back in.
- **The agent service logs `cannot connect to Incus daemon`, but `incus list` in a new login works:** the systemd user manager (`user@UID.service`) started before your user joined `incus-admin`, so it and the agent service it starts lack the group. Logging out does not restart the manager while lingering is on, another session stays open, or you log in again within a few seconds. Run `sudo systemctl restart user@$(id -u).service`. This ends your user services and any desktop session, so save your work first. `packmule doctor` and `packmule service install` check for this when `/etc/group` lists your user in the group.
- **Incus VMs get no IP or cannot reach the internet (UFW, Docker, or firewalld):** allow DHCP and routing on the Incus bridge (`sudo ufw allow in on incusbr0 to any port 67 proto udp && sudo ufw route allow in on incusbr0 && sudo ufw route allow out on incusbr0`). If Docker sets `FORWARD` to `DROP`, allow `incusbr0` in `DOCKER-USER` (`sudo iptables -I DOCKER-USER -i incusbr0 -j ACCEPT && sudo iptables -I DOCKER-USER -o incusbr0 -j ACCEPT`). `packmule doctor` checks for these.
- **macOS `doctor` fails over SSH, but the agent works:** non-login SSH shells miss `/opt/homebrew/bin` in `PATH` and have a locked login keychain. Run in a local login session, or run `security unlock-keychain` and copy `PATH` from `~/Library/LaunchAgents/run.packmule.agent.plist`.
- **Chromium / Electron / Puppeteer `No usable sandbox!`:** Ubuntu 24.04 restricts unprivileged user namespaces. Pass `--no-sandbox`, or set `echo 'kernel.apparmor_restrict_unprivileged_userns = 0' > /etc/sysctl.d/70-userns.conf` in `provision` if you accept weaker slot isolation.
- **Base image build fails:** check the log tail in the error and fix `packages` or `provision`. The agent retries after 10m; `packmule up` retries immediately.
- **Leftover or incomplete base image VM (`status` or `doctor`):** an earlier restart, `SIGKILL`, or reboot interrupted a base build. Start the agent or run `packmule up`; it stops a valid running base or deletes an incomplete one before rebuilding.
- **"running, not answering":** check `sudo journalctl -b` via `packmule shell VM`. packmule never kills an unresponsive VM automatically in case a job is running.
- **"running, port closed":** an interrupted `limactl start` left the SSH forward closed, or an Incus VM lost its IPv4 address ("no route to host"). After 3m with no running job, the agent restarts the VM (or stops/deletes it if unneeded or busy).
- **Guest "stopped booting":** the agent watches `serial*.log` during boot for `(initramfs)`, `RUN fsck MANUALLY`, `Kernel panic - not syncing`, and emergency mode. It aborts the start immediately, archives logs to `<state_dir>/broken/`, and replaces the VM if it fails again.
- **VM "is broken":** the agent rechecks after 1m and stops the VM so its next boot reuses its disk (`up`/`scale` act immediately). If it breaks again before working, the agent saves VM logs in `<state_dir>/broken/` (last 5 kept; see `packmule doctor`), then replaces the VM.
- **Host disk stalls during builds:** set `host.disk_io` caps and Linux `priority: low` ([When the host is busy](busy-host.md)), then apply fixes printed by `packmule doctor`.
- **Host low on memory / `"not enough memory for another VM"`:** set `host.max_vm_memory` and check `packmule doctor` for external VMs ([When the host is busy](busy-host.md)). On macOS, the agent can [restart an idle VM](busy-host.md#restart-an-idle-vm-for-another-pool-on-macos) to make room for another pool.
- **`no caps (not QEMU)` in `status`:** `vz` and `krunkit` cannot cap disk I/O; set `lima.vm_type: qemu`.
- **Runner slot keeps restarting:** run `packmule logs VM SLOT`. Usually the token lacks rights for the runner group or labels.
- **`packmule run` says `"no build box is free"`:** check the `build boxes:` line before it: `all N slots busy` (scale with `packmule scale build=2` or `build=1x4`), `host takes no new work: CAUSE` (host paused), or `cannot connect (connection refused)` (check `packmule status` on that host for `"running, port closed"`).
- **Cannot reach remote target:** check server `buildbox.listen`, firewalls, and `buildbox.authorized_keys` against the client's `packmule key`.
- **Wrong time in a Lima VM:** the VM follows the clock of its host. Turn on automatic time on the host. On a Mac, `sntp time.apple.com` shows how far its clock is off.
- **Leftover VMs from an old pool name:** get the VM name from `packmule status` and run `incus delete --force NAME` (for Incus) or `LIMA_HOME=/path/to/home limactl delete NAME` (for Lima, using the home path from `packmule doctor`).
