package fleet

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
)

func runnerPool(minVMs, maxVMs, slots int) config.Pool {
	return config.Pool{
		Name: "ci", Kind: config.KindRunner, VMs: config.VMRange{Min: minVMs, Max: maxVMs}, Slots: slots,
		IdleTimeout: config.Duration(10 * time.Minute), ScaleDown: config.ScaleDownStop,
		Runner: &config.RunnerSpec{Repo: "acme/app", Recycle: config.RecycleSlot, Labels: []string{"self-hosted", "linux", "x64"}},
	}
}

func buildPool(minVMs, maxVMs, slots int) config.Pool {
	return config.Pool{
		Name: "build", Kind: config.KindBuildbox, VMs: config.VMRange{Min: minVMs, Max: maxVMs}, Slots: slots,
		IdleTimeout: config.Duration(10 * time.Minute), ScaleDown: config.ScaleDownStop,
		Buildbox: &config.BuildboxSpec{Listen: "127.0.0.1", Port: 2222},
	}
}

var allow = hostload.Verdict{Allow: true}

// runnerVM returns a running runner VM. Each slot is "busy", "idle" or "empty".
func runnerVM(n int, slots ...string) VMView {
	st := &guest.Status{Kind: "runner", Slots: len(slots), Ready: true}
	for i, s := range slots {
		sl := guest.Slot{Number: i + 1}
		switch s {
		case "busy":
			sl.Listener, sl.Worker, sl.Used = true, true, true
		case "idle":
			sl.Listener, sl.Used = true, true
		case "used":
			sl.Used, sl.Ran = true, true
		}
		st.SlotStates = append(st.SlotStates, sl)
	}
	return VMView{Name: "packmule-ci-" + itoa(n), N: n, Status: vm.StatusRunning, Guest: st}
}

func buildVM(n, jobs, slots int) VMView {
	return VMView{Name: "packmule-build-" + itoa(n), N: n, Status: vm.StatusRunning,
		Guest: &guest.Status{Kind: "buildbox", Slots: slots, Jobs: jobs, Ready: true}}
}

func stoppedVM(prefix string, n int) VMView {
	return VMView{Name: prefix + itoa(n), N: n, Status: vm.StatusStopped}
}

func itoa(n int) string { return string(rune('0' + n)) }

func TestRunnerScalesUpForQueuedJobs(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(0, 3, 2), Queued: 3, Verdict: allow})
	if !reflect.DeepEqual(plan.Create, []int{1, 2}) {
		t.Fatalf("3 queued jobs with 2 slots per VM need VMs 1 and 2, got %v", plan.Create)
	}
}

func TestRunnerScaleUpStopsAtMax(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(0, 2, 1), Queued: 10, Verdict: allow})
	if !reflect.DeepEqual(plan.Create, []int{1, 2}) {
		t.Fatalf("create = %v, want [1 2]", plan.Create)
	}
}

func TestRunnerStartsStoppedVMBeforeCreating(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(0, 3, 1), Queued: 2, Verdict: allow,
		VMs: []VMView{stoppedVM("packmule-ci-", 2)}})
	if !reflect.DeepEqual(plan.Start, []string{"packmule-ci-2"}) || !reflect.DeepEqual(plan.Create, []int{1}) {
		t.Fatalf("start = %v create = %v", plan.Start, plan.Create)
	}
}

func TestRunnerKeepsMinimum(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(1, 3, 2), Verdict: allow})
	if !reflect.DeepEqual(plan.Create, []int{1}) {
		t.Fatalf("min 1 must create VM 1, got %v", plan.Create)
	}
}

func TestInFlightVMCountsAsCapacity(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(0, 3, 1), Queued: 1, Verdict: allow,
		VMs: []VMView{{Name: "packmule-ci-1", N: 1, Status: vm.StatusStopped, InFlight: true}}})
	if len(plan.Create)+len(plan.Start) != 0 {
		t.Fatalf("a VM that is starting already covers the queued job: %+v", plan)
	}
}

func TestRunnerFillsEmptySlots(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(1, 1, 3), Verdict: allow,
		VMs: []VMView{runnerVM(1, "busy", "empty", "idle")}})
	want := []SlotRef{{VM: "packmule-ci-1", Slot: 2}}
	if !reflect.DeepEqual(plan.Fill, want) {
		t.Fatalf("fill = %v, want %v", plan.Fill, want)
	}
}

func TestRunnerFillsSlotsAddedByScale(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(1, 1, 3), Verdict: allow,
		VMs: []VMView{runnerVM(1, "idle")}})
	want := []SlotRef{{VM: "packmule-ci-1", Slot: 2}, {VM: "packmule-ci-1", Slot: 3}}
	if !reflect.DeepEqual(plan.Fill, want) {
		t.Fatalf("fill = %v, want %v", plan.Fill, want)
	}
}

