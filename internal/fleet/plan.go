// Package fleet decides what each pool needs and makes the VM driver match it.
package fleet

import (
	"fmt"
	"sort"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/vm"
)

// VMView is what the planner knows about one pool VM.
type VMView struct {
	Name, Status             string
	N                        int
	Outdated                 bool
	InFlight, Leaving        bool
	Guest                    *guest.Status
	IdleFor                  time.Duration
	Warming                  bool
	StopPaused, PausedToStop bool
	Reserved, ReservedAbove  int
	BrokenFor                time.Duration
	BrokenStopped            bool
	PortClosed               bool
	PortClosedFor            time.Duration
	UnreadyFor               time.Duration
	CacheDisk                string
	Address                  string `json:"-"`
}

const (
	brokenAfter           = time.Minute
	portClosedAfter       = 3 * time.Minute
	defaultProvisionGrace = 30 * time.Minute
)

func (v VMView) activeWork() bool {
	return (v.Guest != nil && v.Guest.Busy() > 0) || v.Reserved > 0 || v.Warming
}

// Input is everything the planner looks at for one pool.
type Input struct {
	Pool           config.Pool
	Pinned         bool
	VMs            []VMView
	Queued         int
	Verdict        hostload.Verdict
	StopWhenBusy   bool
	RunnerBlock    string
	InBackoff      func(vm string, slot int) bool
	MemLimited     bool
	MemRoom        int
	MemNote        string
	ProvisionGrace time.Duration
	// Yield asks for the stop of one idle VM, so that another pool can start.
	Yield bool
}

// SlotRef names one runner slot.
type SlotRef struct {
	VM   string
	Slot int
}

// Plan is the work for one pool in one pass.
type Plan struct {
	Create          []int
	Start, Stop     []string
	Delete, Recycle []string
	Restart         []string
	Fill, Drain     []SlotRef
	Pause           map[string]bool
	Notes           []string
	// Short: memory alone keeps the pool below its minimum.
	// Yielded: a VM stops because of Input.Yield.
	Short, Yielded bool
}

func (p Plan) Empty() bool {
	return len(p.Create)+len(p.Start)+len(p.Stop)+len(p.Delete)+len(p.Recycle)+len(p.Restart)+len(p.Fill)+len(p.Drain)+len(p.Pause) == 0
}

func (p *Plan) note(format string, args ...any) { p.Notes = append(p.Notes, fmt.Sprintf(format, args...)) }

func (p *Plan) stopOrDelete(name string, del bool) {
	if del {
		p.Delete = append(p.Delete, name)
	} else {
		p.Stop = append(p.Stop, name)
	}
}

