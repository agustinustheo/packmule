package lima

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A guest that cannot mount its disk stops in the initramfs shell or waits
// for a manual fsck. Lima then waits for SSH until lima.start_timeout ends.
// watchBoot reads the serial logs while a start runs and ends the start at
// the first of these markers.
var bootMarkers = []string{
	"(initramfs)",
	"RUN fsck MANUALLY",
	"Kernel panic - not syncing",
	"You are in emergency mode",
	"Give root password for maintenance",
}

// bootPoll is how often watchBoot reads the serial logs. Tests lower it.
var bootPoll = 2 * time.Second

// BootError is a start that ended because the guest stopped booting.
type BootError struct {
	VM string
	// Line is the serial log line with the marker.
	Line string
}

func (e *BootError) Error() string {
	return fmt.Sprintf("starting VM %s failed: the guest stopped booting; its serial log shows %q", e.VM, e.Line)
}

// serialLogs returns the serial logs of a VM: serial.log, serialp.log and
// serialv.log with QEMU, serialv.log with VZ.
func serialLogs(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "serial*.log"))
	return files
}

// logPos is where the output of the next boot starts in a serial log: its
// size, the file, and the bytes just before that point. A log that Lima
// replaces or writes again from its start no longer has those bytes there.
type logPos struct {
	off  int64
	fi   os.FileInfo
	tail []byte
	// carry is the end of what this boot wrote, so a marker that two reads
	// split is still found. An earlier boot's marker is never in it.
	carry []byte
}

// idWindow is how many bytes before the end of a log identify it: enough to
// hold the kernel's timestamps, which differ from boot to boot.
const idWindow = 4096

// maxMarker is the length of the longest boot marker.
var maxMarker = func() int {
	n := 0
	for _, m := range bootMarkers {
		n = max(n, len(m))
	}
	return n
}()

// logOffsets returns the end of each serial log, where the output of the
// next boot starts.
func logOffsets(dir string) map[string]logPos {
	offs := map[string]logPos{}
	for _, f := range serialLogs(dir) {
		if fi, err := os.Stat(f); err == nil {
			tail, _ := readFrom(f, max(0, fi.Size()-idWindow), fi.Size())
			offs[f] = logPos{off: fi.Size(), fi: fi, tail: tail}
		}
	}
	return offs
}

// rewritten reports whether the log at f is no longer the one at p: Lima
// replaced it, or truncated it and wrote it again.
func rewritten(f string, fi os.FileInfo, p logPos) bool {
	if p.fi == nil {
		return false
	}
	if !os.SameFile(fi, p.fi) || fi.Size() < p.off {
		return true
	}
	// Written again to the same size: an append would have grown it.
	if fi.Size() == p.off && !fi.ModTime().Equal(p.fi.ModTime()) {
		return true
	}
	if len(p.tail) == 0 {
		return false
	}
	now, err := readFrom(f, p.off-int64(len(p.tail)), p.off)
	return err == nil && !bytes.Equal(now, p.tail)
}

// watchBoot reads what the serial logs of the VM get after offs, until ctx
// ends, and returns the first line with a boot marker, or "".
func watchBoot(ctx context.Context, dir string, offs map[string]logPos) string {
	t := time.NewTicker(bootPoll)
	defer t.Stop()
	for {
		for _, f := range serialLogs(dir) {
			fi, err := os.Stat(f)
			if err != nil {
				continue
			}
			p := offs[f]
			if rewritten(f, fi, p) {
				// Lima started the log again for this boot.
				p = logPos{}
			}
			if fi.Size() == p.off {
				p.fi = fi
				offs[f] = p
				continue
			}
			data, err := readFrom(f, p.off, fi.Size())
			if err != nil {
				continue
			}
			buf := append(append([]byte(nil), p.carry...), data...)
			if line := markerLine(buf); line != "" {
				return line
			}
			end := buf[max(0, len(buf)-maxMarker):]
			tail := append(append([]byte(nil), p.tail...), data...)
			tail = tail[max(0, len(tail)-idWindow):]
			offs[f] = logPos{off: p.off + int64(len(data)), fi: fi, tail: tail, carry: append([]byte(nil), end...)}
		}
		select {
		case <-ctx.Done():
			return ""
		case <-t.C:
		}
	}
}

func readFrom(path string, off, end int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.NewSectionReader(f, off, end-off))
}

// markerLine returns the line of buf with the first boot marker, or "".
func markerLine(buf []byte) string {
	for _, m := range bootMarkers {
		i := bytes.Index(buf, []byte(m))
		if i < 0 {
			continue
		}
		start := bytes.LastIndexByte(buf[:i], '\n') + 1
		end := len(buf)
		if j := bytes.IndexByte(buf[i:], '\n'); j >= 0 {
			end = i + j
		}
		line := strings.TrimSpace(strings.ToValidUTF8(string(buf[start:end]), ""))
		if len(line) > 200 {
			line = line[:200]
		}
		return line
	}
	return ""
}
