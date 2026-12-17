---
title: When the host is busy
---

# When the host is busy

Before starting new work, packmule measures the host:

- **Memory.** Free memory must stay above `host.reserve_memory`. Memory pressure must be normal: on macOS the system pressure level, on Linux the memory PSI (`/proc/pressure/memory`, `some avg10` above 10% is a warning and above 30% is critical).
- **CPU.** CPU use *outside* packmule VMs must stay below `host.max_cpu_percent`. Your running CI and build box jobs do not count against this limit.
- **Owner idle (macOS).** When `host.idle_seconds` is greater than `0`, nobody may have touched the keyboard or mouse for that long. An app that keeps the display awake, for example a video or a call, also counts as use: the host takes no new work while it does, and the idle time starts again when it stops.

While the host refuses new work:

- No VM starts and no new runner registers, except in pools with `slots_when_active` while only the owner's activity holds them back (see below).
- Build boxes pause, and `packmule run` moves on to the next build box.
- Running jobs finish normally.
- With `host.stop_vms_when_busy: true`, VMs with no running jobs stop (or are deleted with `recycle: vm`), so the host gets its memory back. Low memory or high CPU stop them at once. When only the owner uses the host, they stop after 5 minutes of use: the first and the last activity that packmule sees must be 5 minutes apart. A short visit, such as one key press, does not stop them.

## Fewer jobs while the owner works

On a machine that someone uses every day, a pool can keep taking a few jobs
while the owner is at the keyboard. Set `slots_when_active` on the pool. It
works for build box and runner pools:

```yaml
host:
  idle_seconds: 600
pools:
  - name: build
    kind: buildbox
    slots: 2
    slots_when_active: 1
```

When the only reason the host refuses work is that the owner is active, new jobs
go only to the first `slots_when_active` slots of each VM:

- A build box refuses new jobs on its other slots, so `packmule run` moves on
  to the next build box.
- A runner pool registers runners only in the first `slots_when_active` slots
  of each VM and removes the idle runners above them. A coordinated pool
  reports only those slots to the coordinator. When jobs wait, the pool can
  start more VMs up to `vms.max`, each taking `slots_when_active` new jobs.

Jobs that were already running in other slots when the owner came back finish, so
for a while a VM can run more than `slots_when_active` jobs. Low memory or high
CPU use still hold the whole pool back, as above. Running jobs always finish.

## AirDrop off while a job runs (macOS)

AirDrop and other Apple features use the `awdl0` interface. While it is busy,
Wi-Fi latency can jump, which slows down jobs that download a lot. With
`host.awdl_off_while_busy: true`, the agent turns `awdl0` off while a job runs
in any VM on the host, and on again when no job has run for 2 minutes or the agent stops. It
turns `awdl0` on only if it turned it off itself.

The agent runs `sudo -n /sbin/ifconfig awdl0 down` and `up`, so it needs a
sudoers rule without a password. Create it with `sudo visudo -f
/etc/sudoers.d/packmule-awdl`:

```text
youruser ALL=(root) NOPASSWD: /sbin/ifconfig awdl0 down, /sbin/ifconfig awdl0 up
```

Without the rule, the agent logs one warning and goes on.

## Optional macOS sharing restrictions

To turn AirDrop off only during jobs, use `awdl_off_while_busy` above. The
profile below turns it off all the time.

On macOS 13 or later, `packmule disable-sharing` opens a configuration profile.
Review and install **Packmule Sharing Restrictions** in System Settings →
General → Device Management. It disables Handoff, Universal Control, and AirDrop
for all users of the Mac. Remove the profile there to restore those features.
The settings persist across agent stops and restarts. packmule never opens the
profile on its own. Run `packmule disable-sharing --print` to inspect the XML
without opening System Settings.
