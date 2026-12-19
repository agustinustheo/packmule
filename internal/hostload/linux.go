//go:build linux

package hostload

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

var sampleWindow = time.Second

// System samples the real Linux host, reusing the prior CPU snapshot when 1-30s
// old with the same VM PIDs so agent passes avoid sleeping.
type System struct {
	mu     sync.Mutex
	prevAt time.Time
	prev   cpuTimes
	prevVM map[int]uint64
}

// Start seeds the initial CPU snapshot at agent startup.
func (s *System) Start(context.Context, time.Duration) {
	if c, err := readCPU(); err == nil {
		s.mu.Lock()
		if s.prevAt.IsZero() {
			s.prev, s.prevAt = c, time.Now()
		}
		s.mu.Unlock()
	}
}

func readCPU() (cpuTimes, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuTimes{}, err
	}
	return parseProcStat(string(data))
}

func readVMTicks(pids []int) map[int]uint64 {
	if len(pids) == 0 {
		return nil
	}
	m := make(map[int]uint64, len(pids))
	for _, p := range pids {
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p)); err == nil {
			m[p] = parsePIDStat(string(data))
		}
	}
	return m
}

func readMeminfo() (avail, total int64, err error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	return parseMeminfoBytes(string(b))
}

func readMemoryPSI() (float64, string) {
	b, err := os.ReadFile("/proc/pressure/memory")
	if err != nil {
		return -1, ""
	}
	s := string(b)
	v := psiValue(s)
	return v, psiLevel(v)
}

func (s *System) Sample(ctx context.Context, vmPIDs []int) (Load, error) {
	now := time.Now()
	s.mu.Lock()
	age := now.Sub(s.prevAt)
	havePrev := !s.prevAt.IsZero() && age >= sampleWindow && age <= 30*time.Second
	a, prevVM := s.prev, s.prevVM
	s.mu.Unlock()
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
		if a, err = readCPU(); err != nil {
			return Load{}, err
		}
		prevVM = readVMTicks(vmPIDs)
		timer := time.NewTimer(sampleWindow)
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
	s.prevAt, s.prev, s.prevVM = now, b, curVM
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
	if l.MemAvailable, l.MemTotal, err = readMeminfo(); err != nil {
		return Load{}, err
	}
	l.MemPSI, l.MemPressure = readMemoryPSI()
	return l, nil
}

// SampleMemory reads available memory and Linux memory PSI without sleeping.
func (*System) SampleMemory(_ context.Context) (Load, error) {
	avail, total, err := readMeminfo()
	if err != nil {
		return Load{}, err
	}
	psi, press := readMemoryPSI()
	return Load{MemAvailable: avail, MemTotal: total, MemPSI: psi, MemPressure: press}, nil
}
