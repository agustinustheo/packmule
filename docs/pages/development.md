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
2 GiB of VM memory and space for a 12 GiB disk and its clone. Allow several
minutes for provisioning. The test uses a temporary home, a loopback port
and a disposable Git checkout. It checks that a job runs inside the VM,
receives modified and untracked files, skips ignored files, leaves the
local index intact and returns the correct output and exit code.

The test removes its VMs and temporary files on exit. It prints the temporary
directory at startup and recovery instructions if cleanup fails. Lima can
reuse cached OS downloads. No GitHub credentials or runner registrations
are needed.

The guest side is two shell scripts in `internal/guest`: `packmule-guest` (root,
manages slots and settings) and `packmule-worker` (runs build jobs). packmule
installs them into each VM and updates them when they change.

## Docs and homepage

The docs pages are Markdown files in `docs/pages`. `site/build.mjs` turns them
into HTML for [docs.packmule.run](https://docs.packmule.run), and also publishes
each page as Markdown, `llms.txt` and `llms-full.txt` for agents. The homepage
at [packmule.run](https://packmule.run) is `site/home/index.html`. Both are
static Cloudflare Workers. To deploy, run `npm install` and `npm run deploy` in
`site/`, logged in with `cf auth login`.

