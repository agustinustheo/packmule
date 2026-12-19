package hostload

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type cpuTimes struct{ busy, total uint64 }

func parseTop(out string) (float64, error) {
	var user, sys float64
	found := false
	for _, line := range strings.Split(out, "\n") {
		idx := strings.Index(line, "CPU usage:")
		if idx < 0 {
			continue
		}
		fields := strings.Fields(line[idx+len("CPU usage:"):])
		if len(fields) >= 4 {
			u, err1 := strconv.ParseFloat(strings.TrimSuffix(fields[0], "%"), 64)
			s, err2 := strconv.ParseFloat(strings.TrimSuffix(fields[2], "%"), 64)
			if err1 == nil && err2 == nil {
				user, sys, found = u, s, true
			}
		}
	}
	if !found {
		return 0, fmt.Errorf("top printed no CPU usage line")
	}
	return user + sys, nil
}

// parseIOStatCPU parses the final 1-second sample row of `iostat -C -n 0 -c 2 -w 1`
// on macOS, returning host-wide user + sys CPU percentage.
func parseIOStatCPU(out string) (float64, error) {
	usIdx, syIdx := -1, -1
	var pct float64
	rows := 0
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if usIdx < 0 {
			for i, f := range fields {
				if f == "us" {
					usIdx = i
				} else if f == "sy" {
					syIdx = i
				}
			}
			continue
		}
		if len(fields) <= max(usIdx, syIdx) {
			continue
		}
		u, err1 := strconv.ParseFloat(fields[usIdx], 64)
		s, err2 := strconv.ParseFloat(fields[syIdx], 64)
		if err1 == nil && err2 == nil {
			pct = min(100, max(0, u+s))
			rows++
		}
	}
	if rows < 2 {
		return 0, fmt.Errorf("iostat printed fewer than 2 CPU samples")
	}
	return pct, nil
}

func parseVMStat(out string) (int64, error) {
	ps := int64(16384)
	if i := strings.Index(out, "page size of "); i >= 0 {
		rest := out[i+len("page size of "):]
		if f := strings.Fields(rest); len(f) > 0 {
			if n, err := strconv.ParseInt(f[0], 10, 64); err == nil && n > 0 {
				ps = n
			}
		}
	}
	var pages int64
	found := false
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch k {
		case "Pages free", "Pages inactive", "Pages speculative":
			if n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), "."), 10, 64); err == nil {
				pages += n
				found = true
			}
		case "Pages purgeable":
			found = true
		}
	}
	if !found {
		return 0, fmt.Errorf("vm_stat printed no page counts")
	}
	return pages * ps, nil
}

func parseIdle(out string) (time.Duration, bool) {
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, `"HIDIdleTime"`); i >= 0 {
			if _, rhs, ok := strings.Cut(line[i:], "="); ok {
				if ns, err := strconv.ParseInt(strings.TrimSpace(rhs), 10, 64); err == nil {
					return time.Duration(ns), true
				}
			}
		}
	}
	return 0, false
}

func parsePSCPU(out string, ncpu int) (total, vm float64) {
	if ncpu < 1 {
		ncpu = 1
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			continue
		}
		total += v
		if strings.Contains(line, "com.apple.Virtualization.VirtualMachine") || strings.Contains(line, "qemu-system") {
			vm += v
		}
	}
	return min(100, total/float64(ncpu)), min(100, vm/float64(ncpu))
}

func parseVMCPU(out string, ncpu int) float64 {
	_, vm := parsePSCPU(out, ncpu)
	return vm
}

func pressureLevel(v string) string {
	switch strings.TrimSpace(v) {
	case "2":
		return "warning"
	case "4":
		return "critical"
	default:
		return "normal"
	}
}

func parseProcStat(data string) (cpuTimes, error) {
	line, _, _ := strings.Cut(data, "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return cpuTimes{}, fmt.Errorf("/proc/stat has no cpu line")
	}
	var t cpuTimes
	for i, s := range f[1:] {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return cpuTimes{}, fmt.Errorf("/proc/stat value %q is not a number", s)
		}
		if i >= 8 {
			continue
		}
		t.total += v
		if i != 3 && i != 4 {
			t.busy += v
		}
	}
	return t, nil
}

func parsePIDStat(data string) uint64 {
	end := strings.LastIndexByte(data, ')')
	if end < 0 {
		return 0
	}
	f := strings.Fields(data[end+1:])
	if len(f) < 13 {
		return 0
	}
	u, _ := strconv.ParseUint(f[11], 10, 64)
	s, _ := strconv.ParseUint(f[12], 10, 64)
	return u + s
}

func meminfoField(sc *bufio.Scanner, key string) (int64, error) {
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == key {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			return kb * 1024, err
		}
	}
	return 0, fmt.Errorf("/proc/meminfo has no %s line", key)
}

func parseMeminfo(sc *bufio.Scanner) (int64, error) { return meminfoField(sc, "MemAvailable:") }

func parseMeminfoBytes(data string) (avail, total int64, err error) {
	haveAvail := false
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "MemAvailable:":
			if kb, perr := strconv.ParseInt(f[1], 10, 64); perr == nil {
				avail, haveAvail = kb*1024, true
			}
		case "MemTotal:":
			if kb, perr := strconv.ParseInt(f[1], 10, 64); perr == nil {
				total = kb * 1024
			}
		}
		if haveAvail && total > 0 {
			break
		}
	}
	if !haveAvail {
		return 0, total, fmt.Errorf("/proc/meminfo has no MemAvailable: line")
	}
	return avail, total, nil
}

func parseDisplayAwake(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "PreventUserIdleDisplaySleep" {
			return f[1] != "0"
		}
	}
	return false
}

// ParsePSIAvg10 extracts the some/full avg10 percentages from a Linux PSI file.
func ParsePSIAvg10(out string) (some, full float64, ok bool) {
	some = -1
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		for _, tok := range f[1:] {
			if raw, found := strings.CutPrefix(tok, "avg10="); found {
				if v, err := strconv.ParseFloat(raw, 64); err == nil {
					switch f[0] {
					case "some":
						some, ok = v, true
					case "full":
						full = v
					}
				}
				break
			}
		}
	}
	return some, full, ok
}

func psiValue(out string) float64 {
	some, _, _ := ParsePSIAvg10(out)
	return some
}

func psiLevel(v float64) string {
	switch {
	case v < 0:
		return ""
	case v > 30:
		return "critical"
	case v > 10:
		return "warning"
	default:
		return "normal"
	}
}

func parsePSI(out string) string { return psiLevel(psiValue(out)) }