func TestRunnerBackoffSkipsSlot(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(1, 1, 2), Verdict: allow,
		VMs:       []VMView{runnerVM(1, "empty", "empty")},
		InBackoff: func(vm string, slot int) bool { return slot == 1 }})
	if !reflect.DeepEqual(plan.Fill, []SlotRef{{VM: "packmule-ci-1", Slot: 2}}) {
		t.Fatalf("fill = %v", plan.Fill)
	}
}

func TestRunnerBlockStopsRegistration(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(1, 1, 2), Verdict: allow, RunnerBlock: "acme/app is public",
		VMs: []VMView{runnerVM(1, "empty", "empty")}})
	if len(plan.Fill) != 0 {
		t.Fatalf("no runner may register while blocked, got %v", plan.Fill)
	}
}

func TestRecycleVMReplacesUsedVM(t *testing.T) {
	pool := runnerPool(1, 2, 1)
	pool.Runner.Recycle = config.RecycleVM
	plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{runnerVM(1, "used")}})
	if !reflect.DeepEqual(plan.Recycle, []string{"packmule-ci-1"}) || len(plan.Fill) != 0 {
		t.Fatalf("recycle = %v fill = %v", plan.Recycle, plan.Fill)
	}
}

func TestRecycleSlotReusesVM(t *testing.T) {
	plan := Decide(Input{Pool: runnerPool(1, 2, 1), Verdict: allow, VMs: []VMView{runnerVM(1, "used")}})
	if len(plan.Recycle) != 0 || !reflect.DeepEqual(plan.Fill, []SlotRef{{VM: "packmule-ci-1", Slot: 1}}) {
		t.Fatalf("recycle = %v fill = %v", plan.Recycle, plan.Fill)
	}
}

func TestScaleDownWaitsForIdleTimeout(t *testing.T) {
	pool := runnerPool(0, 2, 1)
	vm := runnerVM(1, "idle")
	vm.IdleFor = 5 * time.Minute
	plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{vm}})
	if len(plan.Stop) != 0 {
		t.Fatalf("a VM idle for 5 of 10 minutes must stay, got stop %v", plan.Stop)
	}
	vm.IdleFor = 11 * time.Minute
	plan = Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{vm}})
	if !reflect.DeepEqual(plan.Stop, []string{"packmule-ci-1"}) {
		t.Fatalf("stop = %v", plan.Stop)
	}
}

func TestScaleDownNeverStopsBusyVM(t *testing.T) {
	vm := runnerVM(1, "busy")
	vm.IdleFor = time.Hour
	plan := Decide(Input{Pool: runnerPool(0, 2, 1), Pinned: true, Verdict: allow, VMs: []VMView{vm}})
	plan2 := Decide(Input{Pool: buildPool(0, 2, 1), Pinned: true, Verdict: allow, VMs: []VMView{buildVM(1, 1, 1)}})
	if len(plan.Stop)+len(plan.Delete)+len(plan2.Stop)+len(plan2.Delete) != 0 {
		t.Fatalf("busy VMs must not stop: %+v %+v", plan, plan2)
	}
}

func TestPinnedScaleDownSkipsIdleTimeout(t *testing.T) {
	pool := buildPool(1, 1, 2)
	plan := Decide(Input{Pool: pool, Pinned: true, Verdict: allow,
		VMs: []VMView{buildVM(1, 0, 2), buildVM(2, 0, 2), buildVM(3, 0, 2)}})
	if !reflect.DeepEqual(plan.Stop, []string{"packmule-build-3", "packmule-build-2"}) {
		t.Fatalf("scale to 1 must stop the highest numbers first, got %v", plan.Stop)
	}
}

func TestScaleDownDeleteMode(t *testing.T) {
	pool := runnerPool(0, 2, 1)
	pool.ScaleDown = config.ScaleDownDelete
	vm := runnerVM(1, "idle")
	vm.IdleFor = time.Hour
	plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{vm}})
	if !reflect.DeepEqual(plan.Delete, []string{"packmule-ci-1"}) || len(plan.Stop) != 0 {
		t.Fatalf("delete = %v stop = %v", plan.Delete, plan.Stop)
	}
}

