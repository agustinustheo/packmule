---
title: Development
---

# Development

```sh
make test        # unit tests, including a fake build box that runs the real worker script
make lint        # go vet and shellcheck
make build
make smoke       # opt-in end-to-end test with a real Lima build box
```

Run `make smoke` from the checkout root on a host that meets the install
requirements and has Python 3. It needs internet access, two virtual CPUs,
2 GiB of VM memory, and disk space for a 12 GiB disk and its clone. Allow
several minutes for provisioning. The test creates a temporary home, a loopback
port, and a disposable Git checkout. It verifies that a job runs inside the VM,
receives modified and untracked files, skips ignored files, leaves the local
index intact, and returns the expected output and exit code.

The test removes its VMs and temporary files on exit. It prints the temporary
directory at startup and prints recovery instructions if cleanup fails. Lima
reuses cached OS downloads. No GitHub credentials or runner registrations are
needed.

The guest side consists of two shell scripts in `internal/guest`:
`packmule-guest` (runs as root to manage slots and settings) and
`packmule-worker` (runs build jobs). packmule installs both into each VM and
updates them when they change.

## Docs and homepage

The latest docs pages are Markdown files in `docs/pages`, and frozen docs for
past minor versions live in `docs/versions/<version>`. `site/build.mjs` builds
them into HTML for [docs.packmule.run](https://docs.packmule.run) and publishes
each latest page as Markdown, along with `llms.txt` and `llms-full.txt` for AI
agents. The homepage at [packmule.run](https://packmule.run) is
`site/home/index.html`, and the redirect page for `packmule.sh` and
`docs.packmule.sh` is `site/redirect/index.html`. All three deploy as static
Cloudflare Workers. The icon and the cover images that link previews show are
in `assets/`: `favicon.ico`, `icon-*.png` and `og-*.png`. To
deploy, log in with `cf auth login`, then run `npm ci` and `npm run deploy`
in `site/`.

