---
title: "Step 2: Run your first build box"
step: 2
---

# Step 2: Run your first build box

```sh
packmule init             # writes ~/.config/packmule/packmule.yaml (Incus on Linux, Lima on macOS)
packmule doctor           # check Incus or Lima, virtualization, keys, and ports
packmule up               # build base image (few minutes once) and start VM
packmule status           # confirm VM is running and host accepts work
cd ~/src/app
packmule run -- hostname  # prints packmule-build-1 (or lima-packmule-build-1 on Lima)
packmule service install  # start background agent (systemd or launchd)
```

> **macOS:** `packmule init` sets `host.idle_seconds: 600`. Set it to `0` while testing so `packmule up` starts the VM right away.

## How `packmule run` works

From any subdirectory in a Git checkout, `packmule run -- CMD`:

1. Snapshots your working tree (uncommitted, untracked non-ignored files, and initialized submodules) on `HEAD` without touching your index.
2. Pushes only new objects to the VM's Git mirror, plus your upstream branch and `origin/HEAD` (or `origin/main` / `origin/master`).
3. Checks it out into a per-repo, per-slot worktree with your changes staged (`git diff --cached`).
4. Runs dependency setup if needed, then runs `bash -lc '<CMD>'` inside its own transient systemd cgroup scope in your subdirectory. Output streams back, `Ctrl-C` stops the whole scope, leftover background processes stop when the job ends, and stderr prints elapsed time and peak memory (including page cache).

Set `buildbox.job_memory` on the pool (for example `4GiB`) or pass `--memory SIZE` to `packmule run` so an OOM kills only that job and leaves sibling slots running. When a box sets `buildbox.job_memory`, client `--memory` requests cannot exceed it. Dependency setup runs outside the job's scope, so peak memory reflects only the job itself.

Worktrees persist so ignored caches (`node_modules`, `target/`) stay warm; extra non-ignored files are cleaned before each run. Each VM keeps its most recent worktrees (at least 6, and `slots + 1`). Set `buildbox.cache_disk`, for example to `40GiB`, to keep the mirrors, the worktrees and the pnpm store on a persistent volume, so a new VM or base image does not start cold.

`packmule run` tries local boxes, then `remote.targets` in order. When none are free, it prints a `build boxes:` line naming the reason per box, then retries every 10s until `remote.timeout` (or runs locally with `remote.fallback: local`).

Install extra toolchains in the base image via `packages` and root `provision` ([Config](config.md)). Base VMs already include CI kernel settings ([Overview](index.md)). Because build box slots share one pnpm store, pnpm's side-effects cache is off so native modules (like Electron) cannot leak between jobs. Re-enable it per repo in `.packmule.yaml` `setup.command` with `pnpm_config_side_effects_cache=true npm_config_side_effects_cache=true pnpm install --frozen-lockfile`.

## Dependency setup

Setup runs before your command whenever the setup command or inputs change, or an output is missing. Setup failures exit with `79`.

Auto-detected root lock files (output: `node_modules`):

| Lock file | Command |
| --- | --- |
| `pnpm-lock.yaml` | `pnpm install --frozen-lockfile` |
| `package-lock.json` | `npm ci` |
| `yarn.lock` | `yarn install --frozen-lockfile` |
| `bun.lock`, `bun.lockb` | `bun install --frozen-lockfile` |

Custom setup via `.packmule.yaml` at the repo root (`setup: {}` disables; `--no-setup` skips once):

```yaml
setup:
  command: uv sync --frozen          # bash -lc at repo root
  inputs: [uv.lock, pyproject.toml]  # Git globs
  outputs: [.venv]                   # must be git-ignored
```

Setup gets `PACKMULE_SETUP=1`; your command gets `PACKMULE_JOB=1`. If `nvm` and `.nvmrc` exist, that Node version is installed and used. Corepack skips download prompts, and worktrees set a fallback Git identity (`packmule`).

## Secrets and `--staged`

Untracked secret files stay local and are printed as skipped: `.env`, `.env.*` (except `.env.example`), `*.pem`, `*.key`, `*.p12`, `*.pfx`, `id_rsa`, `id_ed25519`, `.npmrc`, `.netrc`. Tracked files always send. Customize with `remote.keep_local` (`!` forces inclusion).

`--staged` sends only the Git index and staged submodule commits, for pre-commit hooks:

```sh
#!/bin/sh
exec packmule run --staged -- pnpm lint-staged
```
