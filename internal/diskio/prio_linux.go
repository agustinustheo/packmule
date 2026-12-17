package diskio

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

const (
	ioprioWhoProcess = 1
	ioprioClassShift = 13
	ioprioClassBE    = 2
	ioprioClassIdle  = 3
)

// prioValue is the ioprio for a configured priority. normal is 0: the
// process follows its CPU nice level, as without packmule.
func prioValue(priority string) int {
	switch priority {
	case "low":
		return ioprioClassBE<<ioprioClassShift | 7
	case "idle":
		return ioprioClassIdle << ioprioClassShift
	}
	return 0
}

// SetPriority gives every thread of the process the disk priority (normal,
// low or idle) and reports whether it changed one. A process may lower its
// own priority without root. The kernel's BFQ scheduler honors all levels;
// mq-deadline honors only the idle class.
func SetPriority(pid int, priority string) (bool, error) {
	want := prioValue(priority)
	tasks, err := os.ReadDir(filepath.Join("/proc", strconv.Itoa(pid), "task"))
	if err != nil {
		return false, err
	}
	changed := false
	for _, t := range tasks {
		tid, err := strconv.Atoi(t.Name())
		if err != nil {
			continue
		}
		cur, _, errno := syscall.Syscall(syscall.SYS_IOPRIO_GET, ioprioWhoProcess, uintptr(tid), 0)
		if errno == 0 && int(cur) == want {
			continue
		}
		if _, _, errno := syscall.Syscall(syscall.SYS_IOPRIO_SET, ioprioWhoProcess, uintptr(tid), uintptr(want)); errno != 0 {
			if errno == syscall.ESRCH {
				continue // the thread ended
			}
			return changed, errno
		}
		changed = true
	}
	return changed, nil
}

// Priority returns the configured name of the process's disk priority, or
// the raw class and level when it is not one packmule sets.
func Priority(pid int) (string, error) {
	cur, _, errno := syscall.Syscall(syscall.SYS_IOPRIO_GET, ioprioWhoProcess, uintptr(pid), 0)
	if errno != 0 {
		return "", errno
	}
	for _, p := range []string{"normal", "low", "idle"} {
		if int(cur) == prioValue(p) {
			return p, nil
		}
	}
	return "class " + strconv.Itoa(int(cur)>>ioprioClassShift) + " level " + strconv.Itoa(int(cur)&7), nil
}
