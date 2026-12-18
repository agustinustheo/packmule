---
title: Benchmarks
---

# Benchmarks

These numbers compare Incus and Lima on two Linux hosts, and Lima on one Mac. All of them come from packmule `v0.8.1` (`d62e137`).

Every VM had 2 vCPU and 4 GiB of memory and ran Ubuntu 24.04: amd64 on Linux, arm64 on macOS. Every build ran real tasks on one commit of `bitsentry/monorepo`. That commit has 1,498 packages, 13 workspace projects, and 958 tests in `lint:rules:test`.

## Findings

1. **Incus starts and stops a pool faster.** On both Linux hosts, total `packmule up` and `packmule down` finish sooner with Incus. A copy-on-write clone takes under a second. A Lima copy on Linux takes 14 to 58 seconds. That gain outweighs a slower Incus base build on the Mac Mini and a first boot that is 5 s slower on the T480.
2. **Warm work is a tie on the T480.** Once a VM runs, the two backends stay within run-to-run noise there. On the Mac Mini, Incus runs warm checks faster: about 9–12% faster on `lint:rules:test`.
3. **A warm cache matters more than the backend.** This holds on every device. An install into an empty store takes 2m 35s to 2m 49s on Linux and 52.3 s on `mbp-max`. It peaks at 2.9–3.0 GiB. With a warm store, the install takes 11–35 s on the T480, 40 s to 1m 12s on the Mac Mini, and 4.5–4.7 s on `mbp-max`.
4. **`mbp-max` runs warm work fastest.** With the same 2 vCPU / 4 GiB VM, it finishes warm checks about 2× faster than the T480 and 6–9× faster than the Mac Mini. `mbp-max` is arm64. Both Linux hosts are amd64.

## Results (`v0.8.1`, 2 vCPU / 4 GiB)

Each column is one host with one backend. The hosts are described under Test setup, further down. The tables use three measures:

- **pnpm time:** the duration that pnpm printed.
- **Job time:** the guest scope time that `packmule run` reported.
- **Peak memory:** the cgroup `memory.peak` of the job. It is transient and includes page cache.

Each warm workload ran twice, back to back. A cell with two values shows `run 1 / run 2`.

### Start and stop a pool

| Step | T480 Lima | T480 Incus | Mac Mini Lima | Mac Mini Incus | mbp-max Lima |
| --- | --- | --- | --- | --- | --- |
| Base image build | 3m 16s | 3m 05s | 6m 13s | 7m 18s | 3m 13s |
| Clone base to VM | 58 s | under 1 s | 14 s | under 1 s | under 1 s |
| First boot to ready | 24 s | 29 s | 4m 39s | 1m 11s | 2m 27s |
| **Total `packmule up`** | **4m 42s** | **3m 37s** | **11m 10s** | **8m 32s** | **5m 47s** |
| Clean stop with `packmule down` | 7.3 s | 4.8 s | 13.3 s | 8.7 s | 7.4 s |

The Incus clones are copy-on-write. On `mbp-max`, Lima clones through APFS.

`packmule up` created the cold VM, and every later run reused it. `packmule down` ran once, after the warm runs.

### `pnpm install`

The install ran in three states:

- **Empty store:** the cold run, with nothing in the pnpm store. It ran once.
- **Warm store:** `rm -rf node_modules`, then `pnpm install --prefer-offline`. The job time includes the `rm`.
- **No-op:** `pnpm install --prefer-offline`, with nothing to do.

| Install | T480 Lima | T480 Incus | Mac Mini Lima | Mac Mini Incus | mbp-max Lima |
| --- | --- | --- | --- | --- | --- |
| Empty store, pnpm time | 2m 35.1s | 2m 46.4s | 2m 38.1s | 2m 49s | 52.3 s |
| Empty store, job time | 2m 35s | 2m 46s | 2m 41s | 2m 52s | 52.5 s |
| Warm store, pnpm time | 11.1 s / 35.4 s | 12.8 s / 34.7 s | 1m 12.2s / 40.6 s | 40.1 s / 56.8 s | 4.7 s / 4.5 s |
| Warm store, job time | 13.3 s / 37.7 s | 17.4 s / 37.6 s | 1m 24s / 50.3 s | 50.0 s / 1m 06s | 5.9 s / 5.4 s |
| No-op, pnpm time | 3.7 s / 3.5 s | 3.6 s / 3.8 s | 16.6 s / 15.9 s | 15.4 s / 15.5 s | 1.8 s / 1.7 s |
| No-op, job time | 4.2 s / 4.0 s | 4.1 s / 4.2 s | 19.9 s / 19.2 s | 18.5 s / 18.7 s | 2.0 s / 2.0 s |

### Checks

Both checks ran after the install. The table shows job time.

| Check | T480 Lima | T480 Incus | Mac Mini Lima | Mac Mini Incus | mbp-max Lima |
| --- | --- | --- | --- | --- | --- |
| `format:check` | 39.3 s / 38.2 s | 37.9 s / 38.2 s | 3m 03s / 2m 27s | 2m 28s / 2m 20s | 19.8 s / 18.3 s |
| `lint:rules:test`, 958 tests | 1m 22s / 1m 21s | 1m 25s / 1m 22s | 5m 13s / 5m 02s | 4m 36s / 4m 35s | 42.7 s / 41.8 s |

### Peak memory

