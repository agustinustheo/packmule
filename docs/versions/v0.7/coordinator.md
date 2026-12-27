---
title: "Step 5: Route CI across machines"
step: 5
---

# Step 5: Route CI across machines

The optional coordinator routes CI across multiple hosts and overflows to cloud runners (Blacksmith or GitHub-hosted) when your fleet is full or offline. Coordinated pools use [route/action.yml](https://github.com/agustinustheo/packmule/blob/v0.7.2/route/action.yml) instead of GitHub polling and can coexist with standalone pools.

## 1. Start the coordinator

Use two **distinct** tokens (`--agent-token-file` / `--router-token-file` also work); matching or missing tokens fail startup:

```sh
export PACKMULE_COORDINATOR_AGENT_TOKEN="$(openssl rand -hex 32)"
export PACKMULE_COORDINATOR_ROUTER_TOKEN="$(openssl rand -hex 32)"

# Bind a private IP or add --tls-cert / --tls-key for remote callers.
packmule coordinator \
  --listen 127.0.0.1:8787 \
  --allow-repo owner/app \
  --host-ttl 45s \
  --reservation-ttl 10m
```

## 2. Configure each agent host

Add `coordinator` and `runner.coordinated: true` to `packmule.yaml`, give each host a unique `host.name`, export `PACKMULE_COORDINATOR_AGENT_TOKEN`, check with `packmule doctor`, and run `packmule agent`:

```yaml
coordinator:
  url: https://packmule-coord.example.ts.net
  token_env: PACKMULE_COORDINATOR_AGENT_TOKEN
pools:
  - name: runner
    kind: runner
    vms: {min: 0, max: 3}
    slots: 2
    idle_timeout: 15m
    runner: {repo: owner/app, labels: [packmule], coordinated: true}
```

## 3. Route jobs in GitHub Actions

Save the **router** token (never the agent token) in secret `PACKMULE_ROUTER_TOKEN` and the URL in variable `PACKMULE_COORDINATOR_URL`. The `route` job needs Python 3 and network access to the coordinator.

```yaml
jobs:
  route:
    runs-on: ubuntu-latest
    outputs:
      runner: ${{ steps.pick.outputs.runner }}
      target: ${{ steps.pick.outputs.target }}
      run_attempt: ${{ steps.pick.outputs.run_attempt }}
    steps:
      - id: pick
        uses: agustinustheo/packmule/route@COMMIT_SHA
        with:
          policy: packmule-preferred
          coordinator_url: ${{ vars.PACKMULE_COORDINATOR_URL }}
          coordinator_token: ${{ secrets.PACKMULE_ROUTER_TOKEN }}
          labels: self-hosted,packmule
          fallback_runner: blacksmith-4vcpu-ubuntu-2404
          provision_timeout_seconds: "90"
  test:
    needs: route
    runs-on: ${{ github.run_attempt == needs.route.outputs.run_attempt && fromJSON(needs.route.outputs.runner) || 'blacksmith-4vcpu-ubuntu-2404' }}
    steps:
      - uses: actions/checkout@v4
      - run: make test
```

Comparing `github.run_attempt` with `needs.route.outputs.run_attempt` prevents stuck re-runs. When you click **Re-run failed jobs**, GitHub Actions skips `route` and reuses its earlier outputs, whose single-use `packmule-res-*` label is already closed. With `packmule-preferred`, that guard sends the re-run straight to the fallback runner instead of waiting in the queue for 24 hours. **Re-run all jobs** re-runs `route` and gets a fresh packmule reservation. Pin `route@` to a commit from `v0.7.2` or later before adding this guard; older commits leave `run_attempt` empty and route every job to the fallback. Match the value after `||` to `fallback_runner`, wrapping JSON arrays in `fromJSON(...)`. With `policy: packmule-only`, keep `runs-on: ${{ fromJSON(needs.route.outputs.runner) }}` without an external fallback and use **Re-run all jobs** instead.

Pin `COMMIT_SHA`, keep PR code out of `route`, and scope `PACKMULE_ROUTER_TOKEN` to trusted repos (never an unrestricted org secret; `--allow-repo` is not caller auth). Request one reservation per job; for a matrix, wrap `route` + build in a reusable workflow with a unique `job_key` per leg.

## How it works and policies

Agents report free slots to the coordinator. `route` reserves one matching slot (preferring warm VMs; identical `(repo, run, attempt, job_key)` calls reuse one reservation). The agent registers a JIT runner with that unique label; once online on GitHub, the lease restarts and `route` outputs the label. Cancelled or expired idle reservations clean up without interrupting running jobs.

When a job ends, the agent wipes its slot and unpacks the next runner in the background right away (helpful with `runner.keep_cache` on a slow disk). Reservations prefer clean slots and wait on cleaning ones while heartbeats continue.

| Policy | Behavior (unknown policies fail non-zero) |
| --- | --- |
| `packmule-preferred` *(default)* | Reserves a local slot and waits `provision_timeout_seconds`. Overflows to `fallback_runner` immediately if full/unreachable/unconfigured, or on timeout. |
| `packmule-only` | Retries until `provision_timeout_seconds`, then fails non-zero. Never overflows. |
| `blacksmith-only` | Outputs `fallback_runner` immediately with no coordinator calls or secrets. |

The policy governs the build job; `route` still runs on its own `runs-on`.

## Limits

Run one coordinator: state is in-memory, so restarts clear reservations while running jobs finish (agents go stale after `45s`). Cold boots can exceed 90s; keep `vms.min: 1`, set `warm_only: "true"` with `packmule-preferred` to overflow when no warm slot is free, or raise `provision_timeout_seconds` and `reservation_ttl_seconds` together (default lease `300s`, clamped to `30s`–`900s`). Fallback happens before dispatch; if a runner vanishes mid-flight, rerun both `route` and the build. Use TLS or a private network, restrict `--allow-repo` and org runner groups, and isolate teams on separate coordinators.
