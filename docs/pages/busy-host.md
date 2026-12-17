---
title: When the host is busy
---

# When the host is busy

packmule checks three host limits before accepting new work:

- **Memory:** free memory above `host.reserve_memory` and normal pressure (macOS pressure level, or Linux `/proc/pressure/memory` where `some avg10` > 10% is warning and > 30% is critical).
- **CPU:** host CPU outside packmule VMs below `host.max_cpu_percent`.
- **Activity (macOS):** when `host.idle_seconds > 0`, keyboard/mouse input and display-awake apps (video, calls) reset the idle timer.

While busy, no new work starts (unless `slots_when_active` applies), build boxes reject immediately, and running jobs finish. When no build box is free, `packmule run` prints the cause per box (`memory pressure`, `low memory`, `high CPU use`, `the owner uses it`, `idle time unknown`, or `load unknown`).

With `host.stop_vms_when_busy: true`, idle VMs stop (or delete with `recycle: vm`). Low memory or high CPU stops them right away; user activity waits for 5 minutes of sustained use, so a stray key press will not stop VMs.

## Fewer jobs while you work

Set `slots_when_active` on a build box or runner pool to keep taking limited work when only user activity pauses the host:

```yaml
host: {idle_seconds: 600}
pools:
  - {name: build, kind: buildbox, slots: 2, slots_when_active: 1}
```

New jobs use only slots `1..slots_when_active` per VM. Extra build box requests move to the next target. Runner pools prune idle runners above that limit and report only those slots to the coordinator, while still scaling VMs up to `vms.max`. Running jobs finish, and memory or CPU limits still pause the whole pool.

## Memory budget

VMs eventually fill their configured `memory` with page cache, so packmule budgets by configured `memory`:

- `host.reserve_memory` (default `2GiB`): a new VM starts only if the reserve stays free after its configured `memory` and any unallocated memory of running QEMU VMs. On macOS `vz`, packmule cannot inspect live VM RSS, so set `max_vm_memory` as the hard cap.
- `host.max_vm_memory` (default `0`, unlimited): total configured `memory` across all running packmule VMs. Pools that do not fit wait and log why. Coordinated pools mark those slots unavailable and report the reason in `/v1/status` and `full` replies. If two pools race for the same memory, the losing reservation fails immediately so the router overflows or retries.

External VMs (like Incus) count only through available memory. On Linux, `packmule status` and `packmule doctor` list them, and `doctor` suggests a `max_vm_memory` that fits alongside them and the reserve.

## Slow disk (`disk_io`)

Set `host.disk_io` (overridable per pool via `pools[].disk_io`, including `0` to remove a cap) so heavy builds do not stall the host:

```yaml
host:
  disk_io: {read_bandwidth: 60M, write_bandwidth: 30M, read_iops: 1500, write_iops: 600, priority: low}
```

Bandwidth and IOPS caps apply **per VM** via QEMU (Linux always; macOS only with `lima.vm_type: qemu`, not `vz`/`krunkit`). The agent applies changes live without restarting VMs, including during boot and base builds, without root.

`priority` (Linux only: `low` or `idle`) lowers VM read and flushed-write `ioprio` (use write caps for cached writes). `low` requires BFQ; `idle` also works with `mq-deadline` (Linux 5.14+). Under BFQ with the cgroup `io` controller enabled, sibling cgroups compete by `IOWeight` first (`user.slice` vs `system.slice`, or `packmule-agent.service` under `Delegate=io`), while caps always protect every process.

On Linux with `disk_io` set, `packmule doctor` flags missing BFQ, disk swap without zram, dirty-page limits above 512 MiB, and uncapped external QEMU VMs. `packmule status` shows active limits in `DISK` and Linux I/O pressure (`/proc/pressure/io`).

## AirDrop and macOS sharing

AirDrop (`awdl0`) can spike Wi-Fi latency. `host.awdl_off_while_busy: true` turns `awdl0` off while any job runs and back on 2 minutes after jobs stop (or on agent exit), only if packmule turned it off. Allow passwordless toggling via `sudo visudo -f /etc/sudoers.d/packmule-awdl` (without it, the agent logs one warning):

```text
youruser ALL=(root) NOPASSWD: /sbin/ifconfig awdl0 down, /sbin/ifconfig awdl0 up
```

To disable AirDrop, Handoff, and Universal Control permanently on macOS 13+, run `packmule disable-sharing` (or `--print` to inspect XML) and install **Packmule Sharing Restrictions** in **System Settings → General → Device Management**.
