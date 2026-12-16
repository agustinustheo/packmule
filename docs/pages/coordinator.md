---
title: Step 5: Route CI across machines
step: 5
---

# Step 5: Route CI across machines

Standalone runner pools poll GitHub's job queue independently. When you run
multiple hosts or want immediate overflow to external runners (such as
Blacksmith) when your local fleet is full or offline, opt in to a **coordinated
runner pool** plus the composite routing action in [route/action.yml](https://github.com/agustinustheo/packmule/blob/main/route/action.yml).

Standalone pools (`coordinated: false`, the default) are unaffected and can
coexist on the same host alongside coordinated pools.

## How coordinated routing works

An agent reports capacity and active reservations to one coordinator. For a
coordinated pool, reservations replace queue polling. The coordinator assigns
one slot per request, preferring an idle slot on a running VM. Requests with
the same repository, run, attempt and job key share one reservation.

Pool labels select a host. The agent asks GitHub for a JIT runner with just
the unique reservation label. Once GitHub reports the runner online, the
action returns that label as JSON. GitHub assigns the downstream job. The
lease timer starts again at readiness so a slow boot leaves time for dispatch.
The agent removes idle registrations after cancellation or expiry and protects
running jobs.

## 1. Run the coordinator

Generate two **distinct** random tokens, one for `packmule agent` hosts and one for
GitHub Actions routing jobs (`packmule coordinator` refuses to start if they are
missing or identical):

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

## 2. Opt a runner pool in on each agent host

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

Give each host a unique `host.name`. Export `PACKMULE_COORDINATOR_AGENT_TOKEN` on the agent host, verify with
`packmule doctor`, and run `packmule agent`.

## 3. Route jobs in GitHub Actions

Store the **router** token (never the agent token) in repository secrets as
`PACKMULE_ROUTER_TOKEN` and the coordinator URL in repository variables as
`PACKMULE_COORDINATOR_URL`. The routing job needs Python 3 and network access
to that URL. For a private endpoint, connect the routing job to your private
network first. Loopback on a GitHub-hosted runner cannot reach your server.

Replace `COMMIT_SHA` below with a trusted revision containing the action.
Keep the routing job independent of pull request code. Grant the router
token only to trusted repositories. Never make it an unrestricted organization
secret. The caller supplies the repository name, so the allowlist cannot
authenticate a workflow. Restrict organization runner groups separately.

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

Request one reservation per downstream job. For a matrix, put the route
and build pair in a reusable workflow and pass a distinct `job_key` for
each leg. Sharing one output across multiple builds leaves all but one
waiting for a single-use runner.

## Routing policies

The `policy` input controls fallback and retry behavior. Unknown values are
rejected immediately with a non-zero exit code.

| Policy | Behavior |
| --- | --- |
| `packmule-preferred` *(default)* | Reserves a Packmule slot and waits up to `provision_timeout_seconds` for it to come online on GitHub. Immediately overflows to `fallback_runner` (no retry delay) when Packmule is full, unreachable, or unconfigured, and cancels + overflows if provisioning times out. |
| `packmule-only` | Retries for local Packmule capacity until `provision_timeout_seconds` elapses. Fails explicitly with a non-zero exit code if unavailable, misconfigured, or timed out—never routes to an external runner. |
| `blacksmith-only` | Immediately outputs `fallback_runner` as JSON. Makes no network calls and requires no coordinator URL or token secret. |

## Deployment limits

- Use `packmule-preferred` for ordinary CI. Choose `packmule-only` when work must
  stay local and `blacksmith-only` for jobs that need external capacity.
  The policy applies to the build. The routing job itself runs on the
  runner you specify, even for `packmule-only`.
- Use TLS or an encrypted private network. Keep tokens separate. Each router
  token grants access to every repository served by that coordinator. Use
  separate coordinators across trust boundaries and restrict `--allow-repo`.
- Run one coordinator. Its reservations are in memory. Restarting it loses
  assignments. Agents report capacity again and clean up idle registrations.
  Running jobs continue. An agent is stale after 45 seconds by default.
- Cold boots can exceed the default 90-second routing wait. Set `vms.min: 1`
  to keep a VM warm or increase `provision_timeout_seconds` and
  `reservation_ttl_seconds` together. The action requests a 300-second
  lease by default. The coordinator clamps requests to 30–900 seconds
  unless configured otherwise. For latency-sensitive jobs, set
  `warm_only: "true"` with `packmule-preferred` to go straight to Blacksmith
  when no running VM has an idle slot.
- Fallback happens before the build is queued. If the chosen runner disappears
  after routing, GitHub cannot switch that job to Blacksmith. Rerun the
  routing job along with the build to obtain a new reservation.
