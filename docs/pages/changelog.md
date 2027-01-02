---
title: Changelog
---

# Changelog

User-visible changes in each packmule release, newest first.

## Unreleased (main)

## v0.10.1

- **Restart an idle VM on macOS when another pool waits for its memory.** macOS gets no memory back from an idle Lima VM. So after memory pressure stopped the VM of one pool, that pool could stay down for an hour while the idle VM of another pool kept its memory. The agent now stops that idle VM after 2 minutes, starts the waiting pool first, and then starts the stopped VM again. It never stops a VM with work or a VM of a pinned pool, and it waits at least 30 minutes before it does this again. See [Restart an idle VM for another pool on macOS](busy-host.md#restart-an-idle-vm-for-another-pool-on-macos).

## v0.10.0

- **Run a CI job before you push with `packmule run --workflow`.** It runs the steps of a GitHub Actions job in a build box, on your uncommitted code. `--job` chooses the job and `--matrix KEY=VALUE` the leg of its matrix. It lists the steps it skips, and stops before it runs anything when a job needs secrets, services or other actions. Build boxes need no upgrade. See [Run a CI job before you push](first-build-box.md#run-a-ci-job-before-you-push).
- **Remove the `route` GitHub Action.** Workflows now ask the coordinator for a runner themselves. [Route CI across machines](coordinator.md) has a job to copy and lists the requests. The coordinator did not change, and a workflow that pins `agustinustheo/packmule/route@` to an earlier commit keeps working.
- **Document how to re-run jobs when a host disappears.** [Add GitHub runners](github-runners.md#re-run-jobs-when-a-host-disappears) has a workflow to copy. It re-runs the failed jobs of a run once when GitHub lost contact with a runner.

## v0.9.7

- **Remove stale git locks between jobs of a runner slot.** With `runner.keep_cache`, the checkout stays for the next job. When a job was killed during a `git fetch`, git left a lock such as `refs/remotes/origin/main.lock`, and every later checkout on that slot failed with `File exists`. `actions/checkout` removes only `index.lock` and `shallow.lock`. Slot cleanup now removes all lock files in the `.git` folders of `_work`, after it has ended the processes of the slot.

## v0.9.6

- **Do not count outdated caches as warm in `packmule status`.** Status counted each slot that was ever warmed, also when its caches were for older `runner.warm` files. So it showed all slots as warm while every new warm-up failed. It now counts those slots apart (`outdated` in `--json`). Without a running agent, it says that the warm caches may be for older files (`warm_unchecked`).
- **Name missing `runner.warm.files` in the log.** When a file moved or was deleted, the script ran without it and failed with only an exit code. The agent now logs the path of each file that the default branch does not have.

## v0.9.5

- **Stop the clock in Lima VMs from jumping back and forth.** Lima keeps the VM's clock at the host's clock and checks it every 10 seconds, while NTP in the VM set it to internet time. When a Mac's own clock was 2 seconds off, the VM's clock moved back and forth by 2 seconds many times during a job. Tests that compare times then failed. packmule now turns off NTP in Lima VMs, so their clock always follows the host. The agent does this in running VMs, without a rebuild. Keep the host's own time sync on. Incus VMs keep NTP.

## v0.9.4

- **Notice and repair an Incus build box that lost its IPv4 address.** When a stalled guest failed to renew its DHCP lease, `systemd-networkd` gave up and the address expired. The agent ignored the resulting "No route to host", so the box stayed unreachable until someone repaired it by hand. VMs from a new Incus base image now keep their address when a renewal fails (`critical: true` in netplan). Build boxes get one with this release, and runner pools when their base image next rebuilds. On Incus, the agent also treats "No route to host" like a refused connection: after 3 minutes with no running job, it restarts the VM.
- **Keep build box jobs from starving the VM's own services.** All jobs and SSH sessions of the `builder` user together now leave 640 MiB of the VM's memory free, or a quarter in a VM smaller than 2.5 GiB. When jobs need more, the kernel kills a job instead of `sshd`, `systemd-networkd` or `incus-agent`. The agent applies this to running VMs. The kernel also keeps some memory, so on a 3 GiB VM about 2.2 GiB is left for jobs. Set `buildbox.job_memory` below that, for example `2GiB`, or the VM's limit ends a job first.
- **Stop `packmule run` clients from flooding a busy build box with SSH sessions.** While it waited for a free slot, each client pushed its snapshot again and held a session for 20 seconds on every retry. Many waiting clients used up the sessions that `sshd` allows per connection and opened hundreds of new connections. A retry now only asks whether a slot is free. Build boxes also allow 64 sessions per connection instead of 10. Build box base images rebuild once for this, and the agent then replaces the build VMs.

## v0.9.3

- **Find a systemd user manager that lacks the `incus-admin` group.** A process keeps the groups it started with. If `user@UID.service` started before the user joined `incus-admin`, the agent service it starts cannot open the Incus socket and logs `cannot connect to Incus daemon` every pass, while `packmule doctor` in a new login works. On Linux with `host.backend: incus`, `packmule doctor` now fails with an `agent service:` line when the manager lacks the socket's group and `/etc/group` lists the user in it, and `packmule service install` prints a warning. Both say to run `sudo systemctl restart user@UID.service`. The `cannot connect to Incus daemon` error now also says why when `/etc/group` lists the user in the socket's group. Under the user manager it gives the same advice, and in a login session it says to log out and back in.

## v0.9.2

- **Host preference in coordinator routing (`host.preference`).** Hosts can set an integer `host.preference` (default `0`). The coordinator ranks hosts by preference before warm slots, so a slower machine with a negative preference takes jobs only when faster hosts are full. Agents send `preference` only to a coordinator that advertises `host_preference` in its heartbeat features. Older agents count as `0`. Upgrade the coordinator first.
- **Faster host load checks, `packmule status`, `packmule up`, and `packmule run`.** On macOS, CPU sampling uses `iostat` (falling back to `top`) in a background sampler inside the agent. Agent passes no longer block on the 1 s CPU window while keeping live `vm_stat`, `ioreg`, and `pmset` checks. `packmule status` reads a fresh snapshot while the agent runs and queries VMs and disks in parallel otherwise. A no-op `packmule up` reuses its settled pass instead of running a second status probe. `packmule run` reuses a persistent SSH ControlMaster socket in a private directory and skips `git push` when the build box mirror already holds the commit. In the build box, it picks the highest installed `.nvmrc` Node version directly without sourcing `nvm.sh`.
- **Direct Incus Unix-socket client and boot reliability fixes.** The Incus backend now talks directly to the `incusd` Unix socket with Go's standard HTTP client and calls the `incus` CLI for guest exec. This drops 41 transitive Go dependencies and shrinks release binaries. `CreateBase` serializes concurrent remote image pulls so two pools building at once do not collide in `incusd`. `waitReady` polls sequentially after `incus-agent` responds, restarts a VM up to twice if Ubuntu's first-boot reset leaves it stopped, and checks failed boot units with journal output. Guest `Shell` calls now have bounded deadlines, and stdin exec probes `true` first so a booting or wedged `incus-agent` cannot hang `packmule up` or the agent. Base image provisioning changes update the VM spec hash, so running hosts rebuild each pool's base image and replace VMs once after upgrading.
- **Faster guest status, runner slot preparation, and coordinator long-poll.** `packmule-guest status` reads state with bash builtins and one `ps` call instead of per-slot process scans. Runner slots copy from a pre-unpacked runner directory under a lock (with reflinks when supported) instead of extracting `runner.tar.gz` before every job, and `slot-warm` runs inside a transient systemd scope with fallback. The coordinator advertises `long_poll` and supports `?wait=` on heartbeats and reservation lookups, with `WriteTimeout` raised to 45 s and 2 s memory-gate checks kept during the wait.

## v0.9.1

- **A stopped warm-up ends in the VM too.** On Lima, the end of `limactl shell` does not end the command in the VM. So a warm-up that the host stopped, as when the owner came back, still ran to its end in the VM. The host now runs `slot-warm-stop`, which ends the processes of the slot user but never a runner, and holds the slot until it has run.

## v0.9.0

- **Warm runner caches (`runner.warm`).** On a coordinated pool, a bash script with repository files from the default branch fills the kept caches (pnpm store, tool cache, Docker images) of each idle slot. One slot warms at a time per host. A cold slot first copies the store and tool cache of a warm slot in the same VM. A change of the files or the script warms the idle slots again. A failed warm-up leaves the slot to jobs and tries again after 30 minutes, twice as long after each failure in a row, up to 6 hours. `packmule status` counts warm and cold slots.
- **The coordinator prefers warm caches.** Agents report the idle slots whose caches are warm for the current warm files (`warm_cache_slots`), and reservations go to those hosts first. On the host, a reservation takes a warm slot first. `/v1/status` shows them as `cache_warm_slots`. Heartbeat responses list the optional fields that the coordinator reads (`features`), and an agent sends `warm_cache_slots` only to a coordinator that lists it. Older agents count all idle slots as warm. Upgrade the coordinator first.
- **Persistent cache disks for build boxes (`buildbox.cache_disk`).** The builder's mirrors, worktrees and pnpm store live on one persistent volume per VM number, so a new VM or base image keeps them. Build boxes without it keep their spec.
- **`min_vms_when_idle`.** A pool can use another minimum while nobody uses the host. With `0` on a build box pool, an unused build box stops after `idle_timeout` while the owner is away, so a runner pool gets its memory. It starts again when the owner comes back.
- **Idle build boxes above `vms.min` stop after `idle_timeout`.** Before, a build box that started because the others were full kept running until the agent restarted. While every box with a job is full, one idle box stays as a spare. A box takes no new job for one pass interval before it stops, so a client that pushes to it meanwhile uses another box.
- **Update benchmarks with a uniform `v0.8.1` matrix.** Replace the mixed-size `v0.8.0` tables in [Benchmarks](benchmarks.md) with a 2 vCPU / 4 GiB matrix across ThinkPad T480, Mac Mini, and MacBook Pro M4 Max on a TypeScript monorepo.

## v0.8.1

- **Keep Docker images and BuildKit cache on `cache_disk`.** Docker 29 stores images through containerd by default, in `/var/lib/containerd` on the VM disk, so `runner.cache_disk` kept only Docker's metadata and every new VM built its images from scratch. packmule now sets `"features": {"containerd-snapshotter": false}` next to `data-root` in `/etc/docker/daemon.json`, so images and BuildKit layers stay on the cache disk across VM replacements and base-image updates. Pools with `docker: true` and `cache_disk` rebuild their base image once on upgrade; their Docker cache starts empty one more time, and the pnpm store, tool cache and `_work` stay warm.
- **Document `v0.8.0` benchmarks.** Add [Benchmarks](benchmarks.md) with Incus and Lima measurements across Linux and macOS hosts, plus `runner.cache_disk` warm-cache results across VM replacement.

## v0.8.0

- **Incus as the primary Linux VM backend (`host.backend: incus`, `incus:` config section).** packmule now drives Incus 6.0+ virtual machines directly through the official Incus Go client over the local `incusd` Unix socket, without shelling out to the `incus` CLI. `packmule init` defaults to `host.backend: incus` on Linux (with `--backend lima` to opt into Lima). macOS stays on Lima, and existing Linux configs that omit `host.backend` keep using Lima so running fleets upgrade in place. Incus VMs use copy-on-write clones on Btrfs/ZFS/LVM thin, `virtio-vsock` exec for guest management and `packmule shell`, and `virtio-balloon` free-page reporting for memory reclaim. Runner pools use Incus custom block volumes for `runner.cache_disk` with automatic ext4 expansion on resize, and disk bandwidth/IOPS limits map to native `limits.read` and `limits.write`. Build boxes use direct bridge SSH for `127.0.0.1` and kernel NAT proxy devices for LAN or Tailscale IPv4 addresses. `packmule doctor`, `packmule status`, and `packmule service install` all check and support Incus, including storage pool, UFW/Docker/`firewalld` bridge checks, and excluding packmule's own Incus VMs from external VM reports.

## v0.7.2

- **Tune `cache_disk` mounts and trim freed blocks when idle.** `packmule-guest` now remounts attached runner cache disks with `noatime,commit=30` and slot bind mounts with `noatime` in place without rebuilding base images. On coordinated pools, it also runs a 30-second bounded `fstrim` at most once an hour after cleaning a slot while no other slot runs a job.
- **Emit `run_attempt` from `route/action.yml` to prevent stuck re-runs.** The routing action now outputs `run_attempt` (`GITHUB_RUN_ATTEMPT`). Workflows using `packmule-preferred` can compare `github.run_attempt == needs.route.outputs.run_attempt` in `runs-on` so **Re-run failed jobs** falls back right away instead of waiting on a closed `packmule-res-*` label.

## v0.7.1

- **Clean up leftover base image VMs and protect provisioning VMs.** An unfinished base VM left behind by an agent restart, `SIGKILL`, or reboot is never marked `ready` in `packmule status`. On shutdown, the agent deletes aborted base and pool VMs with a fresh timeout context and skips failure backoff. On each pass, before checking `host.max_vm_memory`, the agent stops valid running base VMs and deletes incomplete or broken ones so the pool rebuilds and starts right away. `packmule status` and `packmule doctor` both report leftover base VMs, and `status` also lists stray base VMs from removed pools. Provisioning VMs are skipped by `stop_vms_when_busy`, automatic idle stops, and closed-port restarts until `lima.start_timeout` passes, after which a stuck unready VM is stopped or deleted.
- **Minimal `PATH` and clean macOS reload in `packmule service install`.** Both macOS launchd and Linux systemd service installs now build a minimal `PATH` from required tool directories plus system directories instead of copying your shell's `PATH`. On macOS, this includes Homebrew paths even over non-login SSH. Re-running `service install` keeps an existing unit's `PATH` and warns if it looks wrong. Pass `--path auto` once on existing hosts to replace an old session `PATH`, or pass `--path DIR:...` to override it. `packmule doctor` warns when an installed unit's `PATH` has missing, duplicate, unneeded, or absent required tool directories. On macOS, `service install` waits for `launchctl bootout` to unload before running `launchctl bootstrap`.

## v0.7.0

- **Per-job cgroup scopes, peak memory reporting, and memory limits for build boxes (`buildbox.job_memory`, `packmule run --memory`).** Each build-box job now runs in its own transient systemd user scope with memory accounting, separate from dependency setup and earlier jobs. Leftover background processes in the scope stop when the job finishes or disconnects. At the end of `packmule run`, stderr reports elapsed time, cgroup peak memory (including page cache), and any cgroup or VM OOM kill, while stdout stays unchanged. Set `buildbox.job_memory` for a pool cap or pass `--memory SIZE` (capped at `buildbox.job_memory` when set) so an OOM kills only that job. `packmule-guest configure` enables cgroup delegation and lingering in place without rebuilding build-box base images.
- **`packmule run --target` matches the local host's short name.** A machine's own build boxes now match `host.name`, its short name without a leading `packmule-`, `<host>-<vm>`, and the machine's short OS hostname (unless claimed by a remote target). Running `packmule run --target mbp-max` on `packmule-mbp-max` itself now works just like on remote clients.
- **Linux QEMU memory reclaim (`virtio-balloon` + guest page-cache reclaim).** On Linux with QEMU 5.1+, packmule starts each VM with `virtio-balloon-pci` and `free-page-reporting=on` (falling back if QEMU rejects it) so unused guest RAM returns to the host. When both QEMU and the guest `virtio_balloon` driver support free page reporting, idle VMs drop caches without `sync` after 5 minutes (1 minute when host memory is tight). Below the job floor or PSI limit, busy VMs run gentle 512 MiB LRU reclaim via `memory.reclaim`. After upgrading, stop existing Linux VMs and let `packmule agent` or `packmule up` start them; `packmule doctor` checks QEMU support.
- **Configurable per-job memory admission gate (`host.min_available_memory`, `host.max_memory_psi`).** Hosts can set a separate available-memory floor for admitting jobs (`min_available_memory`, at least `reserve_memory`) and a Linux memory PSI `some avg10` ceiling (`max_memory_psi`, default `10%`). When the gate closes, coordinated pools report no free capacity (`WarmIdleSlots: 0`, `AcceptingWork: false`), standalone runner pools drain idle listeners, and build boxes pause right away. Coordinated heartbeats check live memory and PSI every 2 seconds. Once closed, the gate reopens only after memory stays 512 MiB above the floor and PSI stays at or below half the limit for 15 seconds.
- **Disk IOPS cap guidance.** Docs and `packmule doctor` now warn that `disk_io.read_iops` and `write_iops` caps heavily slow `pnpm` and Docker workloads, and recommend bandwidth caps instead.
- **Persistent cache disks for runner pools (`runner.cache_disk`).** Runner pools with `recycle: slot` on private repositories can attach one sparse raw Lima disk per VM number (requires `runner.keep_cache` or `docker`, at least `1GiB`). The disk holds Docker's data root and bind-mounts each slot's home. Images, build cache, `_work`, tool cache, and `pnpm-store` stay warm across base-image updates and `scale_down: delete`. Boot cleanup keeps `buildx_buildkit_*` builders and named volumes, and Docker prunes old cache and images when disk usage passes 80–85%. packmule stops a running responsive VM cleanly before deleting it, unlocks stale disk locks, and grows disks on the next start when `cache_disk` increases. `packmule status` flags orphaned disks, `packmule destroy` removes pool disks, and pools without `cache_disk` do not rebuild their base image on upgrade.

## v0.6.2

- **Jobs with `services:` containers run on runner pools with `docker`.** The runner reads `/proc/1/cgroup` before it starts service containers, but runner VMs mounted `/proc` with `hidepid`, so such jobs failed at once with `Could not find a part of the path '/proc/1/cgroup'`. Pools with `docker` no longer hide processes: Docker access is root in the VM, so it hid nothing from a job that wanted to look. Pools without `docker` still hide them. After the upgrade, each Docker pool builds a new base image and replaces its idle VMs.

## v0.6.1

- **Old VMs keep taking jobs while a new base image builds.** When the base changes, for example after an upgrade, the agent builds the new base in the background while the host takes new work. It replaces idle VMs only once the new base is ready. Before, it deleted idle VMs at once, so a pool had no VM for the build, the clone and the start (about 15 minutes on a slow host). With no memory for the build next to the running old VMs, it still replaces them first. If the new base fails to build, the old VMs keep working. `packmule up` still builds the base and replaces the VMs before it returns; if the build fails, it logs the error and keeps the old VMs.
- **Coordinated slots are cleaned when their job ends.** The agent wipes a slot and unpacks the next runner in the background after a job, instead of when the next reservation arrives, and gives reservations to clean slots first. A reservation never waits inside the agent's pass for a slot that is being cleaned, so the agent's heartbeats go on. Before, a wipe during `slot-start` could stop them long enough for the coordinator to mark the host stale and fail the next reservation. A new job no longer waits for the wipe of the last job's files, which took minutes with `runner.keep_cache` on a slow disk. `packmule logs` still shows the last job's runner log after the clean, and the agent log says how long each clean took.

## v0.6.0

- **VMs set the kernel settings CI jobs expect.** Every base image sets `vm.overcommit_memory = 1` and the inotify limits of GitHub-hosted runners (`fs.inotify.max_user_watches = 655360`, `fs.inotify.max_user_instances = 1280`). The VMs have far less memory than GitHub-hosted runners and no swap, so without overcommit the kernel refused large reservations: knip and oxlint failed with `RangeError: Array buffer allocation failed` in oxc-parser. With overcommit, a job that uses more memory than the VM has is stopped by the guest's OOM killer instead of getting an allocation error. Remove these lines from your `provision` if you added them. After the upgrade, each pool builds a new base image and replaces its idle VMs.
- **No pnpm side-effects cache in a reused store.** Build box jobs, which share the builder's pnpm store, and runner slots with `runner.keep_cache` turn off pnpm's side-effects cache (`npm_config_side_effects_cache` and `pnpm_config_side_effects_cache`). A native module that one job rebuilt for another target, such as Electron, no longer reaches other worktrees or the next job. Native modules are built again on each fresh install instead of coming from the store.
- **`runner.keep_cache` works with pnpm 11 and later.** pnpm 11 reads only the `pnpm_config_` environment names, so it ignored `npm_config_store_dir` and used its default store, which packmule wipes with the slot user. Runner slots now set `pnpm_config_store_dir` too.

## v0.5.1

- **Coordinated pools say why memory holds slots back.** When VMs do not fit in memory, the pool's `reason` in the coordinator's `/v1/status` names the limit with the numbers, such as `not enough memory for another 10GiB VM: host.reserve_memory 6GiB, 12GiB available`, while the pool still takes work. The coordinator's 409 `full` reply to a reservation now adds these reasons for the pools that serve the repository and labels and take work but have no room, as in `no available runner capacity for requested repository and labels: host1/ci: not enough memory for ...`. The status code and the `full` code do not change.
- **`packmule status` shows a base image that is being built.** The BASE IMAGE column said `ready` as soon as the base VM existed, also during its first build, while its memory held back the pool's VMs. It now says `building` until the build ends, and a coordinated pool's memory reason adds `the base image of pool ci is being built`, or `the base image VM of pool ci runs` for a base VM still running after an agent restart.
- **A VM start or clone no longer fails when packmule looks at its lock.** `packmule status` and packmule's VM list probe a VM's start or clone lock for a moment. A start or clone that came at the same moment failed with `already starting` or `already cloning`; it now tries again for up to 80ms.
- **`disk_io.priority` is not a limit against other services.** The v0.5.0 notes overstated it. With BFQ, where systemd has turned the io controller on, the disk is shared between sibling cgroups by weight first. The priority only orders the processes inside one io cgroup: by default all units of the agent's user, but not system services. With mq-deadline only `idle` has an effect. The `disk_io` caps are what protect other services. [When the host is busy](busy-host.md), "A slow disk", now explains which weight counts and how to lower it.
- **`packmule doctor` over SSH on a Mac says why it fails.** When the Lima or GitHub check fails in an SSH session on macOS, doctor adds a hint. The SSH shell's PATH and locked login keychain differ from the agent's, which uses the PATH from its launchd job and runs `gh auth token` in the login session. Run doctor in a login session, or run `security unlock-keychain` and set PATH as in the agent's plist first. The checks still fail.

## v0.5.0

- **Disk caps and disk priority (`disk_io`).** `host.disk_io` caps the read and write bandwidth and IOPS of each VM's disks. On Linux it also sets the VMs' disk priority to `low` or `idle`, so a slow disk stays usable for the owner. Pools can override each value. The agent applies them to running VMs on every pass, without a restart and without root. Caps need QEMU VMs (on macOS, `lima.vm_type: qemu`).
- **Disk checks in `packmule doctor`.** With `disk_io` set, doctor checks on Linux that the disk scheduler honors the priority. It also warns about swap on the VM disk, large dirty page limits and other QEMU VMs without caps, each with the commands that fix it.
- **A new VM counts against `reserve_memory`.** A VM starts only if `host.reserve_memory` stays available after its configured memory. Before, packmule checked only the memory available at that moment, so with 5GiB available and a 2GiB reserve it still started a 4GiB VM. It also counts the memory that running QEMU VMs do not use yet. After the upgrade, a pool needs its VM's memory plus the reserve available to start a VM. On a host with little memory, lower the pool's `memory` or the reserve if VMs now wait. `packmule doctor` warns when the minimum VMs do not fit.
- **`host.max_vm_memory`.** The most memory all packmule VMs of a host may have together. Pools wait when their next VM does not fit, and coordinated pools report those slots as unavailable.
- **Memory in `packmule status` and `packmule doctor`.** Status shows available and total memory, the reserve, the memory of the running VMs and `max_vm_memory`, and the memory pressure. On Linux it also shows the VMs that packmule does not run, such as Incus VMs. Doctor warns when the VMs and the reserve can need more than the host's memory.
- **Disk in `packmule status`.** A `DISK` column shows the caps and priority each running VM has now, and on Linux a line shows the disk pressure when programs wait for the disk.
- **Build boxes with a closed port restart.** The agent connects to the forwarded SSH port of each running build box on every pass. When the port refuses connections for 3 minutes and no job runs in the VM, it restarts the VM, so Lima opens the forward again. Before, an interrupted `limactl start` could leave a build box that Lima showed as Running but that refused every client. `packmule status` shows such a VM as "running, port closed", and `--json` sets `PortClosed`. Only a refused connection counts, not a timeout. A box whose status cannot be read is left alone and shows "running, not answering". An idle box the pool does not need stops instead, or is deleted under `scale_down: delete`. While the host takes no new work, `stop_vms_when_busy` stops an idle closed box too.
- **A guest that stops booting is Broken at once.** While a VM starts, the agent reads the new output of its serial logs. At `(initramfs)`, `RUN fsck MANUALLY`, a kernel panic or emergency mode, it ends the start, saves the Lima logs in `broken/` and stops the VM, as for a Broken VM. It replaces the VM if it stops booting again before it has worked. Before, such a start waited for `lima.start_timeout` (30 minutes).
- **`packmule run` names the cause.** When no build box takes the job, a `build boxes:` line before `no build box is free. Trying again in 10s.` names the cause for each one: `cannot connect (connection refused)`, `all 2 slots busy`, or `host takes no new work: memory pressure`. The host tells its paused build boxes the cause, and build boxes from an older packmule report `host takes no new work` without it. With `fallback: local` the `build boxes:` line comes before `no build box took the job. Running here.`. The retry line, exit codes and retries do not change.

## v0.4.2

- **Agent restarts on Linux leave the VMs running.** The systemd unit that `packmule service install` writes now sets `KillMode=process`. Before, stopping or restarting the agent also killed the QEMU processes of its VMs, which could corrupt a guest's disk. After you upgrade, run `packmule service install` once, then restart the agent.

## v0.4.1

- **Coordinated `recycle: vm` keeps `vms.min`.** When several used VMs wait for a recycle, the agent deletes only as many as the pool has above `vms.min` and recycles the rest. Before, it could delete them all, and the pool had no VM until it built a new one.
- **Broken VM and base image backoff.** While the base image of a coordinated pool is in backoff, a Broken VM's slots count as unavailable only once, so the coordinator still sends jobs to the healthy VMs. A Broken VM whose stop or delete still runs is no longer reported as free capacity.
- **A VM being stopped or deleted no longer counts.** While its stop or delete runs, the planner leaves it out, also when it ends just after the agent listed the VMs. So the next pass does not stop or delete a second VM below `vms.min`.
- **A booting VM counts.** Lima shows a VM that still boots as Broken. While its start runs, it now counts as a VM that will take jobs. So a coordinated pool does not start a second VM for the same job, and the coordinator still sees its slots.
- **A running job is never refilled.** A runner slot whose job still runs, even if its listener process is gone, is neither refilled nor recycled.
- **Unreachable VMs and reservations.** A slot of an unreachable VM that is bound to a reservation is no longer counted twice, once as unavailable and once as held by the coordinator.

## v0.4.0

- **`runner.keep_cache`.** Keep the job work folder (`_work`), the tool cache and the pnpm store of each runner slot between jobs, so CI does not download them again. Everything else in the slot user's home is still deleted. Use it only for trusted repositories. With it, runner slots also set `npm_config_store_dir` to the slot's pnpm store. packmule deletes a link in place of a kept folder and gives files that a job made as root back to the slot user.
- **`slots_when_active` for runner pools.** A runner pool, coordinated or not, can keep taking jobs on fewer slots per VM while the owner uses the host, instead of stopping completely. New jobs go only to the first `slots_when_active` slots of each VM, idle runners above them are removed, and jobs already running finish.
- **`stop_vms_when_busy` grace.** When only the owner uses the host, idle VMs stop after 5 minutes of use, not at once. One key press is not 5 minutes of use. Low memory or high CPU still stop them at once.
- **AirDrop delay.** With `awdl_off_while_busy`, `awdl0` goes on again only after no job has run for 2 minutes, so it does not flap between short jobs. Turning the option off turns `awdl0` on again.
- **macOS display-awake activity.** When `host.idle_seconds` is set on macOS, an app that keeps the display awake (such as a video or a call) counts as owner activity. The host takes no new work while it is active, and the idle time starts again when it stops.
- **Linux memory pressure.** On Linux, the memory PSI (`/proc/pressure/memory`) counts like the macOS pressure level: `some avg10` above 10% is a warning and above 30% is critical, and the host takes no new work.
- **Broken VMs.** When Lima reports a VM as Broken, the agent checks again after a minute, then stops the VM so its next start uses its own disk. It deletes the VM only when it is Broken again before it has worked. Before the delete, it saves the VM's Lima logs in the `broken/` folder of the fleet's state directory (`packmule doctor` prints it), keeping the last 5. `packmule up` and `packmule scale` act on a Broken VM at once.
- **Back-to-back `packmule run` jobs.** A job no longer holds its slot and worktree for 10 seconds after it ends, so the next job starts at once.
- **Faster `packmule run`.** One SSH connection for the whole run, fewer Git calls, and the mirror's `git gc` after the job.
- **Lower agent overhead.** The agent checks running VMs in parallel and keeps pinned host keys between passes. On Linux it measures CPU over the time since the last pass instead of waiting 1 second each pass.
- **Fixes in `packmule run`.** A failed checkout in the build box now stops with exit 78 instead of running the command on the files of the last job. A cancelled job stops all its processes before its slot is free again. A job that waits for a slot stops with exit 77 when the host pauses the build box.
- **Docs for each version.** docs.packmule.run has a version selector, frozen docs for v0.1, v0.2 and v0.3, and this changelog.

## v0.3.1

- **`packmule run --target` accepts host names.** Pass a host name from `remote.targets[].host` (or this host's `host.name`) to run on any free build box of that machine. `packmule targets` now prints a `host:` field for each entry.
- **Booting VMs in `packmule status`.** Show a VM that is still booting as `starting` instead of `broken`.
- **Active-slot pool capacity.** Count the slots a build box actually takes while the owner is active (`slots_when_active`) in the pool's capacity in `packmule status`.

## v0.3.0

- **`pools[].slots_when_active`.** Let a build box pool keep taking jobs on fewer slots per VM while the owner uses the host (`host.idle_seconds`), instead of pausing completely.
- **`host.awdl_off_while_busy`.** On macOS, turn AirDrop (`awdl0`) off while any job runs on the host and on again afterwards, using a passwordless sudoers rule for `/sbin/ifconfig awdl0 down` and `up`.

## v0.2.5

- **Pre-commit hooks with submodules.** Keep repository environment variables that Git sets for hooks (such as a relative `GIT_INDEX_FILE`) out of the Git commands packmule runs in submodules. Snapshot the index file named by a pre-commit hook.

## v0.2.4

- **Lima readiness timeout.** Stop a Lima readiness check that hangs after the VM is set up, so `limactl start` retries instead of waiting 30 minutes.

## v0.2.3

- **Build box restart host key.** Make Lima pin the build box SSH host key once the VM holds it, so a build box that restarts is not refused by Lima's host key check.

## v0.2.2

- **Lima 2.3+ host key compatibility.** Add the build box SSH host key to Lima's `known_hosts`, so Lima 2.3 and later can still reach a build box after packmule installs its pinned host key.

## v0.2.1

- **Build box Git identity.** Set a default Git identity (`packmule` / `packmule@localhost`) in build box worktrees unless the build box already has one.
- **Corepack prompts.** Set `COREPACK_ENABLE_DOWNLOAD_PROMPT=0` so Corepack does not stall waiting for confirmation.
- **`.nvmrc` support.** When the build box has `nvm` and the checkout has `.nvmrc`, install that Node version during setup and use it for the job.

## v0.2.0

- **Dependency setup before each run.** Install dependencies automatically from the checkout's lock file (`pnpm-lock.yaml`, `package-lock.json`, `yarn.lock`, `bun.lock`, `bun.lockb`) or from `setup` in `.packmule.yaml`. Skip it for one run with `packmule run --no-setup`. Failed setup exits with code 79.
- **`packmule run --staged`.** Send only the staged changes (the Git index) and each submodule's staged commit, for use in pre-commit hooks.
- **Keep untracked secret files local.** Never send untracked secret files (`.env`, `.env.*` except `.env.example`, `*.pem`, `*.key`, `*.p12`, `*.pfx`, `id_rsa`, `id_ed25519`, `.npmrc`, `.netrc`) by default. Add or override globs with `remote.keep_local`.
- **Default branch tracking refs.** Send `origin/main` or `origin/master` when `origin/HEAD` is unset, so tools comparing against the default branch work in the build box.
- **Worktree pruning.** Keep the most recently used build box worktrees (at least 6 and one more than the slot count) and delete older idle ones.
- **Git hooks in jobs.** Stop the worker's `core.hooksPath=/dev/null` override from leaking into the setup step or the user's job.

## v0.1.0

- **Initial release.** Pools of Lima VMs for single-use (JIT) GitHub Actions runners and SSH build boxes (`packmule run`), with host load and macOS idle limits. It also has an optional HTTP coordinator with cloud overflow (`route/action.yml`), macOS/Linux release binaries, and `go install` support.
