// Package hostload measures host CPU, memory, pressure, and owner activity.
package hostload

import (
	"context"
	"fmt"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
)

type Load struct {
	CPUPercent, VMCPUPercent float64
	MemAvailable, MemTotal   int64
	MemPSI                   float64
	MemPressure              string
	UserIdle                 time.Duration
	IdleKnown, DisplayAwake  bool
}

func (l Load) OtherCPUPercent() float64 { return max(0, l.CPUPercent-l.VMCPUPercent) }

type Verdict struct {
	Allow      bool
	Reason     string
	UserActive bool
	Cause      string
}

type Sampler interface {
	Sample(ctx context.Context, vmPIDs []int) (Load, error)
}

type MemorySampler interface {
	SampleMemory(ctx context.Context) (Load, error)
}

func DecideMemory(l Load, h config.Host) Verdict { return DecideMemoryWithHysteresis(l, h, false) }

func DecideMemoryWithHysteresis(l Load, h config.Host, wasBlocked bool) Verdict {
	if l.MemPSI > 0 {
		limit := h.EffectiveMaxMemoryPSI()
		if l.MemPSI > limit {
			return Verdict{Reason: fmt.Sprintf("memory pressure is %.1f%% (limit %g%%)", l.MemPSI, limit), Cause: "memory pressure"}
		}
		if wasBlocked && l.MemPSI > limit*0.5 {
			return Verdict{Reason: fmt.Sprintf("memory pressure is %.1f%% (waiting for <= %g%% to resume)", l.MemPSI, limit*0.5), Cause: "memory pressure"}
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
		return Verdict{Reason: fmt.Sprintf("only %s of memory is free, below the %s %s", config.Size(l.MemAvailable), floor, label), Cause: "low memory"}
	}
	if wasBlocked {
		if margin := min(512*config.MiB, floor/4); margin > 0 && l.MemAvailable < int64(floor+margin) {
			return Verdict{Reason: fmt.Sprintf("only %s of memory is free (waiting for %s to resume)", config.Size(l.MemAvailable), floor+margin), Cause: "low memory"}
		}
	}
	return Verdict{Allow: true}
}

func Decide(l Load, h config.Host) Verdict { return DecideWithHysteresis(l, h, false) }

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
				UserActive: true, Cause: "the owner uses it",
			}
		}
	}
	return Verdict{Allow: true}
}
