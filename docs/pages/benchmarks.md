---
title: Benchmarks
---

# Benchmarks

These measurements come from packmule `v0.8.0` on two Linux hosts (Incus and Lima at the same VM size per host) and one macOS host (Lima only). All builds ran real tasks on `bitsentry/monorepo`, a 1,498-package pnpm workspace with 13 projects.

Four findings stand out from the runs. First, Incus provisions and replaces VMs faster on both Linux hosts. Copy-on-write clones finish in under a second versus 14 to 52 seconds for full Lima copies. Total `packmule up` finishes in less than half the time on the Mac Mini (`6m 01s` vs `13m 34s`) and about a minute faster on the T480 (`4m 51s` vs `6m 01s`). Second, warm-install gains varied by host and test. On the T480, Incus was about 3× faster on a warm-store install (`9.9 s` vs `30.2 s`), while both backends tied on the no-op install (`3.3 s` vs `3.4 s`). On the Mac Mini, that pattern flipped: both backends tied on the warm-store install (`40.1 s` vs `40.8 s`), while Incus was about 3× faster on the no-op install (`14.7 s` vs `45.4 s`). Third, CPU-bound checks (`format:check` and `lint:rules:test`) finished within 5–7% on the T480 and 8–15% on the Mac Mini. Fourth, a warm cache matters more than the backend. Empty-store installs took 1.7 to 2.8 minutes, while warm installs finished under a minute everywhere and in seconds on the T480 and `mbp-max`.

## Test setup and caveats

Each benchmark cell is a single run, and only columns on the same host compare Incus against Lima directly. The `mbp-max` runs used a larger, already-running VM (8 vCPU / 12 GiB) with a warm store to check for macOS regressions and give a third reference point, not an equal-size comparison. The Mac Mini has an older dual-core CPU and much slower absolute timings than the T480, so compare it only against itself. Each host also checked out a slightly different commit of `bitsentry/monorepo`. Cells marked `not measured` were not run on that host or backend. Both Linux hosts used Btrfs loop pools for testing; production hosts should prefer a real partition, LVM thin, or ZFS (see [Install packmule](install.md)).

- **Mac Mini (Linux):** Ubuntu 24.04 on an Intel Core 2 Duo P8600 (2 cores, 2 threads, 2.40 GHz), 7.5 GiB RAM, and a SATA SSD. Both backends ran a 2 vCPU / 4 GiB RAM / 30 GiB disk Ubuntu 24.04 VM with Node 22 and pnpm `10.32.1`. Tests compared Ubuntu 24.04 `incus 6.0.0` (100 GiB Btrfs loop pool) against Lima `2.3.1` (qcow2 on ext4) on commit `937d1cfcf` (936 tests in `lint:rules:test`). Ubuntu's `6.0.0` package later hit a `cowsql` daemon crash, so Linux hosts should use the upstream Zabbly `lts-6.0` package (`6.0.7+`) from [Install packmule](install.md).
- **ThinkPad T480 (Linux):** Linux Mint 22 (Ubuntu 24.04 base) on an Intel Core i5-8350U (4 cores, 8 threads), 15.5 GiB RAM, and a SATA SSD. Both backends ran a 4 vCPU / 4 GiB RAM / 30 GiB disk Ubuntu 24.04 VM with Node 22 and pnpm `10.32.1`. Tests compared Zabbly `incus 6.0.7` (80 GiB Btrfs loop pool) against Lima `2.3.1` (qcow2 on ext4) on commit `578ba031d`. Backends ran one after the other alongside idle live CI and build VMs, with 7.5 to 8.6 GiB host `MemAvailable` before each start.
- **MacBook Pro M4 Max (`mbp-max`, macOS):** Apple Silicon with 36 GiB RAM running Lima only (`v0.8.0` binary against the live 8 vCPU / 12 GiB RAM build box with `job_memory: 8GiB`). Tests ran on commit `5dae5039f` (958 tests in `lint:rules:test`).

## VM lifecycle

Incus clones from a stopped base VM using storage copy-on-write, while Lima copies the full disk image. Total `packmule up` time covers building the base image from scratch, cloning the VM, and waiting until the guest is ready.

| Operation | Mac Mini Incus (2 vCPU / 4 GiB) | Mac Mini Lima (2 vCPU / 4 GiB) | T480 Incus (4 vCPU / 4 GiB) | T480 Lima (4 vCPU / 4 GiB) | mbp-max Lima (8 vCPU / 12 GiB live) |
| --- | --- | --- | --- | --- | --- |
| Base image build | 4m 51s | 7m 21s | 4m 20s | 4m 41s | not measured |
| Clone base to VM | <1 s (CoW) | 14 s | <1 s (CoW) | 52 s | not measured |
| Clone first boot to ready | 1m 06s | 5m 55s | 29 s | 25 s | not measured |
| Total `packmule up` | 6m 01s | 13m 34s | 4m 51s | 6m 01s | not measured |
| Warm start (stopped VM to ready) | 36 s | 56 s | not measured | not measured | not measured |
| Clean stop (`packmule down`) | 7.9–8.4 s | 10.8–14.1 s | 5.3 s | 7.7 s | not measured |

## Build-box workloads (`packmule run`)

For install rows, `pnpm` is the duration pnpm printed and `job` is the guest job scope time reported by `packmule run` (which includes `rm -rf node_modules` in the warm-store test). Peak memory rows show the transient cgroup peak memory reported by `packmule run`, including page cache.

