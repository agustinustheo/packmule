---
title: Benchmarks
---

# Benchmarks

These numbers measure packmule `v0.9.2` across four devices: two Linux machines running Incus and two Macs running Lima.

Every VM had 2 vCPU, 4 GiB of memory, and a 30 GiB disk running Ubuntu 24.04 (`amd64` on Linux, `arm64` on macOS). Every run used `scripts/bench.sh` on commit `f9ac8d1d4` of `bitsentry/monorepo`, with Node `22.23.3` and pnpm `10.32.1`.

## Devices

Each table below uses a short code name for the host machine.

| Code name | Device | CPU | RAM | Storage | OS | Backend |
| --- | --- | --- | --- | --- | --- | --- |
| `T480` | Lenovo ThinkPad T480 | Intel Core i5-8350U (4c/8t, throttled to 1.7 GHz) | 15.5 GiB | SATA SSD | Linux Mint 22 XFCE | Incus `6.0.7` |
| `Mini 2010` | Mac Mini (2010) | Intel Core 2 Duo P8600 (2c/2t, 2.40 GHz) | 7.5 GiB | SATA SSD | Linux Mint 22.3 XFCE | Incus `6.0.7` |
| `MBP M4` | MacBook Pro M4 Pro (`Mac16,8`) | Apple M4 Pro (12 cores) | 24 GiB | Apple SSD | macOS 15.8.1 | Lima `2.3.1` (`vz`) |
| `MBP M4 Max` | MacBook Pro M4 Max (`Mac16,6`) | Apple M4 Max (14 cores) | 36 GiB | Apple SSD | macOS 15.8.3 | Lima `2.3.0` (`vz`) |

Both Linux machines ran kernel `7.0.0-44-generic` with Zabbly Incus and Btrfs loop pools. Both Macs ran Darwin `24.6.0` with APFS copy-on-write clones. Full host load and memory notes are under Test setup below.

## Findings

1. **Packmule overhead stays small on every device.** With the agent running on `MBP M4 Max`, `packmule status` returns in 9 ms. Without an agent, `status` takes 1.1 s and a no-op `packmule up` takes 1.2–1.4 s on every host.
2. **Short build-box jobs finish in under half a second on modern hosts.** Warm `packmule run -- true` takes 0.4 s wall time on `T480`, `MBP M4`, and `MBP M4 Max`, and 1.9 s on `Mini 2010`. Peak memory is 2 MiB on every device.
3. **A warm cache matters more than the machine.** Installing into an empty pnpm store takes about 3 minutes on Linux and 19–24 s on macOS, peaking near 2.8 GiB. With a warm store, installs drop to 25–42 s on Linux and 2.8–4.8 s on macOS.
4. **Apple Silicon runs warm checks 3–10× faster.** With the same 2 vCPU / 4 GiB VM, `MBP M4` and `MBP M4 Max` finish `format:check` in 12–19 s and `lint:rules:test` in 29–43 s. The Linux machines take 1m 39s–2m 58s and 2m 04s–5m 19s.
5. **Live CI dispatch takes 3 seconds.** Across 870 `bitsentry/monorepo` GitHub Actions jobs, packmule started jobs in a 3 s median queue time, compared to 6 s on Blacksmith 4 vCPU and 7 s on GitHub-hosted runners.

## Results (`v0.9.2`, 2 vCPU / 4 GiB)

Each column is one device from the Devices table above. The tables use four measures:

- **Wall time:** total command time from start to exit on the host.
- **pnpm time:** the duration that pnpm printed inside the VM.
- **Job time:** the guest scope time that `packmule run` reported.
- **Peak memory:** the cgroup `memory.peak` of the job. It is transient and includes page cache.

Each warm workload ran twice, back to back. A cell with two values shows `run 1 / run 2`. Overhead probes ran 5 times and show the median (with the range when runs varied).

### Packmule overhead

| Command | `T480` | `Mini 2010` | `MBP M4` | `MBP M4 Max` |
| --- | --- | --- | --- | --- |
| `packmule status` (agent running) | n/a | n/a | n/a | 9 ms |
| `packmule status` (no agent, 5 runs) | 1.1 s | 1.1 s | 1.1 s | 1.1 s |
| No-op `packmule up` (no agent, 5 runs) | 1.2 s | 1.4 s (1.4–1.6 s) | 1.3 s (1.2–1.4 s) | 1.3 s (1.2–1.5 s) |
| `packmule run -- true`, wall (5 runs) | 0.4 s | 1.9 s (1.9–4.2 s) | 0.4 s (0.4–0.6 s) | 0.4 s (0.4–0.5 s) |
| `packmule run -- true`, job (5 runs) | 0.0 s | 0.2–0.3 s | 0.0 s | 0.0 s |
| `packmule run` after start, wall (job) | 3.3 s (0.3 s) | 3.0 s (0.2 s) | 0.6 s (0.0 s) | 0.6 s (0.0 s) |

