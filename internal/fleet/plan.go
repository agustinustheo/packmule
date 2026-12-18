// Package fleet decides what each pool needs and makes Lima match it.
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
	Name     string
	N        int
	Status   string
	Outdated bool
	// InFlight is set while a create, start, stop or delete of the VM runs.
	InFlight bool
	// Leaving is set while a stop or delete of the VM runs: it takes no
	// more jobs.
	Leaving bool
	// Guest is nil when the VM is not running or did not answer.
	Guest *guest.Status
	// IdleFor is the time since the VM last ran a job or a warm-up.
	IdleFor time.Duration
	// Warming says that slot-warm runs in one of its slots.
	Warming bool
	// StopPaused says that scale-down paused this idle build box to stop
	// it, and PausedToStop that it has been paused for a full pass interval.
	StopPaused, PausedToStop bool
	// Reserved includes active reservations until guest cleanup, even when
	// the guest snapshot has not yet caught up with GitHub.
	Reserved int
	// BrokenFor is how long Lima has reported the VM as Broken.
	BrokenFor time.Duration
	// BrokenStopped is set when the agent stopped the VM because it was
	// Broken, and the VM has not run since.
	BrokenStopped bool
	// ReservedAbove counts the reservations in Reserved whose slot is above
	// slots_when_active while the owner uses the host.
	ReservedAbove int
	// PortClosed is set when the forwarded SSH port of a running build box
	// refused the last connection, and PortClosedFor is how long it has done
	// so in a row.
	PortClosed    bool
	PortClosedFor time.Duration
	// UnreadyFor is how long a running VM has reported ready=false in a row
	// while not InFlight.
	UnreadyFor time.Duration
	// CacheDisk is the persistent cache disk/volume attached to this VM, or "" without one.
	CacheDisk string
	// Address is the direct bridge IPv4 of the VM when available (Incus).
	Address string `json:"-"`
}

// brokenAfter is how long Lima must report a VM as Broken before the agent
// acts. Under heavy memory pressure Lima can report a live VM as Broken for a
// moment.
const brokenAfter = time.Minute

// portClosedAfter is how long the forwarded port of a running build box must
// refuse connections before the agent restarts the VM. Lima opens the forward
// a few seconds after a start, and now and then never: only a new start of
// its host agent opens it.
const portClosedAfter = 3 * time.Minute

// defaultProvisionGrace bounds how long a running VM with ready=false and no
// active start/create is treated as still provisioning (for example after an
// agent restart) before the planner stops or deletes it as stuck.
const defaultProvisionGrace = 30 * time.Minute

func (v VMView) activeWork() bool {
	return (v.Guest != nil && v.Guest.Busy() > 0) || v.Reserved > 0 || v.Warming
}

// Input is everything the planner looks at for one pool.
type Input struct {
	Pool         config.Pool
	Pinned       bool
	VMs          []VMView
	Queued       int
	Verdict      hostload.Verdict
	StopWhenBusy bool
	// RunnerBlock, when set, is why no runner may register now.
	RunnerBlock string
	// InBackoff reports a slot whose runner stopped right after it started.
	InBackoff func(vm string, slot int) bool
	// With MemLimited, only MemRoom more VMs fit in the host's memory now,
	// and MemNote says why.
	MemLimited bool
	MemRoom    int
	MemNote    string
	// ProvisionGrace overrides defaultProvisionGrace (typically lima.start_timeout).
	ProvisionGrace time.Duration
}

// SlotRef names one runner slot.
type SlotRef struct {
	VM   string
	Slot int
}

// Plan is the work for one pool in one pass.
type Plan struct {
	Create  []int
	Start   []string
	Stop    []string
	Delete  []string
	Recycle []string
	// Restart holds build boxes whose forwarded port stays closed: a stop and
	// a start make Lima open the forward again.
	Restart []string
	Fill    []SlotRef
	// Drain holds idle runners above slots_when_active, to remove while the
	// owner uses the host.
	Drain []SlotRef
	// Pause holds build boxes whose paused flag must change, and the new value.
	Pause map[string]bool
	Notes []string
}

