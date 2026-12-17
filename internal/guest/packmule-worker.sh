#!/bin/bash
# packmule-worker: runs one `packmule run` job in a build box, as the builder user.
#
#   packmule-worker init <mirror-id>...
#   packmule-worker run --checkout <id> --repo <mirror-id> --ref <ref> \
#     --snapshot <commit> --base <commit|-> --token <token> --prefix <dir> \
#     [--subs64 <list>] [--setup64 <spec>] [--wait <seconds>] -- <base64 command>
#
# Exit codes before the job starts: 2 bad request, 75 worktree busy, 76 all
# slots busy, 77 this build box takes no new jobs, 78 checkout failed, 79
# dependency setup failed. After the start marker, the exit code is the exit
# code of the job.
set -euo pipefail
export LC_ALL=C
exec 3>&1
exec 1>&2

# The Git commands of this script must not run hooks from the checkout. The
# setup step and the job run without this override.
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/dev/null

state=$HOME/packmule
mirrors=$state/mirrors
worktrees=$state/worktrees
jobs=$HOME/.packmule/jobs
mkdir -p "$mirrors" "$worktrees" "$state/locks" "$state/used" "$state/setup" "$jobs"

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
checkout='' repo='' ref='' snapshot='' base='' token='' prefix='' subs64='' setup64='' wait=60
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
    --setup64) setup64=$2; shift 2 ;;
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

setup_cmd='' setup_inputs=() setup_outputs=()
if [[ -n $setup64 ]]; then
  while IFS=$'\t' read -r kind value; do
    case $kind in
      cmd) setup_cmd=$(printf '%s' "$value" | base64 -d) || fail 2 "setup command is not valid" ;;
      in) safe_path "$value" || fail 2 "setup input '$value' is not inside the checkout"; setup_inputs+=("$value") ;;
      out) safe_path "$value" || fail 2 "setup output '$value' is not inside the checkout"; setup_outputs+=("$value") ;;
      '') ;;
      *) fail 2 "setup spec is not valid" ;;
    esac
  done < <(printf '%s' "$setup64" | base64 -d)
  [[ -n $setup_cmd ]] || fail 2 "setup spec has no command"
fi

# Keep the most recently used worktrees, at least one more than the slots, and
# delete older ones that no job holds.
prune() {
  local keep=$((slots + 1)) dir name t pfd
  ((keep >= 6)) || keep=6
  for dir in "$worktrees"/*; do
    [[ -d $dir ]] || continue
    name=${dir##*/}
    t=$(stat -c %Y "$state/used/$name" 2>/dev/null || stat -c %Y "$dir")
    printf '%s %s\n' "$t" "$name"
  done | sort -rn | tail -n +$((keep + 1)) | while read -r t name; do
    [[ $name != "$lane" ]] || continue
    exec {pfd}>"$state/locks/worktree-$name.lock"
    if flock -n "$pfd"; then
      rm -rf "${worktrees:?}/$name" "$state/used/$name" "$state/setup/$name"
    fi
    exec {pfd}>&-
  done
}