Without an agent running, `packmule status` takes a 1 s host CPU sample (`iostat` on macOS, `/proc/stat` on Linux), so 1.1 s is close to the floor. With an agent running, `status` reads the snapshot the agent writes after each pass.

On `Mini 2010`, the full bench hit one 18.8 s outlier on `run` after start. Four follow-up restart cycles on the same VM measured 3.0, 3.0, 3.0, and 3.2 s with no retries. The table reports that 3.0 s median.

### Start and stop a pool

| Step | `T480` | `Mini 2010` | `MBP M4` | `MBP M4 Max` |
| --- | --- | --- | --- | --- |
| Base image build | 3m 36s | 5m 17s | 2m 33s | 2m 30s |
| Clone base to VM | 0.1 s | 0.3 s | 0.1 s | 0.1 s |
| First boot to ready | 37.9 s | 1m 15s | 8.0 s | 11.0 s |
| **Total `packmule up`** | **4m 16s** | **6m 09s** | **2m 42s** | **2m 42s** |
| Clean stop with `packmule down` | 4.1 s | 6.1–7.0 s | 3.8 s | 4.0 s |
| Start from stopped (`scale auto` + `up`) | 24.8 s | 38.7 s | 12.0 s | 13.5 s |
| `packmule destroy --yes` | 1.9 s | 1.0 s | n/a | 0.4 s |

Base image builds download Ubuntu packages and tools over the network, so single runs vary with mirror speed. On `Mini 2010`, the base build and boot row comes from a clean follow-up run (the initial bench hit a 9m 47s mirror slowdown). Its `down` row shows the 3-cycle spread, and start from stopped ranged from 36.5 to 39.9 s.

Incus clones are copy-on-write on Btrfs, and Lima clones through APFS on macOS.

### `pnpm install`

The install ran in three states:

- **Empty store:** the cold run, with nothing in the pnpm store. It ran once.
- **Warm store:** `rm -rf node_modules`, then `pnpm install --frozen-lockfile --prefer-offline`. The job time includes the `rm`.
- **No-op:** `pnpm install --frozen-lockfile --prefer-offline`, with nothing to do.

| Install | `T480` | `Mini 2010` | `MBP M4` | `MBP M4 Max` |
| --- | --- | --- | --- | --- |
| First run (mirror sync), wall | 35.6 s | 46.0 s | 7.1 s | 10.4 s |
| Empty store, pnpm time | 3m 04s | 3m 08s | 19.3 s | 23.6 s |
| Empty store, job time | 3m 05s | 3m 23s | 19.5 s | 23.8 s |
| Warm store, pnpm time | 25.2 s / 34.4 s | 42.1 s / 40.2 s | 2.9 s / 2.8 s | 4.8 s / 4.4 s |
| Warm store, job time | 27.5 s / 43.8 s | 50.5 s / 47.4 s | 3.6 s / 3.3 s | 5.8 s / 5.1 s |
| No-op, pnpm time | 8.4 s / 9.9 s | 16.8 s / 15.4 s | 1.1 s / 1.1 s | 1.8 s / 1.8 s |
| No-op, job time | 8.8 s / 10.6 s | 17.6 s / 16.1 s | 1.2 s / 1.2 s | 1.9 s / 1.9 s |

### Checks

Both checks ran after the install. The table shows job time.

| Check | `T480` | `Mini 2010` | `MBP M4` | `MBP M4 Max` |
| --- | --- | --- | --- | --- |
| `format:check` | 1m 43s / 1m 39s | 2m 58s / 2m 16s | 12.0 s / 12.6 s | 18.5 s / 18.3 s |
| `lint:rules:test` | 3m 10s / 2m 04s | 5m 19s / 5m 05s | 29.5 s / 29.0 s | 42.7 s / 41.6 s |

### Peak memory

| Workload | `T480` | `Mini 2010` | `MBP M4` | `MBP M4 Max` |
| --- | --- | --- | --- | --- |
| Install, empty store | 2.8 GiB | 2.8 GiB | 2.7 GiB | 2.8 GiB |
| Install, warm store | 563 / 538 MiB | 567 / 528 MiB | 606 / 535 MiB | 613 / 544 MiB |
| Install, no-op | 235 / 240 MiB | 239 / 247 MiB | 229 / 249 MiB | 220 / 238 MiB |
| `format:check` | 263 / 286 MiB | 261 / 256 MiB | 469 / 450 MiB | 440 / 451 MiB |
| `lint:rules:test` | 552 / 514 MiB | 594 / 535 MiB | 581 / 547 MiB | 555 / 530 MiB |
| `run -- true` | 2 MiB | 2 MiB | 2 MiB | 2 MiB |

