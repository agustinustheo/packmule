//go:build linux

package hostload

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

// System samples the real host. Reusing one System across passes lets Linux
// compute CPU from the previous snapshot when it is 1-30 s old and the same VMs
// run, avoiding a 1 s sleep on every pass.
type System struct {
	mu     sync.Mutex
	prevAt time.Time
	prev   cpuTimes
	prevVM map[int]uint64
}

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

func readVMTicks(pids []int) map[int]uint64 {
	if len(pids) == 0 {
		return nil
	}
	m := make(map[int]uint64, len(pids))
	for _, p := range pids {
		m[p] = procTicks(p)
	}
	return m
}

func memAvailable() (int64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return parseMeminfo(bufio.NewScanner(f))
}

// Sample measures CPU and available memory. When called again within 1-30 s on
// the same System with the same VMs, it computes CPU from the previous snapshot
// without sleeping.
func (s *System) Sample(ctx context.Context, vmPIDs []int) (Load, error) {
	now := time.Now()
	s.mu.Lock()
	age := now.Sub(s.prevAt)
	havePrev := !s.prevAt.IsZero() && age >= time.Second && age <= 30*time.Second
	a := s.prev
	prevVM := s.prevVM
	s.mu.Unlock()
	// A VM that started or stopped since the snapshot used CPU that the
	// snapshot cannot count, which would look like CPU outside the VMs.
	if len(prevVM) != len(vmPIDs) {
		havePrev = false
	}
	for _, p := range vmPIDs {
		if _, ok := prevVM[p]; !ok {
			havePrev = false
		}
	}

	if !havePrev {
		var err error
		a, err = readCPU()
		if err != nil {
			return Load{}, err
		}
		prevVM = readVMTicks(vmPIDs)
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Load{}, ctx.Err()
		case <-timer.C:
		}
		now = time.Now()
	}

	b, err := readCPU()
	if err != nil {
		return Load{}, err
	}
	curVM := readVMTicks(vmPIDs)

	s.mu.Lock()
	s.prevAt = now
	s.prev = b
	s.prevVM = curVM
	s.mu.Unlock()

	var l Load
	if b.total > a.total {
		total := float64(b.total - a.total)
		if b.busy > a.busy {
			l.CPUPercent = 100 * float64(b.busy-a.busy) / total
		}
		var vmDelta uint64
		for p, cur := range curVM {
			if prev, ok := prevVM[p]; ok && cur > prev {
				vmDelta += cur - prev
			}
		}
		if vmDelta > 0 {
			l.VMCPUPercent = min(100*float64(vmDelta)/total, l.CPUPercent)
		}
	}
	if l.MemAvailable, err = memAvailable(); err != nil {
		return Load{}, err
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		l.MemTotal, _ = meminfoField(bufio.NewScanner(f), "MemTotal:")
		f.Close()
	}
	// Kernels without PSI have no such file; reserve_memory still applies.
	l.MemPSI = -1
	if psi, err := os.ReadFile("/proc/pressure/memory"); err == nil {
		l.MemPressure = parsePSI(string(psi))
		l.MemPSI = psiValue(string(psi))
	}
	return l, nil
}

// SampleMemory reads only available memory and Linux memory PSI without sleeping.
func (*System) SampleMemory(_ context.Context) (Load, error) {
	avail, err := memAvailable()
	if err != nil {
		return Load{}, err
	}
	l := Load{MemAvailable: avail, MemPSI: -1}
	if psi, err := os.ReadFile("/proc/pressure/memory"); err == nil {
		l.MemPressure = parsePSI(string(psi))
		l.MemPSI = psiValue(string(psi))
	}
	return l, nil
}