func TestHostBusyStartsNothing(t *testing.T) {
	lowMem := hostload.Verdict{Reason: "low memory", Cause: "low memory"}
	vm := runnerVM(1, "empty", "idle")
	vm.Guest.SlotStates[1].RunnerID = 42
	plan := Decide(Input{Pool: runnerPool(1, 3, 2), Queued: 5, Verdict: lowMem,
		VMs: []VMView{vm, stoppedVM("packmule-ci-", 2)}})
	if len(plan.Create)+len(plan.Start)+len(plan.Fill) != 0 {
		t.Fatalf("a busy host must start nothing: %+v", plan)
	}
	if len(plan.Stop) != 0 {
		t.Fatalf("without stop_vms_when_busy nothing stops: %v", plan.Stop)
	}
	wantDrain := []SlotRef{{VM: "packmule-ci-1", Slot: 2}}
	if !reflect.DeepEqual(plan.Drain, wantDrain) {
		t.Fatalf("idle standalone listeners must drain on low memory: got %v, want %v", plan.Drain, wantDrain)
	}
	// Non-memory busy causes (owner active, CPU, load unknown) must NOT churn
	// GitHub registrations by draining idle standalone listeners.
	for _, cause := range []string{"the owner uses it", "high CPU use", "load unknown"} {
		p := Decide(Input{Pool: runnerPool(1, 3, 2), Queued: 5, Verdict: hostload.Verdict{Reason: cause, Cause: cause},
			VMs: []VMView{vm}})
		if len(p.Drain) != 0 {
			t.Fatalf("cause %q must not drain standalone listeners: got %v", cause, p.Drain)
		}
	}
}

func TestHostBusyStopsIdleVMsWhenAsked(t *testing.T) {
	busy := hostload.Verdict{Reason: "user", UserActive: true}
	plan := Decide(Input{Pool: runnerPool(1, 3, 1), Verdict: busy, StopWhenBusy: true,
		VMs: []VMView{runnerVM(1, "idle"), runnerVM(2, "busy")}})
	if !reflect.DeepEqual(plan.Stop, []string{"packmule-ci-1"}) {
		t.Fatalf("only the idle VM stops, got %v", plan.Stop)
	}
}

func TestBuildboxPausesWhenHostBusy(t *testing.T) {
	busy := hostload.Verdict{Reason: "cpu"}
	plan := Decide(Input{Pool: buildPool(1, 2, 2), Verdict: busy, VMs: []VMView{buildVM(1, 1, 2)}})
	if !reflect.DeepEqual(plan.Pause, map[string]bool{"packmule-build-1": true}) {
		t.Fatalf("pause = %v", plan.Pause)
	}
	vm := buildVM(1, 0, 2)
	vm.Guest.Paused = true
	plan = Decide(Input{Pool: buildPool(1, 2, 2), Verdict: allow, VMs: []VMView{vm}})
	if !reflect.DeepEqual(plan.Pause, map[string]bool{"packmule-build-1": false}) {
		t.Fatalf("resume = %v", plan.Pause)
	}
}

func TestBuildboxGrowsWhenFull(t *testing.T) {
	plan := Decide(Input{Pool: buildPool(1, 3, 2), Verdict: allow, VMs: []VMView{buildVM(1, 2, 2)}})
	if !reflect.DeepEqual(plan.Create, []int{2}) {
		t.Fatalf("a full build box adds one VM, got %v", plan.Create)
	}
	plan = Decide(Input{Pool: buildPool(1, 3, 2), Verdict: allow, VMs: []VMView{buildVM(1, 1, 2)}})
	if len(plan.Create) != 0 {
		t.Fatalf("a build box with a free slot needs no new VM, got %v", plan.Create)
	}
}

func TestOutdatedIdleVMIsReplaced(t *testing.T) {
	vm := buildVM(1, 0, 2)
	vm.Outdated = true
	plan := Decide(Input{Pool: buildPool(1, 1, 2), Verdict: allow, VMs: []VMView{vm}})
	if !reflect.DeepEqual(plan.Delete, []string{"packmule-build-1"}) {
		t.Fatalf("delete = %v", plan.Delete)
	}
	if len(plan.Create) != 0 {
		t.Fatalf("the replacement waits for the next pass so names do not clash, got create %v", plan.Create)
	}
	busy := buildVM(1, 1, 2)
	busy.Outdated = true
	plan = Decide(Input{Pool: buildPool(1, 1, 2), Verdict: allow, VMs: []VMView{busy}})
	if len(plan.Delete) != 0 {
		t.Fatalf("a busy outdated VM must finish its jobs first, got delete %v", plan.Delete)
	}
}

