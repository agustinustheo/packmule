---
title: "Step 5: Route CI across machines"
step: 5
---

# Step 5: Route CI across machines

The optional coordinator routes CI across multiple hosts and overflows to cloud runners (Blacksmith or GitHub-hosted) when your fleet is full or offline. A small job in your workflow asks the coordinator for a runner over HTTP. Coordinated pools do not poll GitHub and can coexist with standalone pools.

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

Save the **router** token (never the agent token) in secret `PACKMULE_ROUTER_TOKEN` and the URL in variable `PACKMULE_COORDINATOR_URL`. The `route` job needs `curl`, `jq` and network access to the coordinator. It reserves a slot, waits up to 90 seconds for the runner, and uses the fallback runner in every other case:

```yaml
jobs:
  route:
    runs-on: ubuntu-latest
    outputs:
      runner: ${{ steps.pick.outputs.runner }}
      run_attempt: ${{ github.run_attempt }}
    steps:
      - id: pick
        env:
          URL: ${{ vars.PACKMULE_COORDINATOR_URL }}
          TOKEN: ${{ secrets.PACKMULE_ROUTER_TOKEN }}
          KEY: ${{ github.repository }}:${{ github.run_id }}:${{ github.run_attempt }}:test
          FALLBACK: blacksmith-4vcpu-ubuntu-2404
        run: |
          api() { curl -fsS --max-time 5 -H "Authorization: Bearer $TOKEN" "$@"; }
          state() { jq -r '.state // empty' <<<"$res" 2>/dev/null || true; }
          body=$(jq -nc --arg key "$KEY" --arg repo "$GITHUB_REPOSITORY" \
            '{idempotency_key: $key, repo: $repo, labels: ["self-hosted", "packmule"], ttl_seconds: 300}')
          res=$(api -d "$body" "$URL/v1/reservations") || res=
          deadline=$((SECONDS + 90))
          while [[ $(state) =~ ^(pending|provisioning)$ ]] && ((SECONDS < deadline)); do
            sleep 2
            next=$(api "$URL/v1/reservations/$(jq -r .id <<<"$res")") && res=$next
          done
          if [[ $(state) == ready ]]; then
            runner=$(jq -r .label <<<"$res")
          else
            runner=$FALLBACK
            api -d "{\"idempotency_key\": \"$KEY\"}" "$URL/v1/reservations/cancel-by-key" >/dev/null || true
          fi
          echo "runner=$runner" | tee -a "$GITHUB_OUTPUT"
  test:
    needs: route
    runs-on: ${{ github.run_attempt == needs.route.outputs.run_attempt && needs.route.outputs.runner || 'blacksmith-4vcpu-ubuntu-2404' }}
    steps:
      - uses: actions/checkout@v4
      - run: make test
```

Request one reservation per job, each with its own `KEY`. For a matrix, wrap `route` and the build in a reusable workflow with a different key per leg.

### Re-runs

The `runs-on` expression compares `github.run_attempt` with `needs.route.outputs.run_attempt`. That guard prevents stuck re-runs:

- **Re-run failed jobs** skips `route` and reuses its earlier outputs. Their single-use `packmule-res-*` label is already closed, so the guard sends the re-run straight to the fallback runner. Without the guard, the job waits in the queue for 24 hours.
- **Re-run all jobs** runs `route` again and gets a fresh packmule reservation.

### Keep the router safe

- Keep PR code out of `route`.
- Scope `PACKMULE_ROUTER_TOKEN` to trusted repos. Never make it an unrestricted org secret: `--allow-repo` is not caller auth.

## Coordinator requests

Send the router token as `Authorization: Bearer TOKEN`, and JSON bodies. An error reply has a `status` and an `error` field.

| Request | Replies |
| --- | --- |
| `POST /v1/reservations` | `201` with a new reservation, or `200` with the existing one for the same `idempotency_key`. `409` with `status: full` when no slot is free, or `status: conflict` when the key was used for a different request. `403` when `--allow-repo` does not list the repo. |
| `GET /v1/reservations/{id}` | `200` with the reservation, or `404`. Add `?wait=10s` (at most `25s`) to hold the reply until the state changes. |
| `POST /v1/reservations/{id}/cancel` | `200` with the reservation, `409` when its job runs or has ended, or `404`. |
| `POST /v1/reservations/cancel-by-key` | The same. The body has only the `idempotency_key`. Use it when the reply with the `id` got lost. |

A reservation request has these fields:

| Field | Value |
| --- | --- |
| `idempotency_key` | Required. Up to 128 letters, digits and `_.:/@-`. |
| `repo` | Required. `owner/name`. |
| `labels` | Required. 1 to 50 labels that the pool must have. |
| `ttl_seconds` | How long the reservation lasts, clamped to `30`–`900`. The default is `--reservation-ttl`. |
| `warm_only` | `true` reserves only idle slots of running VMs. |

The reply has the `id`, the `state` and the single-use `label` for `runs-on`. Use the label only when the state is `ready`. The state goes from `pending` to `provisioning`, `ready`, `running` and `completed`, or ends as `failed`, `expired` or `cancelled`.

## How it works

Agents report free slots to the coordinator. A routed job goes through three steps:

1. `route` reserves one matching slot. The coordinator ranks hosts by `host.preference` first (higher wins; default `0`). Within the same preference, it prefers slots with warm caches for the current `runner.warm` files, then other idle slots of running VMs, then VMs that must start.
2. The agent registers a JIT runner with that unique label.
3. Once the runner is online on GitHub, the lease restarts and the state becomes `ready`.

When the job ends, the agent wipes its slot and unpacks the next runner in the background right away. That helps with `runner.keep_cache` on a slow disk.

Reservations prefer clean slots. They wait on slots that are still cleaning, while heartbeats continue. Cancelled or expired idle reservations clean up without interrupting running jobs.

## Limits

- **Run one coordinator.** Its state is in memory. A restart clears reservations, and running jobs finish. Agents go stale after `45s`.
- **Cold boots can exceed 90s.** Pick one of these:
  - Keep `vms.min: 1`.
  - Set `warm_only` to `true`, to overflow when no warm slot is free.
  - Raise the 90 second deadline in `route` and `ttl_seconds` together.
- **Fallback happens before dispatch.** If a host disappears during a job, the job fails. [Re-run such jobs automatically](github-runners.md#re-run-jobs-when-a-host-disappears) on the fallback runner.
- **Protect the coordinator.** Use TLS or a private network. Restrict `--allow-repo` and org runner groups. Isolate teams on separate coordinators.
