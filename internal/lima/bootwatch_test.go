package lima

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// A log that Lima writes again from its start, between two reads, to the
// same size or more, or replaces with a new file, is read from its start.
func TestWatchBootSeesARewrittenLog(t *testing.T) {
	old := bootPoll
	bootPoll = 20 * time.Millisecond
	defer func() { bootPoll = old }()
	dir := t.TempDir()
	serial := filepath.Join(dir, "serial.log")
	first := "[    1.000001] boot\n(initramfs) "
	if err := os.WriteFile(serial, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	watch := func() string {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		return watchBoot(ctx, dir, logOffsets(dir))
	}
	offs := logOffsets(dir)
	// Truncated and written again to the same size: the same failure.
	if err := os.WriteFile(serial, []byte("[    1.000002] boot\n(initramfs) "), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if line := watchBoot(ctx, dir, offs); line != "(initramfs)" {
		t.Fatalf("a log written again to the same size: want the marker, got %q", line)
	}
	// The same failure again, with the same banner at the end: only an
	// earlier timestamp differs.
	banner := "\nBusyBox v1.36.1 (Ubuntu 1:1.36.1-6ubuntu3) built-in shell (ash)\nEnter 'help' for a list of built-in commands.\n\n(initramfs) "
	if err := os.WriteFile(serial, []byte("[    1.000003] boot"+banner), 0o600); err != nil {
		t.Fatal(err)
	}
	offs = logOffsets(dir)
	if err := os.WriteFile(serial, []byte("[    1.000004] boot"+banner), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx3, cancel3 := context.WithTimeout(t.Context(), time.Second)
	defer cancel3()
	if line := watchBoot(ctx3, dir, offs); line != "(initramfs)" {
		t.Fatalf("the same failure written again: want the marker, got %q", line)
	}
	// A long log: the boots share more than the 4 KiB window, and differ
	// only inside it.
	shared := strings.Repeat("[    0.100000] same line of an early boot\n", 200)
	if err := os.WriteFile(serial, []byte(shared+"[    1.000005] boot"+banner), 0o600); err != nil {
		t.Fatal(err)
	}
	offs = logOffsets(dir)
	if err := os.WriteFile(serial, []byte(shared+"[    1.000006] boot"+banner+"x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx4, cancel4 := context.WithTimeout(t.Context(), time.Second)
	defer cancel4()
	if line := watchBoot(ctx4, dir, offs); line != "(initramfs) x" {
		t.Fatalf("a long log written again: want the marker, got %q", line)
	}
	// Nothing new: the old marker does not count.
	if line := watch(); line != "" {
		t.Fatalf("an unchanged log: want no marker, got %q", line)
	}
	// Replaced by a new file with the same content.
	offs = logOffsets(dir)
	tmp := serial + ".new"
	if err := os.WriteFile(tmp, []byte("[    1.000002] boot\n(initramfs) "), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, serial); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
	defer cancel2()
	if line := watchBoot(ctx2, dir, offs); line != "(initramfs)" {
		t.Fatalf("a replaced log: want the marker, got %q", line)
	}
}
