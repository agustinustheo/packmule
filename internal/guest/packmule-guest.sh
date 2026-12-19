#!/bin/bash
# packmule-guest: the part of packmule that runs inside each VM, as root.
# The host calls it through `limactl shell <vm> -- sudo packmule-guest ...`.
set -euo pipefail
export LC_ALL=C

etc=/etc/packmule
lib=/var/lib/packmule
dist=/opt/actions-runner-dist
homes=/home
systemd_dir=/run/systemd/system
mounts_file=/proc/mounts

die() {
  printf 'packmule-guest: %s\n' "$*" >&2
  exit 1
}

slot_count() {
  local n
  n=$(tr -dc '0-9' < "$etc/slots" 2>/dev/null || true)
  [[ $n =~ ^[1-9][0-9]*$ ]] || n=1
  printf '%s\n' "$n"
}

kind() {
  cat "$etc/kind" 2>/dev/null || printf 'unknown\n'
}

valid_slot() {
  [[ $1 =~ ^[1-9][0-9]?$ ]] || die "slot '$1' is not a number from 1 to 99"
}

has_proc() {
  local user=$1 pattern=$2
  id "$user" >/dev/null 2>&1 || return 1
  pgrep -u "$user" -f "$pattern" >/dev/null 2>&1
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
  local slots paused=0 ready=0 k
  slots=$(slot_count)
  k=$(kind)
  [[ -f $etc/paused ]] && paused=1
  [[ -f /run/packmule/ready ]] && ready=1
  local balloon=0 f feat
  for f in /sys/bus/virtio/drivers/virtio_balloon/virtio*/features; do
    if [[ -r $f ]]; then
      feat=$(<"$f")
      if [[ ${feat:5:1} == 1 ]]; then
        balloon=1
        break
      fi
    fi
  done
  printf 'kind=%s slots=%s paused=%s ready=%s runner_version=%s version=%s settings=%s balloon=%s\n' "$k" "$slots" "$paused" "$ready" \
    "$(cat "$dist/version" 2>/dev/null || printf 'none')" '@VERSION@' \
    "$(tr -dc '0-9a-f' < "$etc/settings" 2>/dev/null || printf 'none')" "$balloon"
  if [[ $k == buildbox ]]; then
    printf 'jobs=%s\n' "$(builder_jobs)"
    return 0
  fi
  local slot user listener worker used ran clean locked runner_id started puser pargs stamp warm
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
  for ((slot = 1; slot <= slots; slot++)); do
    user=runner$slot
    listener=${listeners[$user]:-0}
    worker=${workers[$user]:-0}
    used=0 ran=0 clean=0 locked=0
    [[ -f $lib/slot-$slot.used ]] && used=1
    slot_clean "$slot" "$stamp" && clean=1
    # A slot-clean that runs now, maybe one that a restarted agent started.
    # A status that runs at the same time can also show locked=1: the host
    # then waits one pass for the slot.
    if [[ -e $lib/locks/slot-$slot ]] && ! flock -n "$lib/locks/slot-$slot" true 2>/dev/null; then
      locked=1
    fi
    grep -q 'Running job:' "$homes/$user/runner.log" 2>/dev/null && ran=1
    runner_id=$(tr -dc '0-9' < "$lib/slot-$slot.runner-id" 2>/dev/null || true)
    started=$(tr -dc '0-9' < "$lib/slot-$slot.started" 2>/dev/null || true)
    warm=$(head -c 64 "$(warm_stamp "$slot")" 2>/dev/null | tr -dc '0-9a-f' || true)
    printf 'slot=%s listener=%s worker=%s used=%s ran=%s clean=%s locked=%s runner_id=%s started=%s warm=%s\n' \
      "$slot" "$listener" "$worker" "$used" "$ran" "$clean" "$locked" "${runner_id:-0}" "${started:-0}" "${warm:-none}"
  done
}

create_slot_user() {
  local user=$1 slot want_uid
  if [[ $user =~ ^runner([1-9][0-9]*)$ ]]; then
    slot=${BASH_REMATCH[1]}
    want_uid=$((20000 + slot))
    if ! getent passwd "$want_uid" >/dev/null 2>&1 && ! getent group "$want_uid" >/dev/null 2>&1; then
      useradd --create-home --shell /bin/bash -U -u "$want_uid" "$user"
      return 0
    fi
  fi
  useradd --create-home --shell /bin/bash "$user"
}

