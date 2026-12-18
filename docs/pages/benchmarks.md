---
title: Benchmarks
---

# Benchmarks

These measurements compare Incus and Lima on Linux and Lima on macOS with packmule `v0.8.1` (`d62e137`). Every run used a 2 vCPU / 4 GiB Ubuntu 24.04 VM (amd64 on Linux, arm64 on macOS). All builds ran real tasks on the same `bitsentry/monorepo` commit (1,498 packages, 13 workspace projects, 958 tests in `lint:rules:test`).

Four findings stand out across the matrix. First, Incus finishes total `packmule up` and `packmule down` faster on both Linux hosts. Copy-on-write clones take under a second versus 14 to 58 seconds for Lima copies. That offsets a slower Incus base build on the Mac Mini and a 5 s slower first boot on the T480. Second, once a VM is running, warm workloads tie within run-to-run noise on the ThinkPad T480. On the Mac Mini, Incus runs warm checks faster (about 9–12% faster on `lint:rules:test`). Third, a warm cache matters more than the backend on every device. Empty-store installs take 2m 35s to 2m 49s on Linux (52.3 s on `mbp-max`) and peak at 2.9–3.0 GiB. Warm-store installs take 11–35 s on the T480, 40 s to 1m 12s on the Mac Mini, and 4.5–4.7 s on `mbp-max`. Fourth, at 2 vCPU / 4 GiB, `mbp-max` (arm64) finishes warm checks about 2× faster than the T480 and 6–9× faster than the Mac Mini (both amd64).

## Benchmark matrix (`v0.8.1`, 2 vCPU / 4 GiB)

Each warm workload ran twice back to back; both runs appear as `run 1 / run 2`. Clean stop (`packmule down`) ran once after the warm phase. For install rows, `pnpm` is the duration pnpm printed and `job` is the guest scope time reported by `packmule run` (including `rm -rf node_modules` in the warm-store test). The `format:check` and `lint:rules:test` rows also show `packmule run` guest scope times. Peak memory rows show transient cgroup `memory.peak`, including page cache. `-` marks metrics that do not apply to that phase (`packmule up` creates the cold VM that warm runs reuse; checks run only after install).

| Metric | T480 Lima cold | T480 Lima warm | T480 Incus cold | T480 Incus warm | Mac Mini Lima cold | Mac Mini Lima warm | Mac Mini Incus cold | Mac Mini Incus warm | mbp-max Lima cold | mbp-max Lima warm |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Base image build | 3m 16s | - | 3m 05s | - | 6m 13s | - | 7m 18s | - | 3m 13s | - |
| Clone base to VM | 58 s | - | <1 s (CoW) | - | 14 s | - | <1 s (CoW) | - | <1 s (APFS) | - |
| First boot to ready | 24 s | - | 29 s | - | 4m 39s | - | 1m 11s | - | 2m 27s | - |
| Total `packmule up` | 4m 42s | - | 3m 37s | - | 11m 10s | - | 8m 32s | - | 5m 47s | - |
| `pnpm install` (cold: empty store; warm: `rm -rf node_modules`, `--prefer-offline`) | 2m 35.1s pnpm (2m 35s job) | 11.1 s / 35.4 s pnpm (13.3 s / 37.7 s job) | 2m 46.4s pnpm (2m 46s job) | 12.8 s / 34.7 s pnpm (17.4 s / 37.6 s job) | 2m 38.1s pnpm (2m 41s job) | 1m 12.2s / 40.6 s pnpm (1m 24s / 50.3 s job) | 2m 49s pnpm (2m 52s job) | 40.1 s / 56.8 s pnpm (50.0 s / 1m 06s job) | 52.3 s pnpm (52.5 s job) | 4.7 s / 4.5 s pnpm (5.9 s / 5.4 s job) |
| `pnpm install` peak memory | 3.0 GiB | 550 / 507 MiB | 2.9 GiB | 560 / 530 MiB | 2.9 GiB | 562 / 524 MiB | 2.9 GiB | 572 / 515 MiB | 3.0 GiB | 602 / 544 MiB |
| No-op `pnpm install` (`--prefer-offline`) | - | 3.7 s / 3.5 s pnpm (4.2 s / 4.0 s job) | - | 3.6 s / 3.8 s pnpm (4.1 s / 4.2 s job) | - | 16.6 s / 15.9 s pnpm (19.9 s / 19.2 s job) | - | 15.4 s / 15.5 s pnpm (18.5 s / 18.7 s job) | - | 1.8 s / 1.7 s pnpm (2.0 s / 2.0 s job) |
| No-op `pnpm install` peak memory | - | 232 / 209 MiB | - | 208 / 225 MiB | - | 268 / 259 MiB | - | 243 / 262 MiB | - | 221 / 232 MiB |
| `format:check` | - | 39.3 s / 38.2 s | - | 37.9 s / 38.2 s | - | 3m 03s / 2m 27s | - | 2m 28s / 2m 20s | - | 19.8 s / 18.3 s |
| `format:check` peak memory | - | 296 / 295 MiB | - | 261 / 257 MiB | - | 271 / 269 MiB | - | 259 / 255 MiB | - | 482 / 460 MiB |
| `lint:rules:test` (958 tests) | - | 1m 22s / 1m 21s | - | 1m 25s / 1m 22s | - | 5m 13s / 5m 02s | - | 4m 36s / 4m 35s | - | 42.7 s / 41.8 s |
| `lint:rules:test` peak memory | - | 552 / 513 MiB | - | 542 / 569 MiB | - | 602 / 527 MiB | - | 561 / 527 MiB | - | 621 / 592 MiB |
| Clean stop (`packmule down`) | - | 7.3 s | - | 4.8 s | - | 13.3 s | - | 8.7 s | - | 7.4 s |