lane=''
cleanup() {
  local i
  rm -f "$jobs/$$"
  export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/dev/null
  git -C "$mirrors/$repo.git" update-ref -d "$ref" 2>/dev/null || true
  for i in "${!sub_refs[@]}"; do
    git -C "$mirrors/${sub_mirrors[$i]}.git" update-ref -d "${sub_refs[$i]}" 2>/dev/null || true
  done
  if [[ -n $lane ]]; then
    # git gc --auto may go on in the background: it must not hold the slot
    # and worktree locks or the ssh output.
    (
      exec {slot_fd}>&- {wfd}>&- 3>&-
      git -C "$mirrors/$repo.git" gc --auto --quiet
    ) < /dev/null > /dev/null 2>&1 || true
    prune > /dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

# The paused file holds why the host takes no new work, if the host said so.
paused_msg() {
  local why
  why=$(head -c 120 /etc/packmule/paused 2>/dev/null | tr -cd 'a-zA-Z0-9 ,.:%-' || true)
  if [[ -n $why ]]; then
    printf 'this build box takes no new jobs now (its host is busy: %s).' "$why"
  else
    printf 'this build box takes no new jobs now (its host is busy).'
  fi
}
[[ -f /etc/packmule/paused ]] && fail 77 "$(paused_msg)"

slots=$(tr -dc '0-9' 2>/dev/null < /etc/packmule/slots || true)
[[ $slots =~ ^[1-9][0-9]*$ ]] || slots=1

slot_fd=
deadline=$((SECONDS + wait))
while :; do
  # The host may pause the build box while this job waits for a slot.
  [[ -f /etc/packmule/paused ]] && fail 77 "$(paused_msg)"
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
touch "$state/used/$lane"

worktree=$worktrees/$lane
sync_repo() {
  local dir=$1 mirror=$2 r=$3 snap=$4 b=$5 tracking=${6:-}
  local fresh=0
  # setup runs in `if !`, where set -e does not apply: return on each error.
  if [[ ! -e $dir/.git ]]; then
    rm -rf "$dir"
    [[ -z $tracking ]] || rm -rf "$state/setup/$lane"
    git clone --quiet --no-checkout "$mirror" "$dir" || return
    fresh=1
  fi
  git -C "$dir" fetch --quiet --force "$mirror" "$r" || return
  if [[ -n $tracking ]]; then
    # The tracking refs only help tools that compare branches.
    git -C "$dir" fetch --quiet --force --prune "$mirror" "$tracking" || true
  fi
  if ((!fresh)); then
    git -C "$dir" clean -fdq || return
  fi
  git -C "$dir" checkout --quiet --force --detach "$snap" || return
  if [[ $b != - ]]; then
    git -C "$dir" reset --quiet --soft "$b" || return
  fi
}

setup() {
  sync_repo "$worktree" "$mirrors/$repo.git" "$ref" "$snapshot" "$base" "+refs/tracking/$checkout/*:refs/remotes/*" || return
  # Tools that make commits in the job, such as a snapshot with commit-tree,
  # need an identity. Keep one the build box already has.
  local ident
  ident=$(git -C "$worktree" config --get-regexp '^user\.(name|email)$' 2>/dev/null || true)
  [[ $ident == *user.name* ]] || git -C "$worktree" config user.name packmule || return
  [[ $ident == *user.email* ]] || git -C "$worktree" config user.email packmule@localhost || return
  local i
  for i in "${!sub_paths[@]}"; do
    sync_repo "$worktree/${sub_paths[$i]}" "$mirrors/${sub_mirrors[$i]}.git" "${sub_refs[$i]}" "${sub_shas[$i]}" "${sub_bases[$i]}" || return
  done
}
if ! setup; then
  fail 78 "cannot check out the snapshot in the build box. Nothing ran."
fi

# Corepack must not stop at a download prompt. When the build box has nvm and
# the checkout has a .nvmrc, the setup installs that Node version and the job
# uses it.
export COREPACK_ENABLE_DOWNLOAD_PROMPT=0
# All slots share the builder's pnpm store: a native module that one job built
# for another target, such as Electron, must not reach other worktrees through
# the store's side-effects cache. pnpm 11 and later read only the pnpm_config_
# name, pnpm 10 and earlier the npm_config_ one.
export npm_config_side_effects_cache=false pnpm_config_side_effects_cache=false
node_setup='' node_use=''
if [[ -s $HOME/.nvm/nvm.sh && -f $worktree/.nvmrc ]]; then
  node_setup='. "$HOME/.nvm/nvm.sh" && nvm install > /dev/null && { corepack enable > /dev/null 2>&1 || true; } && '
  node_use='{ . "$HOME/.nvm/nvm.sh" && nvm use --silent; } > /dev/null 2>&1; '
fi

# The dependency setup runs again only when its command or an input file
# changed, or an output is missing. The index holds the snapshot, so the blob
# ids of the inputs stand for their content.
if [[ -n $setup_cmd ]]; then
  pathspecs=()
  for f in "${setup_inputs[@]}"; do
    pathspecs+=(":(glob)$f")
  done
  inputs=''
  if ((${#pathspecs[@]})); then
    inputs=$(git -C "$worktree" ls-files -s -- "${pathspecs[@]}") || fail 78 "cannot read the setup inputs. Nothing ran."
  fi
  hash=$(printf '%s\0%s\0%s' "$node_setup$setup_cmd" "$inputs" "$(cat "$worktree/.nvmrc" 2>/dev/null || true)" | sha256sum | cut -c1-64)
  marker=$state/setup/$lane
  need=1
  if [[ -f $marker && $(cat "$marker") == "$hash" ]]; then
    need=
    for f in "${setup_outputs[@]}"; do
      [[ -e $worktree/$f ]] || need=1
    done
  fi
  if [[ -n $need ]]; then
    rm -f "$marker"
    printf 'packmule: setting up dependencies: %s\n' "$setup_cmd"
    if ! (exec {slot_fd}>&- {wfd}>&- && cd "$worktree" && unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 &&
      PACKMULE_SETUP=1 bash -lc "$node_setup$setup_cmd" < /dev/null); then
      fail 79 "dependency setup failed: $setup_cmd. Nothing ran. Fix the setup or its inputs, or skip it with --no-setup."
    fi
    printf '%s\n' "$hash" > "$marker"
  fi
fi

cd "$worktree${prefix:+/$prefix}" || fail 78 "directory '$prefix' does not exist in the snapshot. Nothing ran."
printf 'packmule: running on %s, slot %s.\n' "$(hostname)" "$slot"
printf '__PACKMULE_STARTED_%s__\n' "$token"
exec 1>&3 3>&-
unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0
export PACKMULE_JOB=1
# The job runs in its own session. When the client goes away, ssh closes our
# standard input, and the watcher stops the whole job.
set +e
(
  exec {slot_fd}>&- {wfd}>&-
  exec setsid bash -lc "$node_use$command" < /dev/null
) &
child=$!
# A background command without job control reads /dev/null, so the watcher gets
# the real standard input through fd 4. It must not hold stdout or stderr, or
# ssh would wait for it, and must not hold the slot or worktree lock FDs.
{
  exec {slot_fd}>&- {wfd}>&-
  bg=''
  trap '[[ -n $bg ]] && kill "$bg" 2>/dev/null; exit 0' TERM
  cat <&4 > /dev/null 2>&1 &
  bg=$!
  wait "$bg"
  # The client went away. Stop every process of the job, also after its
  # first process ended, before the worker lets the locks go.
  trap '' TERM
  kill -TERM -- "-$child" 2>/dev/null
  for _ in {1..20}; do
    kill -0 -- "-$child" 2>/dev/null || exit 0
    sleep 0.5
  done
  kill -KILL -- "-$child" 2>/dev/null
} 4<&0 < /dev/null > /dev/null 2>&1 &
watcher=$!
wait "$child"
status=$?
kill "$watcher" 2>/dev/null
wait "$watcher" 2>/dev/null
exit "$status"
