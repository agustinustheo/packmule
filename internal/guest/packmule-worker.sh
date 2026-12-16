#!/bin/bash
# packmule-worker: runs one `packmule run` job in a build box, as the builder user.
#
#   packmule-worker init <mirror-id>...
#   packmule-worker run --checkout <id> --repo <mirror-id> --ref <ref> \
#     --snapshot <commit> --base <commit|-> --token <token> --prefix <dir> \
#     [--subs64 <list>] [--wait <seconds>] -- <base64 command>
#
# Exit codes before the job starts: 2 bad request, 75 worktree busy, 76 all
# slots busy, 77 this build box takes no new jobs, 78 checkout failed. After the
# start marker, the exit code is the exit code of the job.
set -euo pipefail
export LC_ALL=C
exec 3>&1
exec 1>&2

# The Git commands of this script must not run hooks from the checkout.
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/dev/null

state=$HOME/packmule
mirrors=$state/mirrors
worktrees=$state/worktrees
jobs=$HOME/.packmule/jobs
mkdir -p "$mirrors" "$worktrees" "$state/locks" "$jobs"

fail() {
  local code=$1
  shift
  printf 'packmule: %s\n' "$*" >&2
  exit "$code"
}

hex() { [[ $1 =~ ^[0-9a-f]{$2}$ ]]; }

safe_path() {
  [[ -n $1 && $1 != /* && $1 != .. && $1 != ../* && $1 != */../* && $1 != */.. ]]
}

if [[ ${1:-} == init ]]; then
  shift
  exec 6>"$state/locks/mirrors.lock"
  flock 6
  for id in "$@"; do
    hex "$id" 64 || fail 2 "mirror id '$id' is not valid"
    [[ -d $mirrors/$id.git ]] || git init --bare --quiet "$mirrors/$id.git"
  done
  exit 0
fi

[[ ${1:-} == run ]] || fail 2 "usage: packmule-worker init|run"
shift
checkout='' repo='' ref='' snapshot='' base='' token='' prefix='' subs64='' wait=60
while [[ $# -gt 0 ]]; do
  case $1 in
    --checkout) checkout=$2; shift 2 ;;
    --repo) repo=$2; shift 2 ;;
    --ref) ref=$2; shift 2 ;;
    --snapshot) snapshot=$2; shift 2 ;;
    --base) base=$2; shift 2 ;;
    --token) token=$2; shift 2 ;;
    --prefix) prefix=$2; shift 2 ;;
    --subs64) subs64=$2; shift 2 ;;
    --wait) wait=$2; shift 2 ;;
    --) shift; break ;;
    *) fail 2 "unknown worker argument '$1'" ;;
  esac
done
command64=${1:-}
hex "$checkout" 64 || fail 2 "checkout id is not valid"
hex "$repo" 64 || fail 2 "mirror id is not valid"
hex "$snapshot" 40 || fail 2 "snapshot commit is not valid"
hex "$token" 32 || fail 2 "job token is not valid"
[[ $ref == "refs/heads/job-$token" ]] || fail 2 "job ref is not valid"
[[ $base == - ]] || hex "$base" 40 || fail 2 "base commit is not valid"
[[ -z $prefix ]] || safe_path "$prefix" || fail 2 "directory '$prefix' is not inside the checkout"
[[ $command64 =~ ^[A-Za-z0-9+/=]+$ ]] || fail 2 "command is not valid"
[[ $wait =~ ^[0-9]{1,4}$ ]] || fail 2 "wait time is not valid"
command=$(printf '%s' "$command64" | base64 -d) || fail 2 "command is not valid"

sub_shas=() sub_mirrors=() sub_refs=() sub_bases=() sub_paths=()
if [[ -n $subs64 ]]; then
  while IFS=$'\t' read -r s_sha s_mirror s_ref s_base s_path; do
    [[ -n $s_sha ]] || continue
    hex "$s_sha" 40 && hex "$s_mirror" 64 && [[ $s_ref == "$ref"-* ]] && \
      { [[ $s_base == - ]] || hex "$s_base" 40; } && safe_path "$s_path" || fail 2 "submodule list is not valid"
    sub_shas+=("$s_sha") sub_mirrors+=("$s_mirror") sub_refs+=("$s_ref") sub_bases+=("$s_base") sub_paths+=("$s_path")
  done < <(printf '%s' "$subs64" | base64 -d)
fi

