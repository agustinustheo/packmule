package hostload

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// OtherVMs lists the QEMU processes that are not VMs managed by this packmule
// config (identified by ownedPIDs and, for Lima, limaHome). procRoot is /proc;
// tests change it.
func OtherVMs(procRoot, limaHome string, ownedPIDs map[int]bool) []OtherVM {
	// Lima resolves links in LIMA_HOME, so QEMU's arguments name the real path.
	real := ""
	if limaHome != "" {
		real = limaHome
		if r, err := filepath.EvalSymlinks(limaHome); err == nil {
			real = r
		}
	}
	entries, _ := os.ReadDir(procRoot)
	var out []OtherVM
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if ownedPIDs[pid] {
			continue
		}
		b, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cmdline"))
		if err != nil || len(b) == 0 {
			continue
		}
		cmd := string(b)
		args := strings.Split(strings.TrimRight(cmd, "\x00"), "\x00")
		if !strings.HasPrefix(filepath.Base(args[0]), "qemu-system") {
			continue
		}
		if limaHome != "" && (strings.Contains(cmd, limaHome) || (real != "" && strings.Contains(cmd, real))) {
			continue
		}
		vm := OtherVM{PID: pid, Name: "?", RSS: rss(filepath.Join(procRoot, e.Name(), "status"))}
		for i, a := range args[:len(args)-1] {
			if a == "-name" {
				name, _ := strings.CutPrefix(args[i+1], "guest=")
				vm.Name, _, _ = strings.Cut(name, ",")
			}
		}
		switch {
		case strings.Contains(cmd, "incus"):
			vm.Manager = "incus"
		case strings.Contains(cmd, "lxd"):
			vm.Manager = "lxd"
		}
		out = append(out, vm)
	}
	return out
}

func rss(statusFile string) int64 {
	f, err := os.Open(statusFile)
	if err != nil {
		return 0
	}
	defer f.Close()
	v, _ := meminfoField(bufio.NewScanner(f), "VmRSS:")
	return v
}

// ProcessRSS returns the memory a process uses now, in bytes, or 0.
func ProcessRSS(pid int) int64 {
	return rss(filepath.Join("/proc", strconv.Itoa(pid), "status"))
}