| Workload | Mac Mini Incus (2 vCPU / 4 GiB) | Mac Mini Lima (2 vCPU / 4 GiB) | T480 Incus (4 vCPU / 4 GiB) | T480 Lima (4 vCPU / 4 GiB) | mbp-max Lima (8 vCPU / 12 GiB live) |
| --- | --- | --- | --- | --- | --- |
| Empty-store `pnpm install` (setup step) | 2m 29.8s pnpm | 2m 50.3s pnpm | 1m 39.3s pnpm | 1m 51.3s pnpm | not measured (store warm) |
| Warm-store `pnpm install` (`rm -rf node_modules`, `--prefer-offline`) | 40.1 s pnpm (49.7 s job) | 40.8 s pnpm (51.0 s job) | 9.9 s pnpm (12.3 s job) | 30.2 s pnpm (33.0 s job) | 2.7 s pnpm (3.6 s job) |
| Warm-store `pnpm install` peak memory | 566 MiB | 560 MiB | 646 MiB | 674 MiB | 770 MiB |
| Warm no-op `pnpm install` (`--prefer-offline`) | 14.7 s pnpm (18.3 s job) | 45.4 s pnpm (49.3 s job) | 3.3 s pnpm (3.9 s job) | 3.4 s pnpm (4.0 s job) | 1.7 s pnpm (2.0 s job) |
| Warm no-op `pnpm install` peak memory | 245 MiB | 248 MiB | 227 MiB | 220 MiB | 362 MiB |
| Warm `format:check` | 2m 16s job | 2m 27s job | 35.1 s job | 33.4 s job | 13.8 s job |
| Warm `format:check` peak memory | 300 MiB | 263 MiB | 278 MiB | 281 MiB | 563 MiB |
| Warm `lint:rules:test` | 4m 14s job | 4m 51s job | 52.1 s job | 55.5 s job | 18.6 s job |
| Warm `lint:rules:test` peak memory | 536 MiB | 528 MiB | 1,005 MiB | 980 MiB | 1.5 GiB |

On the Mac Mini, the single-run Lima no-op install (`45.4 s`) took longer than its warm-store install (`40.8 s`), reflecting single-run variance on the dual-core host.

## Guest disk microbenchmark

Disk microbenchmarks ran only on the Mac Mini (Incus Btrfs loop pool with `io.cache=none` versus Lima qcow2 on ext4); T480 and `mbp-max` were not measured. Incus sequential reads were lower in the single-file `dd` test because `io.cache=none` bypasses the host page cache, while Lima read from host RAM after dropping only the guest cache.

| Operation | Mac Mini Incus (2 vCPU / 4 GiB) | Mac Mini Lima (2 vCPU / 4 GiB) |
| --- | --- | --- |
| Sequential write 256 MiB (`dd conv=fdatasync`) | 103 MB/s (2.61 s) | 81.8 MB/s (3.28 s) |
| Sequential read 256 MiB (guest cache dropped) | 268 MB/s (1.00 s) | 467 MB/s (0.57 s) |
| Create 4,000 × 4 KiB files + `sync` | 1,372 ms | 1,361 ms |
| Delete 4,000 × 4 KiB files + `sync` | 380 ms | 367 ms |

## Warm caches across VM replacement (`runner.cache_disk`)

To test cache survival across base-image updates and full VM replacements, we ran two `bitsentry/monorepo` CI installs on the T480. The runner pool used Zabbly `incus 6.0.7`, a 4 vCPU / 4 GiB VM, and a 20 GiB `runner.cache_disk` custom block volume (ext4 mounted `rw,noatime,commit=30`).

The first job ran on a cold slot in VM 1. `pnpm install --frozen-lockfile` resolved 1,498 packages (`reused 0, downloaded 1460`) in `1m 30.9s` (`108.3 s` wall) and wrote `1.8 GiB` into the slot's `pnpm-store` on the cache volume. Next, a base-image update deleted VM 1, rebuilt the base image, and cloned VM 2 in under 1 second. VM 2 booted in `31 s` and re-attached the 20 GiB volume with the `1.8 GiB` store intact.

The second job ran on VM 2 after removing all root and workspace `node_modules` directories to match a fresh checkout. `pnpm install --frozen-lockfile` reported `reused 1460, downloaded 0` (100% cache hit) and finished in `46.6 s` (`0.78 min`, `50.5 s` wall). Unlike the `9.9 s` build-box warm install, VM 2 had just booted with a cold Linux page cache, deleted workspace `node_modules` as well as root `node_modules`, and ran without `--prefer-offline`.

The table below compares those two single runs against historical `bitsentry/monorepo` CI runs on the same T480 (different commits and cache states). It also includes a prior standalone long-lived Incus runner that was not managed by packmule.

| T480 CI scenario | `pnpm install` duration |
| --- | --- |
| Incus `runner.cache_disk`, cold slot 1 (VM 1) | 1.52 min (1m 30.9s) |
| Incus `runner.cache_disk`, first job after VM replacement (VM 2) | 0.78 min (46.6 s) |
| T480 Lima runners, `bitsentry/monorepo` CI (historical median / worst) | 2.2 min median (7.0 min worst) |
| T480 Lima runners, `bitsentry/monorepo` CI (historical cold slot) | 5.9–6.8 min |
| Standalone long-lived Incus runner (not managed by packmule) | ~0.2 min (~12 s) |

Before `v0.8.1`, `runner.cache_disk` kept the pnpm store, tool cache, and `_work` across VM replacements, but not Docker images. Docker 29's containerd image store wrote images under `/var/lib/containerd` on the VM root disk instead of the cache volume. From `v0.8.1`, packmule turns that store off on cache-disk pools, so Docker images and BuildKit cache also survive VM replacements.
