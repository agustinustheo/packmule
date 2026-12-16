---
title: Step 2: Run your first build box
step: 2
---

# Step 2: Run your first build box

A build box is a VM that runs commands for you. This step makes one on this
machine and runs a command in it.

1. Write a config with one build box pool:

   ```sh
   packmule init
   ```

   The config is `~/.config/packmule/packmule.yaml`. Look at the CPU, memory
   and disk limits before you go on.

2. Check the machine:

   ```sh
   packmule doctor
   ```

3. Build the base image and start the VM:

   ```sh
   packmule up
   packmule status
   ```

   The first `packmule up` downloads an OS image and installs packages, so it
   takes a few minutes. Later VMs are copies of the base image.

4. Run a command from any Git checkout:

   ```sh
   cd ~/src/app
   packmule run -- hostname
   ```

   The output comes from the VM, not from your machine.

5. Keep the pools running with the agent. It replaces VMs after a config
   change and pauses work when the machine is busy. It runs as a systemd user
   service on Linux and as a launchd agent on macOS:

   ```sh
   packmule service install
   ```

## What `packmule run` does

`packmule run` works from any directory in a Git checkout:

1. It records the working tree as a commit on top of `HEAD`, with uncommitted and untracked files and without ignored ones. Your checkout and index do not change.
2. It does the same for each initialized submodule.
3. It pushes those commits to a mirror in the build box. Only new objects travel, because the last base commit stays in the mirror.
4. The build box checks the snapshot out in a worktree for this checkout and slot, then runs `bash -lc '<your command>'` in the same subdirectory you ran `packmule run` from. Your changes show up as staged changes, so `git diff --cached` shows them.
5. Output streams back, and `packmule run` exits with the command's exit code.

Worktrees persist between jobs, so build caches such as `node_modules` and
`target/` survive. Files that are not in the snapshot are cleaned out first, so
nothing leaks from one job into the next except ignored files.

If you stop `packmule run` (Ctrl-C), the build box stops the job too.

`packmule run` tries the build boxes of this host first, then `remote.targets` in
order. A full or paused build box answers at once, so the next one gets the
job. When none is free, it tries again every 10 seconds until `remote.timeout`.
With `fallback: local` it runs the command here instead.

Set up the build environment with `packages` and `provision`. `provision` runs
as root once, when the base image is built, so put tool installs there (Node,
Rust, Go, browsers for UI tests).

Next, [add GitHub runners](github-runners.md), or skip to [sharing build boxes](share-build-boxes.md) if you do not need CI.
