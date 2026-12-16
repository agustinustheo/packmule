<h1 align="center">packmule</h1>

<p align="center">
  <img src="assets/packmule-hero.png" width="600" alt="A mule is lifted off the ground by a cart overloaded with CI, build and VM servers.">
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue" alt="License: Apache 2.0"></a>
  <img src="https://img.shields.io/badge/platform-macOS%20%7C%20Linux-black" alt="macOS and Linux">
  <img src="https://img.shields.io/badge/powered%20by-Lima%202.0%2B-00ADD8" alt="Powered by Lima 2.0+">
</p>

<p align="center"><b>Put your spare machines to work.</b><br>
<a href="https://packmule.run">packmule.run</a> · <a href="https://docs.packmule.run">Docs</a> · AI agents: <a href="https://docs.packmule.run/llms.txt">llms.txt</a></p>

packmule turns a spare Mac or Linux box into a small fleet of [Lima](https://lima-vm.io)
VMs for two jobs:

- **GitHub Actions runners.** Single-use runners that start when jobs wait and go away after one job.
- **Build boxes.** `packmule run -- make test` runs a command in a VM on a snapshot of your checkout, on this machine or another one.

Both pause when the machine is busy, so your laptop stays usable. No
Kubernetes, no public IP, no webhooks.

> [!CAUTION]
> Jobs run code on your hardware. Use packmule only for people and private
> repositories you trust. packmule refuses public repositories by default.

## Quick start

You need Lima 2.0 or newer and Go 1.27.5 or newer.

```sh
make build && export PATH="$PWD/bin:$PATH"
packmule init        # write ~/.config/packmule/packmule.yaml
packmule doctor      # check Lima, keys, ports and GitHub access
packmule up          # build the base image and start the VMs
packmule run -- hostname
```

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
