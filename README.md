<div align="center">

<img src="assets/packmule-hero.png" width="640" alt="A mule is lifted off the ground by a cart overloaded with CI, build and VM servers.">

<h1>packmule</h1>

<p><b>Put your spare machines to work.</b></p>

<p><a href="https://packmule.run">packmule.run</a> · <a href="https://docs.packmule.run">Docs</a> · AI agents: <a href="https://docs.packmule.run/llms.txt">llms.txt</a></p>

<p>
  <a href="https://github.com/agustinustheo/packmule/actions/workflows/ci.yml"><img src="https://github.com/agustinustheo/packmule/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI status"></a>
  <a href="https://pkg.go.dev/github.com/agustinustheo/packmule"><img src="https://pkg.go.dev/badge/github.com/agustinustheo/packmule.svg" alt="Go Reference"></a>
  <a href="https://github.com/agustinustheo/packmule/releases/latest"><img src="https://img.shields.io/github/v/release/agustinustheo/packmule" alt="Latest release"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/agustinustheo/packmule" alt="Go version">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue" alt="License: Apache 2.0"></a>
  <img src="https://img.shields.io/badge/platform-macOS%20%7C%20Linux-black" alt="macOS and Linux">
  <img src="https://img.shields.io/badge/backends-Incus%206%2B%20%7C%20Lima%202.0%2B-00ADD8" alt="Incus 6+ and Lima 2.0+">
</p>

</div>

packmule turns spare Macs and Linux hosts into VM pools using [Incus](https://linuxcontainers.org/incus/) on Linux and [Lima](https://lima-vm.io) on macOS (and as a secondary backend on Linux):

- **GitHub Actions runners:** single-use JIT runners that scale with queued jobs.
- **Build boxes:** `packmule run -- make test` runs commands on a Git snapshot in a local or remote VM, with auto-installed dependencies, local secret exclusion (`.env`), and `--staged` for pre-commit hooks.

New work pauses when the host is busy. Standalone pools need no Kubernetes, public IP, or webhooks; an optional coordinator routes CI across hosts and overflows to cloud runners (Blacksmith or GitHub-hosted).

> [!CAUTION]
> Jobs run code on your hardware. Use only for trusted people and private repos (public repos are refused by default).

## Quick start

Needs [Incus](https://linuxcontainers.org/incus/docs/main/installing/) 6.0+ on Linux (recommended; Lima 2.0+ also works) or [Lima](https://lima-vm.io/docs/installation/) 2.0+ on macOS, plus Go 1.27.5+ (or a [release binary](https://github.com/agustinustheo/packmule/releases/latest)).

```sh
go install github.com/agustinustheo/packmule/cmd/packmule@latest
packmule init        # write ~/.config/packmule/packmule.yaml (Incus on Linux, Lima on macOS)
packmule doctor      # check Incus/Lima, keys, ports, and GitHub access
packmule up          # build base image and start VMs
cd ~/your-repo && packmule run -- hostname
```

## Docs

Steps: [Install](https://docs.packmule.run/install) → [First build box](https://docs.packmule.run/first-build-box) → [GitHub runners](https://docs.packmule.run/github-runners) → [Share build boxes](https://docs.packmule.run/share-build-boxes) → [Coordinator](https://docs.packmule.run/coordinator)

Reference: [Commands](https://docs.packmule.run/commands) · [Config](https://docs.packmule.run/config) · [Busy host](https://docs.packmule.run/busy-host) · [Security](https://docs.packmule.run/security) · [Troubleshooting](https://docs.packmule.run/troubleshooting) · [FAQ](https://docs.packmule.run/faq)

## Development

```sh
make test    # unit tests
make lint    # go vet + shellcheck + Vale
make build   # bin/packmule
make smoke   # real Lima VM end-to-end test (needs Python 3 + internet)
```

Guest scripts live in `internal/guest` and auto-update inside VMs. Docs live in `docs/pages`; deploy from `site/` via `cf auth login && npm ci && npm run deploy`. Apache 2.0 ([LICENSE](LICENSE)).
