---
title: Benchmarks
---

# Benchmarks

These numbers compare packmule `v0.9.1` and `v0.9.2` on four hosts: Incus on a ThinkPad T480 and a Mac Mini, and Lima on `mbp` and `mbp-max`.

Every VM had 2 vCPU and 4 GiB of memory and ran Ubuntu 24.04: amd64 on Linux, arm64 on macOS. Every run used `scripts/bench.sh` on one commit of `bitsentry/monorepo` (`f9ac8d1d4`), with Node `22.23.3` and pnpm `10.32.1`.

## Findings

1. **Packmule CLI and VM lifecycle overhead dropped across every host.** With the agent running on `mbp-max`, `packmule status` fell from `1.71 s` to `9 ms` (about 180× faster). Without an agent, no-op `packmule up` fell from `4.1 s` to `1.3 s` on `mbp-max`, from `3.5 s` to `1.3 s` on `mbp`, from `2.6 s` to `1.2 s` on the T480, and from `2.8 s` to `1.4 s` on the Mac Mini. Clean `packmule down` dropped on `mbp-max` (`8.0 s` to `4.0 s`), `mbp` (`6.1 s` to `3.8 s`), and the T480 (`6.6 s` to `4.1 s`).
2. **Short build-box jobs start much faster.** Warm `packmule run -- true` wall time dropped from `2.7 s` to `0.4 s` on the T480 (about 6× faster), from `5.1 s` to `1.9 s` on the Mac Mini (job time `3.0 s` to `0.2 s`), from `0.6 s` to `0.4 s` on `mbp`, and from `0.7 s` to `0.4 s` on `mbp-max`. Restarting a stopped pool (`scale auto` + `up`) plus running a first job dropped from `81.5 s` to `28.1 s` on the T480, from `50.2 s` to about `42 s` on the Mac Mini, from `17.6 s` to `12.6 s` on `mbp`, and from `20.5 s` to `14.1 s` on `mbp-max`.
3. **In-guest workloads and base builds are ties.** Once a job runs inside the VM, `format:check`, `lint:rules:test`, warm-store `pnpm install`, and no-op `pnpm install` stay within run-to-run noise between `v0.9.1` and `v0.9.2`. Base image build times and cold `pnpm install` times vary with apt and npm mirror speed rather than packmule.
4. **Smaller binaries and far fewer dependencies.** Replacing the Incus Go SDK with a direct Unix-socket client cut `go.mod` dependencies from `48` to `7`. Stripped release binaries shrank from `16.6 MiB` to `11.3 MiB` on `linux/amd64` and from `13.5 MiB` to `10.6 MiB` on `darwin/arm64`. Production Go and guest shell code shrank by about 1,500 lines with no removed features.
5. **Live CI dispatch is already 3 seconds.** Across 870 `bitsentry/monorepo` GitHub Actions jobs on `v0.9.1`, both `mbp-max` and the T480 started jobs in a 3 s median queue time. That is twice as fast as Blacksmith 4 vCPU runners (6 s) and GitHub-hosted runners (7 s).

## Results (`v0.9.1` vs `v0.9.2`, 2 vCPU / 4 GiB)

Each pair ran back to back on the same host with `scripts/bench.sh`. The hosts are described under Test setup, further down. The tables use four measures:

- **Wall time:** total command time from start to exit on the host.
- **pnpm time:** the duration that pnpm printed inside the VM.
- **Job time:** the guest scope time that `packmule run` reported.
- **Peak memory:** the cgroup `memory.peak` of the job. It is transient and includes page cache.

Each warm workload ran twice, back to back. A cell with two values shows `run 1 / run 2`. Overhead probes ran 5 times and show the range and median.

### Packmule overhead

