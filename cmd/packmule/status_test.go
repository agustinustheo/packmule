package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/fleet"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/vm"
)

// A build box whose forwarded port refuses connections shows so in status and
// in status --json.
func TestStatusShowsClosedPort(t *testing.T) {
	v := fleet.VMView{Name: "packmule-build-2", Status: vm.StatusRunning, Guest: &guest.Status{Kind: "buildbox"}, PortClosed: true}
	if got := vmState(v); got != "running, port closed" {
		t.Fatalf("vmState = %q", got)
	}
	b, err := json.Marshal(fleet.VMReport{VMView: v})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"PortClosed":true`) {
		t.Fatalf("status --json lacks the closed port: %s", b)
	}
	// A box that does not answer says so first: the agent leaves it alone.
	quiet := v
	quiet.Guest = nil
	if got := vmState(quiet); got != "running, not answering" {
		t.Fatalf("no status and a closed port: vmState = %q", got)
	}
	v.PortClosed = false
	if got := vmState(v); got != "running" {
		t.Fatalf("an open port: vmState = %q", got)
	}
}

func TestCachedStatusRespectsFreshnessAndOverrides(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status.json")
	overridePath := filepath.Join(dir, "overrides.json")
	now := time.Now()
	raw, err := json.Marshal(struct {
		GeneratedAt time.Time    `json:"generated_at"`
		Data        fleet.Report `json:"data"`
	}{GeneratedAt: now, Data: fleet.Report{Host: "mbp-max"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statusPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rep, ok := fleet.ReadCachedStatus(dir, 30*time.Second, overridePath)
	if !ok || rep.Host != "mbp-max" {
		t.Fatalf("expected fresh cached report, got %+v, %v", rep, ok)
	}
	// Newer overrides file invalidates cached status immediately.
	future := now.Add(2 * time.Second)
	if err := os.WriteFile(overridePath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(overridePath, future, future)
	if _, ok := fleet.ReadCachedStatus(dir, 30*time.Second, overridePath); ok {
		t.Fatal("cached status must invalidate when overrides.json is newer")
	}
	// Expired generated_at invalidates cached status.
	old, _ := json.Marshal(struct {
		GeneratedAt time.Time    `json:"generated_at"`
		Data        fleet.Report `json:"data"`
	}{GeneratedAt: now.Add(-time.Minute), Data: fleet.Report{Host: "mbp-max"}})
	_ = os.WriteFile(statusPath, old, 0o600)
	if _, ok := fleet.ReadCachedStatus(dir, 30*time.Second); ok {
		t.Fatal("expired cached status must not be returned")
	}
}
