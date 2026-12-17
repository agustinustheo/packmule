package lima

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// A probe such as packmule status holds a shared lock for a moment: a start
// that lands then waits for it instead of failing.
func TestStartWaitsForALockProbe(t *testing.T) {
	dir := t.TempDir()
	l := Limactl{Home: dir, StateDir: dir, Path: filepath.Join(dir, "limactl"), Owner: "ours"}
	if err := os.WriteFile(l.Path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	lock, ok, err := st.TryLock(StartLock("packmule-build-base"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	lock.Release()
	f, err := os.Open(filepath.Join(dir, StartLock("packmule-build-base")+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	fd := int(f.Fd())
	released := make(chan struct{})
	time.AfterFunc(10*time.Millisecond, func() {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		close(released)
	})
	err = l.Start(t.Context(), "packmule-build-base")
	<-released
	if err != nil {
		t.Fatalf("a start during a lock probe: %v", err)
	}
}
