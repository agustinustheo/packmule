# Agent instructions

packmule is a Go CLI that runs Lima VM pools: GitHub runner pools, build
boxes for `packmule run`, and an optional coordinator. Read `README.md` and
`docs/pages/index.md` first.

## Build and test

```sh
make test    # go test ./...
make lint    # go vet, shellcheck of scripts/smoke.sh, scripts/bench.sh and the guest scripts, Vale
make build   # bin/packmule
```

Run `make test` and `make lint` before each commit. CI runs the same checks.
The guest scripts in `internal/guest/*.sh` run inside the VMs:
`packmule-guest.sh` as root, `packmule-worker.sh` as the build box user
`builder`. Keep them shellcheck-clean, and keep their exit codes (2, 75, 76, 77, 78, 79) and
the `configure` keys compatible. A new host must work with an old guest until
the agent installs the new guest scripts, and the other way around.

## Rules for changes

- Standard behavior goes into packmule. Add a config option only when hosts
  really need different values. Prefer a fixed, documented default.
- A config field, a flag or a behavior change needs a test and a docs change
  in the same pull request.
- Do not change the on-disk state layout (`host.state_dir`, the Lima home and
  the guest files in `/etc/packmule` and `/var/lib/packmule`) without a
  migration. Running hosts upgrade in place.

## Docs

The docs site is [docs.packmule.run](https://docs.packmule.run). Its sources:

- `docs/pages/*.md`: the latest docs. They describe `main`.
- `docs/versions/vX.Y/*.md`: frozen docs for each released minor series. Each
  describes the last patch release of that series. Do not change them,
  except to fix a mistake about that version.
- `docs/pages/changelog.md`: one section per release, and `Unreleased (main)`
  at the top.
- `docs/llms.txt`: the index for agents. Add new pages to it and to `NAV` in
  `site/build.mjs`.

When you change behavior, a config field, a flag or a message, update
`docs/pages` and add a line to `Unreleased (main)` in the changelog, in the
same pull request. Build the site to check it: `cd site && npm ci && npm run
build` (it fails on a broken internal link).

## Releases

Make few releases. Group the changes of a piece of work into one release
instead of a release per fix.

Version numbers: a new config field, flag or behavior is a minor release
(v0.4.0). A fix only is a patch release (v0.4.1).

Every release must update the docs site. Do these steps in this order:

1. On `main`, rename `Unreleased (main)` in `docs/pages/changelog.md` to the
   new version, and add an empty `Unreleased (main)` section above it.
2. Freeze the docs of the new release, because `docs/pages` describes it
   only until the next change lands on `main`:
   - Minor release (vX.Y.0): copy `docs/pages/*.md` except `changelog.md` and
     `benchmarks.md` to a new `docs/versions/vX.Y/`. In its `index.md`, add
     `range: vX.Y.0` to the front matter and the "Covers packmule ..." notice
     at the top, as in the other versions.
   - Patch release (vX.Y.Z): copy the changed pages (not `changelog.md` or
     `benchmarks.md`) from `docs/pages` to `docs/versions/vX.Y/`, and update
     `range:` and the notice in its `index.md` (for example `vX.Y.0-vX.Y.Z`).
   - Both: in `docs/versions/vX.Y/install.md`, pin the `go install` command
     to `@vX.Y.Z` and the release link to `releases/tag/vX.Y.Z`, as in the
     other versions.
3. Commit, push, and wait for CI to pass on `main`.
4. Tag: `git tag -a vX.Y.Z -m "packmule vX.Y.Z"` and `git push origin vX.Y.Z`.
   The Release workflow builds the archives and checksums. Check that
   `gh release view vX.Y.Z` lists 4 archives and `checksums.txt`.
5. Index the module:
   `GOPROXY=https://proxy.golang.org go list -m github.com/agustinustheo/packmule@vX.Y.Z`
   and `curl -X POST https://pkg.go.dev/fetch/github.com/agustinustheo/packmule@vX.Y.Z`.
6. Check that the Site workflow deployed `main` (or run `cd site && npm ci && npm run deploy` manually). Then open
   docs.packmule.run and check that the changelog shows the new version.

## Commits

- One commit message is one sentence that says what changed and why. Read
  `git log -10 --format=%s` for the style.
- Do not add a `Co-Authored-By` line or any other attribution line.
- Commit or push only when the user tells you to.

## Prose lint

Run Vale on each Markdown file that you add or change:
`vale --config=.github/vale/vale.ini <files>`. The rules are in
`.github/vale/styles/Plain`. Fix every error before you finish. A
warning is advice: fix it when the plain version reads better. `make lint`
and CI fail on any Vale error in `README.md`, `AGENTS.md` and `docs/pages`.

Vale checks words, not structure. Also:

- Write prose. Use a list only for real lists, such as steps or options.
- Do not end a section with a summary of that section.
- Delete a sentence that only repeats the sentence before it.
- Use a heading only for a section longer than a few sentences.
- If a rule flags correct text, such as a product name, tell the user. Do not
  add a Vale ignore comment.