On the T480, the two warm-store install runs had a large spread on both backends (`12.8 s` vs `34.7 s` on Incus; `11.1 s` vs `35.4 s` on Lima), so neither backend wins on that metric. The earlier `v0.8.0` single-run 4 vCPU result (where Incus looked 3× faster) did not reproduce here, and the cause of the spread was not isolated. The Mac Mini also showed wide warm-store variance (`1m 12.2s` vs `40.6 s` on Lima; `40.1 s` vs `56.8 s` on Incus). The T480 Incus cold install hit a `21.6 s` npm registry stall during download (`2m 46.4s` versus `2m 35.1s` on Lima).

## Test conditions

Every cell in the matrix above used packmule `v0.8.1` (`d62e137`) and a temporary 2 vCPU / 4 GiB RAM / 30 GiB disk Ubuntu 24.04 build-box pool (`slots: 1`). Every VM ran Node `v22.24.0`, pnpm `10.32.1`, and the exact tree of `bitsentry/monorepo` commit `df6ec8063`. All commands ran with `packmule run --no-setup` after a pre-test git mirror warmup that left the pnpm store empty. Each backend ran under an isolated `--config` and `state_dir`, one backend after the other on each Linux host. Both Linux hosts used Incus Btrfs loop pools for testing; production hosts should prefer a real partition, LVM thin, or ZFS (see [Install packmule](install.md)).

- **ThinkPad T480 (`linux-t480`, Linux):** Linux Mint 22 (Ubuntu 24.04 base, kernel `7.0.0-44-generic`), Intel Core i5-8350U (4 cores, 8 threads), 15.5 GiB RAM, and a SATA SSD. Backends were Zabbly `incus 6.0.7` (80 GiB Btrfs loop pool) and Lima `2.3.1` (qcow2 on ext4). Both backends ran alongside idle live `ci` and `build` VMs with zero live CI jobs (`9.2 GiB` host `MemAvailable` before Incus, `7.8 GiB` before Lima).
- **Mac Mini (`linux-macmini`, Linux):** Ubuntu 24.04 (kernel `7.0.0-44-generic`), Intel Core 2 Duo P8600 (2 cores, 2 threads, 2.40 GHz), 7.5 GiB RAM, and a SATA SSD. Backends were Zabbly `incus 6.0.7` (100 GiB Btrfs loop pool) and Lima `2.3.1` (qcow2 on ext4). Both backends ran on an idle host (`5.9 GiB` host `MemAvailable` before each run).
- **MacBook Pro M4 Max (`mbp-max`, macOS):** Darwin `24.6.0` on Apple Silicon with 36 GiB RAM, running Lima `2.3.0` (`vz`) only, because macOS has no Incus. The temporary 2 vCPU / 4 GiB pool ran alongside idle live `ci` and `build` VMs (`14.3–15.0 GiB` available, `reserve_memory: 3GiB`).

## Warm caches across VM replacement (`runner.cache_disk`)

The `v0.8.1` build-box matrix above keeps one VM alive between cold and warm runs. To verify that runner caches survive base-image updates and full VM replacements, we ran two `bitsentry/monorepo` CI installs on the T480 during `v0.8.0` testing on commit `578ba031d`. That runner pool used Zabbly `incus 6.0.7`, a 4 vCPU / 4 GiB VM (larger than the 2 vCPU matrix above), and a 20 GiB `runner.cache_disk` custom block volume (ext4 mounted `rw,noatime,commit=30`).

The first job ran on a cold slot in VM 1. `pnpm install --frozen-lockfile` resolved 1,498 packages (`reused 0, downloaded 1460`) in `1m 30.9s` (`108.3 s` wall) and wrote `1.8 GiB` into the slot's `pnpm-store` on the cache volume. Next, a base-image update deleted VM 1, rebuilt the base image, and cloned VM 2 in under 1 second. VM 2 booted in `31 s` and re-attached the 20 GiB volume with the `1.8 GiB` store intact.

The second job ran on VM 2 after removing all root and workspace `node_modules` directories to match a fresh checkout. `pnpm install --frozen-lockfile` reported `reused 1460, downloaded 0` (100% cache hit) and finished in `46.6 s` (`0.78 min`, `50.5 s` wall). Unlike the 2 vCPU `v0.8.1` build-box warm installs above, VM 2 had 4 vCPU on commit `578ba031d`, started with a cold Linux page cache, deleted workspace `node_modules` too, and ran without `--prefer-offline`.

The table below compares those two single runs against historical `bitsentry/monorepo` CI runs on the same T480 (different commits and cache states). It also includes a prior standalone long-lived Incus runner that was not managed by packmule.

| T480 CI scenario | `pnpm install` duration |
| --- | --- |
| Incus `runner.cache_disk`, cold slot 1 (VM 1, `v0.8.0`, 4 vCPU / 4 GiB, `578ba031d`) | 1.52 min (1m 30.9s) |
| Incus `runner.cache_disk`, first job after VM replacement (VM 2, `v0.8.0`, 4 vCPU / 4 GiB, `578ba031d`) | 0.78 min (46.6 s) |
| T480 Lima runners, `bitsentry/monorepo` CI (historical median / worst) | 2.2 min median (7.0 min worst) |
| T480 Lima runners, `bitsentry/monorepo` CI (historical cold slot) | 5.9–6.8 min |
| Standalone long-lived Incus runner (not managed by packmule) | ~0.2 min (~12 s) |

Those two cache-disk runs used `v0.8.0`, when `runner.cache_disk` preserved the pnpm store, tool cache, and `_work` but not Docker images. Starting in `v0.8.1`, `runner.cache_disk` also keeps Docker images and BuildKit cache on `docker: true` pools (see [Changelog](changelog.md)); Docker cache survival was not re-measured here.