// Lima can report a live VM as Broken for a moment under memory pressure. The
// agent waits a minute, stops the VM once, and deletes it only when it is
// still Broken after that.
func TestBrokenVMIsCheckedStoppedThenDeleted(t *testing.T) {
	broken := VMView{Name: "packmule-build-1", N: 1, Status: vm.StatusBroken}
	decide := func(vm VMView) Plan {
		return Decide(Input{Pool: buildPool(0, 1, 1), Verdict: allow, VMs: []VMView{vm}})
	}
	if plan := decide(broken); len(plan.Delete)+len(plan.Stop)+len(plan.Create) != 0 {
		t.Fatalf("just seen Broken: wait, got %+v", plan)
	}
	broken.BrokenFor = brokenAfter
	if plan := decide(broken); len(plan.Delete) != 0 || !reflect.DeepEqual(plan.Stop, []string{"packmule-build-1"}) {
		t.Fatalf("Broken for a minute: stop it, got %+v", plan)
	}
	broken.BrokenStopped = true
	if plan := decide(broken); !reflect.DeepEqual(plan.Delete, []string{"packmule-build-1"}) {
		t.Fatalf("still Broken after a stop: delete it, got %+v", plan)
	}
	// While it waits or gets its stop, it counts: no new VM takes its place.
	wide := buildPool(1, 2, 1)
	for _, v := range []VMView{{Name: "packmule-build-1", N: 1, Status: vm.StatusBroken},
		{Name: "packmule-build-1", N: 1, Status: vm.StatusBroken, BrokenFor: brokenAfter},
		{Name: "packmule-build-1", N: 1, Status: vm.StatusBroken, BrokenFor: brokenAfter, InFlight: true, Leaving: true}} {
		if plan := Decide(Input{Pool: wide, Verdict: allow, VMs: []VMView{v}}); len(plan.Create) != 0 {
			t.Fatalf("a Broken VM that may come back: no new VM, got %+v", plan)
		}
		// It does no work, so the healthy idle VM next to it stays.
		v.Name = "packmule-ci-1"
		healthy := runnerVM(2, "idle")
		healthy.IdleFor = time.Hour
		if plan := Decide(Input{Pool: runnerPool(1, 2, 1), Verdict: allow, VMs: []VMView{v, healthy}}); slices.Contains(plan.Stop, healthy.Name) || len(plan.Delete)+len(plan.Create) != 0 {
			t.Fatalf("a Broken VM must not let the only healthy VM go, got %+v", plan)
		}
		// Work that waits needs a healthy VM: the coordinator already counts
		// the Broken VM's slots as unavailable.
		coord := runnerPool(0, 2, 1)
		coord.Runner.Coordinated = true
		if plan := Decide(Input{Pool: coord, Verdict: allow, Queued: 1, VMs: []VMView{v}}); !reflect.DeepEqual(plan.Create, []int{2}) {
			t.Fatalf("a queued reservation next to a Broken VM: start VM 2, got %+v", plan)
		}
		// With recycle: vm, the used healthy VM is recycled, not deleted.
		coord.VMs.Min = 1
		coord.Runner.Recycle = config.RecycleVM
		used := runnerVM(2, "used")
		if plan := Decide(Input{Pool: coord, Verdict: allow, VMs: []VMView{v, used}}); !reflect.DeepEqual(plan.Recycle, []string{used.Name}) || len(plan.Delete) != 0 {
			t.Fatalf("recycle: vm beside a Broken VM: recycle the used VM, got %+v", plan)
		}
		// Two used VMs and vms.min 1: one goes, the other is recycled.
		if plan := Decide(Input{Pool: coord, Verdict: allow, VMs: []VMView{runnerVM(1, "used"), used}}); len(plan.Delete) != 1 || len(plan.Recycle) != 1 {
			t.Fatalf("recycle: vm with one VM above vms.min: delete one, recycle one, got %+v", plan)
		}
		// On the next pass the first VM's delete still runs: it no longer
		// counts, so the second VM is recycled, not deleted too.
		leaving := runnerVM(1)
		leaving.InFlight, leaving.Leaving = true, true
		if plan := Decide(Input{Pool: coord, Verdict: allow, VMs: []VMView{leaving, used}}); !reflect.DeepEqual(plan.Recycle, []string{used.Name}) || len(plan.Delete) != 0 {
			t.Fatalf("a VM that is being deleted must not count: recycle the other, got %+v", plan)
		}
	}
	// A busy host with recycle: vm deletes idle VMs, but still gives a Broken
	// VM its stop first.
	pool := runnerPool(0, 2, 1)
	pool.Runner.Recycle = config.RecycleVM
	v := VMView{Name: "packmule-ci-1", N: 1, Status: vm.StatusBroken, BrokenFor: brokenAfter}
	plan := Decide(Input{Pool: pool, Verdict: hostload.Verdict{Reason: "memory pressure is critical"}, StopWhenBusy: true,
		VMs: []VMView{v, runnerVM(2, "empty")}})
	if !reflect.DeepEqual(plan.Stop, []string{"packmule-ci-1"}) || !reflect.DeepEqual(plan.Delete, []string{"packmule-ci-2"}) {
		t.Fatalf("busy host with recycle: vm: stop the Broken VM, delete the idle one; got %+v", plan)
	}
}

