package hostload

import (
	"bufio"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type cpuTimes struct{ busy, total uint64 }

var (
	topCPU  = regexp.MustCompile(`CPU usage:\s*([0-9.]+)% user,\s*([0-9.]+)% sys`)
	hidIdle = regexp.MustCompile(`"HIDIdleTime"\s*=\s*([0-9]+)`)
	psiSome = regexp.MustCompile(`(?m)^some\s.*\bavg10=([0-9.]+)`)
	// The system-wide count in `pmset -g assertions`.
	displayAssert = regexp.MustCompile(`(?m)^\s*PreventUserIdleDisplaySleep\s+([0-9]+)\s*$`)
	pageSize      = regexp.MustCompile(`page size of ([0-9]+) bytes`)
	vmLine        = regexp.MustCompile(`^(Pages free|Pages inactive|Pages speculative|Pages purgeable):\s+([0-9]+)`)
)

func parseTop(out string) (float64, error) {
	m := topCPU.FindAllStringSubmatch(out, -1)
	if len(m) == 0 {
		return 0, fmt.Errorf("top printed no CPU usage line")
	}
	last := m[len(m)-1]
	u, _ := strconv.ParseFloat(last[1], 64)
	s, _ := strconv.ParseFloat(last[2], 64)
	return u + s, nil
}

func parseVMStat(out string) (int64, error) {
	ps := int64(16384)
	if m := pageSize.FindStringSubmatch(out); m != nil {
		ps, _ = strconv.ParseInt(m[1], 10, 64)
	}
	var pages int64
	found := false
	for _, line := range strings.Split(out, "\n") {
		if m := vmLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			n, _ := strconv.ParseInt(m[2], 10, 64)
			if m[1] != "Pages purgeable" {
				pages += n
			}
			found = true
		}
	}
	if !found {
		return 0, fmt.Errorf("vm_stat printed no page counts")
	}
	return pages * ps, nil
}

func parseIdle(out string) (time.Duration, bool) {
	m := hidIdle.FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	ns, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(ns), true
}

func parseVMCPU(out string, ncpu int) float64 {
	var sum float64
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if strings.Contains(line, "com.apple.Virtualization.VirtualMachine") || strings.Contains(line, "qemu-system") {
			v, _ := strconv.ParseFloat(f[0], 64)
			sum += v
		}
	}
	return sum / float64(ncpu)
}

func pressureLevel(v string) string {
	switch strings.TrimSpace(v) {
	case "1":
		return "normal"
	case "2":
		return "warning"
	case "4":
		return "critical"
	}
	return "normal"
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
		// guest and guest_nice are already part of user and nice.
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

func parseMeminfo(sc *bufio.Scanner) (int64, error) {
	return meminfoField(sc, "MemAvailable:")
}

// meminfoField returns a field of /proc/meminfo, such as MemTotal:, in bytes.
func meminfoField(sc *bufio.Scanner, field string) (int64, error) {
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == field {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return kb * 1024, nil
		}
	}
	return 0, fmt.Errorf("/proc/meminfo has no %s line", field)
}

// parseDisplayAwake reads `pmset -g assertions`: true when an app holds
// PreventUserIdleDisplaySleep.
func parseDisplayAwake(out string) bool {
	m := displayAssert.FindStringSubmatch(out)
	return m != nil && m[1] != "0"
}

// psiValue returns the "some avg10" value of a PSI file, or -1.
func psiValue(out string) float64 {
	m := psiSome.FindStringSubmatch(out)
	if m == nil {
		return -1
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return -1
	}
	return v
}

// parsePSI reads /proc/pressure/memory. The "some avg10" value is the share of
// the last 10 seconds in which a task waited for memory. Above 10% is a
// warning and above 30% is critical, as on macOS. It returns "" when the line
// is missing.
func parsePSI(out string) string {
	v := psiValue(out)
	switch {
	case v < 0:
		return ""
	case v > 30:
		return "critical"
	case v > 10:
		return "warning"
	}
	return "normal"
}
