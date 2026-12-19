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

// System samples the real macOS host via parallel ps/vm_stat/ioreg/pmset (~20ms).
type System struct{}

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

// Start is a no-op on macOS because Sample completes in ~20ms without sleeping.
func (*System) Start(context.Context, time.Duration) {}

func (*System) Sample(ctx context.Context, _ []int) (Load, error) {
	var (
		psOut, vmOut, ioregOut, pmsetOut string
		psErr, vmErr, ioregErr, pmsetErr error
		wg                               sync.WaitGroup
	)
	run := func(out *string, err *error, name string, args ...string) {
		wg.Add(1)
		go func() { defer wg.Done(); *out, *err = output(ctx, name, args...) }()
	}
	run(&psOut, &psErr, "ps", "-Ax", "-o", "%cpu=,comm=")
	run(&vmOut, &vmErr, "vm_stat")
	run(&ioregOut, &ioregErr, "ioreg", "-c", "IOHIDSystem", "-d", "4")
	run(&pmsetOut, &pmsetErr, "pmset", "-g", "assertions")
	wg.Wait()

	l := Load{MemTotal: hostMemTotal(), MemPSI: -1, MemPressure: macMemoryPressure()}
	if psErr != nil {
		return l, psErr
	}
	l.CPUPercent, l.VMCPUPercent = parsePSCPU(psOut, runtime.NumCPU())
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
