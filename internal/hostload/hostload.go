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

// MemorySampler is an optional fast path for checking host memory availability
// and pressure without measuring CPU over a sleep window.
type MemorySampler interface {
	SampleMemory(ctx context.Context) (Load, error)
}

// DecideMemory checks only the memory pressure and available memory admission
// thresholds against a measurement.
func DecideMemory(l Load, h config.Host) Verdict {
	return DecideMemoryWithHysteresis(l, h, false)
}

// DecideMemoryWithHysteresis checks memory pressure and available memory
// thresholds. When wasBlocked is true, the gate reopens only after available
// memory rises by a hysteresis margin above the floor (up to 512 MiB) and Linux
// PSI drops to at most half of max_memory_psi, preventing boundary flapping.
func DecideMemoryWithHysteresis(l Load, h config.Host, wasBlocked bool) Verdict {
	if l.MemPSI > 0 {
		limit := h.EffectiveMaxMemoryPSI()
		if l.MemPSI > limit {
			return Verdict{
				Reason: fmt.Sprintf("memory pressure is %.1f%% (limit %g%%)", l.MemPSI, limit),
				Cause:  "memory pressure",
			}
		}
		if wasBlocked && l.MemPSI > limit*0.5 {
			return Verdict{
				Reason: fmt.Sprintf("memory pressure is %.1f%% (waiting for <= %g%% to resume)", l.MemPSI, limit*0.5),
				Cause:  "memory pressure",
			}
		}
	} else if l.MemPressure == "warning" || l.MemPressure == "critical" {
		return Verdict{Reason: fmt.Sprintf("memory pressure is %s", l.MemPressure), Cause: "memory pressure"}
	}
	floor := h.JobMemoryFloor()
	if l.MemAvailable < int64(floor) {
		label := "reserve"
		if h.MinAvailableMemory > 0 {
			label = "min_available_memory limit"
		}
		return Verdict{
			Reason: fmt.Sprintf("only %s of memory is free, below the %s %s",
				config.Size(l.MemAvailable).String(), floor.String(), label),
			Cause: "low memory",
		}
	}
	if wasBlocked {
		margin := min(512*config.MiB, floor/4)
		resumeAt := floor + margin
		if margin > 0 && l.MemAvailable < int64(resumeAt) {
			return Verdict{
				Reason: fmt.Sprintf("only %s of memory is free (waiting for %s to resume)",
					config.Size(l.MemAvailable).String(), resumeAt.String()),
				Cause: "low memory",
			}
		}
	}
	return Verdict{Allow: true}
}

// Decide applies the host limits of the config to a measurement.
func Decide(l Load, h config.Host) Verdict {
	return DecideWithHysteresis(l, h, false)
}

// DecideWithHysteresis applies the host limits with optional memory-gate
// reopen hysteresis.
func DecideWithHysteresis(l Load, h config.Host, memBlocked bool) Verdict {
	if v := DecideMemoryWithHysteresis(l, h, memBlocked); !v.Allow {
		return v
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