| Command | T480 Incus `v0.9.1` | T480 Incus `v0.9.2` | Mac Mini Incus `v0.9.1` | Mac Mini Incus `v0.9.2` | `mbp` Lima `v0.9.1` | `mbp` Lima `v0.9.2` | `mbp-max` Lima `v0.9.1` | `mbp-max` Lima `v0.9.2` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `packmule status` (agent running) | n/a | n/a | n/a | n/a | n/a | n/a | 1.71 s | **9 ms** |
| `packmule status` (no agent, 5 runs) | 1.3–1.4 s (med 1.3 s) | **1.1 s** | 1.4–1.5 s (med 1.5 s) | **1.1 s** | 1.6–1.8 s (med 1.8 s) | **1.1 s** | 1.9–2.3 s (med 2.1 s) | **1.1 s** |
| No-op `packmule up` (no agent, 5 runs) | 2.4–2.8 s (med 2.6 s) | **1.2 s** | 2.8–2.9 s (med 2.8 s) | **1.4–1.6 s (med 1.4 s)** | 3.2–3.8 s (med 3.5 s) | **1.2–1.4 s (med 1.3 s)** | 4.1–4.2 s (med 4.1 s) | **1.2–1.5 s (med 1.3 s)** |
| `packmule run -- true`, wall (5 runs) | 2.2–2.8 s (med 2.7 s) | **0.4 s** | 4.8–8.2 s (med 5.1 s) | **1.9–4.2 s (med 1.9 s)** | 0.6 s | **0.4–0.6 s (med 0.4 s)** | 0.6–1.2 s (med 0.7 s) | **0.4–0.5 s (med 0.4 s)** |
| `packmule run -- true`, job (5 runs) | 0.7–1.0 s | **0.0 s** | 2.9–6.3 s (med 3.0 s) | **0.2–0.3 s** | 0.1 s | **0.0 s** | 0.1–0.2 s | **0.0 s** |
| `packmule run` after start, wall (job) | 4.1 s (0.7 s) | **3.3 s (0.3 s)** | 5.6 s (3.0 s) | **3.0 s (0.2 s)** | 0.6 s (0.1 s) | **0.6 s (0.0 s)** | 0.7 s (0.2 s) | **0.6 s (0.0 s)** |

Without an agent running, `packmule status` still takes a 1 s host CPU sample (`iostat` on macOS, `/proc/stat` on Linux), so 1.1 s is close to the floor. With an agent running, `status` reads the snapshot the agent writes after each pass.

On the Mac Mini, the full `v0.9.2` bench hit one `18.8 s` outlier on `run` after start. Four follow-up restart cycles on the same VM measured `3.0, 3.0, 3.0, 3.2 s` (median `3.0 s`) with no retries, so the table reports `3.0 s`.

### Start and stop a pool

| Step | T480 Incus `v0.9.1` | T480 Incus `v0.9.2` | Mac Mini Incus `v0.9.1` | Mac Mini Incus `v0.9.2` | `mbp` Lima `v0.9.1` | `mbp` Lima `v0.9.2` | `mbp-max` Lima `v0.9.1` | `mbp-max` Lima `v0.9.2` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Base image build | 4m 25s | 3m 36s | 5m 15s | 9m 47s | 2m 38s | 2m 33s | 3m 19s | 2m 30s |
| Clone base to VM | 0.2 s | 0.1 s | 0.3 s | 0.3 s | 0.0 s | 0.1 s | 0.1 s | 0.1 s |
| First boot to ready | 57.4 s | 37.9 s | 1m 15s | 1m 33s | 9.1 s | **8.0 s** | 15.7 s | **11.0 s** |
| **Total `packmule up`** | 5m 25s | 4m 16s | 6m 33s | 11m 22s | 2m 50s | 2m 42s | 3m 39s | 2m 42s |
| Clean stop with `packmule down` | 6.6 s | **4.1 s** | 8.4 s | 8.9 s | 6.1 s | **3.8 s** | 8.0 s | **4.0 s** |
| Start from stopped (`scale auto` + `up`) | 1m 17s | **24.8 s** | 44.6 s | **38.7 s** | 17.0 s | **12.0 s** | 19.8 s | **13.5 s** |
| `packmule destroy --yes` | 0.9 s | 1.9 s | 1.0 s | 1.0 s | n/a | n/a | 0.4 s | 0.4 s |

Base image builds download Ubuntu packages and tools over the network, so single-run deltas are network noise. A follow-up Mac Mini `v0.9.2` build took `5m 17s` (base) and `1m 15s` (first boot), matching `v0.9.1`. Across three follow-up Mac Mini restart cycles, `down` took `6.1–7.0 s` and start from stopped took `36.5–39.9 s`.

On the Mac Mini, `v0.9.1` failed its first two `up` attempts on Ubuntu's first-boot reset ("VM stopped during boot") and passed on the third try. `v0.9.2` restarts a VM up to twice in `waitReady` when that reset happens.

First boot on the T480 varies with host load and throttling, so this page does not claim a boot speedup on Linux. Incus clones are copy-on-write, and Lima clones through APFS on macOS.

### `pnpm install`

The install ran in three states:

