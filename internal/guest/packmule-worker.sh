#!/bin/bash
# packmule-worker: runs one `packmule run` job in a build box, as builder.
# Exit codes before job starts: 2 bad request, 75 worktree busy, 76 all slots
# busy, 77 paused, 78 checkout failed, 79 dependency setup failed.
set -euo pipefail
export LC_ALL=C
exec 3>&1
exec 1>&2

fail() { local code=$1; shift; printf 'packmule: %s\n' "$*" >&2; exit "$code"; }
hex() { [[ $1 =~ ^[0-9a-f]{$2}$ ]]; }
safe_path() { [[ -n $1 && $1 != /* && $1 != .. && $1 != ../* && $1 != */../* && $1 != */.. ]]; }

# Internal entrypoint inside `systemd-run --user --scope` (runs before mkdirs).
if [[ ${1:-} == _scope ]]; then
  exec 1>&3 3>&-
  token=${2:-} stats=${3:-} started=${4:-} cmd=${5:-}
  hex "$token" 32 || fail 2 "job token is not valid"
  : > "$started"
  printf '__PACKMULE_STARTED_%s__\n' "$token" >&2
  set +e
  (
    printf '50\n' > /proc/self/oom_score_adj 2>/dev/null || true
    exec setsid bash -lc "$cmd" < /dev/null
  ) &
  jpid=$!
  trap 'kill -TERM -- "-$jpid" 2>/dev/null || kill -TERM "$jpid" 2>/dev/null || true' TERM INT
  wait "$jpid"
  rc=$?
  ((rc > 128)) && wait "$jpid" 2>/dev/null || true
  cg=''
  if [[ -r /proc/self/cgroup ]]; then
    while IFS=: read -r hid _ cpath; do
      [[ $hid == 0 ]] && { cg=$cpath; break; }
    done < /proc/self/cgroup
  fi
  peak='' cgroup_oom=0 oom_kill=0
  if [[ -n $cg ]]; then
    [[ -r /sys/fs/cgroup$cg/memory.peak ]] && IFS= read -r peak < "/sys/fs/cgroup$cg/memory.peak" || true
    if [[ -r /sys/fs/cgroup$cg/memory.events ]]; then
      while read -r ev val _; do
        case $ev in
          oom) [[ $val =~ ^[0-9]+$ ]] && cgroup_oom=$val ;;
          oom_kill) [[ $val =~ ^[0-9]+$ ]] && oom_kill=$val ;;
        esac
      done < "/sys/fs/cgroup$cg/memory.events"
    fi
  fi
  printf 'peak=%s\ncgroup_oom=%s\noom_kill=%s\n' "${peak:-}" "$cgroup_oom" "$oom_kill" > "$stats" 2>/dev/null || true
  exit "$rc"
fi

export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/dev/null
state=$HOME/packmule
mirrors=$state/mirrors
worktrees=$state/worktrees
jobs=$HOME/.packmule/jobs
mkdir -p "$mirrors" "$worktrees" "$state/locks" "$state/used" "$state/setup" "$state/stats" "$jobs"

