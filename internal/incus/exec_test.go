package incus

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/vm"
)

func TestShellAndInteractiveShell(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "incus")
	logFile := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logFile + `"
if [ "$1" = "exec" ]; then
  echo "ARGS:$*"
  if [ "$INCUS_SOCKET" != "" ]; then echo "SOCK:$INCUS_SOCKET"; fi
  case "$*" in
    *fail-cmd*) echo "boom" >&2; exit 7 ;;
    *stdin-cmd*) cat ;;
  esac
fi
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	drv := &Driver{Owner: "fleet-a", Project: "ci", Socket: "/tmp/custom.sock", IncusBin: bin}
	ctx := t.Context()

	// Strips bare leading sudo, probes agent with `true` before stdin exec, and passes project + socket + stdin.
	out, err := drv.Shell(ctx, "vm-1", strings.NewReader("hello"), "sudo", "stdin-cmd")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, " sudo ") || !strings.Contains(s, "--project ci") || !strings.Contains(s, "local:vm-1 --") || !strings.Contains(s, "--mode=non-interactive") || !strings.Contains(s, "SOCK:/tmp/custom.sock") || !strings.Contains(s, "hello") {
		t.Fatalf("unexpected Shell output:\n%s", s)
	}
	calls, _ := os.ReadFile(logFile)
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) < 2 || !strings.HasSuffix(lines[0], "-- true") || !strings.HasSuffix(lines[1], "-- stdin-cmd") {
		t.Fatalf("stdin Shell must probe with `true` first, got calls:\n%s", calls)
	}

	// Default project still passes --project default and local: explicitly.
	defDrv := &Driver{Owner: "fleet-a", IncusBin: bin}
	defOut, err := defDrv.Shell(ctx, "vm-2", nil, "true")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(defOut), "--project default") || !strings.Contains(string(defOut), "local:vm-2 --") {
		t.Fatalf("default project must pass --project default and local: prefix, got:\n%s", defOut)
	}

	// Non-zero exit wraps vm.ShellError with exit code and stderr.
	_, err = drv.Shell(ctx, "vm-1", nil, "fail-cmd")
	var se *vm.ShellError
	if !errors.As(err, &se) || se.Code != 7 || !strings.Contains(se.Stderr, "boom") {
		t.Fatalf("expected ShellError(7, boom), got %v", err)
	}

	// InteractiveShell preserves exit code and streams stdout/stderr.
	var stdout, stderr bytes.Buffer
	code, err := drv.InteractiveShell(ctx, "vm-1", []string{"fail-cmd"}, nil, &stdout, &stderr)
	if err != nil || code != 7 || !strings.Contains(stderr.String(), "boom") {
		t.Fatalf("InteractiveShell = (%d, %v), stderr=%q", code, err, stderr.String())
	}
}

func TestShellDefaultDeadlineCancelsHungExec(t *testing.T) {
	origDef, origProbe := defaultShellTimeout, stdinProbeTimeout
	defaultShellTimeout, stdinProbeTimeout = 120*time.Millisecond, 120*time.Millisecond
	t.Cleanup(func() { defaultShellTimeout, stdinProbeTimeout = origDef, origProbe })

	bin := filepath.Join(t.TempDir(), "incus")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	drv := &Driver{Owner: "fleet-a", IncusBin: bin}
	t0 := time.Now()
	_, err := drv.Shell(context.Background(), "vm-1", strings.NewReader("payload"), "bash", "-s")
	if err == nil {
		t.Fatal("expected hung Shell to fail on deadline")
	}
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("hung Shell took %s, expected prompt timeout", d)
	}
}