// Lima shows a VM that still boots as Broken. While its start runs, it counts
// as a VM that will take jobs: no second VM starts for the same work.
func TestBootingVMCountsAsCapacity(t *testing.T) {
	pool := runnerPool(0, 2, 2)
	pool.Runner.Coordinated = true
	booting := VMView{Name: "packmule-ci-1", N: 1, Status: vm.StatusBroken, InFlight: true}
	if plan := Decide(Input{Pool: pool, Verdict: allow, Queued: 1, VMs: []VMView{booting}}); len(plan.Create)+len(plan.Start) != 0 {
		t.Fatalf("a booting VM covers the queued job: no new VM, got %+v", plan)
	}
}

// The guest sees the listener and the worker apart: a slot whose job still
// runs without its listener is neither refilled nor recycled.
func TestWorkerWithoutListenerIsLeftAlone(t *testing.T) {
	v := runnerVM(1, "used")
	v.Guest.SlotStates[0].Worker = true
	for _, recycle := range []string{config.RecycleSlot, config.RecycleVM} {
		pool := runnerPool(1, 1, 1)
		pool.Runner.Recycle = recycle
		if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{v}}); len(plan.Fill)+len(plan.Recycle)+len(plan.Delete) != 0 {
			t.Fatalf("recycle %s: a running job must be left alone, got %+v", recycle, plan)
		}
	}
}

func TestUnreachableVMIsLeftAlone(t *testing.T) {
	v := VMView{Name: "packmule-ci-1", N: 1, Status: vm.StatusRunning, IdleFor: time.Hour}
	plan := Decide(Input{Pool: runnerPool(0, 1, 1), Pinned: true, Verdict: allow, VMs: []VMView{v}})
	if !plan.Empty() {
		t.Fatalf("a VM that did not answer may run a job; nothing may happen to it: %+v", plan)
	}
}

// While the owner uses the host, a runner pool with slots_when_active fills
// only the first slots of each VM and removes idle runners above them. Jobs
// that run go on.
func TestRunnerSlotsWhenActive(t *testing.T) {
	pool := runnerPool(1, 1, 4)
	pool.SlotsWhenActive = 2
	vm := runnerVM(1, "empty", "idle", "idle", "busy")
	vm.Guest.SlotStates[1].RunnerID = 6
	vm.Guest.SlotStates[2].RunnerID = 7
	vm.Guest.SlotStates[3].RunnerID = 8
	active := poolVerdict(&pool, hostload.Verdict{Reason: "someone used this machine", UserActive: true})
	if !active.Allow {
		t.Fatalf("owner activity alone must not stop a pool with slots_when_active: %+v", active)
	}
	plan := Decide(Input{Pool: pool, Verdict: active, StopWhenBusy: true, VMs: []VMView{vm}})
	one := []SlotRef{{VM: vm.Name, Slot: 1}}
	if !reflect.DeepEqual(plan.Fill, one) || !reflect.DeepEqual(plan.Drain, []SlotRef{{VM: vm.Name, Slot: 3}}) || len(plan.Stop) != 0 {
		t.Fatalf("owner active: fill slot 1, drain idle slot 3, stop nothing; got %+v", plan)
	}
	plan = Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{vm}})
	if !reflect.DeepEqual(plan.Fill, one) || len(plan.Drain) != 0 {
		t.Fatalf("owner away: all slots, got %+v", plan)
	}
	if v := poolVerdict(&pool, hostload.Verdict{Reason: "memory pressure is critical"}); v.Allow {
		t.Fatal("memory pressure must still stop the pool")
	}
	// Jobs wait and the first VM has its 2 jobs: a second VM starts, as the
	// coordinator counts vms.max x slots_when_active slots.
	coord := pool
	coord.VMs.Max = 2
	coord.Runner.Coordinated = true
	full := runnerVM(1, "busy", "busy", "empty", "empty")
	if plan := Decide(Input{Pool: coord, Verdict: active, Queued: 1, VMs: []VMView{full}}); !reflect.DeepEqual(plan.Create, []int{2}) {
		t.Fatalf("owner active, 2 of 2 slots busy, 1 waiting: start VM 2, got %+v", plan)
	}
	// Jobs from before run in slots 3 and 4; slots 1 and 2 are free. They
	// take the waiting job: no new VM.
	upper := runnerVM(1, "empty", "empty", "busy", "busy")
	upper.Reserved, upper.ReservedAbove = 2, 2
	for _, p := range []config.Pool{coord, func() config.Pool {
		p := pool
		p.VMs.Max = 2
		r := *p.Runner
		r.Coordinated = false
		p.Runner = &r
		return p
	}()} {
		if plan := Decide(Input{Pool: p, Verdict: active, Queued: 1, VMs: []VMView{upper}}); len(plan.Create) != 0 {
			t.Fatalf("coordinated=%v: jobs above the limit must not start a VM, got %+v", p.Runner.Coordinated, plan)
		}
	}
}

