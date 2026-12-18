package hostload

import (
	"os/exec"
	"strconv"
	"strings"
)

// OtherVMs finds other VMs only on Linux.
func OtherVMs(procRoot, limaHome string, ownedPIDs map[int]bool) []OtherVM { return nil }

// ProcessRSS returns the memory a process uses now, in bytes, or 0.
func ProcessRSS(pid int) int64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return kb << 10
}
