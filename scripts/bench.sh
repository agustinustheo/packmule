#!/usr/bin/env bash
# Benchmark one packmule binary on this host with a temporary build box.
#
# The run uses its own HOME, state directory, config, pool name and port, so
# it never touches the live agent, its VMs or its cache disks. It deletes its
# VM and base image at the end, also after an error.
#
# Usage:
#   scripts/bench.sh --packmule BIN --repo DIR [--commit SHA] [--out FILE]
#                    [--runs 2] [--overhead-runs 5] [--port 2399]
#
# BIN is the packmule binary to test. DIR is a local clone of the code to
# build; the script clones it again, so DIR does not change. The results go
# to FILE as tab-separated rows, and the full output goes to FILE.log.
#
# Environment: BENCH_BACKEND (incus or lima; the default is incus on Linux
# and lima on macOS), BENCH_INCUS_POOL and BENCH_INCUS_NETWORK (Incus only),
# BENCH_CPUS (2), BENCH_MEMORY (4GiB), BENCH_DISK (30GiB), BENCH_NODE (from
# .nvmrc), BENCH_INSTALL (the install command).
#
# Bash 3.2 compatible, because macOS ships it.
set -euo pipefail
export LC_ALL=C

packmule='' repo='' commit='' out='' runs=2 overhead_runs=5 port=2399
while (($#)); do
  case $1 in
    --packmule) packmule=$2; shift 2 ;;
    --repo) repo=$2; shift 2 ;;
    --commit) commit=$2; shift 2 ;;
    --out) out=$2; shift 2 ;;
    --runs) runs=$2; shift 2 ;;
    --overhead-runs) overhead_runs=$2; shift 2 ;;
    --port) port=$2; shift 2 ;;
    -h|--help) sed -n '2,21p' "$0"; exit 0 ;;
    *) echo "bench: unknown argument: $1" >&2; exit 2 ;;
  esac
done
[[ -n $packmule && -n $repo ]] || { echo "bench: --packmule and --repo are required" >&2; exit 2; }
packmule=$(cd "$(dirname "$packmule")" && pwd)/$(basename "$packmule")
repo=$(cd "$repo" && pwd)
[[ -x $packmule ]] || { echo "bench: $packmule is not executable" >&2; exit 2; }
commit=$(git -C "$repo" rev-parse "${commit:-HEAD}")
if [[ $(git -C "$repo" rev-parse --is-shallow-repository) == true ]]; then
  echo "bench: $repo is a shallow clone; packmule run cannot push from it. Run git -C $repo fetch --unshallow" >&2
  exit 2
fi
version=$("$packmule" version)
host=$(hostname -s)
case $(uname -s) in
  Linux) backend=${BENCH_BACKEND:-incus} ;;
  Darwin) backend=${BENCH_BACKEND:-lima} ;;
  *) echo "bench: unsupported OS" >&2; exit 2 ;;
esac
[[ $(uname -s) == Linux && $backend == lima ]] && { echo "bench: use Incus on Linux" >&2; exit 2; }
out=${out:-$PWD/bench-$host-${version:0:7}.tsv}
log=$out.log
: > "$log"

now() { perl -MTime::HiRes=time -e 'printf "%.3f\n", time'; }
say() { printf '%s\n' "$*" | tee -a "$log" >&2; }

# Keep downloaded OS images; isolate everything else.
export XDG_CACHE_HOME="${XDG_CACHE_HOME:-$HOME/.cache}"
work=$(mktemp -d /tmp/pmbench.XXXXXX)
real_home=$HOME
export HOME="$work" XDG_STATE_HOME="$work/state" XDG_CONFIG_HOME="$work/config"
export PACKMULE_CONFIG="$work/packmule.yaml"
export GIT_CONFIG_NOSYSTEM=1
unset LIMA_HOME GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
pm() { "$packmule" --config "$PACKMULE_CONFIG" "$@"; }

