package lima

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A limactl that ends well while a child keeps its output open has worked.
func TestRunIgnoresOutputHeldOpen(t *testing.T) {
	old := waitDelay
	waitDelay = 100 * time.Millisecond
	defer func() { waitDelay = old }()
	dir := t.TempDir()
	l := Limactl{Home: dir, StateDir: dir, Path: filepath.Join(dir, "limactl")}
	if err := os.WriteFile(l.Path, []byte("#!/bin/sh\nsleep 2 &\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	if err := l.run(t.Context(), "testing"); err != nil {
		t.Fatalf("run = %v, want nil", err)
	}
	if took := time.Since(begin); took > 3*time.Second {
		t.Fatalf("run waited %s for the output", took)
	}
}