cleanup() {
  local i
  git -C "$mirrors/$repo.git" update-ref -d "$ref" 2>/dev/null || true
  for i in "${!sub_refs[@]}"; do
    git -C "$mirrors/${sub_mirrors[$i]}.git" update-ref -d "${sub_refs[$i]}" 2>/dev/null || true
  done
  rm -f "$jobs/$$"
}
trap cleanup EXIT

[[ -f /etc/packmule/paused ]] && fail 77 "this build box takes no new jobs now (its host is busy)."

slots=$(tr -dc '0-9' < /etc/packmule/slots 2>/dev/null || true)
[[ $slots =~ ^[1-9][0-9]*$ ]] || slots=1

slot_fd=
deadline=$((SECONDS + wait))
while :; do
  for ((slot = 1; slot <= slots; slot++)); do
    exec {fd}>"$state/locks/slot-$slot.lock"
    if flock -n "$fd"; then
      slot_fd=$fd
      break 2
    fi
    exec {fd}>&-
  done
  ((SECONDS < deadline)) || break
  sleep 2
done
[[ -n $slot_fd ]] || fail 76 "all $slots job slots are busy."
: > "$jobs/$$"

# One worktree for each checkout and slot, so jobs from one checkout run side by
# side and the next job reuses the build output of the last one.
lane=
for ((n = 1; n <= slots; n++)); do
  candidate=$checkout-$n
  exec {wfd}>"$state/locks/worktree-$candidate.lock"
  if flock -n "$wfd"; then
    lane=$candidate
    break
  fi
  exec {wfd}>&-
done
[[ -n $lane ]] || fail 75 "every worktree of this checkout is busy."

worktree=$worktrees/$lane
setup() {
  if [[ ! -d $worktree/.git ]]; then
    rm -rf "$worktree"
    git clone --quiet --no-checkout "$mirrors/$repo.git" "$worktree"
  fi
  git -C "$worktree" remote set-url origin "$mirrors/$repo.git"
  git -C "$worktree" fetch --quiet --force origin "$ref"
  git -C "$worktree" fetch --quiet --force --prune origin "+refs/tracking/$checkout/*:refs/remotes/*" || true
  git -C "$mirrors/$repo.git" gc --auto --quiet || true
  git -C "$worktree" reset --quiet --hard
  git -C "$worktree" clean -fdq
  git -C "$worktree" checkout --quiet --detach "$snapshot"
  if [[ $base != - ]]; then
    git -C "$worktree" reset --quiet --soft "$base"
  fi
  local i dir
  for i in "${!sub_paths[@]}"; do
    dir=$worktree/${sub_paths[$i]}
    if [[ ! -e $dir/.git ]]; then
      rm -rf "$dir"
      git clone --quiet --no-checkout "$mirrors/${sub_mirrors[$i]}.git" "$dir"
    fi
    git -C "$dir" remote set-url origin "$mirrors/${sub_mirrors[$i]}.git"
    git -C "$dir" fetch --quiet --force origin "${sub_refs[$i]}"
    git -C "$dir" reset --quiet --hard
    git -C "$dir" clean -fdq
    git -C "$dir" checkout --quiet --detach "${sub_shas[$i]}"
    if [[ ${sub_bases[$i]} != - ]]; then
      git -C "$dir" reset --quiet --soft "${sub_bases[$i]}"
    fi
  done
}
if ! setup; then
  fail 78 "cannot check out the snapshot in the build box. Nothing ran."
fi

cd "$worktree${prefix:+/$prefix}" || fail 78 "directory '$prefix' does not exist in the snapshot. Nothing ran."
printf 'packmule: running on %s, slot %s.\n' "$(hostname)" "$slot"
printf '__PACKMULE_STARTED_%s__\n' "$token"
exec 1>&3 3>&-
export PACKMULE_JOB=1
# The job runs in its own session. When the client goes away, ssh closes our
# standard input, and the watcher stops the whole job.
set +e
setsid bash -lc "$command" < /dev/null &
child=$!
# A background command without job control reads /dev/null, so the watcher gets
# the real standard input through fd 4. It must not hold stdout or stderr, or
# ssh would wait for it.
{
  cat <&4 > /dev/null 2>&1
  kill -TERM -- "-$child" 2>/dev/null
  sleep 10
  kill -KILL -- "-$child" 2>/dev/null
} 4<&0 < /dev/null > /dev/null 2>&1 &
watcher=$!
wait "$child"
status=$?
pkill -P "$watcher" 2>/dev/null
kill "$watcher" 2>/dev/null
exit "$status"