// Empty reports whether the plan changes nothing.
func (p Plan) Empty() bool {
	return len(p.Create)+len(p.Start)+len(p.Stop)+len(p.Delete)+len(p.Recycle)+len(p.Restart)+len(p.Fill)+len(p.Drain)+len(p.Pause) == 0
}

func (p *Plan) note(format string, args ...any) {
	p.Notes = append(p.Notes, fmt.Sprintf(format, args...))
}

// Decide plans one pass for one pool.
func Decide(in Input) Plan {
	plan := Plan{Pause: map[string]bool{}}
	pool := in.Pool
	acted := map[string]bool{}
	exists := map[int]bool{}
	recycleVM := pool.Kind == config.KindRunner && pool.Runner != nil && pool.Runner.Recycle == config.RecycleVM
	grace := in.ProvisionGrace
	if grace <= 0 {
		grace = defaultProvisionGrace
	}
	provisioning := func(vm VMView) bool {
		return vm.Guest != nil && !vm.Guest.Ready && vm.UnreadyFor < grace
	}
	stuckUnready := func(vm VMView) bool {
		return vm.Guest != nil && !vm.Guest.Ready && vm.UnreadyFor >= grace && !vm.activeWork()
	}

	var running, stopped, closed []VMView
	// recovering counts Broken VMs that may come back. They hold a place for
	// vms.min, but they do no work: queued and running jobs need healthy VMs,
	// and they never let a healthy VM go.
	capacity, recovering := 0, 0
	for _, v := range in.VMs {
		exists[v.N] = true
		switch {
		case v.InFlight:
			switch {
			case !v.Leaving:
				// A create or start: Lima shows a VM that still boots as
				// Broken, so this counts whatever the status.
				capacity++
			case v.Status == vm.StatusBroken:
				// The stop a Broken VM gets: it does no work yet.
				capacity++
				recovering++
			}
		case v.Status == vm.StatusBroken:
			acted[v.Name] = true
			switch {
			case v.BrokenFor < brokenAfter:
				// It may come back: no new VM takes its place yet.
				capacity++
				recovering++
				plan.note("%s is broken; checking it again in a minute", v.Name)
			case !v.BrokenStopped:
				// A stopped VM starts again from its own disk, which is
				// faster than a new clone.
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
			if stuckUnready(v) {
				acted[v.Name] = true
				if pool.ScaleDown == config.ScaleDownDelete || recycleVM {
					plan.Delete = append(plan.Delete, v.Name)
					plan.note("%s did not finish provisioning after %s; deleting it", v.Name, grace)
				} else {
					capacity++
					recovering++
					plan.Stop = append(plan.Stop, v.Name)
					plan.note("%s did not finish provisioning after %s; stopping it", v.Name, grace)
				}
				continue
			}
			if v.PortClosed {
				// No client reaches it. Like a Broken VM it holds a place for
				// vms.min, but it does no work.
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
				continue
			}
			stopped = append(stopped, v)
		}
	}
	sort.Slice(running, func(i, j int) bool { return running[i].N < running[j].N })
	sort.Slice(stopped, func(i, j int) bool { return stopped[i].N < stopped[j].N })

	desired, work := capacity, 0
	switch pool.Kind {
	case config.KindRunner:
		// While the owner uses the host, each VM takes at most limit jobs.
		limit := activeSlots(&pool, in.Verdict)
		busy := 0
		for _, vm := range running {
			if pool.IsCoordinatedRunner() && in.Queued > 0 {
				// Queued counts only unbound requests. A slot in backoff or
				// awaiting cleanup cannot satisfy an additional request.
				if vm.Guest == nil || vm.Outdated {
					busy += limit
					continue
				}
				occupied := 0
				for n := 1; n <= limit; n++ {
					s, _ := vm.Guest.Slot(n)
					if s.Listener || s.Worker || (in.InBackoff != nil && in.InBackoff(vm.Name, n)) {
						occupied++
					}
				}
				busy += min(max(occupied, vm.Reserved-vm.ReservedAbove), limit)
			} else if vm.Guest != nil {
				// Jobs above the limit do not use the slots that take jobs.
				for n := 1; n <= limit; n++ {
					if s, _ := vm.Guest.Slot(n); s.Worker {
						busy++
					}
				}
			}
		}
		work = ceilDiv(busy+in.Queued, limit)
		desired = work
	case config.KindBuildbox:
		// A box with a job stays; an idle one above the minimum stops once
		// it has been idle for idle_timeout (the scale-down below checks).
		// While every box with a job is full, one idle box stays as a spare,
		// or one more starts: else the spare would stop and start again.
		idle, working, full := 0, 0, true
		for _, vm := range running {
			switch {
			case vm.Guest != nil && !vm.activeWork():
				idle++
			case vm.Guest == nil || vm.Guest.Busy() < pool.Slots:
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
	// min_vms_when_idle replaces vms.min while nobody uses the host.
	minVMs := min(pool.MinVMs(in.Verdict.UserActive), pool.VMs.Max)
	desired = max(minVMs, min(desired, pool.VMs.Max))

	// A closed build box the pool does not need, as after packmule down,
	// stops like any other VM the pool has too many of.
	spare := capacity - recovering
	// Like scale-down, keep the lowest numbers: the first ones fill what
	// the pool needs, the rest stop.
	sort.Slice(closed, func(i, j int) bool { return closed[i].N < closed[j].N })
	// A box known to stay, busy or not idle long enough, counts first, so
	// it is never kept beside an idle one. A box whose status cannot be read
	// may never restart, unlike a busy one once its job ends, so it never
	// fills what the pool needs.
	canStop := func(vm VMView) bool {
		return vm.Guest != nil && !vm.activeWork() && (in.Pinned || (!provisioning(vm) && vm.IdleFor >= pool.IdleTimeout.D()))
	}
	for _, vm := range closed {
		if vm.Guest != nil && !canStop(vm) {
			spare++
		}
	}
	for _, vm := range closed {
		idle := vm.Guest != nil && !vm.activeWork()
		stoppable := canStop(vm)
		if stoppable && spare >= desired {
			if pool.ScaleDown == config.ScaleDownDelete {
				plan.Delete = append(plan.Delete, vm.Name)
			} else {
				plan.Stop = append(plan.Stop, vm.Name)
			}
			capacity--
			recovering--
			continue
		}
		if stoppable {
			spare++
		}
		switch {
		case !in.Verdict.Allow && in.StopWhenBusy && idle && !provisioning(vm):
			// stop_vms_when_busy stops it like the other idle VMs.
			plan.Stop = append(plan.Stop, vm.Name)
		case provisioning(vm):
			plan.note("%s is still provisioning; waiting before acting on its closed port", vm.Name)
		case vm.PortClosedFor < portClosedAfter:
			plan.note("%s runs, but its port refuses connections; checking it again on each pass", vm.Name)
		case vm.Guest == nil:
			// Without its status a job may still run in it.
			plan.note("%s: its port has refused connections for %.0f minutes, but its status cannot be read; waiting until it can", vm.Name, portClosedAfter.Minutes())
		case vm.activeWork():
			plan.note("%s: its port has refused connections for %.0f minutes, but a job runs in it; restarting it after the job", vm.Name, portClosedAfter.Minutes())
		case in.Verdict.Allow:
			plan.Restart = append(plan.Restart, vm.Name)
			plan.note("%s: its port has refused connections for %.0f minutes; restarting it to reopen the port", vm.Name, portClosedAfter.Minutes())
		}
	}
	if !in.Verdict.Allow {
		plan.note("host takes no new work: %s", in.Verdict.Reason)
		for _, vm := range running {
			if pool.Kind == config.KindBuildbox && vm.Guest != nil && !vm.Guest.Paused {
				plan.Pause[vm.Name] = true
			}
			if in.StopWhenBusy && vm.Guest != nil && !provisioning(vm) && !vm.activeWork() {
				if recycleVM {
					plan.Delete = append(plan.Delete, vm.Name)
				} else {
					plan.Stop = append(plan.Stop, vm.Name)
				}
				acted[vm.Name] = true
			}
			if !acted[vm.Name] && pool.Kind == config.KindRunner && !pool.IsCoordinatedRunner() && vm.Guest != nil &&
				(in.Verdict.Cause == "low memory" || in.Verdict.Cause == "memory pressure") {
				for slot := 1; slot <= pool.Slots; slot++ {
					if s, _ := vm.Guest.Slot(slot); s.Listener && !s.Worker && s.RunnerID != 0 {
						plan.Drain = append(plan.Drain, SlotRef{VM: vm.Name, Slot: slot})
					}
				}
			}
		}
		return plan
	}
	for _, vm := range running {
		if pool.Kind == config.KindBuildbox && vm.Guest != nil && vm.Guest.Paused {
			plan.Pause[vm.Name] = false
		}
	}

	healthy := capacity - recovering
	// excess is shared by scale-down and the coordinated recycle below, so
	// together they never take the pool under desired.
	excess := max(0, healthy-desired)
	grow := desired - capacity
	if pool.Kind == config.KindRunner {
		grow = max(min(work, pool.VMs.Max), minVMs-recovering) - healthy
	}
	switch {
	case grow > 0:
		need := grow
		if in.MemLimited && need > in.MemRoom {
			plan.note("%s", in.MemNote)
			need = max(in.MemRoom, 0)
		}
		for _, vm := range stopped {
			if need == 0 {
				break
			}
			plan.Start = append(plan.Start, vm.Name)
			acted[vm.Name] = true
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
			vm := running[i]
			if vm.Guest == nil || vm.activeWork() || (!in.Pinned && provisioning(vm)) {
				continue
			}
			if !in.Pinned && vm.IdleFor < pool.IdleTimeout.D() {
				continue
			}
			if pool.Kind == config.KindBuildbox && !in.Pinned && !vm.PausedToStop {
				// A client may push to the box and not have a slot yet. The
				// box takes no new job for one pass interval first: such a
				// client gets "takes no new jobs" and uses another box.
				if vm.StopPaused && vm.Guest.Paused {
					delete(plan.Pause, vm.Name)
				} else {
					plan.Pause[vm.Name] = true
				}
				acted[vm.Name] = true
				excess--
				continue
			}
			if pool.Kind == config.KindBuildbox {
				// Paused for a pass interval and still idle: it stops paused.
				delete(plan.Pause, vm.Name)
			}
			if pool.ScaleDown == config.ScaleDownDelete || recycleVM {
				plan.Delete = append(plan.Delete, vm.Name)
			} else {
				plan.Stop = append(plan.Stop, vm.Name)
			}
			acted[vm.Name] = true
			excess--
		}
	}

	if pool.Kind != config.KindRunner {
		return plan
	}
	if in.RunnerBlock != "" {
		plan.note("no runners start: %s", in.RunnerBlock)
		return plan
	}
	coordinated := pool.IsCoordinatedRunner()
	limit := activeSlots(&pool, in.Verdict)
	for _, vm := range running {
		if acted[vm.Name] || vm.Guest == nil || !vm.Guest.Ready {
			continue
		}
		for slot := 1; slot <= pool.Slots; slot++ {
			s, _ := vm.Guest.Slot(slot)
			if slot > limit && !coordinated && s.Listener && !s.Worker && s.RunnerID != 0 {
				plan.Drain = append(plan.Drain, SlotRef{VM: vm.Name, Slot: slot})
			}
			if s.Listener || s.Worker {
				continue
			}
			if recycleVM && s.Used {
				if vm.Reserved == 0 {
					if coordinated && excess > 0 {
						plan.Delete = append(plan.Delete, vm.Name)
						excess--
					} else {
						plan.Recycle = append(plan.Recycle, vm.Name)
					}
					acted[vm.Name] = true
				}
				break
			}
			if coordinated {
				// Coordinated pools only register JIT runners for explicit
				// reservations, never generic idle runners.
				continue
			}
			if slot > limit || in.InBackoff != nil && in.InBackoff(vm.Name, slot) {
				continue
			}
			plan.Fill = append(plan.Fill, SlotRef{VM: vm.Name, Slot: slot})
		}
	}
	return plan
}

// activeSlots is how many slots of each VM may take a job: slots_when_active
// while the owner uses the host, else all.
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
