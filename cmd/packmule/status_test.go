package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/fleet"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/lima"
)

// A build box whose forwarded port refuses connections shows so in status and
// in status --json.
func TestStatusShowsClosedPort(t *testing.T) {
	v := fleet.VMView{Name: "packmule-build-2", Status: lima.StatusRunning, Guest: &guest.Status{Kind: "buildbox"}, PortClosed: true}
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
