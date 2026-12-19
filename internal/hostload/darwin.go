//go:build darwin

package hostload

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// System samples the real macOS host. When Start is called (in the agent), a
// background goroutine refreshes 1-second host-wide CPU usage asynchronously so
// Sample never blocks on the measurement window.
type System struct {
	mu       sync.Mutex
	started  bool
	interval time.Duration
	cpuAt    time.Time
	cpuPct   float64
	vmPct    float64
}

var (
	memTotalOnce sync.Once
	memTotalVal  int64
)

func hostMemTotal() int64 {
	memTotalOnce.Do(func() {
		if v, err := unix.SysctlUint64("hw.memsize"); err == nil {
			memTotalVal = int64(v)
		}
	})
	return memTotalVal
}

func macMemoryPressure() string {
	v, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return ""
	}
	switch v {
	case 2:
		return "warning"
	case 4:
		return "critical"
	default:
		return "normal"
	}
}

func output(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return "", fmt.Errorf("%s failed: %w", name, err)
	}
	return string(out), nil
}

func sampleMacHostCPU(ctx context.Context) (float64, error) {
	if out, err := output(ctx, "iostat", "-C", "-n", "0", "-c", "2", "-w", "1"); err == nil {
		if pct, perr := parseIOStatCPU(out); perr == nil {
			return pct, nil
		}
	}
	out, err := output(ctx, "top", "-l", "2", "-n", "0", "-s", "1")
	if err != nil {
		return 0, err
	}
	return parseTop(out)
}

func sampleMacCPUAndVM(ctx context.Context) (cpuPct, vmPct float64, err error) {
	var (
		psOut string
		psErr error
		wg    sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		psOut, psErr = output(ctx, "ps", "-Ax", "-o", "%cpu=,comm=")
	}()
	cpuPct, err = sampleMacHostCPU(ctx)
	wg.Wait()
	if err != nil {
		return 0, 0, err
	}
	if psErr == nil {
		_, vmPct = parsePSCPU(psOut, runtime.NumCPU())
		vmPct = min(vmPct, cpuPct)
	}
	return cpuPct, vmPct, nil
}

// Start runs a background goroutine that refreshes 1-second host-wide CPU%
// every interval so agent passes do not block on the CPU window.
func (s *System) Start(ctx context.Context, interval time.Duration) {
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.interval = interval
	s.mu.Unlock()

	go func() {
		refresh := func() {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			cpuPct, vmPct, err := sampleMacCPUAndVM(rctx)
			cancel()
			if err == nil {
				s.mu.Lock()
				s.cpuPct, s.vmPct, s.cpuAt = cpuPct, vmPct, time.Now()
				s.mu.Unlock()
			}
		}
		refresh()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
}

func (s *System) cachedCPU() (cpuPct, vmPct float64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cpuAt.IsZero() {
		return 0, 0, false
	}
	maxAge := max(2*s.interval, 20*time.Second)
	if time.Since(s.cpuAt) > maxAge {
		return 0, 0, false
	}
	return s.cpuPct, s.vmPct, true
}

func (s *System) Sample(ctx context.Context, _ []int) (Load, error) {
	var (
		vmOut, ioregOut, pmsetOut string
		vmErr, ioregErr, pmsetErr error
		cpuPct, vmPct             float64
		cpuErr                    error
		wg                        sync.WaitGroup
	)
	run := func(out *string, err *error, name string, args ...string) {
		wg.Add(1)
		go func() { defer wg.Done(); *out, *err = output(ctx, name, args...) }()
	}
	run(&vmOut, &vmErr, "vm_stat")
	run(&ioregOut, &ioregErr, "ioreg", "-c", "IOHIDSystem", "-d", "4")
	run(&pmsetOut, &pmsetErr, "pmset", "-g", "assertions")
	cachedCPUPct, cachedVMPct, haveCPU := s.cachedCPU()
	if !haveCPU {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cpuPct, vmPct, cpuErr = sampleMacCPUAndVM(ctx)
		}()
	} else {
		cpuPct, vmPct = cachedCPUPct, cachedVMPct
	}
	wg.Wait()

	l := Load{MemTotal: hostMemTotal(), MemPSI: -1, MemPressure: macMemoryPressure()}
	if cpuErr != nil {
		return l, cpuErr
	}
	l.CPUPercent, l.VMCPUPercent = cpuPct, vmPct
	if vmErr != nil {
		return l, vmErr
	}
	var err error
	if l.MemAvailable, err = parseVMStat(vmOut); err != nil {
		return l, err
	}
	if ioregErr == nil {
		l.UserIdle, l.IdleKnown = parseIdle(ioregOut)
	}
	if pmsetErr == nil {
		l.DisplayAwake = parseDisplayAwake(pmsetOut)
	}
	return l, nil
}

func (*System) SampleMemory(ctx context.Context) (Load, error) {
	vmOut, err := output(ctx, "vm_stat")
	if err != nil {
		return Load{}, err
	}
	avail, err := parseVMStat(vmOut)
	if err != nil {
		return Load{}, err
	}
	return Load{MemAvailable: avail, MemTotal: hostMemTotal(), MemPSI: -1, MemPressure: macMemoryPressure()}, nil
}