paused_msg() {
  local why=''
  [[ -r /etc/packmule/paused ]] && IFS= read -r why < /etc/packmule/paused || true
  why=${why:0:120}; why=${why//[^a-zA-Z0-9 ,.:%-]/}
  if [[ -n $why ]]; then
    printf 'this build box takes no new jobs now (its host is busy: %s).' "$why"
  else
    printf 'this build box takes no new jobs now (its host is busy).'
  fi
}

read_slots() {
  local s=''
  [[ -r /etc/packmule/slots ]] && IFS= read -r s < /etc/packmule/slots || true
  s=${s//[^0-9]/}
  [[ $s =~ ^[1-9][0-9]*$ ]] || s=1
  printf '%s' "$s"
}

init_mirrors() {
  exec 6>"$state/locks/mirrors.lock"
  flock 6
  local id
  for id in "$@"; do
    hex "$id" 64 || fail 2 "mirror id '$id' is not valid"
    [[ -d $mirrors/$id.git ]] || git init --bare --quiet "$mirrors/$id.git"
  done
  exec 6>&-
}

if [[ ${1:-} == init ]]; then
  shift
  init_mirrors "$@"
  exit 0
fi

# Fast pre-push admission check + mirror init in one SSH call: avoids pushing
# git objects to paused or full build boxes, and skips git push completely when
# every mirror already holds the requested commit(s) (printing HAVE).
if [[ ${1:-} == check ]]; then
  shift
  [[ -f /etc/packmule/paused ]] && fail 77 "$(paused_msg)"
  slots=$(read_slots)
  free=0
  for ((slot = 1; slot <= slots; slot++)); do
    exec {fd}>"$state/locks/slot-$slot.lock"
    if flock -n "$fd"; then
      free=1
      exec {fd}>&-
      break
    fi
    exec {fd}>&-
  done
  ((free)) || fail 76 "all $slots job slots are busy."
  spec64=''
  if [[ ${1:-} == --spec64 ]]; then
    spec64=$2
    shift 2
  fi
  init_mirrors "$@"
  if [[ -n $spec64 ]]; then
    have_all=1
    have_any=0
    while IFS=$'\t' read -r m_id m_ref m_sha; do
      [[ -n $m_id ]] || continue
      hex "$m_id" 64 && hex "$m_sha" 40 || fail 2 "check spec is not valid"
      have_any=1
      if ! git -C "$mirrors/$m_id.git" cat-file -e "$m_sha^{commit}" 2>/dev/null; then
        have_all=0
        break
      fi
    done < <(printf '%s' "$spec64" | base64 -d)
    if ((have_all && have_any)); then
      printf 'HAVE\n' >&3
      exit 0
    fi
  fi
  printf 'NEED\n' >&3
  exit 0
fi

[[ ${1:-} == run ]] || fail 2 "usage: packmule-worker init|check|run"
shift
checkout='' repo='' ref='' snapshot='' base='' token='' prefix='' subs64='' setup64='' refs64='' wait=60 mem_arg='' mem_set=0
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
    --refs64) refs64=$2; shift 2 ;;
    --wait) wait=$2; shift 2 ;;
    --memory) mem_arg=$2; mem_set=1; shift 2 ;;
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
if ((mem_set)); then [[ $mem_arg =~ ^[0-9]{1,15}$ ]] || fail 2 "memory limit is not valid"; fi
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

ref_entries=()
if [[ -n $refs64 ]]; then
  while IFS=$'\t' read -r m_id m_ref m_sha; do
    [[ -n $m_id ]] || continue
    hex "$m_id" 64 && hex "$m_sha" 40 || fail 2 "ref spec is not valid"
    [[ $m_ref != *..* ]] || fail 2 "ref spec is not valid"
    case $m_ref in
      "$ref"|"$ref"-*|"refs/keep/$checkout"|"refs/keep/$checkout"-*|"refs/tracking/$checkout/"*) ;;
      *) fail 2 "ref spec '$m_ref' is not allowed" ;;
    esac
    ref_entries+=("$m_id"$'\t'"$m_ref"$'\t'"$m_sha")
  done < <(printf '%s' "$refs64" | base64 -d)
fi

