// Package hostload measures how busy this machine is, so packmule starts new
// work only when the owner does not need the machine.
package hostload

import (
	"context"
	"fmt"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
)

// Load is one measurement of the host.
type Load struct {
	// CPUPercent is the CPU use of the whole host, 0 to 100.
	CPUPercent float64
	// VMCPUPercent is the part of CPUPercent used by VMs, 0 to 100.
	VMCPUPercent float64
	// MemAvailable is the memory the host can still give out, in bytes.
	MemAvailable int64
	// MemTotal is the physical memory, in bytes. 0 when unknown.
	MemTotal int64
	// MemPSI is the Linux memory PSI "some avg10": the share of the last 10
	// seconds, in percent, in which a program waited for memory. -1 when
	// unknown.
	MemPSI float64
	// MemPressure is normal, warning or critical: the macOS pressure level, or
	// on Linux the memory PSI. Empty when unknown.
	MemPressure string
	// UserIdle is the time since the last keyboard or mouse input.
	UserIdle  time.Duration
	IdleKnown bool
	// DisplayAwake is set when an app keeps the display awake, for example a
	// video or a call (macOS PreventUserIdleDisplaySleep). The owner then
	// counts as active, even without keyboard or mouse input.
	DisplayAwake bool
}

// OtherCPUPercent is the CPU use outside VMs.
func (l Load) OtherCPUPercent() float64 {
	v := l.CPUPercent - l.VMCPUPercent
	if v < 0 {
		return 0
	}
	return v
}

// Verdict says whether the host takes new work, and why not.
type Verdict struct {
	Allow  bool
	Reason string
	// UserActive is set when the only reason is that the owner uses the host.
	UserActive bool
	// Cause is Reason in a few fixed words, such as "memory pressure". Build
	// boxes tell `packmule run` clients this cause; it has no numbers, so it
	// changes only when the cause does.
	Cause string
}

// Sampler measures the host. vmPIDs are the processes of the packmule VMs.
type Sampler interface {
	Sample(ctx context.Context, vmPIDs []int) (Load, error)
}

// Decide applies the host limits of the config to a measurement.
func Decide(l Load, h config.Host) Verdict {
	if l.MemPressure == "warning" || l.MemPressure == "critical" {
		return Verdict{Reason: fmt.Sprintf("memory pressure is %s", l.MemPressure), Cause: "memory pressure"}
	}
	if l.MemAvailable < int64(h.ReserveMemory) {
		return Verdict{Reason: fmt.Sprintf("only %s of memory is free, below the %s reserve",
			config.Size(l.MemAvailable).String(), h.ReserveMemory.String()), Cause: "low memory"}
	}
	if other := l.OtherCPUPercent(); other >= h.MaxCPUPercent {
		return Verdict{Reason: fmt.Sprintf("CPU use outside packmule VMs is %.0f%%, at or above the %.0f%% limit", other, h.MaxCPUPercent), Cause: "high CPU use"}
	}
	if h.IdleSeconds > 0 {
		if l.DisplayAwake {
			return Verdict{Reason: "an app keeps the display awake, for example a video or a call", UserActive: true, Cause: "the owner uses it"}
		}
		if !l.IdleKnown {
			return Verdict{Reason: "cannot read how long the keyboard and mouse were idle", Cause: "idle time unknown"}
		}
		if l.UserIdle < time.Duration(h.IdleSeconds)*time.Second {
			return Verdict{
				Reason:     fmt.Sprintf("someone used this machine %s ago; new work waits for %ds of idle time", l.UserIdle.Round(time.Second), h.IdleSeconds),
				UserActive: true,
				Cause:      "the owner uses it",
			}
		}
	}
	return Verdict{Allow: true}
}