| Workload | T480 Lima | T480 Incus | Mac Mini Lima | Mac Mini Incus | mbp-max Lima |
| --- | --- | --- | --- | --- | --- |
| Install, empty store | 3.0 GiB | 2.9 GiB | 2.9 GiB | 2.9 GiB | 3.0 GiB |
| Install, warm store | 550 / 507 MiB | 560 / 530 MiB | 562 / 524 MiB | 572 / 515 MiB | 602 / 544 MiB |
| Install, no-op | 232 / 209 MiB | 208 / 225 MiB | 268 / 259 MiB | 243 / 262 MiB | 221 / 232 MiB |
| `format:check` | 296 / 295 MiB | 261 / 257 MiB | 271 / 269 MiB | 259 / 255 MiB | 482 / 460 MiB |
| `lint:rules:test` | 552 / 513 MiB | 542 / 569 MiB | 602 / 527 MiB | 561 / 527 MiB | 621 / 592 MiB |

### Where two runs disagree

The warm-store install is the least stable number on this page.

On the T480, the two runs were far apart on both backends. Lima took `11.1 s`, then `35.4 s`. Incus took `12.8 s`, then `34.7 s`. Neither backend wins on that metric.

An earlier `v0.8.0` single run of the T480 warm-store install, at 4 vCPU, made Incus look 3× faster. That result did not reproduce here, and we did not isolate the cause of the spread.

The Mac Mini varied as well. Lima took `1m 12.2s`, then `40.6 s`. Incus took `40.1 s`, then `56.8 s`.

The T480 Incus cold install hit a `21.6 s` npm registry stall during download. It took `2m 46.4s`, and the Lima install took `2m 35.1s`.

## Test setup

Every cell in the tables above shares this setup:

- **packmule:** `v0.8.1` (`d62e137`)
- **Pool:** a temporary build-box pool with `slots: 1`
- **VM:** 2 vCPU, 4 GiB RAM, 30 GiB disk, Ubuntu 24.04
- **Tools in the VM:** Node `v22.24.0` and pnpm `10.32.1`
- **Code:** the exact tree of `bitsentry/monorepo` commit `df6ec8063`

A git mirror warmup ran before the tests and left the pnpm store empty. All commands then ran with `packmule run --no-setup`.

Each backend ran under its own `--config` and `state_dir`. On each Linux host, one backend ran after the other.

| Spec | ThinkPad T480 | Mac Mini | MacBook Pro M4 Max |
| --- | --- | --- | --- |
| Host name | `linux-t480` | `linux-macmini` | `mbp-max` |
| OS | Linux Mint 22, on an Ubuntu 24.04 base | Ubuntu 24.04 | macOS |
| Kernel | `7.0.0-44-generic` | `7.0.0-44-generic` | Darwin `24.6.0` |
| CPU | Intel Core i5-8350U, 4 cores, 8 threads | Intel Core 2 Duo P8600, 2 cores, 2 threads, 2.40 GHz | Apple Silicon |
| RAM | 15.5 GiB | 7.5 GiB | 36 GiB |
| Incus | Zabbly `incus 6.0.7`, 80 GiB Btrfs loop pool | Zabbly `incus 6.0.7`, 100 GiB Btrfs loop pool | none |
| Lima | `2.3.1`, qcow2 on ext4 | `2.3.1`, qcow2 on ext4 | `2.3.0` with `vz` |
| Other load | idle live `ci` and `build` VMs, zero live CI jobs | idle host | idle live `ci` and `build` VMs |
| Memory available before a run | `9.2 GiB` before Incus, `7.8 GiB` before Lima | `5.9 GiB` before each run | `14.3–15.0 GiB`, with `reserve_memory: 3GiB` |

Both Linux hosts have a SATA SSD. On Linux, the memory row is the host's `MemAvailable`. macOS has no Incus, so `mbp-max` ran Lima only.

Both Linux hosts used Incus Btrfs loop pools for these tests. A production host should prefer a real partition, LVM thin, or ZFS. See [Install packmule](install.md).

## `runner.cache_disk` across VM replacement (`v0.8.0`)

This section is an older test. It ran during `v0.8.0` testing, on a 4 vCPU / 4 GiB runner VM, on commit `578ba031d`. Do not compare its times with the `v0.8.1` tables above.

Those tables keep one VM alive between the cold and warm runs. This test asks a different question: does a runner cache survive a base-image update and a full VM replacement?

It ran two `bitsentry/monorepo` CI installs on the T480, with this runner pool:

- **Backend:** Zabbly `incus 6.0.7`
- **VM:** 4 vCPU, 4 GiB
- **Cache:** a 20 GiB `runner.cache_disk` custom block volume, ext4 mounted `rw,noatime,commit=30`

The test had three steps:

1. **Cold job on VM 1.** The job ran on a cold slot. `pnpm install --frozen-lockfile` resolved 1,498 packages with `reused 0, downloaded 1460`. pnpm reported `1m 30.9s`, and the wall time was `108.3 s`. The install wrote `1.8 GiB` into the slot's `pnpm-store` on the cache volume.
2. **VM replacement.** A base-image update deleted VM 1, rebuilt the base image, and cloned VM 2 in under 1 second. VM 2 booted in `31 s`. It attached the 20 GiB volume again, with the `1.8 GiB` store intact.
3. **First job on VM 2.** We first removed all root and workspace `node_modules` directories, to match a fresh checkout. `pnpm install --frozen-lockfile` reported `reused 1460, downloaded 0`, a 100% cache hit. It finished in `46.6 s`, or `0.78 min`, with a wall time of `50.5 s`.

The second job differs from the `v0.8.1` warm-store installs in these ways:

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
