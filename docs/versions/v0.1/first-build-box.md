---
title: Step 2: Run your first build box
step: 2
---

# Step 2: Run your first build box

This step creates a local build box VM, runs a command in it from a Git checkout,
and installs the background agent.

## Actions

1. Write a starter config with one build box pool:

   ```sh
   packmule init
   ```

   This writes `~/.config/packmule/packmule.yaml`. Check the CPU, memory, and
   disk settings before continuing. On macOS, `packmule init` sets
   `host.idle_seconds: 600`, so packmule waits until nobody has used the Mac for
   10 minutes. Set it to `0` while you try this step, so `packmule up` starts
   the VM right away.

2. Check the machine for Lima, virtualization, tools, keys, and ports:

   ```sh
   packmule doctor
   ```

3. Build the base VM image and start the build box:

   ```sh
   packmule up
   packmule status
   ```

   The first `packmule up` downloads an OS image and installs packages, so it
   takes a few minutes. Every later VM clones the base image.

4. Run a command from any Git checkout:

   ```sh
   cd ~/src/app
   packmule run -- hostname
   ```

5. Install the background agent so your pools stay running:

   ```sh
   packmule service install
   ```

   The agent replaces VMs after a config change and pauses new work when the
   host is busy. It runs as a systemd user service on Linux and as a launchd
   agent on macOS.

## What you should see

- `packmule doctor` passes with no errors.
- `packmule status` lists your running build box VM and shows that the host accepts work.
- `packmule run -- hostname` prints the VM's hostname (such as `lima-packmule-build-1`), not your host machine's hostname.

## How `packmule run` works

`packmule run` works from any directory inside a Git checkout:

1. It records your working tree as a commit on top of `HEAD`, including uncommitted and untracked files and skipping ignored files. Your local checkout and index stay untouched.
2. It repeats this for each initialized submodule.
3. It pushes those commits to a Git mirror inside the build box. Only new objects travel, because the last base commit stays in the mirror.
4. The build box checks the snapshot out in a worktree for your checkout and slot, then runs `bash -lc '<your command>'` in the same subdirectory you ran `packmule run` from. Your changes appear as staged changes, so `git diff --cached` shows them.
5. Output streams back to your terminal, and `packmule run` exits with your command's exit code.

Worktrees persist between jobs, so build caches like `node_modules` and
`target/` survive. Files not in the snapshot are cleaned out before each run, so
nothing leaks between jobs except ignored files.

If you press Ctrl-C, `packmule run` stops the job in the build box too.

`packmule run` tries this host's build boxes first, then `remote.targets` in
order. A full or paused build box replies right away so the next one can take
the job. When no build box is free, `packmule run` retries every 10 seconds
until `remote.timeout`. Set `fallback: local` to run the command locally instead.

Configure the build environment with `packages` and `provision`. `provision`
runs once as root when the base image is built. Install your toolchains there
(Node, Rust, Go, or browsers for UI tests).

Next, [add GitHub runners](github-runners.md), or skip to [sharing build boxes](share-build-boxes.md) if you do not need CI.