// Decide plans one pass for one pool.
func Decide(in Input) Plan {
	plan, pool := Plan{Pause: map[string]bool{}}, in.Pool
	acted, exists := map[string]bool{}, map[int]bool{}
	recycleVM := pool.Kind == config.KindRunner && pool.Runner != nil && pool.Runner.Recycle == config.RecycleVM
	delOnDown := pool.ScaleDown == config.ScaleDownDelete || recycleVM
	grace := in.ProvisionGrace
	if grace <= 0 {
		grace = defaultProvisionGrace
	}
	provisioning := func(v VMView) bool { return v.Guest != nil && !v.Guest.Ready && v.UnreadyFor < grace }

	var running, stopped, closed []VMView
	capacity, recovering := 0, 0
	for _, v := range in.VMs {
		exists[v.N] = true
		switch {
		case v.InFlight:
			if !v.Leaving {
				capacity++
			} else if v.Status == vm.StatusBroken {
				capacity++
				recovering++
			}
		case v.Status == vm.StatusBroken:
			acted[v.Name] = true
			switch {
			case v.BrokenFor < brokenAfter:
				capacity++
				recovering++
				plan.note("%s is broken; checking it again in a minute", v.Name)
			case !v.BrokenStopped:
				capacity++
				recovering++
				plan.Stop = append(plan.Stop, v.Name)
				plan.note("%s is still broken; stopping it", v.Name)
			default:
				plan.Delete = append(plan.Delete, v.Name)
				plan.note("%s is still broken after a stop; deleting it", v.Name)
			}
		case v.Status == vm.StatusRunning:
			if v.Outdated && v.Guest != nil && !v.activeWork() {
				plan.Delete = append(plan.Delete, v.Name)
				acted[v.Name] = true
				plan.note("%s was built from an older config; replacing it", v.Name)
				continue
			}
			if v.Guest != nil && !v.Guest.Ready && v.UnreadyFor >= grace && !v.activeWork() {
				acted[v.Name] = true
				plan.stopOrDelete(v.Name, delOnDown)
				if delOnDown {
					plan.note("%s did not finish provisioning after %s; deleting it", v.Name, grace)
				} else {
					capacity++
					recovering++
					plan.note("%s did not finish provisioning after %s; stopping it", v.Name, grace)
				}
				continue
			}
			if v.PortClosed {
				acted[v.Name] = true
				capacity++
				recovering++
				closed = append(closed, v)
				continue
			}
			running = append(running, v)
			capacity++
		default:
			if v.Outdated {
				plan.Delete = append(plan.Delete, v.Name)
				acted[v.Name] = true
			} else {
				stopped = append(stopped, v)
			}
		}
	}
	byN := func(s []VMView) { sort.Slice(s, func(i, j int) bool { return s[i].N < s[j].N }) }
	byN(running)
	byN(stopped)
	byN(closed)

	desired, work := capacity, 0
	limit := activeSlots(&pool, in.Verdict)
	if pool.Kind == config.KindRunner {
		busy := 0
		for _, v := range running {
			if pool.IsCoordinatedRunner() && in.Queued > 0 {
				if v.Guest == nil || v.Outdated {
					busy += limit
					continue
				}
				occ := 0
				for n := 1; n <= limit; n++ {
					if s, _ := v.Guest.Slot(n); s.Listener || s.Worker || (in.InBackoff != nil && in.InBackoff(v.Name, n)) {
						occ++
					}
				}
				busy += min(max(occ, v.Reserved-v.ReservedAbove), limit)
			} else if v.Guest != nil {
				for n := 1; n <= limit; n++ {
					if s, _ := v.Guest.Slot(n); s.Worker {
						busy++
					}
				}
			}
		}
		work = ceilDiv(busy+in.Queued, limit)
		desired = work
	} else if pool.Kind == config.KindBuildbox {
		idle, working, full := 0, 0, true
		for _, v := range running {
			switch {
			case v.Guest != nil && !v.activeWork():
				idle++
			case v.Guest == nil || v.Guest.Busy() < pool.Slots:
				working++
				full = false
			default:
				working++
			}
		}
		desired = capacity - idle
		if working > 0 && full {
			desired++
		}
	}
	minVMs := min(pool.MinVMs(in.Verdict.UserActive), pool.VMs.Max)
	desired = max(minVMs, min(desired, pool.VMs.Max))

	idleAfter := pool.IdleTimeout.D()
	if in.Yield {
		idleAfter = min(idleAfter, yieldAfter)
	}
	canStop := func(v VMView) bool {
		return v.Guest != nil && !v.activeWork() && (in.Pinned || (!provisioning(v) && v.IdleFor >= idleAfter))
	}
	spare := capacity - recovering
	for _, v := range closed {
		if v.Guest != nil && !canStop(v) {
			spare++
		}
	}
	for _, v := range closed {
		stoppable := canStop(v)
		if stoppable && spare >= desired {
			plan.stopOrDelete(v.Name, pool.ScaleDown == config.ScaleDownDelete)
			capacity--
			recovering--
			continue
		}
		if stoppable {
			spare++
		}
		switch {
		case !in.Verdict.Allow && in.StopWhenBusy && v.Guest != nil && !v.activeWork() && !provisioning(v):
			plan.Stop = append(plan.Stop, v.Name)
		case provisioning(v):
			plan.note("%s is still provisioning; waiting before acting on its closed port", v.Name)
		case v.PortClosedFor < portClosedAfter:
			plan.note("%s runs, but its port cannot be reached; checking it again on each pass", v.Name)
		case v.Guest == nil:
			plan.note("%s: its port has been unreachable for %.0f minutes, but its status cannot be read; waiting until it can", v.Name, portClosedAfter.Minutes())
		case v.activeWork():
			plan.note("%s: its port has been unreachable for %.0f minutes, but a job runs in it; restarting it after the job", v.Name, portClosedAfter.Minutes())
		case in.Verdict.Allow:
			plan.Restart = append(plan.Restart, v.Name)
			plan.note("%s: its port has been unreachable for %.0f minutes; restarting it to reopen the port", v.Name, portClosedAfter.Minutes())
		}
	}
	if !in.Verdict.Allow {
		plan.note("host takes no new work: %s", in.Verdict.Reason)
		for _, v := range running {
			if pool.Kind == config.KindBuildbox && v.Guest != nil && !v.Guest.Paused {
				plan.Pause[v.Name] = true
			}
			if in.StopWhenBusy && v.Guest != nil && !provisioning(v) && !v.activeWork() {
				plan.stopOrDelete(v.Name, recycleVM)
				acted[v.Name] = true
			}
			if !acted[v.Name] && pool.Kind == config.KindRunner && !pool.IsCoordinatedRunner() && v.Guest != nil &&
				(in.Verdict.Cause == "low memory" || in.Verdict.Cause == "memory pressure") {
				for slot := 1; slot <= pool.Slots; slot++ {
					if s, _ := v.Guest.Slot(slot); s.Listener && !s.Worker && s.RunnerID != 0 {
						plan.Drain = append(plan.Drain, SlotRef{VM: v.Name, Slot: slot})
					}
				}
			}
		}
		return plan
	}
	for _, v := range running {
		if pool.Kind == config.KindBuildbox && v.Guest != nil && v.Guest.Paused {
			plan.Pause[v.Name] = false
		}
	}

	healthy := capacity - recovering
	excess := max(0, healthy-desired)
	grow := desired - capacity
	if pool.Kind == config.KindRunner {
		grow = max(min(work, pool.VMs.Max), minVMs-recovering) - healthy
	}
	yielding := in.Yield && excess == 0 && grow <= 0
	if yielding {
		excess = 1
		delOnDown = recycleVM // it starts again soon
	}
	switch {
	case grow > 0:
		need := grow
		if in.MemLimited && need > in.MemRoom {
			plan.note("%s", in.MemNote)
			need = max(in.MemRoom, 0)
			plan.Short = capacity+need < minVMs
		}
		for _, v := range stopped {
			if need == 0 {
				break
			}
			plan.Start = append(plan.Start, v.Name)
			acted[v.Name] = true
			need--
		}
		for n := 1; n <= pool.VMs.Max && need > 0; n++ {
			if !exists[n] {
				plan.Create = append(plan.Create, n)
				need--
			}
		}
	case excess > 0:
		for i := len(running) - 1; i >= 0 && excess > 0; i-- {
			v := running[i]
			if !canStop(v) {
				continue
			}
			if pool.Kind == config.KindBuildbox && !in.Pinned && !v.PausedToStop {
				if v.StopPaused && v.Guest.Paused {
					delete(plan.Pause, v.Name)
				} else {
					plan.Pause[v.Name] = true
				}
				acted[v.Name] = true
				excess--
				continue
			}
			if pool.Kind == config.KindBuildbox {
				delete(plan.Pause, v.Name)
			}
			plan.stopOrDelete(v.Name, delOnDown)
			plan.Yielded = in.Yield
			acted[v.Name] = true
			excess--
		}
	}

	if yielding {
		excess = 0
	}

	if pool.Kind != config.KindRunner {
		return plan
	}
	if in.RunnerBlock != "" {
		plan.note("no runners start: %s", in.RunnerBlock)
		return plan
	}
	coordinated := pool.IsCoordinatedRunner()
	for _, v := range running {
		if acted[v.Name] || v.Guest == nil || !v.Guest.Ready {
			continue
		}
		for slot := 1; slot <= pool.Slots; slot++ {
			s, _ := v.Guest.Slot(slot)
			if slot > limit && !coordinated && s.Listener && !s.Worker && s.RunnerID != 0 {
				plan.Drain = append(plan.Drain, SlotRef{VM: v.Name, Slot: slot})
			}
			if s.Listener || s.Worker {
				continue
			}
			if recycleVM && s.Used {
				if v.Reserved == 0 {
					if coordinated && excess > 0 {
						plan.Delete = append(plan.Delete, v.Name)
						excess--
					} else {
						plan.Recycle = append(plan.Recycle, v.Name)
					}
					acted[v.Name] = true
				}
				break
			}
			if coordinated || slot > limit || (in.InBackoff != nil && in.InBackoff(v.Name, slot)) {
				continue
			}
			plan.Fill = append(plan.Fill, SlotRef{VM: v.Name, Slot: slot})
		}
	}
	return plan
}

func activeSlots(pool *config.Pool, v hostload.Verdict) int {
	if v.Allow && v.UserActive && pool.SlotsWhenActive > 0 {
		return min(pool.SlotsWhenActive, pool.Slots)
	}
	return pool.Slots
}

func ceilDiv(a, b int) int {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}
