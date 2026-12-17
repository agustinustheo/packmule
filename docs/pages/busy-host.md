---
title: When the host is busy
---

# When the host is busy

Before starting new work, packmule measures the host:

- **Memory.** Free memory must stay above `host.reserve_memory`. Memory pressure must be normal: on macOS the system pressure level, on Linux the memory PSI (`/proc/pressure/memory`, `some avg10` above 10% is a warning and above 30% is critical). See "Memory for the owner" below for how a new VM counts.
- **CPU.** CPU use *outside* packmule VMs must stay below `host.max_cpu_percent`. Your running CI and build box jobs do not count against this limit.
- **Owner idle (macOS).** When `host.idle_seconds` is greater than `0`, nobody may have touched the keyboard or mouse for that long. An app that keeps the display awake, for example a video or a call, also counts as use: the host takes no new work while it does, and the idle time starts again when it stops.

While the host refuses new work:

- No VM starts and no new runner registers, except in pools with `slots_when_active` while only the owner's activity holds them back (see below).
- Build boxes pause, and `packmule run` moves on to the next build box. A client that finds no free build box names the cause for each one, such as `host takes no new work: memory pressure`. The cause is one of `memory pressure`, `low memory`, `high CPU use`, `the owner uses it`, `idle time unknown` and `load unknown`.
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

## Memory for the owner

A VM takes its whole memory over time: the guest fills it with page cache
during a build. So packmule counts a VM's configured `memory` when it starts
it, not what the VM uses at that moment:

- **`host.reserve_memory`** (default 2GiB): a VM starts only if the reserve
  stays available after its memory, and after the memory that running VMs do
  not use yet but will. With 5GiB available and a 2GiB reserve, a 4GiB VM
  does not start. While less than the reserve is available, the host takes no
  new work at all. packmule knows what a running VM uses only for QEMU VMs
  (on Linux always). With vz on macOS it counts a VM's memory only while the
  VM starts, so there `max_vm_memory` is the hard limit.
- **`host.max_vm_memory`** (default: no limit): the most memory all packmule
  VMs of the host may have together, counted by their configured `memory`. A
  pool whose VM does not fit waits, and logs why. A coordinated pool reports
  the slots of such VMs as unavailable, so the coordinator sends the job to
  another host. It still takes work, and its `reason` in the coordinator's
  `/v1/status` names the limit with the numbers, for example `not enough
  memory for another 10GiB VM: host.reserve_memory 6GiB, 12GiB available`.
  When no pool has room, the coordinator's `full` reply to a reservation
  lists these reasons for the pools that serve the job's repository and
  labels and take work.
  When two pools get jobs that need the same memory, the
  reservation whose VM cannot start fails at once. The routing action then
  runs the job on `fallback_runner` (`packmule-preferred`), or makes a new
  reservation, which may land on another host (`packmule-only`).

```yaml
host:
  reserve_memory: 2GiB
  max_vm_memory: 4GiB   # one 4GiB build box at a time
```

VMs that packmule does not run, such as an Incus VM, count only through the
available memory. On Linux, `packmule status` and `packmule doctor` list them
with the memory they use. `packmule doctor` also warns when the VMs that
packmule may start, the other VMs and the reserve together need more than the
host's memory, and says which `max_vm_memory` fits. To keep one budget for
all VMs, cap the other VMs in the tool that runs them, or move their jobs into
a packmule pool.

`packmule status` shows the memory line: available and total memory, the
reserve, the memory of the running packmule VMs and `max_vm_memory`, and the
memory pressure (on Linux the PSI `some avg10`).

## A slow disk

A build that writes a lot can fill a slow disk so that the owner's programs
wait seconds for every file. `host.disk_io` caps the disk use of each VM, and
a pool can change any of its values with its own `disk_io`:

```yaml
host:
  disk_io:
    read_bandwidth: 60M
    write_bandwidth: 30M
    read_iops: 1500
    write_iops: 600
    priority: low
```