// A build box with a closed port holds its place for vms.min but takes no
// jobs, so a full pool still grows; it restarts only after portClosedAfter,
// only when no job runs, and not while the host takes no new work.
func TestClosedPortBuildbox(t *testing.T) {
	closed := buildVM(1, 0, 2)
	closed.PortClosed = true
	in := Input{Pool: buildPool(1, 3, 2), VMs: []VMView{closed, buildVM(2, 2, 2)}, Verdict: allow}
	if plan := Decide(in); !reflect.DeepEqual(plan.Create, []int{3}) || len(plan.Restart)+len(plan.Stop)+len(plan.Delete) != 0 {
		t.Fatalf("just closed, other VM full: grow and wait, got %+v", plan)
	}
	in.VMs = []VMView{closed}
	if plan := Decide(in); len(plan.Create)+len(plan.Start)+len(plan.Restart) != 0 {
		t.Fatalf("just closed: it keeps vms.min, got %+v", plan)
	}
	closed.PortClosedFor = portClosedAfter
	in.VMs = []VMView{closed}
	if plan := Decide(in); !reflect.DeepEqual(plan.Restart, []string{"packmule-build-1"}) || len(plan.Create) != 0 {
		t.Fatalf("closed for 3 minutes: restart it in place, got %+v", plan)
	}
	in.Verdict = hostload.Verdict{Reason: "busy"}
	if plan := Decide(in); len(plan.Restart)+len(plan.Stop) != 0 {
		t.Fatalf("host takes no new work: wait, got %+v", plan)
	}
	// stop_vms_when_busy stops an idle closed box at once.
	young := closed
	young.PortClosedFor = time.Minute
	busyStop := Input{Pool: buildPool(1, 3, 2), VMs: []VMView{young}, Verdict: hostload.Verdict{Reason: "busy"}, StopWhenBusy: true}
	if plan := Decide(busyStop); !reflect.DeepEqual(plan.Stop, []string{"packmule-build-1"}) {
		t.Fatalf("stop_vms_when_busy: stop the idle closed box, got %+v", plan)
	}
	in.Verdict = allow
	closed.Guest.Jobs = 1
	in.VMs = []VMView{closed}
	if plan := Decide(in); len(plan.Restart) != 0 {
		t.Fatalf("a job runs: leave it, got %+v", plan)
	}
	// Its status cannot be read: a job may still run in it.
	unknown := closed
	unknown.Guest = nil
	in.VMs = []VMView{unknown}
	if plan := Decide(in); len(plan.Restart)+len(plan.Stop)+len(plan.Delete) != 0 {
		t.Fatalf("status unknown: leave it, got %+v", plan)
	}
	// packmule down: an idle closed box stops, before and after 3 minutes,
	// and a busy one waits for its job.
	closed.Guest.Jobs = 0
	for _, after := range []time.Duration{time.Minute, portClosedAfter} {
		closed.PortClosedFor = after
		down := Input{Pool: buildPool(0, 0, 2), Pinned: true, Verdict: allow, VMs: []VMView{closed}}
		if plan := Decide(down); !reflect.DeepEqual(plan.Stop, []string{"packmule-build-1"}) || len(plan.Restart) != 0 {
			t.Fatalf("scaled to 0, closed for %s: stop it, got %+v", after, plan)
		}
	}
	// Scaled to 1 with two idle closed boxes: box 1 restarts, box 2 stops.
	two := buildVM(2, 0, 2)
	two.PortClosed, two.PortClosedFor = true, portClosedAfter
	closed.PortClosedFor = portClosedAfter
	one := Input{Pool: buildPool(1, 1, 2), Pinned: true, Verdict: allow, VMs: []VMView{two, closed}}
	if plan := Decide(one); !reflect.DeepEqual(plan.Stop, []string{"packmule-build-2"}) || !reflect.DeepEqual(plan.Restart, []string{"packmule-build-1"}) {
		t.Fatalf("scaled to 1: restart box 1 and stop box 2, got %+v", plan)
	}
	// A busy box counts first: the idle one stops, even with a lower number.
	busyTwo := buildVM(2, 1, 2)
	busyTwo.PortClosed, busyTwo.PortClosedFor = true, portClosedAfter
	mixed := Input{Pool: buildPool(1, 1, 2), Pinned: true, Verdict: allow, VMs: []VMView{closed, busyTwo}}
	if plan := Decide(mixed); !reflect.DeepEqual(plan.Stop, []string{"packmule-build-1"}) || len(plan.Restart) != 0 {
		t.Fatalf("scaled to 1 with box 2 busy: stop box 1, got %+v", plan)
	}
	// A box whose status cannot be read does not fill the pool: the idle
	// one is kept and restarts, here with the lower number.
	quiet := buildVM(2, 0, 2)
	quiet.Guest = nil
	quiet.PortClosed, quiet.PortClosedFor = true, portClosedAfter
	if plan := Decide(Input{Pool: buildPool(1, 1, 2), Pinned: true, Verdict: allow, VMs: []VMView{closed, quiet}}); !reflect.DeepEqual(plan.Restart, []string{"packmule-build-1"}) || len(plan.Stop) != 0 {
		t.Fatalf("box 2 without status: restart box 1, got %+v", plan)
	}
	// The same with the numbers swapped: the unreadable box 1 does not take
	// box 2's place.
	quiet1, closed2 := quiet, closed
	quiet1.Name, quiet1.N = "packmule-build-1", 1
	closed2.Name, closed2.N = "packmule-build-2", 2
	if plan := Decide(Input{Pool: buildPool(1, 1, 2), Pinned: true, Verdict: allow, VMs: []VMView{quiet1, closed2}}); !reflect.DeepEqual(plan.Restart, []string{"packmule-build-2"}) || len(plan.Stop) != 0 {
		t.Fatalf("box 1 without status: restart box 2, got %+v", plan)
	}
	closed.Guest.Jobs = 1
	down := Input{Pool: buildPool(0, 0, 2), Pinned: true, Verdict: allow, VMs: []VMView{closed}}
	if plan := Decide(down); len(plan.Stop)+len(plan.Restart) != 0 {
		t.Fatalf("scaled to 0 with a job: wait, got %+v", plan)
	}
}

