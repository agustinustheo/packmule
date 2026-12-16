package lima

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/state"
)

func TestStartHoldsLock(t *testing.T) {
	dir := t.TempDir()
	l := Limactl{Home: dir, StateDir: dir, Path: filepath.Join(dir, "limactl"), Owner: "ours"}
	// start waits until the test removes the gate file.
	gate := filepath.Join(dir, "gate")
	script := "#!/bin/sh\nif [ \"$1\" = start ]; then while [ -e " + gate + " ]; do sleep 0.05; done; fi\n"
	if err := os.WriteFile(l.Path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	st := state.Store{Dir: dir}
	done := make(chan error, 1)
	go func() { done <- l.Start(t.Context(), "packmule-build-1") }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if locked, _ := st.Locked(StartLock("packmule-build-1")); locked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Start does not hold the start lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := l.Start(t.Context(), "packmule-build-1"); err == nil || !strings.Contains(err.Error(), "already starting") {
		t.Fatalf("second start of the same VM: %v", err)
	}
	os.Remove(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if locked, _ := st.Locked(StartLock("packmule-build-1")); locked {
		t.Fatal("Start keeps the lock after limactl start ended")
	}
}
