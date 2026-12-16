---
title: When the host is busy
---

# When the host is busy

Before it starts anything new, packmule measures the host:

- **Memory.** Free memory must stay above `host.reserve_memory`. On macOS, memory pressure must be normal.
- **CPU.** CPU use *outside* packmule VMs must be below `host.max_cpu_percent`. Your own CI jobs do not count against you.
- **Owner idle (macOS).** With `host.idle_seconds`, nobody may have touched the keyboard or mouse for that long.

While the host refuses work:

- no VM starts and no runner registers;
- build boxes are paused, and `packmule run` moves on to the next build box;
- running jobs keep running;
- with `stop_vms_when_busy: true`, VMs that run no job stop, so the owner gets the memory back.

## Optional macOS sharing restrictions

On macOS 13 or later, `packmule disable-sharing` opens a configuration profile.
Review and install **Packmule Sharing Restrictions** in System Settings →
General → Device Management. It disables Handoff, Universal Control and AirDrop
for all users of the Mac. Remove the profile there to lift these restrictions.
The settings persist across agent stops and restarts. Packmule never opens
the profile automatically. Use `packmule disable-sharing --print` to inspect
the XML without opening System Settings.
