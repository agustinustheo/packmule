---
title: When the host is busy
---

# When the host is busy

packmule checks three host limits before accepting new work:

- **Memory:** available memory above `host.min_available_memory` (default `host.reserve_memory`) and normal pressure (macOS pressure level, or Linux `/proc/pressure/memory` `some avg10` at or below `host.max_memory_psi`, default `10%`).
- **CPU:** host CPU outside packmule VMs below `host.max_cpu_percent`.
- **Activity (macOS):** when `host.idle_seconds > 0`, keyboard/mouse input and display-awake apps (video, calls) reset the idle timer.

While busy, no new work starts (unless `slots_when_active` applies), coordinated pools report no free capacity, build boxes reject jobs, and running jobs finish. Standalone runner pools also drain idle listeners on low memory or memory pressure. On coordinated hosts, the agent checks memory and pressure every 2 seconds so both coordinator capacity and build boxes pause right away. Once closed for memory or pressure, the gate reopens only after memory stays at least 512 MiB above `min_available_memory` and PSI stays at or below half of `max_memory_psi` for 15 seconds. When no build box is free, `packmule run` prints the cause per box (`memory pressure`, `low memory`, `high CPU use`, `the owner uses it`, `idle time unknown`, or `load unknown`).

With `host.stop_vms_when_busy: true`, idle VMs stop (or delete with `recycle: vm`). Low memory or high CPU stops them right away; user activity waits for 5 minutes of sustained use, so a stray key press will not stop VMs. Avoid combining `stop_vms_when_busy: true` with a high `min_available_memory` on `vms.min >= 1` pools, or stopping an idle VM can free enough RAM to start it back up.

## Fewer jobs while you work

Set `slots_when_active` on a build box or runner pool to keep taking limited work when only user activity pauses the host:

```yaml
host: {idle_seconds: 600}
pools:
  - {name: build, kind: buildbox, slots: 2, slots_when_active: 1}
```

New jobs use only slots `1..slots_when_active` per VM. Extra build box requests move to the next target. Runner pools prune idle runners above that limit and report only those slots to the coordinator, while still scaling VMs up to `vms.max`. Running jobs finish, and memory or CPU limits still pause the whole pool.

## Memory budget and reclaim

VMs can grow up to their configured `memory`, so packmule separates starting new VMs from admitting individual jobs:

- `host.reserve_memory` (default `2GiB`): a new VM starts only if the reserve stays free after its configured `memory` and any unallocated memory of running QEMU VMs. On macOS `vz`, packmule cannot inspect live VM RSS, so set `max_vm_memory` as the hard cap.
- `host.min_available_memory` (default `host.reserve_memory`): no new runner or build-box job starts while available host memory is below this floor (must be at least `reserve_memory`). Set this higher than `reserve_memory` when a tight host can fit its VMs at boot but should stop taking jobs earlier.
- `host.max_memory_psi` (Linux only, default `10`): no new job starts while Linux memory PSI `some avg10` is above this percentage (for example `5` on a memory-tight host).
- `host.max_vm_memory` (default `0`, unlimited): total configured `memory` across all running packmule VMs. The agent stops or deletes leftover base image VMs before checking this cap, so an interrupted base build does not hold memory across restarts. Pools that do not fit wait and log why. Coordinated pools mark those slots unavailable and report the reason in `/v1/status` and `full` replies. If two pools race for the same memory, the losing reservation fails immediately so the router overflows or retries.

On Linux QEMU (Incus, or Lima with QEMU 5.1+), packmule configures `virtio-balloon-pci` with `free-page-reporting=on` so unused guest RAM returns to the host. Incus sets this via `raw.qemu.conf`; Lima injects it unless you set `QEMU_SYSTEM_<ARCH>` yourself. When both QEMU and the guest `virtio_balloon` driver support free page reporting, the agent reclaims guest page cache without `sync`. Idle balloon VMs drop caches after 5 minutes (or 1 minute when host memory is tight), and again only if QEMU RSS grows by 128 MiB. Busy balloon VMs run gentle LRU reclaim (512 MiB via cgroup `memory.reclaim`, or page cache only) only below `min_available_memory` or above `max_memory_psi`. If QEMU RSS does not shrink, busy reclaim backs off to every 5 minutes. After upgrading Lima hosts, stop existing Linux VMs (`packmule down` or `limactl stop`) and let `packmule agent` or `packmule up` start them so QEMU attaches the balloon device.

External VMs (such as unmanaged Incus or LXD VMs) count only through available memory. On Linux, `packmule status` and `packmule doctor` list them, excluding packmule's own Incus and Lima VMs, and `doctor` suggests a `max_vm_memory` that fits alongside them and the reserve.

## Slow disk (`disk_io`)

Set `host.disk_io` (overridable per pool via `pools[].disk_io`, including `0` to remove a cap) so heavy builds do not stall the host:

```yaml
host:
  disk_io: {read_bandwidth: 60M, write_bandwidth: 30M, priority: low}
```

Bandwidth caps are usually enough on slow disks. Avoid `read_iops` and `write_iops` caps unless you have a specific need. Small-file workloads such as `pnpm install` and Docker builds do thousands of small reads and writes and slow down sharply under IOPS caps.

Bandwidth and IOPS caps apply **per VM** via Incus disk device limits (`limits.read` / `limits.write`) or QEMU monitor throttling on Lima (Linux always; macOS only with `lima.vm_type: qemu`, not `vz`/`krunkit`). On Incus, set either bandwidth or IOPS per direction (not both); bandwidth caps are recommended. The agent applies bandwidth and IOPS changes live without restarting VMs, though clearing all caps on a running Incus VM takes effect in QEMU on its next restart.

`priority` (Linux Lima only: `low` or `idle`) lowers QEMU `ioprio` against host programs. Incus QEMU VMs ignore `limits.disk.priority` (Incus enforces it only on containers), so use `read_bandwidth` and `write_bandwidth` on Incus. `low` requires BFQ; `idle` also works with `mq-deadline` (Linux 5.14+). Under BFQ with the cgroup `io` controller enabled, sibling cgroups compete by `IOWeight` first (`user.slice` vs `system.slice`, or `packmule-agent.service` under `Delegate=io`), while caps always protect every process.

On Linux with `disk_io` set, `packmule doctor` flags IOPS caps, missing BFQ, disk swap without zram, dirty-page limits above 512 MiB, and uncapped external QEMU VMs. `packmule status` shows active limits in `DISK` and Linux I/O pressure (`/proc/pressure/io`).

## AirDrop and macOS sharing

AirDrop (`awdl0`) can spike Wi-Fi latency. `host.awdl_off_while_busy: true` turns `awdl0` off while any job runs and back on 2 minutes after jobs stop (or on agent exit), only if packmule turned it off. Allow passwordless toggling via `sudo visudo -f /etc/sudoers.d/packmule-awdl` (without it, the agent logs one warning):

```text
youruser ALL=(root) NOPASSWD: /sbin/ifconfig awdl0 down, /sbin/ifconfig awdl0 up
```

To disable AirDrop, Handoff, and Universal Control permanently on macOS 13+, run `packmule disable-sharing` (or `--print` to inspect XML) and install **Packmule Sharing Restrictions** in **System Settings → General → Device Management**.
