---
title: Step 3: Add GitHub runners
step: 3
---

# Step 3: Add GitHub runners

Add a runner pool to `~/.config/packmule/packmule.yaml`. `packmule init --repo you/app`
writes one for you. See [the config reference](config.md) for every field.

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

Run `packmule doctor` to check GitHub access, then `packmule up` or let the agent pick it up.

Point a pool at a repository (or an organization and its repositories) and use
its labels in your workflow:

```yaml
jobs:
  test:
    runs-on: [self-hosted, packmule]
```

How the agent scales a runner pool:

1. It counts the jobs that wait for a runner and whose labels all appear in the pool's labels. It looks at queued runs and at running runs, because a run with one finished job is "in progress" while its next job waits.
2. It wants enough VMs for the running jobs plus the waiting ones, between `vms.min` and `vms.max`.
3. It starts stopped VMs first, then clones new ones from the base image.
4. It fills each empty slot with a fresh JIT runner.
5. A VM above the minimum that ran no job for `idle_timeout` is stopped (or deleted). Its waiting runners are removed from GitHub first, so no job lands on a runner that is about to go away. A VM with a running job is never stopped.

Runners are named `<host>-<pool>-<vm>-<slot>-<unix time>`. The agent removes
offline runners with this host's prefix that are older than 10 minutes, so
VMs that died do not leave ghosts behind. Give each host its own `host.name`
when several hosts serve the same repository.

A runner that exits within 90 seconds without taking a job puts its slot on
hold for 5 minutes. `packmule logs VM SLOT` shows why.

The agent keeps the runner binary current once a day when `version: latest`.
GitHub refuses runners that are too old, so leave it on `latest` unless you
have a reason.

Next, [share build boxes between machines](share-build-boxes.md).