## Live CI jobs

This table summarizes 870 `bitsentry/monorepo` GitHub Actions jobs read from the GitHub API (`created` to `started` for queue time, `started` to `completed` for run time).

| Runner | Jobs | Queue median / p90 | Run median / p90 |
| --- | --- | --- | --- |
| packmule `MBP M4 Max` | 55 | 3 s / 3 s | 108 s / 297 s |
| packmule `T480` | 18 | 3 s / 3 s | 370 s / 1411 s |
| Blacksmith 4 vCPU | 70 | 6 s / 8 s | 182 s / 307 s |
| GitHub-hosted | 140 | 7 s / 9 s | 28 s / 37 s |

GitHub-hosted jobs in this sample are small workflow jobs; the other three rows run the full monorepo check and test matrix.

## Test setup

Every cell in the `v0.9.2` tables shares this setup:

- **Script:** `scripts/bench.sh`, using an isolated config, state directory, pool name `bench`, and SSH port `2399`
- **Pool:** a temporary build-box pool with `slots: 1`
- **VM:** 2 vCPU, 4 GiB RAM, 30 GiB disk, Ubuntu 24.04
- **Tools in the VM:** Node `22.23.3` and pnpm `10.32.1`
- **Code:** the exact tree of `bitsentry/monorepo` commit `f9ac8d1d4`

A git mirror warmup (`first_run`) ran before the installs and left the pnpm store empty. All commands then ran with `packmule run --no-setup`.

| Condition | `T480` | `Mini 2010` | `MBP M4` | `MBP M4 Max` |
| --- | --- | --- | --- | --- |
| Kernel | `7.0.0-44-generic` | `7.0.0-44-generic` | Darwin `24.6.0` | Darwin `24.6.0` |
| Storage pool | 180 GiB Btrfs loop | 100 GiB Btrfs loop | APFS | APFS |
| Other load | idle `ci` (7 GiB) and `build` (3 GiB) VMs, load 6–11 | idle host | live `ci` VM started warming mid-run | idle live `ci` and `build` VMs |
| Memory free before run | 7.4 GiB | 5.7–5.9 GiB | 82% free | 57% free |
| Notes | throttled to 1.7 GHz (battery discharging on AC) | SATA SSD | idle rule started `ci` warm-up mid-run | agent `status` measured on an isolated temporary agent |

Both Linux hosts used Incus Btrfs loop pools on SATA SSDs. `T480` ran throttled to 1.7 GHz (battery discharging on AC), so its in-guest times are slower than on an idle unthrottled host. A production Linux host should prefer a real partition, LVM thin, or ZFS. See [Install packmule](install.md).

## `runner.cache_disk` across VM replacement (`v0.8.0`)

This section is an older test. It ran during `v0.8.0` testing, on a 4 vCPU / 4 GiB runner VM on `T480`, on commit `578ba031d`. Do not compare its times with the `v0.9.2` tables above.

Those tables keep one VM alive between the cold and warm runs. This test asks a different question: does a runner cache survive a base-image update and a full VM replacement?

It ran two `bitsentry/monorepo` CI installs on `T480`, with this runner pool:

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

The table compares those two single runs with earlier `bitsentry/monorepo` CI runs on `T480`. The earlier runs used other commits and cache states. The last row is an earlier standalone Incus runner that packmule did not manage.

| `T480` CI scenario | Setup | `pnpm install` |
| --- | --- | --- |
| Incus `runner.cache_disk`, cold slot on VM 1 | `v0.8.0`, 4 vCPU / 4 GiB, `578ba031d` | 1.52 min (`1m 30.9s`) |
| Incus `runner.cache_disk`, first job on VM 2 after the replacement | `v0.8.0`, 4 vCPU / 4 GiB, `578ba031d` | 0.78 min (`46.6 s`) |
| Lima runners, historical median | other commits and cache states | 2.2 min |
| Lima runners, historical worst | other commits and cache states | 7.0 min |
| Lima runners, historical cold slot | other commits and cache states | 5.9–6.8 min |
| Standalone long-lived Incus runner | not managed by packmule | about 0.2 min, about 12 s |

Both cache-disk runs used `v0.8.0`. In that version, `runner.cache_disk` kept the pnpm store, the tool cache, and `_work`, but not Docker images.

From `v0.8.1`, `runner.cache_disk` also keeps Docker images and BuildKit cache on `docker: true` pools. See the [Changelog](changelog.md). This page did not measure Docker cache survival again.
