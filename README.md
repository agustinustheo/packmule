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
  <img src="https://img.shields.io/badge/powered%20by-Lima%202.0%2B-00ADD8" alt="Powered by Lima 2.0+">
</p>

</div>

packmule is a Go CLI that turns spare Macs and Linux machines into [Lima](https://lima-vm.io)
VM pools for two jobs:

- **GitHub Actions runners.** Single-use JIT runners start when jobs wait and exit after one job.
- **Build boxes.** `packmule run -- make test` runs a command in a VM on a snapshot of your Git checkout, on this machine or another host. It installs dependencies there first, keeps secret files such as `.env` local, and with `--staged` checks only what you are about to commit.

packmule pauses new work when the host is busy, so your machine stays usable.
Standalone runner pools need no Kubernetes, no public IP and no webhooks. An
optional coordinator routes CI jobs to free machines and overflows to cloud
runners (Blacksmith or GitHub-hosted) when your fleet is full, busy or offline.

> [!CAUTION]
> Jobs run code on your hardware. Use packmule only for people and private
> repositories you trust. packmule refuses public repositories by default.

## Quick start

You need Lima 2.0 or newer. Install packmule with Go 1.27.5 or newer, or take a
binary from the [latest release](https://github.com/agustinustheo/packmule/releases/latest).

```sh
go install github.com/agustinustheo/packmule/cmd/packmule@latest
packmule init        # write ~/.config/packmule/packmule.yaml
packmule doctor      # check Lima, keys, ports and GitHub access
packmule up          # build the base image and start the VMs
cd ~/your-repo       # packmule run sends a snapshot of this Git checkout
packmule run -- hostname
```

On a Mac, `packmule init` sets `host.idle_seconds: 600`, so `packmule up`
starts no VM while you use the Mac. To try it now, set `idle_seconds: 0` in
the config first ([details](https://docs.packmule.run/first-build-box)).

## Learn more

The docs go one step at a time:

1. [Install packmule](https://docs.packmule.run/install)
2. [Run your first build box](https://docs.packmule.run/first-build-box)
3. [Add GitHub runners](https://docs.packmule.run/github-runners)
4. [Share build boxes between machines](https://docs.packmule.run/share-build-boxes)
5. [Route CI across machines](https://docs.packmule.run/coordinator)

Reference: [commands](https://docs.packmule.run/commands),
[config](https://docs.packmule.run/config),
[security](https://docs.packmule.run/security),
[troubleshooting](https://docs.packmule.run/troubleshooting) and
[FAQ](https://docs.packmule.run/faq).

## Development

```sh
make test        # unit tests
make lint        # go vet and shellcheck
make build
make smoke       # opt-in end-to-end test with a real Lima build box (needs Python 3 and internet)
```

The guest side is two shell scripts in `internal/guest`. packmule installs them
into each VM and updates them when they change.

The docs pages are Markdown in `docs/pages`. The homepage is
`site/home/index.html`. To build and deploy both sites to Cloudflare, run
`npm install` and `npm run deploy` in `site/`, logged in with `cf auth login`.

## License

Apache License 2.0. See [LICENSE](LICENSE).
