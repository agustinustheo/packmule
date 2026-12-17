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
3. It pushes those commits to a Git mirror inside the build box. Only new objects travel, because the last base commit stays in the mirror. Your upstream branch and `origin/HEAD` go along too (`origin/main` or `origin/master` when `origin/HEAD` is not set), so tools that compare against them work in the box.
4. The build box checks the snapshot out in a worktree for your checkout and slot.
5. It runs the dependency setup (see below) when it is needed.
6. It runs `bash -lc '<your command>'` in the same subdirectory you ran `packmule run` from. Your changes appear as staged changes, so `git diff --cached` shows them.
7. Output streams back to your terminal, and `packmule run` exits with your command's exit code.

Worktrees persist between jobs, so build caches like `node_modules` and
`target/` survive. Files not in the snapshot are cleaned out before each run, so
nothing leaks between jobs except ignored files. Each build box keeps the most
recently used worktrees (at least 6, and one more than its slots) and deletes
older ones.

### Files that stay on your machine

`packmule run` never sends untracked files that often hold secrets: `.env`,
`.env.*` (but not `.env.example`), `*.pem`, `*.key`, `*.p12`, `*.pfx`,
`id_rsa`, `id_ed25519`, `.npmrc` and `.netrc`, in any directory. It prints the
files it left out. Tracked files are always sent, because they are already in
your Git history. Add more globs with `remote.keep_local` in the
[config](config.md); a glob that starts with `!` sends matching files after all.

### Dependency setup

Before your command runs, the build box installs dependencies in the worktree.
It runs the setup again only when the setup command or one of its input files
changed, or when one of its outputs is missing. A failed setup stops the job
with exit code 79, before your command runs.

Without a config, `packmule run` picks the setup from the lock file at the root
of the checkout:

| Lock file | Setup command |
|---|---|
| `pnpm-lock.yaml` | `pnpm install --frozen-lockfile` |
| `package-lock.json` | `npm ci` |
| `yarn.lock` | `yarn install --frozen-lockfile` |
| `bun.lock`, `bun.lockb` | `bun install --frozen-lockfile` |

Its output is `node_modules`. For anything else, add `.packmule.yaml` to the
root of the checkout:

```yaml
setup:
  command: uv sync --frozen        # runs with bash -lc at the checkout root
  inputs: [uv.lock, pyproject.toml] # Git globs, such as "packages/*/package.json"
  outputs: [.venv]                  # must be ignored by Git
```

`setup: {}` turns the setup off for the checkout, and `packmule run --no-setup`
skips it for one run. The setup runs with `PACKMULE_SETUP=1`, and your command
runs with `PACKMULE_JOB=1`.

When the build box has [nvm](https://github.com/nvm-sh/nvm) and the checkout
has a `.nvmrc`, the setup installs that Node version and your command runs with
it. Corepack downloads the `packageManager` version without asking. The
worktree has a Git identity (`packmule`) unless the build box sets one, so
commands that make commits work.

### Staged changes only

`packmule run --staged -- CMD` sends the Git index instead of the working tree:
your staged changes, without unstaged or untracked files, and each submodule at
the commit that the index records. Use it in a pre-commit hook, so the checks
see exactly what you are about to commit:

```sh
#!/bin/sh
exec packmule run --staged -- pnpm lint-staged
```

If you press Ctrl-C, `packmule run` stops the job in the build box too.

`packmule run` tries this host's build boxes first, then `remote.targets` in
order. A full or paused build box replies right away so the next one can take
the job. When no build box is free, `packmule run` prints a `build boxes:` line
that says why for each one, such as `packmule-build-1: all 2 slots busy` or
`host2-packmule-build-1: cannot connect (connection refused)`, then
`no build box is free. Trying again in 10s.`, and retries until
`remote.timeout`.
Set `fallback: local` to run the command locally instead.

Configure the build environment with `packages` and `provision`. `provision`
runs once as root when the base image is built. Install your toolchains there
(Node, Rust, Go, or browsers for UI tests). packmule already sets the kernel
settings CI jobs expect (see [how it works](index.md)), and turns off pnpm's
side-effects cache in jobs, because all slots of a build box share one pnpm
store: a native module that one job builds for Electron must not reach the
others. Native modules are then built again on each fresh install. To keep the
cache for one repository, set both variables to `true` in its `setup.command`
in `.packmule.yaml`: `pnpm_config_side_effects_cache=true
npm_config_side_effects_cache=true pnpm install --frozen-lockfile`.

Next, [add GitHub runners](github-runners.md), or skip to [sharing build boxes](share-build-boxes.md) if you do not need CI.
