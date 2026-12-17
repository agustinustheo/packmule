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

// logOffsets returns the size of each serial log, where the output of the
// next boot starts.
func logOffsets(dir string) map[string]int64 {
	offs := map[string]int64{}
	for _, f := range serialLogs(dir) {
		if fi, err := os.Stat(f); err == nil {
			offs[f] = fi.Size()
		}
	}
	return offs
}

// watchBoot reads what the serial logs of the VM get after offs, until ctx
// ends, and returns the first line with a boot marker, or "".
func watchBoot(ctx context.Context, dir string, offs map[string]int64) string {
	maxMarker := 0
	for _, m := range bootMarkers {
		maxMarker = max(maxMarker, len(m))
	}
	// tail keeps the end of the last read of each log, so a marker that two
	// reads split is still found.
	tail := map[string][]byte{}
	t := time.NewTicker(bootPoll)
	defer t.Stop()
	for {
		for _, f := range serialLogs(dir) {
			fi, err := os.Stat(f)
			if err != nil {
				continue
			}
			off := offs[f]
			if fi.Size() < off {
				// Lima started the log again for this boot.
				off, offs[f], tail[f] = 0, 0, nil
			}
			if fi.Size() == off {
				continue
			}
			data, err := readFrom(f, off, fi.Size())
			if err != nil {
				continue
			}
			offs[f] = off + int64(len(data))
			buf := append(tail[f], data...)
			if line := markerLine(buf); line != "" {
				return line
			}
			if len(buf) > maxMarker {
				buf = buf[len(buf)-maxMarker:]
			}
			tail[f] = append([]byte(nil), buf...)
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