mount_opts() {
  awk -v m="$1" '$2 == m {opts=$4} END {print opts}' "$mounts_file" 2>/dev/null || true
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
  # noatime is a per-mount flag on Linux, so existing slot bind mounts also
  # need remounting after an in-place upgrade or VM restart.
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
        if [[ $pargs == *Runner.Worker* || $pargs == *Runner.Listener* ]]; then
          return 0
        fi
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
  # Another slot may start a job after the check; SIGKILL bounds any overlap to 30s.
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
      # ext4 FITRIM ignores SIGTERM and only checks fatal signals (SIGKILL)
      # between block groups.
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
  if ! mountpoint -q "$home"; then
    mount --bind "$cache_mnt/slots/$user" "$home"
  fi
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
    for _ in 1 2 3 4 5; do
      pgrep -u "$user" >/dev/null 2>&1 || break
      sleep 1
    done
    find /tmp /var/tmp /dev/shm -xdev -user "$user" -delete 2>/dev/null || true
    # Docker is shared by all slots of a VM. With one slot, nothing else can
    # own a container, so the containers, volumes and networks of the last job
    # go. Images stay as a cache.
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
    # Keep the CI caches; delete everything else.
    find "$home" -mindepth 1 -maxdepth 1 ! -name _work ! -name toolcache ! -name pnpm-store \
      -exec rm -rf {} +
    local d
    for d in _work toolcache pnpm-store; do
      # A job may have put a link here; root must not follow it.
      if [[ -L $home/$d || ( -e $home/$d && ! -d $home/$d ) ]]; then
        rm -rf "${home:?}/$d"
      elif [[ -d $home/$d ]]; then
        # Files a job made as root, for example through Docker, or files left
        # on a reused cache disk with another UID.
        find "$home/$d" -xdev \( ! -user "$user" -o ! -group "$user" \) -exec chown -h "$user:$user" {} + 2>/dev/null || true
      fi
    done
  elif mountpoint -q "$home" 2>/dev/null; then
    find "$home" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
  else
    rm -rf "$home"
  fi
  install -d -m 750 -o "$user" -g "$user" "$home"
  cp -RT /etc/skel "$home" 2>/dev/null || true
  # The kept caches already belong to the user; do not walk them.
  find "$home" -mindepth 1 -maxdepth 1 ! -name _work ! -name toolcache ! -name pnpm-store \
    -exec chown -R "$user:$user" {} +
  user_access "$user"
}

# user_access gives the slot user the groups and sudo rights of the settings.
user_access() {
  local user=$1
  if getent group docker >/dev/null 2>&1; then
    usermod -aG docker "$user"
  fi
  if [[ -f $etc/sudo ]]; then
    printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$user" > "/etc/sudoers.d/packmule-$user"
    chmod 440 "/etc/sudoers.d/packmule-$user"
  else
    rm -f "/etc/sudoers.d/packmule-$user"
  fi
}

# runner_env prints the runner's .env for the slot whose home is $1.
runner_env() {
  local home=$1
  printf '%s\n' "RUNNER_TOOL_CACHE=$home/toolcache"
  if [[ -f $etc/keep_cache ]]; then
    # The next job in this slot uses the same store: a native module that a
    # job built for another target, such as Electron, must not come from the
    # store's side-effects cache. pnpm 11 and later read only the pnpm_config_
    # names, pnpm 10 and earlier the npm_config_ ones.
    printf '%s\n' "npm_config_store_dir=$home/pnpm-store" "pnpm_config_store_dir=$home/pnpm-store" \
      "npm_config_side_effects_cache=false" "pnpm_config_side_effects_cache=false"
  fi
}

# clean_stamp names what a cleaned slot was prepared for: the runner version
# and the settings that change the wipe. A slot cleaned for other ones is
# cleaned again.
clean_stamp() {
  local keep=0
  [[ -f $etc/keep_cache ]] && keep=1
  printf 'runner=%s keep_cache=%s slots=%s\n' "$(cat "$dist/version" 2>/dev/null || printf 'none')" "$keep" "$(slot_count)"
}

