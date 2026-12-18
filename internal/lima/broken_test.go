package lima

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Broken VM refuses a plain stop; ForceStop uses --force.
func TestForceStop(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	l := Limactl{Home: dir, Path: filepath.Join(dir, "limactl")}
	if err := os.WriteFile(l.Path, []byte("#!/bin/sh\necho \"$*\" >> "+log+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.ForceStop(t.Context(), "packmule-build-1"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if got := strings.TrimSpace(string(b)); got != "stop --tty=false --force packmule-build-1" {
		t.Fatalf("calls:\n%s", got)
	}
}

func TestSaveLogsKeepsTheNewest(t *testing.T) {
	home, st := t.TempDir(), t.TempDir()
	l := Limactl{Home: home, StateDir: st}
	vm := filepath.Join(home, "packmule-build-1")
	if err := os.MkdirAll(vm, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"lima.yaml", "ha.stderr.log", "serial.log", "serialv.log", "diffdisk"} {
		if err := os.WriteFile(filepath.Join(vm, f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := l.SaveLogs(t.Context(), "packmule-build-1")
	if err != nil || !strings.HasPrefix(dir, filepath.Join(st, "broken", "packmule-build-1-")) {
		t.Fatalf("%q %v", dir, err)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if got := strings.Join(names, " "); got != "ha.stderr.log lima.yaml serial.log serialv.log" {
		t.Fatalf("saved %s", got)
	}
	for i := 0; i < keepLogs+2; i++ {
		if err := os.MkdirAll(filepath.Join(st, "broken", "old-"+string(rune('a'+i))), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.SaveLogs(t.Context(), "packmule-build-1"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(st, "broken")); len(entries) != keepLogs {
		t.Fatalf("kept %d folders, want %d", len(entries), keepLogs)
	}
	if dir, err := l.SaveLogs(t.Context(), "packmule-build-9"); dir != "" || err != nil {
		t.Fatalf("nothing to save: %q %v", dir, err)
	}
}
