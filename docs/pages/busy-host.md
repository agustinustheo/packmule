---
title: When the host is busy
---

# When the host is busy

Before starting new work, packmule measures the host:

- **Memory.** Free memory must stay above `host.reserve_memory`. On macOS, memory pressure must be normal.
- **CPU.** CPU use *outside* packmule VMs must stay below `host.max_cpu_percent`. Your running CI and build box jobs do not count against this limit.
- **Owner idle (macOS).** When `host.idle_seconds` is greater than `0`, nobody may have touched the keyboard or mouse for that long.

While the host refuses new work:

- No VM starts and no new runner registers.
- Build boxes pause, and `packmule run` moves on to the next build box.
- Running jobs finish normally.
- With `host.stop_vms_when_busy: true`, VMs with no running jobs stop (or are deleted with `recycle: vm`), so the host gets its memory back.

## Optional macOS sharing restrictions

On macOS 13 or later, `packmule disable-sharing` opens a configuration profile.
Review and install **Packmule Sharing Restrictions** in System Settings →
General → Device Management. It disables Handoff, Universal Control, and AirDrop
for all users of the Mac. Remove the profile there to restore those features.
The settings persist across agent stops and restarts. packmule never opens the
profile on its own. Run `packmule disable-sharing --print` to inspect the XML
without opening System Settings.