# slot_clean says whether slot $1 is clean for stamp $2: slot-clean prepared it
# and no runner started in it since. slot-clean puts a random token, readable
# by root only, in the runner folder it unpacks, and every wipe, also one of an
# older guest, deletes that folder.
slot_clean() {
  local token dir=$homes/runner$1/actions-runner
  [[ ! -e $lib/slot-$1.used && -f $lib/slot-$1.clean ]] || return 1
  if [[ -f $etc/cache_disk ]] && ! mountpoint -q "$homes/runner$1" 2>/dev/null; then
    return 1
  fi
  # The folder belongs to the slot user: read only a small file of root's
  # there, never a link or a FIFO a job left.
  [[ ! -L $dir && ! -L $dir/.packmule-clean && -f $dir/.packmule-clean && -O $dir/.packmule-clean ]] || return 1
  token=$(head -c 64 "$dir/.packmule-clean" 2>/dev/null) || return 1
  [[ -n $token && $(cat "$lib/slot-$1.clean" 2>/dev/null) == "$2 token=$token" ]]
}

# lock_slot holds the lock of slot $1 on fd 9 until the command ends, waiting
# at most $2 seconds for it, so a clean and a start of the same slot do not
# overlap. The lock lives in a folder of root only, and commands that run as
# the slot user close fd 9 (9>&-): no job process may hold the lock.
lock_slot() {
  install -d -m 700 "$lib/locks"
  exec 9> "$lib/locks/slot-$1"
  flock -w "$2" 9 || die "slot $1 is still locked by another command"
}

# prepare_slot wipes the user of a slot and unpacks a new runner for it.
prepare_slot() {
  local user=$1 home=$homes/$1
  wipe_user "$user"
  install -d -m 750 -o "$user" -g "$user" "$home/actions-runner" "$home/_work" "$home/toolcache" "$home/pnpm-store"
  runuser -u "$user" -- tar -xzf "$dist/runner.tar.gz" -C "$home/actions-runner" 9>&-
  # The runner puts its work folder _work next to run.sh; it lives in the home,
  # so keep_cache keeps it.
  runuser -u "$user" -- ln -sfn ../_work "$home/actions-runner/_work" 9>&-
}

