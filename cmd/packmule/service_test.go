package main

import (
	"strings"
	"testing"
)

// The VMs run in the agent unit's cgroup. A restart of the agent must not
// kill QEMU, which can corrupt a guest's disk.
func TestSystemdUnitLeavesVMsRunning(t *testing.T) {
	if !strings.Contains(systemdUnit, "\nKillMode=process\n") {
		t.Fatalf("the systemd unit must set KillMode=process:\n%s", systemdUnit)
	}
}