- **Empty store:** the cold run, with nothing in the pnpm store. It ran once.
- **Warm store:** `rm -rf node_modules`, then `pnpm install --frozen-lockfile --prefer-offline`. The job time includes the `rm`.
- **No-op:** `pnpm install --frozen-lockfile --prefer-offline`, with nothing to do.

| Install | T480 Incus `v0.9.1` | T480 Incus `v0.9.2` | Mac Mini Incus `v0.9.1` | Mac Mini Incus `v0.9.2` | `mbp` Lima `v0.9.1` | `mbp` Lima `v0.9.2` | `mbp-max` Lima `v0.9.1` | `mbp-max` Lima `v0.9.2` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| First run (mirror sync), wall | 36.4 s | 35.6 s | 46.5 s | 46.0 s | 7.2 s | 7.1 s | 10.1 s | 10.4 s |
| Empty store, pnpm time | 2m 54s | 3m 04s | 3m 03s | 3m 08s | 19.1 s | 19.3 s | 40.2 s | 23.6 s |
| Empty store, job time | 2m 56s | 3m 05s | 3m 07s | 3m 23s | 19.3 s | 19.5 s | 40.5 s | 23.8 s |
| Warm store, pnpm time | 26.1 s / 47.3 s | 25.2 s / 34.4 s | 41.8 s / 37.9 s | 42.1 s / 40.2 s | 2.9 s / 2.7 s | 2.9 s / 2.8 s | 4.5 s / 4.4 s | 4.8 s / 4.4 s |
| Warm store, job time | 31.1 s / 52.5 s | 27.5 s / 43.8 s | 51.4 s / 50.1 s | 50.5 s / 47.4 s | 3.6 s / 3.3 s | 3.6 s / 3.3 s | 5.4 s / 5.3 s | 5.8 s / 5.1 s |
| No-op, pnpm time | 8.7 s / 8.8 s | 8.4 s / 9.9 s | 15.0 s / 14.5 s | 16.8 s / 15.4 s | 1.1 s / 1.0 s | 1.1 s / 1.1 s | 1.8 s / 1.8 s | 1.8 s / 1.8 s |
| No-op, job time | 9.8 s / 10.1 s | 8.8 s / 10.6 s | 18.3 s / 20.3 s | 17.6 s / 16.1 s | 1.2 s / 1.2 s | 1.2 s / 1.2 s | 2.0 s / 2.0 s | 1.9 s / 1.9 s |

On `mbp-max`, the empty-store install difference (`40.2 s` vs `23.6 s`) is inside pnpm itself and reflects registry download speed, not packmule. Warm-store and no-op installs tie on all four hosts.

### Checks

Both checks ran after the install. The table shows job time.

| Check | T480 Incus `v0.9.1` | T480 Incus `v0.9.2` | Mac Mini Incus `v0.9.1` | Mac Mini Incus `v0.9.2` | `mbp` Lima `v0.9.1` | `mbp` Lima `v0.9.2` | `mbp-max` Lima `v0.9.1` | `mbp-max` Lima `v0.9.2` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `format:check` | 1m 42s / 1m 31s | 1m 43s / 1m 39s | 2m 57s / 2m 25s | 2m 58s / 2m 16s | 12.6 s / 12.3 s | 12.0 s / 12.6 s | 19.5 s / 18.8 s | 18.5 s / 18.3 s |
| `lint:rules:test` | 3m 18s / 3m 08s | 3m 10s / 2m 04s | 6m 31s / 6m 19s | 5m 19s / 5m 05s | 28.8 s / 28.1 s | 29.5 s / 29.0 s | 42.6 s / 42.0 s | 42.7 s / 41.6 s |

### Peak memory

| Workload | T480 Incus `v0.9.1` | T480 Incus `v0.9.2` | Mac Mini Incus `v0.9.1` | Mac Mini Incus `v0.9.2` | `mbp` Lima `v0.9.1` | `mbp` Lima `v0.9.2` | `mbp-max` Lima `v0.9.1` | `mbp-max` Lima `v0.9.2` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Install, empty store | 2.9 GiB | 2.8 GiB | 3.1 GiB | 2.8 GiB | 2.9 GiB | 2.7 GiB | 3.0 GiB | 2.8 GiB |
| Install, warm store | 560 / 534 MiB | 563 / 538 MiB | 559 / 527 MiB | 567 / 528 MiB | 604 / 532 MiB | 606 / 535 MiB | 604 / 546 MiB | 613 / 544 MiB |
| Install, no-op | 243 / 248 MiB | 235 / 240 MiB | 243 / 267 MiB | 239 / 247 MiB | 221 / 219 MiB | 229 / 249 MiB | 238 / 219 MiB | 220 / 238 MiB |
| `format:check` | 267 / 250 MiB | 263 / 286 MiB | 273 / 266 MiB | 261 / 256 MiB | 487 / 448 MiB | 469 / 450 MiB | 466 / 465 MiB | 440 / 451 MiB |
| `lint:rules:test` | 540 / 529 MiB | 552 / 514 MiB | 548 / 533 MiB | 594 / 535 MiB | 571 / 542 MiB | 581 / 547 MiB | 567 / 602 MiB | 555 / 530 MiB |
| `run -- true` | 10 MiB | 2 MiB | 10 MiB | 2 MiB | 10–11 MiB | 2 MiB | 10 MiB | 2 MiB |

