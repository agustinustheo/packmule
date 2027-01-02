---
title: When the host is busy
---

# When the host is busy

packmule checks three host limits before accepting new work:

- **Memory:** available memory above `host.min_available_memory` (default `host.reserve_memory`) and normal pressure (macOS pressure level, or Linux `/proc/pressure/memory` `some avg10` at or below `host.max_memory_psi`, default `10%`).
- **CPU:** host CPU outside packmule VMs below `host.max_cpu_percent`.
- **Activity (macOS):** when `host.idle_seconds > 0`, keyboard/mouse input and display-awake apps (video, calls) reset the idle timer.

## While the host is busy

- No new work starts, unless `slots_when_active` applies.
- Coordinated pools report no free capacity.
- Build boxes reject jobs.
- Running jobs finish.
- Standalone runner pools also drain idle listeners on low memory or memory pressure.

On coordinated hosts, the agent checks memory and pressure every 2 seconds, so coordinator capacity and build boxes both pause right away.

A gate that closed for memory or pressure reopens only after both of these hold for 15 seconds:

- Memory stays at least 512 MiB above `min_available_memory`.
- PSI stays at or below half of `max_memory_psi`.

When no build box is free, `packmule run` prints the cause per box. The causes are `memory pressure`, `low memory`, `high CPU use`, `the owner uses it`, `idle time unknown`, and `load unknown`.

### Stop idle VMs

With `host.stop_vms_when_busy: true`, idle VMs stop, or delete with `recycle: vm`. Low memory or high CPU stops them right away. User activity waits for 5 minutes of sustained use, so a stray key press does not stop VMs.

Avoid `stop_vms_when_busy: true` together with a high `min_available_memory` on pools with `vms.min >= 1`. Stopping an idle VM can then free enough RAM to start it back up.

## Fewer jobs while you work

Set `slots_when_active` on a build box or runner pool to keep taking limited work when only user activity pauses the host:

```yaml
host: {idle_seconds: 600}
pools:
  - {name: build, kind: buildbox, slots: 2, slots_when_active: 1}
```

New jobs use only slots `1..slots_when_active` per VM. Extra build box requests move to the next target. Runner pools prune idle runners above that limit and report only those slots to the coordinator, while still scaling VMs up to `vms.max`. Running jobs finish, and memory or CPU limits still pause the whole pool.

## Build boxes while you work, CI while you are away

A laptop often has memory for one VM at a time. Set `min_vms_when_idle: 0` on the build box pool to give its memory to CI while nobody uses the host:

```yaml
host: {idle_seconds: 600, stop_vms_when_busy: true}
pools:
  - {name: ci, kind: runner, vms: {min: 1, max: 1}, slots_when_active: 0}
  - {name: build, kind: buildbox, vms: {min: 1, max: 1}, min_vms_when_idle: 0, slots: 2, slots_when_active: 1, idle_timeout: 15m}
```

While you use the host, the runner pool takes no jobs and `stop_vms_when_busy` stops its idle VM, so the build box starts. When you leave, the build box keeps the jobs that it has. After `idle_timeout` without a job, it takes no new job for one pass interval and then stops, and the runner VM starts in its memory. A scale pin (`packmule scale build=1`) keeps the build box at all times.

## Memory budget and reclaim

VMs can grow up to their configured `memory`, so packmule decides two things separately: when to start a new VM, and when to admit a job. Four `host` settings control this:

- **`host.reserve_memory`**, default `2GiB`. A new VM starts only if this reserve stays free after packmule subtracts the VM's configured `memory` and any unallocated memory of running QEMU VMs from available memory. On macOS `vz`, packmule cannot inspect live VM RSS, so set `max_vm_memory` as the hard cap.
- **`host.min_available_memory`**, default `host.reserve_memory`. No new runner or build-box job starts while available host memory is below this floor. It must be at least `reserve_memory`. Set it higher than `reserve_memory` on a tight host that can fit its VMs at boot but should stop taking jobs earlier.
- **`host.max_memory_psi`**, Linux only, default `10`. No new job starts while Linux memory PSI `some avg10` is above this percentage. A memory-tight host might use `5`.
- **`host.max_vm_memory`**, default `0` for unlimited. It caps the total configured `memory` of all running packmule VMs.

Before the agent checks `max_vm_memory`, it stops or deletes leftover base image VMs so an interrupted base build does not hold memory across restarts.

A pool that does not fit waits and logs why. A coordinated pool marks those slots unavailable and reports the reason in `/v1/status` and in `full` replies. If two pools race for the same memory, the losing reservation fails immediately, so the router overflows or retries.

External VMs, such as unmanaged Incus or LXD VMs, count only through available memory. On Linux, `packmule status` and `packmule doctor` list them, without packmule's own Incus and Lima VMs. `doctor` also suggests a `max_vm_memory` that fits alongside them and the reserve.

### Restart an idle VM for another pool on macOS

