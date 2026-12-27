---
title: Step 5: Route CI across machines
step: 5
---

# Step 5: Route CI across machines

This step adds a coordinator that routes GitHub Actions jobs across multiple
packmule hosts and overflows to cloud runners (such as Blacksmith or
GitHub-hosted runners) when your fleet is full or offline.

Standalone runner pools (`coordinated: false`, the default) poll GitHub's job
queue on their own. Coordinated pools use the coordinator and the composite
routing action in [route/action.yml](https://github.com/agustinustheo/packmule/blob/v0.6.2/route/action.yml).
Both pool types can run side by side on the same host.

## Actions

### 1. Run the coordinator

Generate two **distinct** random tokens: one for `packmule agent` hosts and one
for GitHub Actions routing jobs. `packmule coordinator` refuses to start if
either token is missing or if both are identical.

```sh
export PACKMULE_COORDINATOR_AGENT_TOKEN="$(openssl rand -hex 32)"
export PACKMULE_COORDINATOR_ROUTER_TOKEN="$(openssl rand -hex 32)"

# Defaults to loopback (127.0.0.1:8787). Bind a Tailscale/WireGuard/LAN IP or
# pass --tls-cert / --tls-key when serving remote hosts and GitHub Actions.
packmule coordinator \
  --listen 127.0.0.1:8787 \
  --allow-repo owner/app \
  --host-ttl 45s \
  --reservation-ttl 10m
```

You can also pass `--agent-token-file` and `--router-token-file` to read tokens
from permission-restricted files instead of environment variables.

### 2. Opt a runner pool in on each agent host

Add the `coordinator` block and set `runner.coordinated: true` in
`~/.config/packmule/packmule.yaml`:

```yaml
coordinator:
  url: https://packmule-coord.example.ts.net   # or private network / reverse proxy URL
  token_env: PACKMULE_COORDINATOR_AGENT_TOKEN

pools:
  - name: runner
    kind: runner
    vms: {min: 0, max: 3}
    slots: 2
    idle_timeout: 15m
    runner:
      repo: owner/app
      labels: [packmule]
      coordinated: true
```

Give each host a unique `host.name`. Export `PACKMULE_COORDINATOR_AGENT_TOKEN`
on each agent host, run `packmule doctor` to verify, and start `packmule agent`.

### 3. Route jobs in GitHub Actions

Store the **router** token (never the agent token) in repository secrets as
`PACKMULE_ROUTER_TOKEN`. Store the coordinator URL in repository variables as
`PACKMULE_COORDINATOR_URL`.

The routing job needs Python 3 and network access to the coordinator URL. For a
private endpoint, connect the routing job to your private network first.
Loopback on a GitHub-hosted runner cannot reach your server.

Replace `COMMIT_SHA` below with a trusted revision containing the action. Keep
the routing job independent of pull request code. Grant the router token only to
trusted repositories, and never make it an unrestricted organization secret. The
caller supplies the repository name, so `--allow-repo` cannot authenticate a
workflow. Restrict organization runner groups separately.

```yaml
jobs:
  route:
    runs-on: ubuntu-latest
    outputs:
      runner: ${{ steps.pick.outputs.runner }}
      target: ${{ steps.pick.outputs.target }}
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
    runs-on: ${{ fromJSON(needs.route.outputs.runner) }}
    steps:
      - uses: actions/checkout@v4
      - run: make test
```

Request one reservation per downstream job. For a matrix, put the route and
build jobs in a reusable workflow and pass a distinct `job_key` for each leg.
Sharing one routing output across multiple builds leaves all but one waiting on
a single-use runner.

## What you should see

- `packmule doctor` confirms the agent can reach the coordinator.
- When a workflow runs, the `route` job reserves a free slot on an available host, waits for the JIT runner to come online, and passes its unique label to the `test` job.
- When all local hosts are full, busy, or offline, `packmule-preferred` immediately outputs `fallback_runner` so the `test` job runs in the cloud without waiting.

## How coordinated routing works

Each agent reports its capacity and active reservations to one coordinator. For
a coordinated pool, reservations replace GitHub queue polling. The coordinator
assigns one slot per request and prefers an idle slot on a running VM. Requests
with the same repository, run, attempt, and job key share one reservation.

Pool labels select which host can take the job. The agent asks GitHub for a JIT
runner with only the unique reservation label. Once GitHub reports the runner
online, the routing action returns that label as JSON and GitHub dispatches the
downstream job. The lease timer restarts at readiness so a slow boot still
leaves time for dispatch. The agent removes idle registrations after
cancellation or expiry while protecting running jobs.

When a job ends, the agent wipes its slot and unpacks the next runner right
away, in the background. The next reservation then only registers and starts
a runner, instead of waiting for the wipe of the last job's files, which takes
longest with `runner.keep_cache` on a slow disk. A reservation goes to a slot
that is already clean first, and waits for a slot that is being cleaned, while
the agent keeps sending heartbeats.

## Routing policies

The `policy` input controls fallback and retry behavior. Unknown values fail
immediately with a non-zero exit code.

| Policy | Behavior |
| --- | --- |
| `packmule-preferred` *(default)* | Reserves a packmule slot and waits up to `provision_timeout_seconds` for it to come online on GitHub. Overflows immediately to `fallback_runner` (no retry delay) when packmule is full, unreachable, or unconfigured. Cancels and overflows if provisioning times out. |
| `packmule-only` | Retries for local packmule capacity until `provision_timeout_seconds` elapses. Fails with a non-zero exit code if unavailable, misconfigured, or timed out. Never routes to an external runner. |
| `blacksmith-only` | Outputs `fallback_runner` as JSON right away. Makes no network calls and needs no coordinator URL or token secret. |

## Deployment limits

- **Choosing a policy.** Use `packmule-preferred` for ordinary CI, `packmule-only` when work must stay local, and `blacksmith-only` for jobs that need external capacity. The policy applies to the build job. The routing job itself still runs on the runner you specify, even for `packmule-only`.
- **Network and token isolation.** Use TLS or an encrypted private network. Keep agent and router tokens separate. Each router token grants access to every repository served by that coordinator, so run separate coordinators across trust boundaries and restrict `--allow-repo`.
- **Single in-memory coordinator.** Run one coordinator instance. It stores reservations in memory, so restarting it clears current assignments. Agents report capacity again and clean up idle registrations while running jobs continue. An agent goes stale after 45 seconds by default.
- **Cold boots and timeouts.** Cold boots can take longer than the default 90-second routing wait. Set `vms.min: 1` to keep a VM warm, or raise `provision_timeout_seconds` and `reservation_ttl_seconds` together. The action requests a 300-second lease by default, and the coordinator clamps leases to 30 to 900 seconds unless configured otherwise. For latency-sensitive jobs, set `warm_only: "true"` with `packmule-preferred` to overflow straight to `fallback_runner` when no running VM has an idle slot.
- **No mid-job fallback.** Fallback happens before the build is queued. If the chosen runner disappears after routing, GitHub cannot move that job to the fallback runner. Rerun the routing job along with the build to get a new reservation.

You have finished all five setup steps. See [Commands](commands.md) and [Config reference](config.md) for daily use.
