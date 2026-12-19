#!/usr/bin/env bash
# Print the user-facing surface of a packmule checkout and its binary:
# the commands and their flags, the config keys, the coordinator routes and
# the coordinator features. Compare two versions with diff, so that a
# refactor shows each command, flag, key or route that it removed or changed.
#
# Usage: scripts/surface.sh [CHECKOUT] [BINARY] > surface.txt
#   CHECKOUT defaults to the current directory. BINARY defaults to a fresh
#   build of CHECKOUT.
set -euo pipefail
export LC_ALL=C
src=$(cd "${1:-.}" && pwd)
bin=${2:-}
if [[ -z $bin ]]; then
  bin=$(mktemp -d)/packmule
  (cd "$src" && go build -o "$bin" ./cmd/packmule)
fi

echo "## commands"
cmds=$({ "$bin" 2>&1 || true; } | sed -n 's/^  \([a-z][a-z-]*\)  .*/\1/p' | sort -u)
printf '%s\n' "$cmds"

echo "## flags"
for c in $cmds; do
  case $c in version) continue ;; esac
  # Each command prints its usage and flags for -h. Keep the flag names and
  # the usage line, not the help text, so wording changes do not show.
  { "$bin" "$c" -h 2>&1 || true; } | sed -n -e "s/^\(packmule: \)\{0,1\}[Uu]sage: \(.*\)/$c usage: \2/p" -e "s/^  -\([a-z-]*\).*/$c -\1/p" | sort -u
done

echo "## config keys"
# Every yaml struct tag in the config package. A key that moves to another
# file still shows; a key that is removed or renamed does not.
grep -rhoE 'yaml:"[a-z_]+' "$src/internal/config" --include '*.go' --exclude '*_test.go' | sed 's/yaml:"//' | sort -u

echo "## coordinator routes"
grep -rhoE 'HandleFunc\("[A-Z]+ [^"]+"' "$src/internal/coordinator" --include '*.go' --exclude '*_test.go' | sed 's/HandleFunc("//; s/"$//' | sort -u

echo "## coordinator features"
grep -rhoE 'Feature[A-Za-z]+ += +"[a-z_]+"' "$src/internal" --include '*.go' --exclude '*_test.go' | sed 's/.*"\(.*\)"/\1/' | sort -u
