# Runs the steps of a GitHub Actions job. packmule run adds the calls. The
# variables have a prefix because the env of the workflow is exported here.
pm_failed=0
pm_workspace=$PWD
pm_tmp=$(mktemp -d) || exit 1
trap 'rm -rf "$pm_tmp"' EXIT
mkdir "$pm_tmp/temp"
export CI=true GITHUB_WORKSPACE=$pm_workspace RUNNER_TEMP=$pm_tmp/temp RUNNER_OS=Linux
export GITHUB_ENV=$pm_tmp/env GITHUB_PATH=$pm_tmp/path GITHUB_OUTPUT=$pm_tmp/output GITHUB_STEP_SUMMARY=$pm_tmp/summary

fill() {
  pm_filled=${1//__PACKMULE_WORKSPACE__/$pm_workspace}
  pm_filled=${pm_filled//__PACKMULE_TEMP__/$pm_tmp/temp}
}

job_env() {
  for pm_kv in "$@"; do fill "$pm_kv"; export "${pm_filled?}"; done
}

# step WHEN stop|continue SHELL DIR NAME SCRIPT [KEY=VALUE...]
step() {
  local pm_when=$1 pm_soft=$2 pm_shell=$3 pm_dir pm_name=$5 pm_rc=0 pm_vars=() pm_line pm_key pm_end
  case $pm_when in
    success) ((pm_failed == 0)) || return 0 ;;
    failure) ((pm_failed != 0)) || return 0 ;;
  esac
  fill "$4"; pm_dir=$pm_filled
  fill "$6"; printf '%s\n' "$pm_filled" > "$pm_tmp/step.sh"
  shift 6
  for pm_kv in "$@"; do fill "$pm_kv"; pm_vars+=("$pm_filled"); done
  : > "$GITHUB_ENV"; : > "$GITHUB_PATH"
  printf 'packmule: step: %s\n' "$pm_name" >&2
  # shellcheck disable=SC2086 # the shell has arguments
  (cd "$pm_dir" && exec env ${pm_vars[@]+"${pm_vars[@]}"} $pm_shell "$pm_tmp/step.sh") < /dev/null || pm_rc=$?
  while IFS= read -r pm_line || [[ -n $pm_line ]]; do
    if [[ $pm_line =~ ^([A-Za-z_][A-Za-z0-9_]*)'<<'(.+)$ ]]; then
      pm_key=${BASH_REMATCH[1]} pm_end=${BASH_REMATCH[2]} pm_kv=
      while IFS= read -r pm_line && [[ $pm_line != "$pm_end" ]]; do pm_kv+=$pm_line$'\n'; done
      export "$pm_key=${pm_kv%$'\n'}"
    elif [[ $pm_line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]]; then
      export "${pm_line?}"
    fi
  done < "$GITHUB_ENV"
  while IFS= read -r pm_line || [[ -n $pm_line ]]; do PATH=${pm_line:+$pm_line:}$PATH; done < "$GITHUB_PATH"
  ((pm_rc == 0)) && return
  printf 'packmule: step failed with exit code %s: %s\n' "$pm_rc" "$pm_name" >&2
  if [[ $pm_soft == stop ]] && ((pm_failed == 0)); then pm_failed=$pm_rc; fi
  return 0
}

