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

## Run a CI job before you push

`packmule run --workflow` runs the steps of a GitHub Actions job in a build box, on your uncommitted code and with warm dependencies:

```sh
packmule run --workflow ci.yml --job test
packmule run --workflow ci.yml --job test --matrix node=22   # choose one leg of a matrix
```

Give a path, or a file name in `.github/workflows`. The steps start at the root of the checkout, and packmule reads the workflow file as it is on your disk. The first step that fails decides the exit code.

It runs `run` steps with `bash` or `sh`, and follows `env`, `working-directory`, `if`, `continue-on-error`, `defaults`, `GITHUB_ENV`, `GITHUB_PATH` and `${{ }}` expressions. Some things differ from a run on GitHub, and packmule prints them before it starts:

- **Skipped steps:** checkouts, submodule updates, caches, artifact uploads and the setup actions for Node, pnpm, Bun, Go, Java, Python and uv. The build box uses its own tools, so their versions can differ from the ones in the workflow.
- **Empty values:** `github`, `needs`, `vars` and `inputs` values that only GitHub knows. `github.event_name` is `pull_request`.

The `if` and `needs` of the job itself do not count, because you chose the job.

A step that uses `sudo` fails, because build box jobs have no root access. Install what it needs in the base image with `packages` or `provision` ([Config](config.md)).

packmule stops before it runs anything, with exit code `2`, when a job needs something it cannot do. That covers other actions, secrets, `services`, `container`, outputs of other steps, functions such as `contains`, and Windows or macOS runners.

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
