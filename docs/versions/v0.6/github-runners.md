---
title: Step 3: Add GitHub runners
step: 3
---

# Step 3: Add GitHub runners

This step adds a self-hosted GitHub Actions runner pool on your machine and
connects a workflow to it.

## Actions

1. Add a runner pool to `~/.config/packmule/packmule.yaml`. If you have no
   config file yet, run `packmule init --repo you/app` to generate one. See
   [the config reference](config.md) for every field.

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
         repo: you/app
         labels: [packmule]
   ```

   Point `runner.repo` at a repository, or use `runner.org` with `runner.repos`
   for an organization.

2. Check GitHub access and make sure the agent runs:

   ```sh
   packmule doctor
   ```

   If you installed the agent in Step 2, it picks up the new pool on its next
   pass. Otherwise, start it with `packmule service install`. With
   `vms.min: 0`, `packmule up` alone starts no VMs while no jobs wait, so the
   agent must run to answer new jobs.

3. Use the pool's labels in your GitHub Actions workflow:

   ```yaml
   jobs:
     test:
       runs-on: [self-hosted, packmule]
   ```

4. Push a commit or trigger the workflow to run a job.

## What you should see

- `packmule doctor` confirms GitHub API access for your repository or organization.
- When a matching workflow job queues, the agent starts a VM, registers a single-use JIT runner, and `packmule status` shows the running job.
- After the job finishes, the runner exits and packmule wipes the slot user before registering a fresh runner. With [`runner.keep_cache: true`](config.md), the slot keeps its `_work` folder, tool cache and pnpm store, and turns off pnpm's side-effects cache, so a native module that one job built for another target, such as Electron, does not reach the next job.
- When Lima reports a VM as Broken for a minute, packmule stops it, so its next start uses its own disk. If it is Broken again before it has worked, packmule saves its Lima logs in the `broken/` folder of the fleet's state directory (`packmule doctor` prints it) and deletes it.

## How runner scaling works

1. The agent counts queued jobs whose labels all appear in the pool's labels. It checks both queued runs and in-progress runs, because a run with one finished job is "in progress" while its next job waits.
2. It calculates how many VMs it needs for running and waiting jobs, clamped between `vms.min` and `vms.max`.
3. It starts stopped VMs first, then clones new VMs from the base image.
4. It fills each empty slot with a fresh JIT runner.
5. The agent stops (or deletes, depending on `scale_down`) any VM above `vms.min` that runs no job for `idle_timeout`. It removes waiting runners from GitHub first, so no job lands on a stopping VM. It never stops a VM with a running job.

Runners are named `<host>-<pool>-<vm>-<slot>-<unix time>`. The agent deletes
offline runners with this host's prefix that are older than 10 minutes so dead
VMs do not leave ghosts behind. Give each host its own `host.name` when several
hosts serve the same repository.

If a runner exits within 90 seconds without taking a job, packmule puts that
slot on hold for 5 minutes. Run `packmule logs VM SLOT` to see why.

With `version: latest`, the agent checks for runner binary updates once a day.
GitHub rejects runners that are too old, so keep `version: latest` unless you
need to pin a specific version.

Next, [share build boxes between machines](share-build-boxes.md).
