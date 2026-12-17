//go:build linux

package hostload

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"time"
)

// System samples the real host.
type System struct{}

func readCPU() (cpuTimes, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuTimes{}, err
	}
	return parseProcStat(string(data))
}

func procTicks(pid int) uint64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	return parsePIDStat(string(data))
}

func memAvailable() (int64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return parseMeminfo(bufio.NewScanner(f))
}

// Sample measures CPU over one second, and the available memory.
func (System) Sample(ctx context.Context, vmPIDs []int) (Load, error) {
	a, err := readCPU()
	if err != nil {
		return Load{}, err
	}
	var vmA uint64
	for _, p := range vmPIDs {
		vmA += procTicks(p)
	}
	select {
	case <-ctx.Done():
		return Load{}, ctx.Err()
	case <-time.After(time.Second):
	}
	b, err := readCPU()
	if err != nil {
		return Load{}, err
	}
	var vmB uint64
	for _, p := range vmPIDs {
		vmB += procTicks(p)
	}
	var l Load
	if total := float64(b.total - a.total); total > 0 {
		l.CPUPercent = 100 * float64(b.busy-a.busy) / total
		if vmB > vmA {
			l.VMCPUPercent = min(100*float64(vmB-vmA)/total, l.CPUPercent)
		}
	}
	if l.MemAvailable, err = memAvailable(); err != nil {
		return Load{}, err
	}
	// Kernels without PSI have no such file; reserve_memory still applies.
	if psi, err := os.ReadFile("/proc/pressure/memory"); err == nil {
		l.MemPressure = parsePSI(string(psi))
	}
	return l, nil
}
