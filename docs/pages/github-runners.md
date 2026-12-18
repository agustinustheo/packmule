---
title: "Step 3: Add GitHub runners"
step: 3
---

# Step 3: Add GitHub runners

Add a runner pool to `~/.config/packmule/packmule.yaml` (or run `packmule init --repo you/app`):

```yaml
pools:
  - name: runner
    kind: runner
    vms: {min: 0, max: 3}
    slots: 2
    cpus: 4
    memory: 8GiB
    disk: 60GiB
    runner:
      repo: you/app        # or org: your-org with repos: [app, lib]
      labels: [packmule]
```

Check access and make sure the agent is running (`vms.min: 0` needs the agent to start VMs on demand):

```sh
packmule doctor
packmule service install   # skip if already installed
```

Target the pool in GitHub Actions:

```yaml
jobs:
  test:
    runs-on: [self-hosted, packmule]
```

Push a commit and watch `packmule status`.

## Scaling and lifecycle

1. The agent counts queued jobs (across queued and in-progress runs) whose labels all match the pool.
2. It sizes VMs to `[vms.min, vms.max]`, starting stopped VMs before cloning new ones.
3. Each empty slot registers one single-use JIT runner.
4. Extra VMs idle for `idle_timeout` stop or delete (`scale_down`) after removing idle GitHub registrations. Running jobs are never interrupted.

After each job, packmule wipes the slot user, or deletes the VM with `recycle: vm`.

With `runner.keep_cache: true`, three things stay: `_work`, the tool cache, and the pnpm store. pnpm's side-effects cache stays off, so native modules such as Electron do not leak across jobs.

## Keep caches across VM replacement

Set `runner.cache_disk`, for example to `40GiB`, to keep caches across base-image updates and VM replacements. It requires all of these:

- `runner.keep_cache: true` or `docker: true`
- `recycle: slot`
- private repositories

### What the volume holds

Each VM number gets one persistent cache volume. On Linux it is an Incus custom block volume. With Lima it is a sparse raw disk. Plan for up to `vms.max × cache_disk` of host disk.

The volume holds Docker's data root and each slot's home folder. So `pnpm-store` and `_work` stay on one filesystem, and hardlinks work.

Docker 29 keeps images in containerd's store on the VM disk by default. packmule turns that store off, so images and BuildKit cache stay in the data root.

### How packmule maintains it

- **Mount options:** the cache volume mounts with `noatime,commit=30`, and its slot bind mounts with `noatime`.
- **Trim:** on coordinated pools, packmule runs a bounded `fstrim` at most once an hour. It runs after cleaning a slot, while no other slot runs a job. On Linux/QEMU hosts, that frees deleted blocks on the host SSD.
- **Prune:** on boot, and when the disk passes 80–85% full, packmule prunes old Docker build cache and images. It keeps active buildx builders.

### Resize or remove it

Growing `cache_disk` resizes the volume and its ext4 filesystem on the next VM start. To apply it now, run `packmule down <pool>`, then `packmule scale <pool>=auto`.

`packmule destroy` deletes the cache volumes of a pool. `packmule status` flags orphaned volumes and prints the removal command: `incus storage volume delete` or `limactl disk delete`.

## Runner names, holds and updates

- **Names:** runners register as `<host>-<pool>-<vm>-<slot>-<unix-time>`. packmule prunes offline runners that match this host and are older than 10m, so give each host a unique `host.name`.
- **Holds:** a runner that exits within 90s without a job puts its slot on a 5m hold. Read the reason with `packmule logs VM SLOT`.
- **Updates:** `version: latest` checks for runner updates daily.
- **Broken VMs:** they recover automatically. See [Troubleshooting](troubleshooting.md).