cleanup() {
  local code=$?
  cd /tmp
  local t0 t1
  t0=$(now)
  if pm destroy --yes bench >> "$log" 2>&1; then
    t1=$(now)
    row destroy 1 "$(awk -v a="$t0" -v b="$t1" 'BEGIN{printf "%.1f", b-a}')" '' '' ''
    rm -rf "$work"
  else
    echo "bench: cleanup failed. Kept $work. Retry: HOME=$work XDG_STATE_HOME=$work/state $packmule --config $PACKMULE_CONFIG destroy --yes bench" >&2
    code=1
  fi
  exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# row WORKLOAD RUN WALL_S JOB PNPM PEAK
printf 'version\thost\tbackend\tworkload\trun\twall_s\tjob\tpnpm\tpeak\n' > "$out"
row() { printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "${version:0:7}" "$host" "$backend" "$@" >> "$out"; }

git clone -q --shared --no-checkout "$repo" "$work/src"
git -C "$work/src" checkout -q --detach "$commit"
node=${BENCH_NODE:-$(tr -d ' v\n' < "$work/src/.nvmrc" 2>/dev/null || echo 22)}
pnpm_spec=$(sed -n 's/.*"packageManager": *"\(pnpm@[^"]*\)".*/\1/p' "$work/src/package.json" | head -n 1)
install=${BENCH_INSTALL:-pnpm install --frozen-lockfile}

{
  echo "host:"
  echo "  name: bench-$host"
  echo "  backend: $backend"
  echo "  reserve_memory: 1GiB"
  echo "  max_cpu_percent: 100"
  if [[ $backend == incus ]]; then
    echo "incus:"
    echo "  storage_pool: ${BENCH_INCUS_POOL:-default}"
    echo "  network: ${BENCH_INCUS_NETWORK:-incusbr0}"
  fi
  cat <<YAML
remote: {local: true, fallback: fail, timeout: 10m}
pools:
  - name: bench
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 1
    cpus: ${BENCH_CPUS:-2}
    memory: ${BENCH_MEMORY:-4GiB}
    disk: ${BENCH_DISK:-30GiB}
    egress: internet
    packages: [build-essential, ca-certificates, curl, git, jq, python3, unzip, zip]
    provision: |
      su - builder -c 'curl -fsSL https://raw.githubusercontent.com/nvm-sh/nvm/v0.40.3/install.sh | bash && . ~/.nvm/nvm.sh && nvm install $node && corepack enable && corepack prepare ${pnpm_spec:-pnpm@10} --activate'
      for f in /home/builder/.nvm/versions/node/v$node/bin/*; do ln -sf "\$f" /usr/local/bin/; done
    buildbox: {listen: 127.0.0.1, port: $port}
YAML
} > "$PACKMULE_CONFIG"

case $(uname -s) in
  Linux) mem=$(awk '/MemAvailable/ {printf "%.1fGiB", $2/1048576}' /proc/meminfo) ;;
  Darwin) mem=$(memory_pressure -Q 2>/dev/null | awk -F': ' '/free percentage/ {print $2 " free"}') ;;
esac
say "bench: packmule $version, $backend on $host, code $commit"
say "bench: node $node, ${pnpm_spec:-pnpm}, memory before the run: $mem"
say "bench: work directory $work (real HOME $real_home)"

# timed NAME RUN CMD...: run CMD, record wall time, and parse the job summary.
timed() {
  local name=$1 n=$2 t0 t1 o code=0
  shift 2
  o=$work/last.out
  t0=$(now)
  "$@" > "$o" 2>&1 || code=$?
  t1=$(now)
  cat "$o" >> "$log"
  local wall job pnpm peak
  wall=$(awk -v a="$t0" -v b="$t1" 'BEGIN{printf "%.1f", b-a}')
  job=$(sed -n 's/^packmule: finished in \([^,.]*[0-9.]*s\).*/\1/p' "$o" | tail -n 1)
  pnpm=$(sed -n 's/^Done in \(.*\) using pnpm.*/\1/p' "$o" | tail -n 1)
  peak=$(sed -n 's/^packmule: finished in .*, peak memory \([0-9.]*[KMG]iB\).*/\1/p' "$o" | tail -n 1)
  row "$name" "$n" "$wall" "$job" "$pnpm" "$peak"
  say "bench: $name #$n: wall ${wall}s, job ${job:--}, pnpm ${pnpm:--}, peak ${peak:--}, exit $code"
  return "$code"
}

# running: print how many VMs of the bench pool run.
running() { pm status --json | python3 -c 'import json,sys; print(sum(p["running"] for p in json.load(sys.stdin)["pools"] if p["name"] == "bench"))'; }
need_vm() {
  [[ $(running) -ge 1 ]] || { say "bench: $1 left no running bench VM; the run is not valid. See $log"; exit 1; }
}

# Stamp each line of `packmule up` to split base build, clone and boot.
up_stamped() {
  pm up 2>&1 | perl -MTime::HiRes=time -ne 'printf "%.3f %s", time, $_' | tee -a "$log" > "$work/up.out"
}
t0=$(now)
up_stamped
t1=$(now)
awk -v t0="$t0" -v t1="$t1" '
  /packmule-bench-base: base image is ready/ { base = $1 }
  /packmule-bench-1: creating from the base image/ { cs = $1 }
  /packmule-bench-1: starting/ { st = $1 }
  /packmule-bench-1: ready/ { rd = $1 }
  END {
    if (base) printf "base_build\t%.1f\n", base - t0
    if (cs && st) printf "clone\t%.1f\n", st - cs
    if (st && rd) printf "boot\t%.1f\n", rd - st
    printf "up_total\t%.1f\n", t1 - t0
  }' "$work/up.out" > "$work/up.tsv"
need_vm "packmule up"
while IFS=$'\t' read -r k v; do row "$k" 1 "$v" '' '' ''; say "bench: $k ${v}s"; done < "$work/up.tsv"

cd "$work/src"
run() { pm run --fallback fail --timeout 10m --no-setup -- bash -lc "$1"; }

timed first_run 1 run true
timed install_empty 1 run "$install"
i=1; while ((i <= runs)); do timed install_warm "$i" run "rm -rf node_modules && $install --prefer-offline"; i=$((i + 1)); done
i=1; while ((i <= runs)); do timed install_noop "$i" run "$install --prefer-offline"; i=$((i + 1)); done
i=1; while ((i <= runs)); do timed format_check "$i" run 'pnpm run format:check'; i=$((i + 1)); done
i=1; while ((i <= runs)); do timed lint_rules_test "$i" run 'pnpm run lint:rules:test'; i=$((i + 1)); done

i=1; while ((i <= overhead_runs)); do timed run_true "$i" run true; i=$((i + 1)); done
i=1; while ((i <= overhead_runs)); do timed status "$i" pm status; i=$((i + 1)); done
i=1; while ((i <= overhead_runs)); do timed up_noop "$i" pm up; i=$((i + 1)); done
timed down 1 pm down bench
# `down` pins the pool to 0 VMs; `scale bench=auto` lifts the pin, so `up` starts it.
restart() { pm scale bench=auto && pm up; }
timed up_from_stopped 1 restart
need_vm "packmule up after packmule down"
timed run_after_start 1 run true
say "bench: results in $out"
