package lima

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A guest that drops to the initramfs shell ends the start at once, with a
// BootError, instead of after lima.start_timeout. The marker in the log of an
// earlier boot does not count.
func TestStartEndsWhenGuestStopsBooting(t *testing.T) {
	old := bootPoll
	bootPoll = 20 * time.Millisecond
	defer func() { bootPoll = old }()
	dir := t.TempDir()
	name := "packmule-build-1"
	vmDir := filepath.Join(dir, name)
	if err := os.MkdirAll(vmDir, 0o700); err != nil {
		t.Fatal(err)
	}
	serial := filepath.Join(vmDir, "serialv.log")
	// An earlier boot that stopped in the initramfs.
	if err := os.WriteFile(serial, []byte("Begin: Running /scripts/local-block ... done.\n(initramfs) "), 0o600); err != nil {
		t.Fatal(err)
	}
	l := Limactl{Home: dir, StateDir: dir, Path: filepath.Join(dir, "limactl"), Owner: "ours"}
	write := func(script string) {
		if err := os.WriteFile(l.Path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// This boot works: the old marker must not end it.
	write("sleep 0.3\nprintf 'Ubuntu 24.04 LTS lima-packmule-build-1 hvc0\\n' >> " + serial + "\n")
	if err := l.Start(t.Context(), name); err != nil {
		t.Fatalf("a boot that works failed on the marker of an earlier boot: %v", err)
	}

	// This boot stops in the initramfs and would hang until the timeout.
	write("printf 'Gave up waiting for root file system device.\\nALERT!  UUID=1234 does not exist.  Dropping to a shell!\\n\\n\\nBusyBox v1.36.1 built-in shell (ash)\\n(initr' >> " + serial + "\nsleep 0.1\nprintf 'amfs) ' >> " + serial + "\nexec sleep 30\n")
	begin := time.Now()
	err := l.Start(t.Context(), name)
	var be *BootError
	if !errors.As(err, &be) {
		t.Fatalf("want a BootError, got %v", err)
	}
	if took := time.Since(begin); took > 10*time.Second {
		t.Fatalf("the start ended after %s, want at once", took)
	}
	if be.VM != name || be.Line == "" {
		t.Fatalf("BootError lacks the VM or the line: %+v", be)
	}

	// QEMU starts the log again on each boot; a shorter log is all new.
	write(": > " + serial + "\nprintf '/dev/vda1: UNEXPECTED INCONSISTENCY; RUN fsck MANUALLY.\\n' >> " + serial + "\nexec sleep 30\n")
	err = l.Start(t.Context(), name)
	if !errors.As(err, &be) || be.Line != "/dev/vda1: UNEXPECTED INCONSISTENCY; RUN fsck MANUALLY." {
		t.Fatalf("a log that started again: want a BootError with the fsck line, got %v", err)
	}
}

func TestMarkerLine(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"[  OK  ] Reached target Basic System.\r\n", ""},
		{"update-initramfs: Generating /boot/initrd.img-6.8.0\n", ""},
		{"x\r\n/dev/vda1: UNEXPECTED INCONSISTENCY; RUN fsck MANUALLY.\r\n\t(i.e., without -a or -p options)\n", "/dev/vda1: UNEXPECTED INCONSISTENCY; RUN fsck MANUALLY."},
		{"You are in emergency mode. After logging in, type \"journalctl -xb\"\n", "You are in emergency mode. After logging in, type \"journalctl -xb\""},
		{"[    2.1] Kernel panic - not syncing: VFS: Unable to mount root fs\n", "[    2.1] Kernel panic - not syncing: VFS: Unable to mount root fs"},
	} {
		if got := markerLine([]byte(c.in)); got != c.want {
			t.Errorf("markerLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
