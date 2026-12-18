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

After each job, packmule wipes the slot user or deletes the VM (`recycle: vm`). With `runner.keep_cache: true`, `_work`, tool cache, and the pnpm store stay, while pnpm's side-effects cache stays off so native modules (like Electron) do not leak across jobs.

Set `runner.cache_disk` (for example `40GiB`) to keep caches across base-image updates and VM replacements. It requires `runner.keep_cache: true` or `docker: true`, `recycle: slot`, and private repositories. Each VM number gets one persistent cache volume (an Incus custom block volume on Linux, or a sparse raw Lima disk; up to `vms.max × cache_disk` of host disk). It holds Docker's data root and each slot's home folder, so `pnpm-store` and `_work` stay on one filesystem for hardlinks. Docker 29 keeps images in containerd's store on the VM disk by default. packmule turns that store off, so images and BuildKit cache stay in the data root. packmule mounts the cache volume with `noatime,commit=30` and its slot bind mounts with `noatime`. On coordinated pools, it also runs a bounded `fstrim` at most once an hour after cleaning a slot while no other slot runs a job. On Linux/QEMU hosts, that frees deleted blocks on the host SSD. On boot and when the disk passes 80–85% full, packmule prunes old Docker build cache and images while keeping active buildx builders. Growing `cache_disk` resizes the volume and ext4 filesystem on the next VM start (use `packmule down <pool>` then `packmule scale <pool>=auto` to apply it now). `packmule destroy` deletes pool cache volumes; `packmule status` flags orphaned volumes and prints the removal command (`incus storage volume delete` or `limactl disk delete`).

Runners register as `<host>-<pool>-<vm>-<slot>-<unix-time>`; offline runners matching this host older than 10m are pruned, so give each host a unique `host.name`. A runner exiting within 90s without a job puts its slot on a 5m hold (`packmule logs VM SLOT`). `version: latest` checks daily for runner updates. Broken VMs recover automatically ([Troubleshooting](troubleshooting.md)).
