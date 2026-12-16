package lima

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agustinustheo/packmule/internal/state"
)

func TestIncompleteClone(t *testing.T) {
	dir := t.TempDir()
	l := Limactl{Home: dir, StateDir: dir, Path: filepath.Join(dir, "limactl"), Owner: "ours"}
	if err := os.WriteFile(l.Path, []byte("#!/bin/sh\necho \"$INSTANCES\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	st := state.Store{Dir: dir}
	lock, ok, err := st.TryLock("clone-packmule-build-1")
	if err != nil || !ok {
		t.Fatal(err)
	}
	const broken = `{"name":"packmule-build-1","status":"Broken"}`
	const owned = `{"name":"packmule-build-2","status":"Running","param":{"PackmuleOwner":"ours"}}`
	t.Setenv("INSTANCES", broken+"\n"+owned)
	list, err := l.List(t.Context())
	if err != nil || len(list) != 1 || list[0].Name != "packmule-build-2" {
		t.Fatalf("%v %v", list, err)
	}
	for _, instance := range []string{
		`{"name":"packmule-build-1","status":"Broken","param":{"PackmuleOwner":"foreign"}}`,
		`{"name":"packmule-build-1","status":"Running"}`,
		`{"name":"packmule-build-2","status":"Broken"}`,
	} {
		t.Setenv("INSTANCES", instance)
		if _, err := l.List(t.Context()); err == nil {
			t.Errorf("accepted %s", instance)
		}
	}
	lock.Release()
	t.Setenv("INSTANCES", broken)
	if _, err := l.List(t.Context()); err == nil {
		t.Fatal("ignored incomplete VM after lock released")
	}
}
