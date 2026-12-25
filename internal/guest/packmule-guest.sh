#!/bin/bash
# packmule-guest: root VM management script invoked by the host.
set -euo pipefail
export LC_ALL=C

etc=/etc/packmule
lib=/var/lib/packmule
dist=/opt/actions-runner-dist
homes=/home
systemd_dir=/run/systemd/system
lima_agent=/etc/systemd/system/lima-guestagent.service
mounts_file=/proc/mounts

die() { printf 'packmule-guest: %s\n' "$*" >&2; exit 1; }

read_file() {
  local v=''
  [[ -r $1 ]] && IFS= read -r v < "$1" || true
  printf '%s' "$v"
}

slot_count() {
  local n
  n=$(read_file "$etc/slots")
  n=${n//[^0-9]/}
  [[ $n =~ ^[1-9][0-9]*$ ]] || n=1
  printf '%s\n' "$n"
}

kind() {
  local k
  k=$(read_file "$etc/kind")
  printf '%s\n' "${k:-unknown}"
}

valid_slot() { [[ $1 =~ ^[1-9][0-9]?$ ]] || die "slot '$1' is not a number from 1 to 99"; }

has_proc() {
  id "$1" >/dev/null 2>&1 || return 1
  pgrep -u "$1" -f "$2" >/dev/null 2>&1
}

builder_jobs() {
  local dir=/home/builder/.packmule/jobs count=0 f pid
  if [[ -d $dir ]]; then
    for f in "$dir"/*; do
      [[ -e $f ]] || continue
      pid=${f##*/}
      if [[ $pid =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null; then
        count=$((count + 1))
      else
        rm -f "$f"
      fi
    done
  fi
  printf '%s\n' "$count"
}

cmd_status() {
  local slots paused=0 ready=0 balloon=0 k f feat rver settings
  slots=$(slot_count)
  k=$(kind)
  [[ -f $etc/paused ]] && paused=1
  [[ -f /run/packmule/ready ]] && ready=1
  for f in /sys/bus/virtio/drivers/virtio_balloon/virtio*/features; do
    if [[ -r $f ]]; then
      feat=$(<"$f")
      if [[ ${feat:5:1} == 1 ]]; then balloon=1; break; fi
    fi
  done
  rver=$(read_file "$dist/version")
  settings=$(read_file "$etc/settings")
  settings=${settings//[^0-9a-f]/}
  printf 'kind=%s slots=%s paused=%s ready=%s runner_version=%s version=%s settings=%s balloon=%s\n' \
    "$k" "$slots" "$paused" "$ready" "${rver:-none}" '@VERSION@' "${settings:-none}" "$balloon"
  if [[ $k == buildbox ]]; then
    printf 'jobs=%s\n' "$(builder_jobs)"
    return 0
  fi
  local slot user listener worker used ran clean locked runner_id started puser pargs stamp warm wf wraw
  local -A listeners=() workers=()
  while read -r puser pargs; do
    case $puser in
      runner[0-9]*)
        if [[ $pargs == *Runner.Listener* ]]; then listeners[$puser]=1; fi
        if [[ $pargs == *Runner.Worker* ]]; then workers[$puser]=1; fi
        ;;
    esac
  done < <(ps -eo user:32=,args= 2>/dev/null || true)
  stamp=$(clean_stamp)
  local cache_mnt=''
  if [[ -r $etc/cache_disk ]]; then
    IFS= read -r cache_mnt < "$etc/cache_disk" || true
    [[ -n $cache_mnt ]] && mountpoint -q "$cache_mnt" 2>/dev/null || cache_mnt=''
  fi
  for ((slot = 1; slot <= slots; slot++)); do
    user=runner$slot
    listener=${listeners[$user]:-0}
    worker=${workers[$user]:-0}
    used=0 ran=0 clean=0 locked=0
    [[ -f $lib/slot-$slot.used ]] && used=1
    slot_clean "$slot" "$stamp" && clean=1
    if [[ -e $lib/locks/slot-$slot ]] && ! flock -n "$lib/locks/slot-$slot" true 2>/dev/null; then
      locked=1
    fi
    [[ -f $homes/$user/runner.log ]] && grep -q 'Running job:' "$homes/$user/runner.log" 2>/dev/null && ran=1
    runner_id=$(read_file "$lib/slot-$slot.runner-id"); runner_id=${runner_id//[^0-9]/}
    started=$(read_file "$lib/slot-$slot.started"); started=${started//[^0-9]/}
    if [[ -n $cache_mnt ]]; then wf=$cache_mnt/warm/runner$slot; else wf=$lib/warm/slot-$slot; fi
    wraw=$(read_file "$wf"); wraw=${wraw:0:64}; warm=${wraw//[^0-9a-f]/}
    printf 'slot=%s listener=%s worker=%s used=%s ran=%s clean=%s locked=%s runner_id=%s started=%s warm=%s\n' \
      "$slot" "$listener" "$worker" "$used" "$ran" "$clean" "$locked" "${runner_id:-0}" "${started:-0}" "${warm:-none}"
  done
}

create_slot_user() {
  local user=$1 want_uid
  if [[ $user =~ ^runner([1-9][0-9]*)$ ]]; then
    want_uid=$((20000 + BASH_REMATCH[1]))
    if ! getent passwd "$want_uid" >/dev/null 2>&1 && ! getent group "$want_uid" >/dev/null 2>&1; then
      useradd --create-home --shell /bin/bash -U -u "$want_uid" "$user"
      return 0
    fi
  fi
  useradd --create-home --shell /bin/bash "$user"
}

mount_opts() {
  local _dev mnt _fs opts _rest found=''
  [[ -r $mounts_file ]] || return 0
  while read -r _dev mnt _fs opts _rest; do
    if [[ $mnt == "$1" ]]; then found=$opts; fi
  done < "$mounts_file"
  printf '%s\n' "$found"
}

tune_slot_mount() {
  local home=$1 mopts
  mountpoint -q "$home" 2>/dev/null || return 0
  mopts=$(mount_opts "$home")
  [[ ,$mopts, == *,noatime,* ]] && return 0
  mount -o remount,bind,noatime "$home" 2>/dev/null || true
}

tune_cache_mount() {
  local cache_mnt opts home
  [[ -f $etc/cache_disk ]] || return 0
  IFS= read -r cache_mnt < "$etc/cache_disk" || true
  [[ -n $cache_mnt ]] && mountpoint -q "$cache_mnt" 2>/dev/null || return 0
  opts=$(mount_opts "$cache_mnt")
  if [[ ,$opts, != *,noatime,* || ,$opts, != *,commit=30,* ]]; then
    mount -o remount,noatime,commit=30 "$cache_mnt" 2>/dev/null || true
  fi
  for home in "$homes"/runner[0-9]*; do
    [[ -d $home ]] || continue
    tune_slot_mount "$home"
  done
}

any_slot_busy() {
  local puser pargs
  while read -r puser pargs; do
    case $puser in
      runner[0-9]*)
        [[ $pargs == *Runner.Worker* || $pargs == *Runner.Listener* ]] && return 0
        ;;
    esac
  done < <(ps -eo user:32=,args= 2>/dev/null || true)
  return 1
}

trim_cache_disk() {
  local cache_mnt now last=0
  [[ -f $etc/cache_disk ]] || return 0
  command -v fstrim >/dev/null 2>&1 || return 0
  IFS= read -r cache_mnt < "$etc/cache_disk" || true
  [[ -n $cache_mnt ]] && mountpoint -q "$cache_mnt" 2>/dev/null || return 0
  any_slot_busy && return 0
  install -d -m 700 "$lib/locks" || return 0
  (
    flock -n 8 || exit 0
    any_slot_busy && exit 0
    now=$(date +%s)
    if [[ -f $lib/last-fstrim ]]; then
      IFS= read -r last < "$lib/last-fstrim" || true
      [[ $last =~ ^[0-9]+$ ]] || last=0
    fi
    (( now < last || now - last >= 3600 )) || exit 0
    printf '%s\n' "$now" > "$lib/last-fstrim" || exit 0
    if command -v timeout >/dev/null 2>&1; then
      timeout -s KILL 30 fstrim "$cache_mnt" >/dev/null 2>&1 || true
    else
      fstrim "$cache_mnt" >/dev/null 2>&1 || true
    fi
  ) 8> "$lib/locks/fstrim" || true
}

ensure_slot_mount() {
  local user=$1 home=$homes/$1 cache_mnt
  [[ -f $etc/cache_disk ]] || return 0
  IFS= read -r cache_mnt < "$etc/cache_disk" || true
  [[ -n $cache_mnt ]] || return 0
  mountpoint -q "$cache_mnt" || die "cache disk $cache_mnt is not mounted"
  tune_cache_mount
  install -d -m 755 "$cache_mnt/slots"
  install -d -m 750 -o "$user" -g "$user" "$cache_mnt/slots/$user" "$home"
  mountpoint -q "$home" || mount --bind "$cache_mnt/slots/$user" "$home"
  tune_slot_mount "$home"
}

prune_cache_disk() {
  local cache_mnt use_pct
  [[ -f $etc/cache_disk ]] || return 0
  command -v docker >/dev/null 2>&1 || return 0
  IFS= read -r cache_mnt < "$etc/cache_disk" || true
  [[ -n $cache_mnt ]] && mountpoint -q "$cache_mnt" 2>/dev/null || return 0
  use_pct=$(df --output=pcent "$cache_mnt" 2>/dev/null | awk 'NR==2 {gsub(/[^0-9]/,""); print}')
  if [[ ${use_pct:-0} -ge 85 ]]; then
    docker builder prune -f --filter until=168h >/dev/null 2>&1 || true
    docker image prune -af --filter until=168h >/dev/null 2>&1 || true
    use_pct=$(df --output=pcent "$cache_mnt" 2>/dev/null | awk 'NR==2 {gsub(/[^0-9]/,""); print}')
    if [[ ${use_pct:-0} -ge 92 && $(slot_count) == 1 ]]; then
      docker builder prune -af >/dev/null 2>&1 || true
      docker image prune -af >/dev/null 2>&1 || true
    fi
  fi
}

wipe_user() {
  local user=$1 home=$homes/$1
  if id "$user" >/dev/null 2>&1; then
    pkill -KILL -u "$user" 2>/dev/null || true
    for _ in $(seq 1 50); do
      pgrep -u "$user" >/dev/null 2>&1 || break
      sleep 0.1
    done
    find /tmp /var/tmp /dev/shm -xdev -user "$user" -delete 2>/dev/null || true
    if [[ $(slot_count) == 1 ]] && command -v docker >/dev/null 2>&1; then
      docker ps -a --format '{{.ID}} {{.Names}}' 2>/dev/null | awk '$2 !~ /^buildx_buildkit_/ {print $1}' | xargs -r docker rm -f >/dev/null 2>&1 || true
      docker volume prune -f >/dev/null 2>&1 || true
      docker network prune -f >/dev/null 2>&1 || true
    fi
    prune_cache_disk
  else
    create_slot_user "$user"
  fi
  ensure_slot_mount "$user"
  if [[ -f $etc/keep_cache && -d $home ]]; then
    find "$home" -mindepth 1 -maxdepth 1 ! -name _work ! -name toolcache ! -name pnpm-store -exec rm -rf {} +
    local d
    local -a fix_dirs=()
    for d in _work toolcache pnpm-store; do
      if [[ -L $home/$d || ( -e $home/$d && ! -d $home/$d ) ]]; then
        rm -rf "${home:?}/$d"
      elif [[ -d $home/$d ]]; then
        fix_dirs+=("$home/$d")
      fi
    done
    if ((${#fix_dirs[@]})); then
      find "${fix_dirs[@]}" -xdev \( ! -user "$user" -o ! -group "$user" \) -exec chown -h "$user:$user" {} + 2>/dev/null || true
    fi
    # No process of the slot is left, so a lock in a checkout belongs to a
    # killed git and would fail each later checkout.
    if [[ -d $home/_work ]]; then
      find "$home/_work" -xdev -type f -path '*/.git/*' -name '*.lock' -delete 2>/dev/null || true
    fi
  elif mountpoint -q "$home" 2>/dev/null; then
    find "$home" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
  else
    rm -rf "$home"
  fi
  install -d -m 750 -o "$user" -g "$user" "$home"
  cp -RT /etc/skel "$home" 2>/dev/null || true
  find "$home" -mindepth 1 -maxdepth 1 ! -name _work ! -name toolcache ! -name pnpm-store -exec chown -R "$user:$user" {} +
  user_access "$user"
}

user_access() {
  local user=$1
  getent group docker >/dev/null 2>&1 && usermod -aG docker "$user"
  if [[ -f $etc/sudo ]]; then
    printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$user" > "/etc/sudoers.d/packmule-$user"
    chmod 440 "/etc/sudoers.d/packmule-$user"
  else
    rm -f "/etc/sudoers.d/packmule-$user"
  fi
}

runner_env() {
  local home=$1
  printf '%s\n' "RUNNER_TOOL_CACHE=$home/toolcache"
  if [[ -f $etc/keep_cache ]]; then
    printf '%s\n' "npm_config_store_dir=$home/pnpm-store" "pnpm_config_store_dir=$home/pnpm-store" \
      "npm_config_side_effects_cache=false" "pnpm_config_side_effects_cache=false"
  fi
}

clean_stamp() {
  local keep=0 rver
  [[ -f $etc/keep_cache ]] && keep=1
  rver=$(read_file "$dist/version")
  printf 'runner=%s keep_cache=%s slots=%s\n' "${rver:-none}" "$keep" "$(slot_count)"
}

slot_clean() {
  local token dir=$homes/runner$1/actions-runner
  [[ ! -e $lib/slot-$1.used && -f $lib/slot-$1.clean ]] || return 1
  if [[ -f $etc/cache_disk ]] && ! mountpoint -q "$homes/runner$1" 2>/dev/null; then
    return 1
  fi
  [[ ! -L $dir && ! -L $dir/.packmule-clean && -f $dir/.packmule-clean && -O $dir/.packmule-clean ]] || return 1
  token=$(read_file "$dir/.packmule-clean")
  token=${token:0:64}
  [[ -n $token && $(read_file "$lib/slot-$1.clean") == "$2 token=$token" ]]
}

lock_slot() {
  install -d -m 700 "$lib/locks"
  exec 9> "$lib/locks/slot-$1"
  flock -w "$2" 9 || die "slot $1 is still locked by another command"
}

# Pre-unpack runner.tar.gz once into $dist/unpacked under a shared/exclusive
# VM-wide lock so concurrent slot cleans copy safely without racing.
copy_unpacked_runner() {
  local user=$1 dst=$2 ver tmp
  install -d -m 700 "$lib/locks"
  ver=$(read_file "$dist/version")
  ver=${ver:-none}
  (
    flock -w 300 -s 7 || die "runner unpack lock timed out"
    if [[ ! -f $dist/unpacked/.packmule-ver || $(read_file "$dist/unpacked/.packmule-ver") != "$ver" ]]; then
      flock -u 7
      flock -w 300 -x 7 || die "runner unpack lock timed out"
      if [[ ! -f $dist/unpacked/.packmule-ver || $(read_file "$dist/unpacked/.packmule-ver") != "$ver" ]]; then
        tmp=$(mktemp -d "$dist/unpacked.XXXXXX")
        chmod 755 "$tmp"
        if ! tar -xzf "$dist/runner.tar.gz" -C "$tmp"; then
          rm -rf "$tmp"
          die "failed to unpack $dist/runner.tar.gz"
        fi
        printf '%s\n' "$ver" > "$tmp/.packmule-ver"
        rm -rf "$dist/unpacked"
        mv "$tmp" "$dist/unpacked"
      fi
      flock -u 7
      flock -w 300 -s 7 || die "runner unpack lock timed out"
    fi
    cp -a --reflink=auto "$dist/unpacked/." "$dst/" 2>/dev/null || cp -a "$dist/unpacked/." "$dst/"
  ) 7> "$lib/locks/runner-unpack"
  rm -f "$dst/.packmule-ver"
  chown -R "$user:$user" "$dst"
}

prepare_slot() {
  local user=$1 home=$homes/$1
  wipe_user "$user"
  install -d -m 750 -o "$user" -g "$user" "$home/actions-runner" "$home/_work" "$home/toolcache" "$home/pnpm-store"
  copy_unpacked_runner "$user" "$home/actions-runner"
  runuser -u "$user" -- ln -sfn ../_work "$home/actions-runner/_work" 9>&-
}

cmd_slot_clean() {
  local slot=${1:-} user stamp
  valid_slot "$slot"
  [[ -f $dist/runner.tar.gz ]] || die "the GitHub runner is not installed in this VM"
  lock_slot "$slot" 900
  user=runner$slot
  if has_proc "$user" 'Runner.Listener' || has_proc "$user" 'Runner.Worker'; then
    die "the runner of slot $slot still runs"
  fi
  stamp=$(clean_stamp)
  if slot_clean "$slot" "$stamp"; then
    printf 'cleaned\n'
    return 0
  fi
  clean_locked_slot "$slot"
  printf 'cleaned\n'
}

keep_last_log() {
  local slot=$1 user=runner$1
  pkill -KILL -u "$user" 2>/dev/null || true
  if [[ -f $homes/$user/runner.log && ! -L $homes/$user/runner.log ]]; then
    (umask 077 && tail -c 1048576 "$homes/$user/runner.log" > "$lib/slot-$slot.last.log") || true
  fi
}

clean_locked_slot() {
  local slot=$1 user=runner$1 stamp token
  stamp=$(clean_stamp)
  rm -f "$lib/slot-$slot.clean" "$lib/slot-$slot.used" "$lib/slot-$slot.started" "$lib/slot-$slot.runner-id"
  keep_last_log "$slot"
  prepare_slot "$user"
  if [[ $(clean_stamp) == "$stamp" ]]; then
    token=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
    (umask 077 && printf '%s\n' "$token" > "$homes/$user/actions-runner/.packmule-clean" \
      && printf '%s token=%s\n' "$stamp" "$token" > "$lib/slot-$slot.clean")
  fi
  trim_cache_disk || true
}

warm_stamp() {
  local cache_mnt=''
  [[ -f $etc/cache_disk ]] && IFS= read -r cache_mnt < "$etc/cache_disk" || true
  if [[ -n $cache_mnt ]] && mountpoint -q "$cache_mnt" 2>/dev/null; then
    printf '%s/warm/runner%s\n' "$cache_mnt" "$1"
  else
    printf '%s/warm/slot-%s\n' "$lib" "$1"
  fi
}

seed_slot() {
  local slot=$1 seed=$2 key=$3 user=runner$1 suser=runner$2 d
  [[ $seed != 0 && $seed != "$slot" ]] || return 0
  [[ $(read_file "$(warm_stamp "$seed")") == "$key" ]] || return 0
  install -d -m 700 "$lib/locks"
  exec 8> "$lib/locks/slot-$seed"
  if ! flock -n 8; then exec 8>&-; return 0; fi
  if ! has_proc "$suser" 'Runner.Listener' && ! has_proc "$suser" 'Runner.Worker'; then
    for d in pnpm-store toolcache; do
      if [[ -d $homes/$suser/$d && ! -L $homes/$suser/$d && -d $homes/$user/$d && ! -L $homes/$user/$d ]] \
        && [[ -z $(find "$homes/$user/$d" -mindepth 1 -maxdepth 1 -print -quit 2>/dev/null) ]]; then
        printf 'packmule: copying %s from slot %s\n' "$d" "$seed"
        cp -a --reflink=auto "$homes/$suser/$d/." "$homes/$user/$d/" 2>/dev/null \
          || cp -a "$homes/$suser/$d/." "$homes/$user/$d/" || true
        chown -R -h "$user:$user" "$homes/$user/$d" || true
      fi
    done
  fi
  exec 8>&-
}

cmd_slot_seed() {
  local slot=${1:-} seed=${2:-} key=${3:-} user home
  valid_slot "$slot"
  valid_slot "$seed"
  [[ $key =~ ^[0-9a-f]{16,64}$ ]] || die "warm key '$key' is not valid"
  [[ -f $etc/keep_cache ]] || die "slot-seed needs keep_cache"
  lock_slot "$slot" 30
  user=runner$slot
  home=$homes/$user
  if has_proc "$user" 'Runner.Listener' || has_proc "$user" 'Runner.Worker'; then
    die "the runner of slot $slot still runs"
  fi
  if [[ -s $(warm_stamp "$slot") ]]; then
    printf 'not cold\n'
    return 0
  fi
  keep_last_log "$slot"
  wipe_user "$user"
  install -d -m 750 -o "$user" -g "$user" "$home/_work" "$home/toolcache" "$home/pnpm-store"
  seed_slot "$slot" "$seed" "$key"
  clean_locked_slot "$slot"
  printf 'seeded\n'
}

cmd_slot_warm() {
  local slot=${1:-} key=${2:-} seed=${3:-0} user home dir stamp_file log rc=0
  valid_slot "$slot"
  [[ $key =~ ^[0-9a-f]{16,64}$ ]] || die "warm key '$key' is not valid"
  [[ $seed =~ ^[0-9]{1,2}$ ]] || die "seed slot '$seed' is not a number"
  [[ -f $etc/keep_cache ]] || die "slot-warm needs keep_cache"
  [[ -f $dist/runner.tar.gz ]] || die "the GitHub runner is not installed in this VM"
  warm_input=$(mktemp /tmp/packmule-warm-input.XXXXXX)
  trap 'rm -f "$warm_input"' EXIT
  head -c 67108864 > "$warm_input"
  lock_slot "$slot" 30
  user=runner$slot
  home=$homes/$user
  if has_proc "$user" 'Runner.Listener' || has_proc "$user" 'Runner.Worker'; then
    die "the runner of slot $slot still runs"
  fi
  keep_last_log "$slot"
  if ! slot_clean "$slot" "$(clean_stamp)"; then
    wipe_user "$user"
  fi
  install -d -m 750 -o "$user" -g "$user" "$home/_work" "$home/toolcache" "$home/pnpm-store"
  stamp_file=$(warm_stamp "$slot")
  install -d -m 700 "${stamp_file%/*}"
  [[ -s $stamp_file ]] || seed_slot "$slot" "$seed" "$key"
  dir=$(mktemp -d /tmp/packmule-warm.XXXXXX)
  chown "$user:$user" "$dir"
  log=$lib/slot-$slot.warm.log
  (umask 077 && : > "$log")
  set +e
  runuser -u "$user" -- tar -xf - -C "$dir" --no-same-owner --no-same-permissions < "$warm_input" 8>&- 9>&-
  rc=$?
  set -e
  if ((rc != 0)); then
    rm -rf "$dir"
    die "the warm files on standard input are not a valid tar file"
  fi
  [[ -f $dir/warm.sh && ! -L $dir/warm.sh ]] || { rm -rf "$dir"; die "the warm files have no warm.sh"; }
  local -a cmd=(env -i "HOME=$home" "USER=$user" "LOGNAME=$user" SHELL=/bin/bash LANG=C.UTF-8
    PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin PACKMULE_WARM=1)
  local env_line
  while IFS= read -r env_line; do
    if [[ -n $env_line ]]; then cmd+=("$env_line"); fi
  done < <(runner_env "$home")
  command -v timeout >/dev/null 2>&1 && cmd+=(timeout -k 30 1800)
  local entered=$dir/.packmule-entered unit="packmule-warm-${slot}-$$.scope" unit_file=$lib/slot-$slot.warm.unit
  cmd+=(bash -c ': > "$2" && cd "$1" && exec bash -euo pipefail ./warm.sh' warm "$dir" "$entered")
  set +e
  if [[ ( ${EUID:-$(id -u)} -eq 0 || $systemd_dir != /run/systemd/system ) && -d $systemd_dir ]] && command -v systemd-run >/dev/null 2>&1; then
    (umask 077 && printf '%s\n' "$unit" > "$unit_file")
    systemd-run --scope --quiet --collect --unit="$unit" \
      runuser -u "$user" -- "${cmd[@]}" < /dev/null >> "$log" 2>&1 8>&- 9>&-
    rc=$?
    rm -f "$unit_file"
    if ((rc != 0)) && [[ ! -e $entered ]]; then
      systemctl reset-failed "$unit" >/dev/null 2>&1 || true
      runuser -u "$user" -- "${cmd[@]}" < /dev/null >> "$log" 2>&1 8>&- 9>&-
      rc=$?
    fi
  else
    runuser -u "$user" -- "${cmd[@]}" < /dev/null >> "$log" 2>&1 8>&- 9>&-
    rc=$?
  fi
  set -e
  if [[ $(stat -c %s "$log" 2>/dev/null || printf 0) -gt 1048576 ]]; then
    (umask 077 && tail -c 1048576 "$log" > "$log.new" && mv "$log.new" "$log") || true
  fi
  pkill -KILL -u "$user" 2>/dev/null || true
  rm -rf "$dir"
  clean_locked_slot "$slot"
  if ((rc != 0)); then
    tail -n 30 "$log" >&2 2>/dev/null || true
    die "the warm script of slot $slot failed with exit code $rc"
  fi
  (umask 077 && printf '%s\n' "$key" > "$stamp_file.new" && mv "$stamp_file.new" "$stamp_file")
  printf 'warmed\n'
}

cmd_slot_warm_stop() {
  local slot=${1:-} user unit='' unit_file
  valid_slot "$slot"
  user=runner$slot
  unit_file=$lib/slot-$slot.warm.unit
  id "$user" >/dev/null 2>&1 || return 0
  if has_proc "$user" 'Runner.Listener' || has_proc "$user" 'Runner.Worker'; then
    die "the runner of slot $slot runs; its processes stay"
  fi
  unit=$(read_file "$unit_file")
  if [[ -d $systemd_dir ]]; then
    if [[ -n $unit ]]; then
      systemctl stop "$unit" >/dev/null 2>&1 || true
    fi
    systemctl stop "packmule-warm-$slot.scope" >/dev/null 2>&1 || true
  fi
  rm -f "$unit_file"
  pkill -KILL -u "$user" 2>/dev/null || true
  printf 'stopped\n'
}

cmd_slot_start() {
  local slot=${1:-} runner_id=${2:-0} user home jit
  valid_slot "$slot"
  [[ $runner_id =~ ^[0-9]+$ ]] || die "runner id '$runner_id' is not a number"
  [[ -f $dist/runner.tar.gz ]] || die "the GitHub runner is not installed in this VM"
  IFS= read -r jit || true
  [[ $jit =~ ^[A-Za-z0-9+/=]+$ ]] || die "the runner registration on standard input is not valid"
  user=runner$slot
  home=$homes/$user
  lock_slot "$slot" 30
  if slot_clean "$slot" "$(clean_stamp)" && [[ -x $home/actions-runner/run.sh ]]; then
    pkill -KILL -u "$user" 2>/dev/null || true
    user_access "$user"
  else
    prepare_slot "$user"
  fi
  rm -f "$lib/slot-$slot.clean" "$home/actions-runner/.packmule-clean"
  runner_env "$home" > "$home/actions-runner/.env"
  chown "$user:$user" "$home/actions-runner/.env"
  chmod 600 "$home/actions-runner/.env"
  printf '%s\n' "$jit" > "$home/.jitconfig"
  chown "$user:$user" "$home/.jitconfig"
  chmod 600 "$home/.jitconfig"
  date +%s > "$lib/slot-$slot.started"
  printf '%s\n' "$runner_id" > "$lib/slot-$slot.runner-id"
  touch "$lib/slot-$slot.used"
  runuser -l "$user" -c 'cd ~/actions-runner && jit=$(cat ~/.jitconfig) && rm -f ~/.jitconfig && exec setsid -f ./run.sh --jitconfig "$jit" < /dev/null > ~/runner.log 2>&1' 9>&-
  for _ in $(seq 1 100); do
    if has_proc "$user" 'Runner.Listener'; then
      printf 'started\n'
      return 0
    fi
    sleep 0.1
  done
  tail -n 20 "$home/runner.log" >&2 2>/dev/null || true
  die "the runner in slot $slot did not start"
}

cmd_slot_stop() {
  local slot=${1:-} user
  valid_slot "$slot"
  user=runner$slot
  id "$user" >/dev/null 2>&1 && pkill -KILL -u "$user" 2>/dev/null || true
  rm -f "$lib/slot-$slot.clean" "$lib/slot-$slot.used" "$lib/slot-$slot.started" "$lib/slot-$slot.runner-id"
}

cmd_slot_log() {
  local slot=${1:-}
  valid_slot "$slot"
  tail -n "${2:-200}" "$homes/runner$slot/runner.log" 2>/dev/null \
    || tail -n "${2:-200}" "$lib/slot-$slot.last.log" 2>/dev/null \
    || die "slot $slot has no runner log"
}

cmd_runner_update() {
  local version=${1:-} arch
  [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "runner version '$version' is not valid"
  if [[ $(read_file "$dist/version") == "$version" ]]; then
    printf 'current\n'
    return 0
  fi
  case $(uname -m) in
    x86_64) arch=x64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die "unsupported CPU $(uname -m)" ;;
  esac
  curl -fsSL --retry 5 --retry-delay 3 -o "$dist/runner.tar.gz.new" \
    "https://github.com/actions/runner/releases/download/v${version}/actions-runner-linux-${arch}-${version}.tar.gz"
  install -d -m 700 "$lib/locks"
  (
    flock -w 300 -x 7 || die "runner unpack lock timed out"
    mv "$dist/runner.tar.gz.new" "$dist/runner.tar.gz"
    printf '%s\n' "$version" > "$dist/version"
    rm -rf "$dist/unpacked"
  ) 7> "$lib/locks/runner-unpack"
  printf 'updated\n'
}

cmd_drop_caches() {
  if [[ ${1:-} == --busy ]]; then
    if [[ -w /sys/fs/cgroup/memory.reclaim ]]; then
      printf '536870912\n' > /sys/fs/cgroup/memory.reclaim 2>/dev/null || true
    else
      printf '1\n' > /proc/sys/vm/drop_caches
    fi
    printf 'reclaimed\n'
    return 0
  fi
  printf '3\n' > /proc/sys/vm/drop_caches
  printf 'dropped\n'
}

ensure_builder_cgroup() {
  [[ -d $systemd_dir ]] || return 0
  local buid dropin want total reserve changed=0 pending=/run/packmule/builder-cgroup-pending
  buid=$(id -u builder 2>/dev/null) || return 0
  dropin=/etc/systemd/system/user@.service.d/60-packmule.conf
  want=$'[Service]\nDelegate=memory pids cpu io\n'
  if [[ ! -f $dropin ]] || [[ "$(<"$dropin")"$'\n' != "$want" ]]; then
    if install -d -m 755 /etc/systemd/system/user@.service.d && printf '%s' "$want" > "$dropin"; then
      systemctl daemon-reload >/dev/null 2>&1 || printf 'packmule-guest: warning: systemctl daemon-reload failed\n' >&2
      changed=1
    else
      printf 'packmule-guest: warning: cannot write %s\n' "$dropin" >&2
    fi
  fi
  # Jobs that outgrow the VM must not starve sshd, networkd and the VM agent:
  # keep 640 MiB for them, or a quarter of a small VM.
  total=$(awk '/^MemTotal:/ {print $2}' /proc/meminfo)
  reserve=$((total / 4 < 655360 ? total / 4 : 655360))
  systemctl set-property "user-${buid}.slice" "MemoryMax=$((total - reserve))K" >/dev/null 2>&1 ||
    printf 'packmule-guest: warning: cannot limit the memory of the builder user\n' >&2
  [[ -f /var/lib/systemd/linger/builder ]] || loginctl enable-linger builder >/dev/null 2>&1 || true
  if ((changed)) || [[ -f $pending ]]; then
    if [[ $(builder_jobs) -eq 0 ]]; then
      systemctl restart "user@${buid}.service" >/dev/null 2>&1 || true
      rm -f "$pending"
    else
      install -d -m 755 /run/packmule 2>/dev/null || true
      : > "$pending" 2>/dev/null || true
      systemctl start "user@${buid}.service" >/dev/null 2>&1 || true
      return 10
    fi
  else
    systemctl start "user@${buid}.service" >/dev/null 2>&1 || true
  fi
  return 0
}

cmd_configure() {
  local hash=${1:-} key value restart_ssh=0 decoded keep_cache=0 job_memory='' kind_val='' cgroup_rc=0
  [[ $hash =~ ^[0-9a-f]{1,64}$ ]] || die "configure needs the settings hash"
  install -d -m 755 "$etc"
  while read -r key value; do
    [[ -n $key ]] || continue
    decoded=$(printf '%s' "$value" | base64 -d) || die "the value of $key is not base64"
    case $key in
      kind)
        [[ $decoded =~ ^(runner|buildbox)$ ]] || die "kind '$decoded' is not valid"
        kind_val=$decoded
        printf '%s\n' "$decoded" > "$etc/kind"
        ;;
      slots)
        [[ $decoded =~ ^[1-9][0-9]?$ ]] || die "slots '$decoded' is not valid"
        printf '%s\n' "$decoded" > "$etc/slots"
        ;;
      sudo) if [[ $decoded == 1 ]]; then touch "$etc/sudo"; else rm -f "$etc/sudo"; fi ;;
      paused) if [[ $decoded == 1 ]]; then : > "$etc/paused"; else rm -f "$etc/paused"; fi ;;
      pause_reason)
        if [[ -f $etc/paused ]]; then
          local clean_reason=${decoded//[^a-zA-Z0-9 ,.:%-]/}
          printf '%s\n' "${clean_reason:0:120}" > "$etc/paused"
        fi
        ;;
      keep_cache) if [[ $decoded == 1 ]]; then keep_cache=1; fi ;;
      job_memory)
        [[ $decoded =~ ^[0-9]{1,15}$ ]] || die "job_memory '$decoded' is not valid"
        job_memory=$decoded
        ;;
      authorized_keys)
        install -d -m 755 "$etc/authorized_keys"
        printf '%s\n' "$decoded" > "$etc/authorized_keys/builder.new"
        chmod 644 "$etc/authorized_keys/builder.new"
        mv "$etc/authorized_keys/builder.new" "$etc/authorized_keys/builder"
        ;;
      host_key)
        if ! cmp -s <(printf '%s\n' "$decoded") /etc/ssh/ssh_host_ed25519_key; then
          printf '%s\n' "$decoded" > /etc/ssh/ssh_host_ed25519_key.new
          chmod 600 /etc/ssh/ssh_host_ed25519_key.new
          ssh-keygen -y -f /etc/ssh/ssh_host_ed25519_key.new > /etc/ssh/ssh_host_ed25519_key.pub.new || die "the SSH host key is not valid"
          mv /etc/ssh/ssh_host_ed25519_key.new /etc/ssh/ssh_host_ed25519_key
          mv /etc/ssh/ssh_host_ed25519_key.pub.new /etc/ssh/ssh_host_ed25519_key.pub
          restart_ssh=1
        fi
        ;;
      *) die "unknown setting '$key'" ;;
    esac
  done
  if ((keep_cache)); then touch "$etc/keep_cache"; else rm -f "$etc/keep_cache"; fi
  if [[ -n $job_memory && $job_memory != 0 ]]; then printf '%s\n' "$job_memory" > "$etc/job_memory"; else rm -f "$etc/job_memory"; fi
  # Lima's guest agent sets the clock to the host's. With NTP as a second source,
  # the clock jumps back and forth while the host's clock is off.
  if [[ -f $lima_agent ]]; then
    timedatectl set-ntp false || printf 'packmule-guest: warning: cannot turn off NTP\n' >&2
  fi
  if [[ $kind_val == buildbox ]]; then
    ensure_builder_cgroup || cgroup_rc=$?
  elif [[ $kind_val == runner ]]; then
    tune_cache_mount
  fi
  if ((restart_ssh)); then systemctl restart ssh.service; fi
  if ((cgroup_rc != 10)); then printf '%s\n' "$hash" > "$etc/settings"; fi
  printf 'configured\n'
}

case ${1:-} in
  status) cmd_status ;;
  slot-start) shift; cmd_slot_start "$@" ;;
  slot-stop) shift; cmd_slot_stop "$@" ;;
  slot-clean) shift; cmd_slot_clean "$@" ;;
  slot-seed) shift; cmd_slot_seed "$@" ;;
  slot-warm) shift; cmd_slot_warm "$@" ;;
  slot-warm-stop) shift; cmd_slot_warm_stop "$@" ;;
  slot-log) shift; cmd_slot_log "$@" ;;
  runner-update) shift; cmd_runner_update "$@" ;;
  drop-caches) shift; cmd_drop_caches "$@" ;;
  configure) shift; cmd_configure "$@" ;;
  version) printf '%s\n' '@VERSION@' ;;
  *) die "usage: packmule-guest status|slot-start|slot-stop|slot-clean|slot-seed|slot-warm|slot-warm-stop|slot-log|runner-update|drop-caches|configure|version" ;;
esac