prune() {
  local keep=$((slots + 1)) dir name t pfd count=0
  ((keep >= 6)) || keep=6
  for dir in "$worktrees"/*; do
    if [[ -d $dir ]]; then count=$((count + 1)); fi
  done
  ((count > keep)) || return 0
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
stats_file=$state/stats/$token
started_file=$state/stats/$token.started
cleanup() {
  local i
  rm -f "$jobs/$$" "$stats_file" "$started_file"
  export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/dev/null
  git -C "$mirrors/$repo.git" update-ref -d "$ref" 2>/dev/null || true
  for i in "${!sub_refs[@]}"; do
    git -C "$mirrors/${sub_mirrors[$i]}.git" update-ref -d "${sub_refs[$i]}" 2>/dev/null || true
  done
  if [[ -n $lane ]]; then
    git -C "$mirrors/$repo.git" gc --auto --quiet 2>/dev/null || true
    prune
  fi
}
trap cleanup EXIT

[[ -f /etc/packmule/paused ]] && fail 77 "$(paused_msg)"
slots=$(read_slots)

slot_fd=
deadline=$((SECONDS + wait))
while :; do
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
  sleep 0.2
done
[[ -n $slot_fd ]] || fail 76 "all $slots job slots are busy."
: > "$jobs/$$"

for ((n = 1; n <= slots; n++)); do
  candidate=$checkout-$n
  exec {wfd}>"$state/locks/worktree-$candidate.lock"
  if flock -n "$wfd"; then lane=$candidate; break; fi
  exec {wfd}>&-
done
[[ -n $lane ]] || fail 75 "every worktree of this checkout is busy."
touch "$state/used/$lane"

worktree=$worktrees/$lane
if ((${#ref_entries[@]})); then
  export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/dev/null
  for entry in "${ref_entries[@]}"; do
    IFS=$'\t' read -r m_id m_ref m_sha <<< "$entry"
    git -C "$mirrors/$m_id.git" update-ref "$m_ref" "$m_sha" || fail 78 "cannot update mirror ref in the build box. Nothing ran."
  done
fi

sync_repo() {
  local dir=$1 mirror=$2 r=$3 snap=$4 b=$5 tracking=${6:-} fresh=0
  if [[ ! -e $dir/.git ]]; then
    rm -rf "$dir"
    [[ -z $tracking ]] || rm -rf "$state/setup/$lane"
    git clone --quiet --no-checkout "$mirror" "$dir" || return
    fresh=1
  fi
  if ! git -C "$dir" cat-file -e "$snap^{commit}" 2>/dev/null; then
    git -C "$dir" fetch --quiet --force "$mirror" "$r" || return
  fi
  if [[ -n $tracking ]]; then
    local m_refs d_refs
    m_refs=$(git -C "$mirror" for-each-ref --format='%(refname:lstrip=3) %(objectname)' "refs/tracking/$checkout" 2>/dev/null || true)
    d_refs=$(git -C "$dir" for-each-ref --format='%(refname:lstrip=2) %(objectname)' refs/remotes 2>/dev/null || true)
    [[ $m_refs == "$d_refs" ]] || git -C "$dir" fetch --quiet --force --prune "$mirror" "$tracking" || true
  fi
  ((fresh)) || git -C "$dir" clean -fdq || return
  if ((!fresh)) && [[ $b == - || $b == "$snap" ]]; then
    local git_dir
    git_dir=$(git -C "$dir" rev-parse --absolute-git-dir 2>/dev/null || true)
    if [[ -n $git_dir && ! -e $git_dir/index.lock ]] &&
      [[ $(git -C "$dir" rev-parse --abbrev-ref HEAD 2>/dev/null || true) == HEAD ]] &&
      [[ $(git -C "$dir" rev-parse HEAD 2>/dev/null || true) == "$snap" ]] &&
      git -C "$dir" diff-index --quiet --ignore-submodules=none HEAD 2>/dev/null; then
      return 0
    fi
  fi
  git -C "$dir" checkout --quiet --force --detach "$snap" || return
  [[ $b == - ]] || git -C "$dir" reset --quiet --soft "$b" || return
}

setup() {
  sync_repo "$worktree" "$mirrors/$repo.git" "$ref" "$snapshot" "$base" "+refs/tracking/$checkout/*:refs/remotes/*" || return
  local ident
  ident=$(git -C "$worktree" config --get-regexp '^user\.(name|email)$' 2>/dev/null || true)
  [[ $ident == *user.name* ]] || git -C "$worktree" config user.name packmule || return
  [[ $ident == *user.email* ]] || git -C "$worktree" config user.email packmule@localhost || return
  local i
  for i in "${!sub_paths[@]}"; do
    sync_repo "$worktree/${sub_paths[$i]}" "$mirrors/${sub_mirrors[$i]}.git" "${sub_refs[$i]}" "${sub_shas[$i]}" "${sub_bases[$i]}" || return
  done
}
setup || fail 78 "cannot check out the snapshot in the build box. Nothing ran."

export COREPACK_ENABLE_DOWNLOAD_PROMPT=0
export npm_config_side_effects_cache=false pnpm_config_side_effects_cache=false
if mountpoint -q "$state" 2>/dev/null; then
  export npm_config_store_dir=$state/pnpm-store pnpm_config_store_dir=$state/pnpm-store
fi
node_setup='' node_use='' nvmrc_file=''
if [[ -s $HOME/.nvm/nvm.sh ]]; then
  search_dir=$worktree
  [[ -z $prefix ]] || search_dir=$worktree/$prefix
  while :; do
    if [[ -f $search_dir/.nvmrc ]]; then
      nvmrc_file=$search_dir/.nvmrc
      break
    fi
    [[ $search_dir == "$worktree" || $search_dir == / ]] && break
    search_dir=${search_dir%/*}
  done
  if [[ -n $nvmrc_file ]]; then
    nvm_want=''
    IFS= read -r nvm_want < "$nvmrc_file" || true
    nvm_want=${nvm_want%%#*}
    nvm_want=${nvm_want//[[:space:]]/}
    # Fast path: for a concrete numeric version already installed under nvm, pick
    # the highest matching semver and prepend its bin dir without sourcing nvm.sh.
    nvm_bin=''
    if [[ $nvm_want =~ ^[vV]?[0-9]+(\.[0-9]+){0,2}$ && -d $HOME/.nvm/versions/node ]]; then
      nvm_ver=${nvm_want#[vV]}
      nvm_match=$(
        for cand in "$HOME/.nvm/versions/node/v${nvm_ver}" "$HOME/.nvm/versions/node/v${nvm_ver}."*; do
          if [[ -x $cand/bin/node ]]; then printf '%s\n' "$cand"; fi
        done | sort -V | tail -n 1
      )
      if [[ -n $nvm_match ]]; then nvm_bin=$nvm_match/bin; fi
    fi
    if [[ -n $nvm_bin ]]; then
      node_setup="export PATH=\"$nvm_bin:\$PATH\" && { corepack enable > /dev/null 2>&1 || true; } && "
      node_use="export PATH=\"$nvm_bin:\$PATH\"; "
    else
      node_setup='. "$HOME/.nvm/nvm.sh" && nvm install > /dev/null && { corepack enable > /dev/null 2>&1 || true; } && '
      node_use='{ . "$HOME/.nvm/nvm.sh" && nvm use --silent; } > /dev/null 2>&1; '
    fi
  fi
fi

if [[ -n $setup_cmd ]]; then
  pathspecs=()
  for f in "${setup_inputs[@]}"; do pathspecs+=(":(glob)$f"); done
  inputs=''
  if ((${#pathspecs[@]})); then
    inputs=$(git -C "$worktree" ls-files -s -- "${pathspecs[@]}") || fail 78 "cannot read the setup inputs. Nothing ran."
  fi
  hash=$(printf '%s\0%s\0%s' "${nvmrc_file:+nvm:}$setup_cmd" "$inputs" "$([[ -n $nvmrc_file ]] && cat "$nvmrc_file" 2>/dev/null || true)" | sha256sum | cut -c1-64)
  marker=$state/setup/$lane
  need=1
  if [[ -f $marker && $(<"$marker") == "$hash" ]]; then
    need=
    for f in "${setup_outputs[@]}"; do [[ -e $worktree/$f ]] || need=1; done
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

now_ms() {
  local t
  t=$(date +%s%3N 2>/dev/null || true)
  if [[ $t =~ ^[0-9]+$ ]]; then printf '%s\n' "$t"; else printf '%s\n' "$((SECONDS * 1000))"; fi
}

fmt_elapsed() {
  local ms=$1 s
  ((ms >= 0)) || ms=0
  if ((ms < 60000)); then
    local tenths=$(((ms + 50) / 100))
    printf '%d.%ds' "$((tenths / 10))" "$((tenths % 10))"
  else
    s=$((ms / 1000))
    if ((s < 3600)); then printf '%dm%ds' "$((s / 60))" "$((s % 60))"
    else printf '%dh%02dm%02ds' "$((s / 3600))" "$(((s % 3600) / 60))" "$((s % 60))"; fi
  fi
}

fmt_bytes() {
  local b=$1
  if ((b >= 1073741824)); then
    local tenths=$(((b * 10 + 536870912) / 1073741824))
    printf '%d.%dGiB' "$((tenths / 10))" "$((tenths % 10))"
  elif ((b >= 1048576)); then
    printf '%dMiB' "$(((b + 524288) / 1048576))"
  else
    printf '%dKiB' "$(((b + 512) / 1024))"
  fi
}

cfg_mem=0
if [[ -r /etc/packmule/job_memory ]]; then
  raw_mem=$(<"/etc/packmule/job_memory")
  raw_mem=${raw_mem//[^0-9]/}
  if [[ $raw_mem =~ ^[0-9]{1,15}$ ]]; then cfg_mem=$raw_mem; fi
fi
mem_limit=$cfg_mem
if ((mem_set)); then
  if ((cfg_mem > 0)) && ((mem_arg == 0 || mem_arg > cfg_mem)); then
    printf 'packmule: capping --memory to this build box'\''s %s job_memory limit.\n' "$(fmt_bytes "$cfg_mem")"
    mem_limit=$cfg_mem
  else
    mem_limit=$mem_arg
  fi
fi

uid=$(id -u)
runtime_dir=${XDG_RUNTIME_DIR:-/run/user/$uid}
user_bus=${DBUS_SESSION_BUS_ADDRESS:-unix:path=$runtime_dir/bus}
unit=packmule-job-$token.scope
use_scope=0 mem_delegated=0
if command -v systemd-run >/dev/null 2>&1 && [[ -S $runtime_dir/bus ]]; then
  use_scope=1
  user_cg=/sys/fs/cgroup/user.slice/user-${uid}.slice/user@${uid}.service
  if [[ -w $user_cg/cgroup.subtree_control ]] && grep -qw memory "$user_cg/cgroup.controllers" 2>/dev/null; then mem_delegated=1; fi
fi

mem_enforced=0
if ((mem_limit > 0)); then
  if ((use_scope && mem_delegated)); then mem_enforced=$mem_limit
  else printf 'packmule: warning: cannot enforce %s memory limit (systemd user memory cgroup is unavailable).\n' "$(fmt_bytes "$mem_limit")"; fi
fi

cd "$worktree${prefix:+/$prefix}" || fail 78 "directory '$prefix' does not exist in the snapshot. Nothing ran."
printf 'packmule: running on %s, slot %s.\n' "$(hostname)" "$slot"
exec 1>&3 3>&-
unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0
export PACKMULE_JOB=1
start_ms=$(now_ms)

start_watcher() {
  local target_pid=$1 scope_unit=${2:-} steps=${PACKMULE_CANCEL_GRACE_STEPS:-20}
  {
    exec {slot_fd}>&- {wfd}>&-
    bg=''
    trap '[[ -n $bg ]] && kill "$bg" 2>/dev/null; exit 0' TERM
    cat <&4 > /dev/null 2>&1 &
    bg=$!
    wait "$bg"
    trap '' TERM
    [[ -n $scope_unit ]] && XDG_RUNTIME_DIR=$runtime_dir DBUS_SESSION_BUS_ADDRESS=$user_bus systemctl --user stop "$scope_unit" > /dev/null 2>&1 || true
    kill -TERM -- "-$target_pid" 2>/dev/null; kill -TERM "$target_pid" 2>/dev/null
    for ((i = 0; i < steps; i++)); do
      if ! kill -0 -- "-$target_pid" 2>/dev/null && ! kill -0 "$target_pid" 2>/dev/null; then exit 0; fi
      [[ -n $scope_unit ]] && XDG_RUNTIME_DIR=$runtime_dir DBUS_SESSION_BUS_ADDRESS=$user_bus systemctl --user stop "$scope_unit" > /dev/null 2>&1 || true
      sleep 0.5
    done
    kill -KILL -- "-$target_pid" 2>/dev/null; kill -KILL "$target_pid" 2>/dev/null
  } 4<&0 < /dev/null > /dev/null 2>&1 &
  watcher=$!
}

set +e
ran_scoped=0 status=0
if ((use_scope)); then
  sr_args=(--user --scope --quiet --collect "--unit=$unit" -p MemoryAccounting=yes -p TimeoutStopSec=10s)
  ((mem_enforced > 0)) && sr_args+=(-p "MemoryMax=$mem_enforced" -p MemorySwapMax=0)
  (
    exec {slot_fd}>&- {wfd}>&-
    exec env XDG_RUNTIME_DIR="$runtime_dir" DBUS_SESSION_BUS_ADDRESS="$user_bus" \
      systemd-run "${sr_args[@]}" -- "$0" _scope "$token" "$stats_file" "$started_file" "$node_use$command"
  ) &
  child=$!
  start_watcher "$child" "$unit"
  wait "$child"; status=$?
  kill "$watcher" 2>/dev/null; wait "$watcher" 2>/dev/null
  XDG_RUNTIME_DIR=$runtime_dir DBUS_SESSION_BUS_ADDRESS=$user_bus systemctl --user stop "$unit" > /dev/null 2>&1 || true
  if [[ -f $started_file ]]; then
    ran_scoped=1
  else
    printf 'packmule: warning: systemd scope could not start (exit %s); running without scope isolation.\n' "$status" >&2
    ((mem_enforced > 0)) && { printf 'packmule: warning: cannot enforce %s memory limit (systemd user scope failed).\n' "$(fmt_bytes "$mem_enforced")" >&2; mem_enforced=0; }
    rm -f "$stats_file"
    start_ms=$(now_ms)
  fi
fi

if ((!ran_scoped)); then
  printf '__PACKMULE_STARTED_%s__\n' "$token" >&2
  ( exec {slot_fd}>&- {wfd}>&-; exec setsid bash -lc "$node_use$command" < /dev/null ) &
  child=$!
  start_watcher "$child" ""
  wait "$child"; status=$?
  kill "$watcher" 2>/dev/null; wait "$watcher" 2>/dev/null
fi

peak='' cgroup_oom=0 oom_kill=0
if [[ -r $stats_file ]]; then
  while IFS='=' read -r k v; do
    case $k in
      peak) [[ $v =~ ^[0-9]+$ ]] && peak=$v ;;
      cgroup_oom) [[ $v =~ ^[0-9]+$ ]] && cgroup_oom=$v ;;
      oom_kill|oom) [[ $v =~ ^[0-9]+$ ]] && oom_kill=$v ;;
    esac
  done < "$stats_file"
fi
elapsed=$(fmt_elapsed "$(($(now_ms) - start_ms))")
summary="packmule: finished in $elapsed"
[[ -n $peak ]] && summary+=", peak memory $(fmt_bytes "$peak")"
if ((oom_kill > 0)); then
  kw='kills'; ((oom_kill == 1)) && kw='kill'
  if ((cgroup_oom > 0 && mem_enforced > 0)); then
    if ((status != 0)); then summary+=" (OOM killed at $(fmt_bytes "$mem_enforced") limit)"
    else summary+=" (hit $(fmt_bytes "$mem_enforced") memory limit; $oom_kill OOM $kw)"; fi
  elif ((status != 0)); then
    if ((mem_enforced > 0)); then summary+=" (OOM killed by VM; limit $(fmt_bytes "$mem_enforced"))"
    else summary+=" (OOM killed)"; fi
  else
    if ((mem_enforced > 0)); then summary+=" ($oom_kill OOM $kw by VM; limit $(fmt_bytes "$mem_enforced"))"
    else summary+=" ($oom_kill OOM $kw)"; fi
  fi
elif ((mem_enforced > 0)); then
  if [[ -z $peak && $status -eq 137 ]]; then summary+=" (killed, exit 137; limit $(fmt_bytes "$mem_enforced"))"
  else summary+=" (limit $(fmt_bytes "$mem_enforced"))"; fi
fi
printf '%s.\n' "$summary" >&2 || true
exit "$status"