// A VM still provisioning (Guest.Ready == false within ProvisionGrace) must not
// be stopped by stop_vms_when_busy, automatic idle scale-down, or closed-port
// restart. Once it stays unready past ProvisionGrace, it must be stopped (or
// deleted) so a wedged VM cannot hold memory or stall the pool forever.
func TestUnreadyVMNotStoppedByBusyOrIdle(t *testing.T) {
	vm := buildVM(1, 0, 2)
	vm.Guest.Ready = false
	vm.IdleFor = time.Hour
	vm.UnreadyFor = 5 * time.Minute

	busy := hostload.Verdict{Reason: "low memory", Cause: "low memory"}
	plan := Decide(Input{Pool: buildPool(0, 2, 2), Verdict: busy, StopWhenBusy: true, VMs: []VMView{vm}})
	if len(plan.Stop)+len(plan.Delete) != 0 {
		t.Fatalf("stop_vms_when_busy must not stop an unready provisioning VM: %+v", plan)
	}

	plan = Decide(Input{Pool: buildPool(0, 2, 2), Verdict: allow, VMs: []VMView{vm}})
	if len(plan.Stop)+len(plan.Delete) != 0 {
		t.Fatalf("idle scale-down must not stop an unready provisioning VM: %+v", plan)
	}

	// Closed forwarded port while still provisioning must not trigger a restart.
	closedProv := vm
	closedProv.PortClosed = true
	closedProv.PortClosedFor = 10 * time.Minute
	plan = Decide(Input{Pool: buildPool(1, 2, 2), Verdict: allow, VMs: []VMView{closedProv}})
	if len(plan.Restart)+len(plan.Stop)+len(plan.Delete) != 0 {
		t.Fatalf("closed port during provisioning must not restart or stop VM: %+v", plan)
	}

	// Explicit `packmule down` (Pinned) may still stop a non-InFlight unready VM.
	plan = Decide(Input{Pool: buildPool(0, 0, 2), Pinned: true, Verdict: allow, VMs: []VMView{vm}})
	if !reflect.DeepEqual(plan.Stop, []string{"packmule-build-1"}) {
		t.Fatalf("pinned scale-down should stop unready VM, got %+v", plan)
	}

	// Past ProvisionGrace, a stuck unready VM is stopped even when vms.min == 1
	// (without creating a duplicate VM in the same pass).
	stuck := vm
	stuck.UnreadyFor = 31 * time.Minute
	plan = Decide(Input{Pool: buildPool(1, 2, 2), Verdict: allow, VMs: []VMView{stuck}})
	if !reflect.DeepEqual(plan.Stop, []string{"packmule-build-1"}) || len(plan.Create) != 0 {
		t.Fatalf("stuck unready VM past grace should stop without creating duplicate: %+v", plan)
	}
	plan = Decide(Input{Pool: buildPool(1, 2, 2), Verdict: busy, StopWhenBusy: true, VMs: []VMView{stuck}})
	if !reflect.DeepEqual(plan.Stop, []string{"packmule-build-1"}) {
		t.Fatalf("stuck unready VM past grace under busy host should stop: %+v", plan)
	}

	// Under scale_down: delete (or recycle: vm), a stuck unready VM is deleted.
	delPool := buildPool(1, 2, 2)
	delPool.ScaleDown = config.ScaleDownDelete
	plan = Decide(Input{Pool: delPool, Verdict: allow, VMs: []VMView{stuck}})
	if !reflect.DeepEqual(plan.Delete, []string{"packmule-build-1"}) {
		t.Fatalf("stuck unready VM with scale_down: delete should be deleted: %+v", plan)
	}
}

