---
title: Development
---

# Development

```sh
make test    # unit tests (includes fake build box running real worker script)
make lint    # go vet, shellcheck and Vale (prose lint of the docs)
make build   # bin/packmule
make smoke   # opt-in end-to-end test with a real Lima build box
```

Guest scripts in `internal/guest` auto-update inside VMs: `packmule-guest.sh` (root: slots, firewall, runners) and `packmule-worker.sh` (`builder`: `packmule run` jobs).

## Smoke test

`make smoke` tests a real Lima VM with no GitHub credentials. It needs install prerequisites, Python 3, internet, 2 vCPUs, 2 GiB RAM, and space for a 12 GiB disk plus clone (takes several minutes; OS images are cached). It verifies modified/untracked files, ignored files, intact local index, output, and exit code, then cleans up (printing recovery steps on failure).

## Docs and site

- `docs/pages/*.md`: latest docs (`main`), built to [docs.packmule.run](https://docs.packmule.run) plus `.md`, `llms.txt`, `llms-full.txt`.
- `docs/versions/vX.Y/*.md`: frozen docs per minor release.
- `site/home/index.html`, `site/redirect/index.html`, `assets/`: homepage ([packmule.run](https://packmule.run)), `packmule.sh` redirects, icons, and OG images.

Pushes to `main` touching `docs/`, `site/`, or `assets/` auto-deploy all three Cloudflare Workers via `.github/workflows/site.yml` (requires the `CLOUDFLARE_API_TOKEN` repository secret). To deploy manually:

```sh
cd site && cf auth login && npm ci && npm run deploy
```