- **Caps** limit the bandwidth (bytes per second) and the operations per
  second of each VM. All disks of a VM share them, but every VM has its own:
  two VMs with a 60M read cap can read 120M together. QEMU applies them, so
  they work for VMs that run on QEMU: on Linux always, on macOS only with
  `lima.vm_type: qemu`. VMs on vz or krunkit get no caps, and `packmule
  doctor` says so. The caps are what limits the writes of a build, and what
  protects other services from the VMs.
- **`priority`** (Linux only) lowers the disk priority (ioprio) of the VMs:
  `low` is the lowest best-effort level, `idle` the idle class, whose
  requests wait while other programs use the disk, up to a time limit. It acts on the VMs' reads and on
  the writes a guest flushes. Most writes go through the host's page cache
  first, and the kernel writes those back at its own priority, so use the
  write caps for them. `low` needs the BFQ I/O scheduler on the disk that
  holds the VMs; `idle` also works with mq-deadline from Linux 5.14.
  `packmule doctor` checks this and prints the commands that switch the disk
  to BFQ.

  With mq-deadline, only `idle` has an effect, against every program on the
  disk. With BFQ, the priority orders the processes inside one io cgroup:
  BFQ shares the disk between sibling cgroups by their weight
  (`io.bfq.weight`, `io.weight`; default 100) at each level of the cgroup
  tree where systemd has turned the io controller on, and only below that
  by priority. When `/sys/fs/cgroup/cgroup.subtree_control` does not list
  `io`, no unit uses it yet, and the priority orders the VMs against every
  program. QEMU of the VMs the agent starts runs in the agent's cgroup, the
  systemd user unit `packmule-agent.service` under `user@UID.service`. Which weight counts
  depends on where the program you want to protect runs: compare `cat
  /proc/PID/cgroup` of that program and of QEMU, and find the first level
  where they differ.

  - A system service (under `system.slice`) competes with `user.slice`, so
    where the io controller is on, `priority` does not help against it. `sudo systemctl set-property
    user.slice IOWeight=10` does, but it lowers every logged-in user's
    programs, a desktop session too.
  - Another user unit of the same user, such as an app that runs as a
    `systemctl --user` service, competes with `packmule-agent.service` as a
    sibling only if systemd gives the io controller to the user manager
    (`Delegate=io` for `user@.service`; it does not by default) and both
    units are in the same slice, usually `app.slice`. Then `systemctl
    --user set-property packmule-agent.service IOWeight=10` lowers the VMs
    against it. Without the io controller there, all units
    of the user share one weight, and `priority` puts the VMs behind them.

  The `disk_io` caps work whatever the cgroups are, so they are what
  protects other programs on every host.

A pool's `disk_io` replaces each value it sets, also with `0`: `read_iops: 0`
in a pool removes the host's read IOPS cap for that pool.

The agent gives a VM the caps and the priority as soon as QEMU runs, so the
boot and the base image build are capped too, and checks them on every pass.
They take effect at once, without a VM restart, and need no root. A change of
`disk_io` reaches running VMs on the next pass. When you remove `disk_io`, the
agent removes the limits it set; after an agent restart, VMs keep them until
they stop. Without `disk_io`, packmule does not touch the VMs' disk limits.

On Linux, `packmule doctor` also looks for host settings that make a slow
disk worse when `disk_io` is set, and prints a fix for each:

- swap on the disk that holds the VMs with no zram swap in front of it (zram
  with a higher priority, and the disk swap as a fallback, is the recommended
  setup),
- dirty page limits above 512 MiB, which make a flush stall every program.
  With the kernel's default `dirty_ratio` of 20%, every host with more than
  about 2.5 GiB of memory gets this note,
- other QEMU VMs that packmule does not cap, such as Incus VMs.

`packmule status` shows the caps and the priority each running VM has now
in the `DISK` column, read bandwidth/write bandwidth, read IOPS/write IOPS and
priority, such as `60MiB/30MiB 1500/600 low` (`-` is no cap). On Linux it
also shows the disk pressure (`/proc/pressure/io`) when programs waited for
the disk in the last 10 seconds.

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
