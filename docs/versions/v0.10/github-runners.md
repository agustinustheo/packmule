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

Each VM number gets one persistent cache volume. With Incus it is a custom block volume. With Lima it is a sparse raw disk. Plan for up to `vms.max × cache_disk` of host disk.

The volume holds Docker's data root and each slot's home folder. That keeps `pnpm-store` and `_work` on one filesystem, so hardlinks work.

Docker 29 keeps images in containerd's store on the VM disk by default. packmule turns that store off, so images and BuildKit cache stay in the data root.

### How packmule maintains it

- **Mount options:** the cache volume mounts with `noatime,commit=30`, and its slot bind mounts with `noatime`.
- **Trim:** on coordinated pools, packmule runs a bounded `fstrim` at most once an hour. It runs after cleaning a slot, while no other slot runs a job. On Linux/QEMU hosts, that frees deleted blocks on the host SSD.
- **Prune:** on boot, and when the disk passes 80–85% full, packmule prunes old Docker build cache and images. It keeps active buildx builders.

Growing `cache_disk` resizes the volume and its ext4 filesystem on the next VM start. To apply it now, run `packmule down <pool>`, then `packmule scale <pool>=auto`.

`packmule destroy` deletes the cache volumes of a pool. `packmule status` flags orphaned volumes and prints the removal command: `incus storage volume delete` or `limactl disk delete`.

## Warm the caches before the first job

A new VM or a new cache volume starts with empty caches, and its first jobs download and build everything again. Set `runner.warm` on a coordinated pool to fill the caches of each idle slot, so that jobs find them warm:

```yaml
runner:
  coordinated: true
  keep_cache: true
  cache_disk: 40GiB
  warm:
    files: [pnpm-lock.yaml, pnpm-workspace.yaml, package.json, .nvmrc]
    script: |
      v=$(cat .nvmrc)
      d=$RUNNER_TOOL_CACHE/node/$v/x64
      if [ ! -f "$d.complete" ]; then
        mkdir -p "$d"
        curl -fsSL "https://nodejs.org/dist/v$v/node-v$v-linux-x64.tar.xz" | tar -xJ -C "$d" --strip-components=1
        touch "$d.complete"
      fi
      PATH=$d/bin:$PATH npx -y pnpm@10 fetch
      docker pull postgres:17-alpine
```

The agent reads `files` from the default branch through the GitHub API and copies them, with the script, into a new folder in the VM. The script runs there as the slot user, with the environment of a job in that slot: `HOME`, `RUNNER_TOOL_CACHE`, the pnpm store and the `docker` group. No GitHub token goes into the VM. A file that the branch does not have is not in the folder, and the agent logs `runner.warm.files not found` with its path. Fix the path in the config when a file moved.

- **Warm slots first.** Agents tell the coordinator how many idle slots are warm for the current files, and the coordinator sends a job to a host with a warm slot first. On the host, the job takes a warm slot first. A cold slot takes a job only when no warm slot is free, because a job that starts cold ends sooner than a job that waits for a warm-up.
- **One at a time.** Each host warms one idle slot at a time, so a warm-up does not slow down the jobs of the other slots. Only the slot that is warmed takes no job meanwhile. A cold slot first gets the pnpm store and the tool cache of a warm slot of the same VM, so only the first slot downloads them. The warm slot takes no job only while its caches are copied. A VM that runs a warm-up counts as busy, so scale-down does not stop it. When the host stops taking new work, as when you use it, the warm-up stops and runs again later.
- **Changes.** The agent checks `files` every 10 minutes, in the background, and at once after a config change of `runner.warm`. When a file or the script changes, it warms each idle slot again. Until then, the slot still takes jobs.
- **Failures.** A slot whose warm-up fails takes jobs with the caches it has. The agent warms it again after 30 minutes, and waits twice as long after each failure in a row, up to 6 hours. The script stops after 30 minutes. `packmule logs` shows the agent's messages, and `/var/lib/packmule/slot-N.warm.log` in the VM holds the script output. A repository that the token cannot read is an error, not a repository without the files.
- **Status.** `packmule status` counts the slots that are warm for the current files and script, those warmed for older ones, and the cold ones. If the older count does not go down while slots are idle, look for a failed warm-up in `packmule logs`. Only the agent reads the files, so without a running agent the line says that the warm caches may be for older files.
- **Limits.** `runner.warm` needs `keep_cache` and `coordinated: true`, and cannot be used with `recycle: vm`, which gives each job a new VM. `packmule up` does not warm slots; the agent does. Upgrade the coordinator before the agents: an agent sends the count of warm slots only to a coordinator that says it reads it.

The warm-up record of each slot lives on the cache volume, next to the slot homes, so a new VM keeps it with the caches. Without `cache_disk` it lives on the VM disk. Use the same versions as your workflows, because a job that installs another Node or pnpm version does not use the warm ones. `actions/checkout` cleans the checkout, so a warm `node_modules` does not survive into a job: the pnpm store, the tool cache and Docker images do.

## Re-run jobs when a host disappears

When a host sleeps or loses power during a job, GitHub fails the job with "The self-hosted runner lost communication with the server". To re-run such jobs automatically, add `.github/workflows/rerun-lost-jobs.yml` to the default branch of your repository. Put the `name` of your CI workflow in `workflows`:

```yaml
name: Re-run lost jobs
on:
  workflow_run:
    workflows: [CI]
    types: [completed]
permissions:
  actions: write
  checks: read
jobs:
  rerun:
    if: github.event.workflow_run.conclusion == 'failure' && github.event.workflow_run.run_attempt == 1
    runs-on: ubuntu-latest
    env:
      GH_TOKEN: ${{ github.token }}
      GH_REPO: ${{ github.repository }}
      RUN_ID: ${{ github.event.workflow_run.id }}
    steps:
      - run: |
          out=$(gh run view "$RUN_ID")
          if grep 'lost communication with the server' <<<"$out"; then
            gh run rerun "$RUN_ID" --failed
          fi
```

The re-run starts after the whole run ends, and happens once per run. It includes every failed job of that run, also those that failed for another reason. A job that used up the memory or CPU of its VM can show the same error, so it gets one more try too.

On a coordinated pool, the `runs-on` expression needs the [`run_attempt` guard](coordinator.md#re-runs), which sends the re-run to the fallback runner.

## Runner names, holds and updates

- **Names:** runners register as `<host>-<pool>-<vm>-<slot>-<unix-time>`. packmule prunes offline runners that match this host and are older than 10m, so give each host a unique `host.name`.
- **Holds:** a runner that exits within 90s without a job puts its slot on a 5m hold. See `packmule logs VM SLOT`.
- **Updates:** `version: latest` checks for runner updates daily.
- **Broken VMs:** they recover automatically. See [Troubleshooting](troubleshooting.md).