Skipping `nvm.sh` on `.nvmrc` fast-path jobs cut peak job memory for `run -- true` from `10–11 MiB` to `2 MiB` on every host.

### Package size and dependencies

Release archives are built with `CGO_ENABLED=0 -trimpath -ldflags "-s -w"`.

| Metric | `v0.9.1` | `v0.9.2` |
| --- | --- | --- |
| `go.mod` dependencies | 48 | **7** |
| `linux/amd64` binary | 16.6 MiB | **11.3 MiB** |
| `darwin/arm64` binary | 13.5 MiB | **10.6 MiB** |
| Production Go and guest shell lines | 19,887 | **18,385** |

## Live CI jobs (`v0.9.1` baseline)

This table summarizes 870 `bitsentry/monorepo` GitHub Actions jobs read from the GitHub API (`created` to `started` for queue time, `started` to `completed` for run time).

| Runner | Jobs | Queue median / p90 | Run median / p90 |
| --- | --- | --- | --- |
| packmule `mbp-max` | 55 | 3 s / 3 s | 108 s / 297 s |
| packmule T480 | 18 | 3 s / 3 s | 370 s / 1411 s |
| Blacksmith 4 vCPU | 70 | 6 s / 8 s | 182 s / 307 s |
| GitHub-hosted | 140 | 7 s / 9 s | 28 s / 37 s |

GitHub-hosted jobs in this sample are small workflow jobs; the other three rows run the full monorepo check and test matrix.

## Test setup

Every cell in the `v0.9.1` vs `v0.9.2` tables shares this setup:

- **packmule:** `v0.9.1` (`3994104`) vs `v0.9.2` (`a70ef6c` on T480 and `mbp-max`, `229bf7c` on Mac Mini, `4a66a0f` on `mbp`; the release adds only the SSH keepalive change over `a70ef6c`/`229bf7c`)
- **Script:** `scripts/bench.sh`, which uses an isolated config, state directory, pool name `bench`, and SSH port `2399`
- **Pool:** a temporary build-box pool with `slots: 1`
- **VM:** 2 vCPU, 4 GiB RAM, 30 GiB disk, Ubuntu 24.04
- **Tools in the VM:** Node `22.23.3` and pnpm `10.32.1`
- **Code:** the exact tree of `bitsentry/monorepo` commit `f9ac8d1d4`

A git mirror warmup (`first_run`) ran before the installs and left the pnpm store empty. All commands then ran with `packmule run --no-setup`.

| Spec | ThinkPad T480 | Mac Mini | MacBook Pro M4 Pro | MacBook Pro M4 Max |
| --- | --- | --- | --- | --- |
| Host name | `linux-t480` | `linux-macmini` | `mbp` | `mbp-max` |
| OS | Linux Mint 22, on an Ubuntu 24.04 base | Linux Mint 22.3, on an Ubuntu 24.04 base | macOS 15.8.1 | macOS |
| Kernel | `7.0.0-44-generic` | `7.0.0-44-generic` | Darwin `24.6.0` | Darwin `24.6.0` |
| CPU | Intel Core i5-8350U, 4 cores, 8 threads (1.7 GHz throttled) | Intel Core 2 Duo P8600, 2 cores, 2 threads, 2.40 GHz | Apple M4 Pro, 12 cores (`Mac16,8`) | Apple Silicon |
| RAM | 15.5 GiB | 7.5 GiB | 24 GiB | 36 GiB |
| Backend | Zabbly `incus 6.0.7`, 180 GiB Btrfs loop pool | Zabbly `incus 6.0.7`, 100 GiB Btrfs loop pool | Lima `2.3.1` with `vz` | Lima `2.3.0` with `vz` |
| Other load | live `ci` (7 GiB) and `build` (3 GiB) VMs, zero live CI jobs, load 6–11 | idle host | idle live `build` VM (`v0.9.1`); live `ci` VM started warming mid-run (`v0.9.2`) | idle live `ci` and `build` VMs |
| Memory available before a run | `7.6 GiB` (`v0.9.1`), `7.4 GiB` (`v0.9.2`) | `5.7–5.9 GiB` | `82%` free | `80%` free (`v0.9.1`), `57%` free (`v0.9.2`) |
| Notes | throttled to 1.7 GHz (battery discharging on AC) | SATA SSD; `v0.9.1` passed on 3rd try | idle rule started `ci` warm-up during `v0.9.2` run | `status` with agent measured on an isolated temporary agent |