macOS gets no memory back from an idle Lima VM until the VM stops. So a pool whose VM stopped could stay down while the idle VM of another pool kept its memory. When a pool is below its minimum for 2 minutes only because of memory, the agent stops one VM of another pool that was idle for 2 minutes. The waiting pool starts first. Then the stopped VM starts again if it fits, which it usually does, because a fresh VM uses little memory. With `recycle: vm`, the agent deletes the idle VM and creates a new one.

The agent does this only while the host takes new work, and only when the VMs of both pools fit in `max_vm_memory` and in the host's memory without the reserve. It expects to get back half of the idle VM's `memory`, and that must be enough for the waiting VM. It never stops a VM with a job, a reservation or a warm-up, a VM that is still provisioning, or a VM of a pool pinned with `packmule scale`.

Until the waiting pool starts, for at most 3 minutes, the pool of the stopped VM starts no VM and takes no reservation that needs one. If the waiting pool does not start in that time, the stopped VM starts again. The agent waits 30 minutes before it stops another VM this way, or 4 hours when the last stop did not bring both pools back.

### Return unused guest memory on Linux

On Linux QEMU, packmule configures `virtio-balloon-pci` with `free-page-reporting=on`, so unused guest RAM returns to the host. This covers Incus, and Lima with QEMU 5.1+. Incus sets it through `raw.qemu.conf`. Lima injects it unless you set `QEMU_SYSTEM_<ARCH>` yourself.

When both QEMU and the guest `virtio_balloon` driver support free page reporting, the agent reclaims guest page cache without `sync`:

- **Idle VMs** drop caches after 5 minutes, or after 1 minute when host memory is tight. They drop caches again only if QEMU RSS grows by 128 MiB.
- **Busy VMs** get gentle LRU reclaim: 512 MiB through cgroup `memory.reclaim`, or page cache only. It runs only below `min_available_memory` or above `max_memory_psi`. If QEMU RSS does not shrink, busy reclaim backs off to every 5 minutes.

After you upgrade a Lima host, stop its existing Linux VMs with `packmule down` or `limactl stop`. Then let `packmule agent` or `packmule up` start them, so QEMU attaches the balloon device.

## Slow disk (`disk_io`)

Set `host.disk_io` (overridable per pool via `pools[].disk_io`, including `0` to remove a cap) so heavy builds do not stall the host:

```yaml
host:
  disk_io: {read_bandwidth: 60M, write_bandwidth: 30M, priority: low}
```

Bandwidth caps are usually enough on slow disks. Avoid `read_iops` and `write_iops` caps unless you have a specific need. Small-file workloads such as `pnpm install` and Docker builds do thousands of small reads and writes and slow down sharply under IOPS caps.

Bandwidth and IOPS caps apply **per VM**. How packmule applies them depends on the backend:

- **Incus:** disk device limits, `limits.read` and `limits.write`. Set either bandwidth or IOPS per direction, not both. Bandwidth caps are recommended.
- **Lima on Linux:** QEMU monitor throttling, always.
- **Lima on macOS:** QEMU monitor throttling, only with `lima.vm_type: qemu`. It does not work with `vz` or `krunkit`.

The agent applies bandwidth and IOPS changes live, without restarting VMs. One case differs: clearing all caps on a running Incus VM takes effect in QEMU on its next restart.

### `priority`

`priority` lowers QEMU `ioprio` against host programs. It works on Linux Lima only, and takes `low` or `idle`:

- `low` requires BFQ.
- `idle` also works with `mq-deadline`, on Linux 5.14+.

Incus QEMU VMs ignore `limits.disk.priority`, because Incus enforces it only on containers. On Incus, use `read_bandwidth` and `write_bandwidth`.

Under BFQ with the cgroup `io` controller enabled, sibling cgroups compete by `IOWeight` first. Examples are `user.slice` against `system.slice`, or `packmule-agent.service` under `Delegate=io`. Caps always protect every process.

On Linux with `disk_io` set, `packmule doctor` flags IOPS caps, missing BFQ, disk swap without zram, dirty-page limits above 512 MiB, and uncapped external QEMU VMs. `packmule status` shows active limits in `DISK` and Linux I/O pressure (`/proc/pressure/io`).

## AirDrop and macOS sharing

AirDrop (`awdl0`) can spike Wi-Fi latency. `host.awdl_off_while_busy: true` turns `awdl0` off while any job runs and back on 2 minutes after jobs stop (or on agent exit), only if packmule turned it off. Allow passwordless toggling via `sudo visudo -f /etc/sudoers.d/packmule-awdl` (without it, the agent logs one warning):

```text
youruser ALL=(root) NOPASSWD: /sbin/ifconfig awdl0 down, /sbin/ifconfig awdl0 up
```

To disable AirDrop, Handoff, and Universal Control permanently on macOS 13+, run `packmule disable-sharing` (or `--print` to inspect XML) and install **Packmule Sharing Restrictions** in **System Settings → General → Device Management**.
