//go:build darwin

package hostload

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// System samples the real host.
type System struct{}

func output(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return "", fmt.Errorf("%s failed: %w", name, err)
	}
	return string(out), nil
}

// Sample measures CPU over one second, memory and user idle time.
func (*System) Sample(ctx context.Context, _ []int) (Load, error) {
	var (
		topOut, psOut, vmOut, sysctlOut, ioregOut, pmsetOut, memOut string
		topErr, psErr, vmErr, sysctlErr, ioregErr, pmsetErr, memErr error
		wg                                                          sync.WaitGroup
	)
	run := func(out *string, err *error, name string, args ...string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			*out, *err = output(ctx, name, args...)
		}()
	}
	run(&topOut, &topErr, "top", "-l", "2", "-n", "0", "-s", "1")
	run(&psOut, &psErr, "ps", "-A", "-o", "%cpu=,comm=")
	run(&vmOut, &vmErr, "vm_stat")
	run(&sysctlOut, &sysctlErr, "sysctl", "-n", "kern.memorystatus_vm_pressure_level")
	run(&ioregOut, &ioregErr, "ioreg", "-c", "IOHIDSystem", "-d", "4")
	run(&pmsetOut, &pmsetErr, "pmset", "-g", "assertions")
	run(&memOut, &memErr, "sysctl", "-n", "hw.memsize")
	wg.Wait()

	l := Load{MemPSI: -1}
	if memErr == nil {
		l.MemTotal, _ = strconv.ParseInt(strings.TrimSpace(memOut), 10, 64)
	}
	if topErr != nil {
		return l, topErr
	}
	var err error
	if l.CPUPercent, err = parseTop(topOut); err != nil {
		return l, err
	}
	if psErr == nil {
		l.VMCPUPercent = min(parseVMCPU(psOut, runtime.NumCPU()), l.CPUPercent)
	}
	if vmErr != nil {
		return l, vmErr
	}
	if l.MemAvailable, err = parseVMStat(vmOut); err != nil {
		return l, err
	}
	if sysctlErr == nil {
		l.MemPressure = pressureLevel(sysctlOut)
	}
	if ioregErr == nil {
		l.UserIdle, l.IdleKnown = parseIdle(ioregOut)
	}
	if pmsetErr == nil {
		l.DisplayAwake = parseDisplayAwake(pmsetOut)
	}
	return l, nil
}

// SampleMemory reads available memory and macOS memory pressure without sleeping.
func (*System) SampleMemory(ctx context.Context) (Load, error) {
	var (
		vmOut, sysctlOut string
		vmErr, sysctlErr error
		wg               sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		vmOut, vmErr = output(ctx, "vm_stat")
	}()
	go func() {
		defer wg.Done()
		sysctlOut, sysctlErr = output(ctx, "sysctl", "-n", "kern.memorystatus_vm_pressure_level")
	}()
	wg.Wait()
	if vmErr != nil {
		return Load{}, vmErr
	}
	avail, err := parseVMStat(vmOut)
	if err != nil {
		return Load{}, err
	}
	l := Load{MemAvailable: avail, MemPSI: -1}
	if sysctlErr == nil {
		l.MemPressure = pressureLevel(sysctlOut)
	}
	return l, nil
}