# slot-clean wipes a slot whose runner has exited and unpacks the next runner,
# so that the next slot-start only registers and starts it. The host runs it
# after a job, while no job waits for the slot.
cmd_slot_clean() {
  local slot=${1:-} user stamp
  valid_slot "$slot"
  [[ -f $dist/runner.tar.gz ]] || die "the GitHub runner is not installed in this VM"
  # A clean of a slow disk can take minutes.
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

# clean_locked_slot wipes slot $1, whose lock the caller holds, and unpacks
# the next runner.
# keep_last_log keeps the log of the last job of slot $1 for slot-log,
# readable by root only. No process of the user may swap it meanwhile.
keep_last_log() {
  local slot=$1 user=runner$1
  pkill -KILL -u "$user" 2>/dev/null || true
  if [[ -f $homes/$user/runner.log && ! -L $homes/$user/runner.log ]]; then
    # At most the last MiB: a job controls how large the log is.
    (umask 077 && tail -c 1048576 "$homes/$user/runner.log" > "$lib/slot-$slot.last.log") || true
  fi
}

clean_locked_slot() {
  local slot=$1 user=runner$1 stamp
  stamp=$(clean_stamp)
  rm -f "$lib/slot-$slot.clean" "$lib/slot-$slot.used" "$lib/slot-$slot.started" "$lib/slot-$slot.runner-id"
  keep_last_log "$slot"
  prepare_slot "$user"
  # A runner update or new settings during the wipe make it stale.
  if [[ $(clean_stamp) == "$stamp" ]]; then
    local token
    token=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
    (umask 077 && printf '%s\n' "$token" > "$homes/$user/actions-runner/.packmule-clean" \
      && printf '%s token=%s\n' "$stamp" "$token" > "$lib/slot-$slot.clean")
  fi
  trim_cache_disk || true
}

# warm_stamp prints the file that holds the warm key of slot $1. With a cache
# disk it lives there, next to the slot homes, so it stays with the caches
# when the VM is replaced. A job cannot write it.
warm_stamp() {
  local cache_mnt=''
  if [[ -f $etc/cache_disk ]]; then
    IFS= read -r cache_mnt < "$etc/cache_disk" || true
  fi
  if [[ -n $cache_mnt ]] && mountpoint -q "$cache_mnt" 2>/dev/null; then
    printf '%s/warm/runner%s\n' "$cache_mnt" "$1"
  else
    printf '%s/warm/slot-%s\n' "$lib" "$1"
  fi
}

# seed_slot copies the pnpm store and the tool cache of slot $2, which is warm
# for key $3, into the empty caches of slot $1, so that a cold slot does not
# download them again. It skips a seed slot that runs a runner or is locked.
seed_slot() {
  local slot=$1 seed=$2 key=$3 user=runner$1 suser=runner$2 d
  [[ $seed != 0 && $seed != "$slot" ]] || return 0
  [[ $(head -c 64 "$(warm_stamp "$seed")" 2>/dev/null) == "$key" ]] || return 0
  install -d -m 700 "$lib/locks"
  exec 8> "$lib/locks/slot-$seed"
  if ! flock -n 8; then
    exec 8>&-
    return 0
  fi
  if ! has_proc "$suser" 'Runner.Listener' && ! has_proc "$suser" 'Runner.Worker'; then
    for d in pnpm-store toolcache; do
      if [[ -d $homes/$suser/$d && ! -L $homes/$suser/$d && -d $homes/$user/$d && ! -L $homes/$user/$d ]] \
        && [[ -z $(find "$homes/$user/$d" -mindepth 1 -maxdepth 1 -print -quit 2>/dev/null) ]]; then
        printf 'packmule: copying %s from slot %s\n' "$d" "$seed"
        cp -a --reflink=auto "$homes/$suser/$d/." "$homes/$user/$d/" || true
        chown -R -h "$user:$user" "$homes/$user/$d" || true
      fi
    done
  fi
  exec 8>&-
}

# slot-seed copies the pnpm store and the tool cache of slot $2 into the empty
# caches of cold slot $1, when slot $2 is idle and warm for key $3. The host
# runs it before slot-warm, so that slot $2 is out of use only for the copy.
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

# slot-warm runs the warm script in slot $1 as the slot user and then stamps
# the slot with key $2. A cold slot first gets the caches of slot $3 when that
# one is warm for the same key. Standard input is a tar file with warm.sh and
# the warm files. The host runs it while no runner runs in the slot; the slot
# is cleaned again afterwards, as after a job.
cmd_slot_warm() {
  local slot=${1:-} key=${2:-} seed=${3:-0} user home dir stamp_file log rc=0
  valid_slot "$slot"
  [[ $key =~ ^[0-9a-f]{16,64}$ ]] || die "warm key '$key' is not valid"
  [[ $seed =~ ^[0-9]{1,2}$ ]] || die "seed slot '$seed' is not a number"
  [[ -f $etc/keep_cache ]] || die "slot-warm needs keep_cache"
  [[ -f $dist/runner.tar.gz ]] || die "the GitHub runner is not installed in this VM"
  # Read the whole input first: no later command may take part of it.
  # warm_input is global: the EXIT trap runs after this function returns.
  warm_input=$(mktemp /tmp/packmule-warm-input.XXXXXX)
  trap 'rm -f "$warm_input"' EXIT
  head -c 67108864 > "$warm_input"
  lock_slot "$slot" 30
  user=runner$slot
  home=$homes/$user
  if has_proc "$user" 'Runner.Listener' || has_proc "$user" 'Runner.Worker'; then
    die "the runner of slot $slot still runs"
  fi
  # A slot that was not cleaned after its last job keeps that job's log.
  keep_last_log "$slot"
  # A wipe makes the user, the mount and the kept folders, and keeps the caches.
  wipe_user "$user"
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
  # The script gets the environment of a job in the slot: its HOME, the tool
  # cache and the pnpm store of runner_env, and the docker group.
  local -a cmd=(env -i "HOME=$home" "USER=$user" "LOGNAME=$user" SHELL=/bin/bash LANG=C.UTF-8
    PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin PACKMULE_WARM=1)
  mapfile -t -O "${#cmd[@]}" cmd < <(runner_env "$home")
  cmd+=(timeout -k 30 1800 bash -c 'cd "$1" && exec bash -euo pipefail ./warm.sh' warm "$dir")
  set +e
  runuser -u "$user" -- "${cmd[@]}" < /dev/null >> "$log" 2>&1 8>&- 9>&-
  rc=$?
  set -e
  # At most the last MiB: the script controls how much it prints.
  if [[ $(stat -c %s "$log" 2>/dev/null || printf 0) -gt 1048576 ]]; then
    (umask 077 && tail -c 1048576 "$log" > "$log.new" && mv "$log.new" "$log") || true
  fi
  pkill -KILL -u "$user" 2>/dev/null || true
  rm -rf "$dir"
  # The script ran as the slot user: clean the slot as after a job.
  clean_locked_slot "$slot"
  if ((rc != 0)); then
    tail -n 30 "$log" >&2 2>/dev/null || true
    die "the warm script of slot $slot failed with exit code $rc"
  fi
  (umask 077 && printf '%s\n' "$key" > "$stamp_file.new" && mv "$stamp_file.new" "$stamp_file")
  printf 'warmed\n'
}

# slot-warm-stop ends the warm script of slot $1 when the host stops the
# warm-up: the processes of the slot user end, and slot-warm then cleans the
# slot and stamps nothing. It never ends a runner.
cmd_slot_warm_stop() {
  local slot=${1:-} user
  valid_slot "$slot"
  user=runner$slot
  id "$user" >/dev/null 2>&1 || return 0
  if has_proc "$user" 'Runner.Listener' || has_proc "$user" 'Runner.Worker'; then
    die "the runner of slot $slot runs; its processes stay"
  fi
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
  # The host starts a runner inside its pass and sends no heartbeat meanwhile:
  # do not wait long for a clean, which the host normally waits for itself.
  lock_slot "$slot" 30
  if slot_clean "$slot" "$(clean_stamp)" && [[ -x $home/actions-runner/run.sh ]]; then
    # slot-clean already wiped the slot and unpacked the runner. A process
    # that survived its wipe does not live on into the next job.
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
  # setsid detaches the runner from this shell, so `limactl shell` returns.
  runuser -l "$user" -c 'cd ~/actions-runner && jit=$(cat ~/.jitconfig) && rm -f ~/.jitconfig && exec setsid -f ./run.sh --jitconfig "$jit" < /dev/null > ~/runner.log 2>&1' 9>&-
  for _ in $(seq 1 20); do
    if has_proc "$user" 'Runner.Listener'; then
      printf 'started\n'
      return 0
    fi
    sleep 0.5
  done
  tail -n 20 "$home/runner.log" >&2 2>/dev/null || true
  die "the runner in slot $slot did not start"
}

cmd_slot_stop() {
  local slot=${1:-} user
  valid_slot "$slot"
  user=runner$slot
  if id "$user" >/dev/null 2>&1; then
    pkill -KILL -u "$user" 2>/dev/null || true
  fi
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
  local version=${1:-} arch current
  [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "runner version '$version' is not valid"
  current=$(cat "$dist/version" 2>/dev/null || true)
  if [[ $current == "$version" ]]; then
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
  mv "$dist/runner.tar.gz.new" "$dist/runner.tar.gz"
  printf '%s\n' "$version" > "$dist/version"
  printf 'updated\n'
}

# drop-caches releases clean guest page cache so virtio-balloon free page
# reporting returns unused RAM to the host. Never runs sync, because flushing
# dirty pages on a slow or bandwidth-capped disk can exceed the host timeout.
# With --busy, uses proactive LRU reclaim (512 MiB of coldest pages) via
# /sys/fs/cgroup/memory.reclaim when available, falling back to page cache only
# (1) so active dentries and inodes stay warm. Without --busy (idle VMs), drops
# page cache and reclaimable slabs (3).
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

# ensure_builder_cgroup delegates cgroup v2 controllers to the builder user's
# systemd manager and enables lingering so non-interactive SSH jobs can launch
# transient user scopes with MemoryAccounting and MemoryMax. Non-fatal so a
# systemd hiccup never blocks pause/key/slot updates. Returns 0 normally, or
# 10 when a user@UID restart is deferred because a build job is active (so
# cmd_configure leaves $etc/settings unchanged and retries once idle).
ensure_builder_cgroup() {
  [[ -d $systemd_dir ]] || return 0
  local buid dropin want changed=0 pending=/run/packmule/builder-cgroup-pending
  buid=$(id -u builder 2>/dev/null) || return 0
  dropin=/etc/systemd/system/user@.service.d/60-packmule.conf
  want=$'[Service]\nDelegate=memory pids cpu io\n'
  if [[ ! -f $dropin ]] || [[ "$(cat "$dropin" 2>/dev/null || true)"$'\n' != "$want" ]]; then
    if install -d -m 755 /etc/systemd/system/user@.service.d && printf '%s' "$want" > "$dropin"; then
      systemctl daemon-reload >/dev/null 2>&1 || printf 'packmule-guest: warning: systemctl daemon-reload failed\n' >&2
      changed=1
    else
      printf 'packmule-guest: warning: cannot write %s\n' "$dropin" >&2
    fi
  fi
  if [[ ! -f /var/lib/systemd/linger/builder ]]; then
    loginctl enable-linger builder >/dev/null 2>&1 || printf 'packmule-guest: warning: loginctl enable-linger builder failed\n' >&2
  fi
  if ((changed)) || [[ -f $pending ]]; then
    if [[ $(builder_jobs) -eq 0 ]]; then
      if ! systemctl restart "user@${buid}.service" >/dev/null 2>&1; then
        printf 'packmule-guest: warning: systemctl restart user@%s.service failed\n' "$buid" >&2
      fi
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

# configure reads "key base64-value" lines on standard input. Its argument is
# a hash of the input, which status reports so the host can skip unchanged
# settings.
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
      sudo)
        if [[ $decoded == 1 ]]; then touch "$etc/sudo"; else rm -f "$etc/sudo"; fi
        ;;
      paused)
        if [[ $decoded == 1 ]]; then : > "$etc/paused"; else rm -f "$etc/paused"; fi
        ;;
      pause_reason)
        # packmule-worker tells the client why: one short line of plain words.
        if [[ -f $etc/paused ]]; then
          printf '%s\n' "${decoded//[^a-zA-Z0-9 ,.:%-]/}" | head -c 120 > "$etc/paused"
        fi
        ;;
      keep_cache)
        [[ $decoded == 1 ]] && keep_cache=1
        ;;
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
          ssh-keygen -y -f /etc/ssh/ssh_host_ed25519_key.new > /etc/ssh/ssh_host_ed25519_key.pub.new \
            || die "the SSH host key is not valid"
          mv /etc/ssh/ssh_host_ed25519_key.new /etc/ssh/ssh_host_ed25519_key
          mv /etc/ssh/ssh_host_ed25519_key.pub.new /etc/ssh/ssh_host_ed25519_key.pub
          restart_ssh=1
        fi
        ;;
      *)
        die "unknown setting '$key'"
        ;;
    esac
  done
  # The host sends keep_cache and job_memory only when set.
  if ((keep_cache)); then touch "$etc/keep_cache"; else rm -f "$etc/keep_cache"; fi
  if [[ -n $job_memory && $job_memory != 0 ]]; then
    printf '%s\n' "$job_memory" > "$etc/job_memory"
  else
    rm -f "$etc/job_memory"
  fi
  if [[ $kind_val == buildbox ]]; then
    ensure_builder_cgroup || cgroup_rc=$?
  elif [[ $kind_val == runner ]]; then
    tune_cache_mount
  fi
  if ((restart_ssh)); then
    systemctl restart ssh.service
  fi
  if ((cgroup_rc != 10)); then
    printf '%s\n' "$hash" > "$etc/settings"
  fi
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
