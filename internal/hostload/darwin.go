//go:build darwin

package hostload

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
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
func (System) Sample(ctx context.Context, _ []int) (Load, error) {
	var l Load
	out, err := output(ctx, "top", "-l", "2", "-n", "0", "-s", "1")
	if err != nil {
		return l, err
	}
	if l.CPUPercent, err = parseTop(out); err != nil {
		return l, err
	}
	if ps, err := output(ctx, "ps", "-A", "-o", "%cpu=,comm="); err == nil {
		l.VMCPUPercent = min(parseVMCPU(ps, runtime.NumCPU()), l.CPUPercent)
	}
	vs, err := output(ctx, "vm_stat")
	if err != nil {
		return l, err
	}
	if l.MemAvailable, err = parseVMStat(vs); err != nil {
		return l, err
	}
	if lvl, err := output(ctx, "sysctl", "-n", "kern.memorystatus_vm_pressure_level"); err == nil {
		l.MemPressure = pressureLevel(lvl)
	}
	if io, err := output(ctx, "ioreg", "-c", "IOHIDSystem", "-d", "4"); err == nil {
		l.UserIdle, l.IdleKnown = parseIdle(io)
	}
	if as, err := output(ctx, "pmset", "-g", "assertions"); err == nil {
		l.DisplayAwake = parseDisplayAwake(as)
	}
	return l, nil
}