Both Linux hosts used Incus Btrfs loop pools on SATA SSDs. The T480 ran throttled to 1.7 GHz (battery discharging on AC) during the pair, so its in-guest times are slower than on an idle unthrottled host. On `mbp`, the agent's 600 s idle rule stopped the live `build` VM and started the live `ci` VM warm-up mid-way through the `v0.9.2` run. Each host ran both versions back to back under the same script. A production Linux host should prefer a real partition, LVM thin, or ZFS. See [Install packmule](install.md).

## `runner.cache_disk` across VM replacement (`v0.8.0`)

This section is an older test. It ran during `v0.8.0` testing, on a 4 vCPU / 4 GiB runner VM, on commit `578ba031d`. Do not compare its times with the `v0.9.1` and `v0.9.2` tables above.

Those tables keep one VM alive between the cold and warm runs. This test asks a different question: does a runner cache survive a base-image update and a full VM replacement?

It ran two `bitsentry/monorepo` CI installs on the T480, with this runner pool:

- **Backend:** Zabbly `incus 6.0.7`
- **VM:** 4 vCPU, 4 GiB
- **Cache:** a 20 GiB `runner.cache_disk` custom block volume, ext4 mounted `rw,noatime,commit=30`

The test had three steps:

1. **Cold job on VM 1.** The job ran on a cold slot. `pnpm install --frozen-lockfile` resolved 1,498 packages with `reused 0, downloaded 1460`. pnpm reported `1m 30.9s`, and the wall time was `108.3 s`. The install wrote `1.8 GiB` into the slot's `pnpm-store` on the cache volume.
2. **VM replacement.** A base-image update deleted VM 1, rebuilt the base image, and cloned VM 2 in under 1 second. VM 2 booted in `31 s`. It attached the 20 GiB volume again, with the `1.8 GiB` store intact.
3. **First job on VM 2.** We first removed all root and workspace `node_modules` directories, to match a fresh checkout. `pnpm install --frozen-lockfile` reported `reused 1460, downloaded 0`, a 100% cache hit. It finished in `46.6 s`, or `0.78 min`, with a wall time of `50.5 s`.

The second job differs from the warm-store installs above in these ways:

- VM 2 had 4 vCPU, on commit `578ba031d`.
- It started with a cold Linux page cache.
- The workspace `node_modules` directories were deleted too.
- The install ran without `--prefer-offline`.

The table compares those two single runs with earlier `bitsentry/monorepo` CI runs on the same T480. The earlier runs used other commits and cache states. The last row is an earlier standalone Incus runner that packmule did not manage.

| T480 CI scenario | Setup | `pnpm install` |
| --- | --- | --- |
| Incus `runner.cache_disk`, cold slot on VM 1 | `v0.8.0`, 4 vCPU / 4 GiB, `578ba031d` | 1.52 min (`1m 30.9s`) |
| Incus `runner.cache_disk`, first job on VM 2 after the replacement | `v0.8.0`, 4 vCPU / 4 GiB, `578ba031d` | 0.78 min (`46.6 s`) |
| Lima runners, historical median | other commits and cache states | 2.2 min |
| Lima runners, historical worst | other commits and cache states | 7.0 min |
| Lima runners, historical cold slot | other commits and cache states | 5.9–6.8 min |
| Standalone long-lived Incus runner | not managed by packmule | about 0.2 min, about 12 s |

Both cache-disk runs used `v0.8.0`. In that version, `runner.cache_disk` kept the pnpm store, the tool cache, and `_work`, but not Docker images.

From `v0.8.1`, `runner.cache_disk` also keeps Docker images and BuildKit cache on `docker: true` pools. See the [Changelog](changelog.md). This page did not measure Docker cache survival again.
