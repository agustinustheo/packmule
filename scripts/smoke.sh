#!/usr/bin/env bash
# Run a real build box without touching the caller's VM, Git or Packmule state.
set -euo pipefail
packmule="$PWD/bin/packmule"
command -v limactl >/dev/null
port=$(python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
)

# Keep the Lima socket paths short and reuse the downloaded OS image.
export XDG_CACHE_HOME="${XDG_CACHE_HOME:-$HOME/.cache}"
work=$(mktemp -d /tmp/packmule.XXXXXXXX)
export HOME="$work" XDG_STATE_HOME="$work/state" XDG_CONFIG_HOME="$work/config"
export PACKMULE_CONFIG="$work/packmule.yaml"
unset LIMA_HOME GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
echo "Smoke test directory: $work"
cleanup() {
  cd /tmp
  if ! "$packmule" destroy --yes; then
    echo "Cleanup failed. Kept $work. Retry with HOME=$work XDG_STATE_HOME=$work/state $packmule --config $PACKMULE_CONFIG destroy --yes" >&2
    exit 1
  fi
  rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

cat > "$PACKMULE_CONFIG" <<YAML
host:
  name: smoke
  reserve_memory: 1GiB
  max_cpu_percent: 95
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 1
    cpus: 2
    memory: 2GiB
    disk: 12GiB
    packages: [python3]
    buildbox: {listen: 127.0.0.1, port: $port}
YAML
"$packmule" doctor
"$packmule" up --verbose

git init -q "$work/project"
cd "$work/project"
echo ignored > .gitignore
echo private > ignored
echo staged > input
git add input
echo modified > input
cat > check.py <<'PY'
import os
from pathlib import Path
assert os.environ["PACKMULE_JOB"] == "1"
assert Path("/etc/packmule/identity").read_text().startswith("pool=build ")
assert Path("input").read_text().strip() == "modified"
assert not Path("ignored").exists()
print("snapshot ok")
PY
run_job() {
  "$packmule" run --fallback fail --timeout 2m -- "$@"
}
output=$(run_job python3 check.py)
[[ "$output" == "snapshot ok" ]] || { echo "Unexpected output: $output" >&2; exit 1; }
[[ $(git show :input) == staged && $(cat input) == modified ]]
code=0
run_job sh -c 'exit 42' || code=$?
[[ $code == 42 ]] || { echo "Expected exit 42, got $code" >&2; exit 1; }
echo "Build box smoke test passed."