// min_vms_when_idle lets an unused build box stop while the owner is away, so
// a runner pool gets its memory, and keeps it while the owner is active.
func active(pool *config.Pool) hostload.Verdict {
	return poolVerdict(pool, hostload.Verdict{Allow: true, Reason: "someone used this machine", UserActive: true})
}

// A full build box keeps one idle spare: the spare does not stop and start
// again each idle_timeout while the full box stays full.
func TestBuildboxKeepsASpareBesideFullBoxes(t *testing.T) {
	pool := buildPool(1, 2, 1)
	full := buildVM(1, 1, 1)
	spare := buildVM(2, 0, 1)
	spare.IdleFor = time.Hour
	if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{full, spare}}); !plan.Empty() {
		t.Fatalf("the spare beside a full box stays, got %+v", plan)
	}
	half := buildVM(1, 1, 2)
	pool.Slots = 2
	spare2 := buildVM(2, 0, 2)
	spare2.IdleFor = time.Hour
	if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{half, spare2}}); !plan.Pause[spare2.Name] {
		t.Fatalf("a box with a free slot needs no spare: the idle one is paused to stop, got %+v", plan)
	}
}

func TestMinVMsWhenIdle(t *testing.T) {
	pool := buildPool(1, 1, 2)
	zero := 0
	pool.MinVMsWhenIdle = &zero
	pool.SlotsWhenActive = 1
	idle := buildVM(1, 0, 2)
	idle.IdleFor = 20 * time.Minute
	// The box takes no new job for one pass, then stops.
	if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{idle}}); len(plan.Stop) != 0 || !plan.Pause[idle.Name] {
		t.Fatalf("owner away: an unused build box is paused first, got %+v", plan)
	}
	paused := idle
	g := *idle.Guest
	g.Paused = true
	paused.Guest = &g
	paused.StopPaused = true
	if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{paused}}); len(plan.Stop) != 0 || len(plan.Pause) != 0 {
		t.Fatalf("owner away: the box stays paused for a full pass interval, got %+v", plan)
	}
	paused.PausedToStop = true
	if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{paused}}); !reflect.DeepEqual(plan.Stop, []string{idle.Name}) || len(plan.Pause) != 0 {
		t.Fatalf("owner away: the paused unused build box stops, got %+v", plan)
	}
	if plan := Decide(Input{Pool: pool, Verdict: active(&pool), VMs: []VMView{paused}}); len(plan.Stop) != 0 || plan.Pause[idle.Name] {
		t.Fatalf("owner back: the paused build box takes jobs again, got %+v", plan)
	}
	busy := buildVM(1, 1, 2)
	if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{busy}}); len(plan.Stop) != 0 {
		t.Fatalf("owner away: a build box with a job stays, got %+v", plan)
	}
	if plan := Decide(Input{Pool: pool, Verdict: active(&pool), VMs: []VMView{idle}}); len(plan.Stop) != 0 {
		t.Fatalf("owner active: the build box stays, got %+v", plan)
	}
	if plan := Decide(Input{Pool: pool, Verdict: active(&pool), VMs: []VMView{stoppedVM("packmule-build-", 1)}}); !reflect.DeepEqual(plan.Start, []string{"packmule-build-1"}) {
		t.Fatalf("owner active: the stopped build box starts, got %+v", plan)
	}
	if plan := Decide(Input{Pool: pool, Verdict: allow, VMs: []VMView{stoppedVM("packmule-build-", 1)}}); len(plan.Start) != 0 {
		t.Fatalf("owner away: the stopped build box stays stopped, got %+v", plan)
	}
	// A scale pin holds at all times.
	one := 1
	pinned, _ := EffectivePool(pool, state.Override{Min: &one})
	if plan := Decide(Input{Pool: pinned, Verdict: allow, VMs: []VMView{idle}}); len(plan.Stop) != 0 {
		t.Fatalf("a pinned build box stays while the owner is away, got %+v", plan)
	}
}
