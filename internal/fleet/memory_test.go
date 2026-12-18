package fleet

import (
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

func TestDecideStartsOnlyTheVMsThatFitInMemory(t *testing.T) {
	in := Input{Pool: runnerPool(2, 3, 1), Verdict: allow, MemLimited: true, MemRoom: 1, MemNote: "not enough memory"}
	plan := Decide(in)
	if len(plan.Create) != 1 || !strings.Contains(strings.Join(plan.Notes, ";"), "not enough memory") {
		t.Fatalf("vms.min 2 with room for 1: want 1 create and the note, got %+v", plan)
	}
	in.MemRoom = 0
	if plan := Decide(in); len(plan.Create) != 0 {
		t.Fatalf("no room: want no create, got %+v", plan)
	}
	in.MemLimited = false
	if plan := Decide(in); len(plan.Create) != 2 || len(plan.Notes) != 0 {
		t.Fatalf("no memory limit: want 2 creates, got %+v", plan)
	}
}

const memYAML = `
host: {name: host1, reserve_memory: 2GiB}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    memory: 4GiB
    buildbox: {port: 2222}
`

func TestReserveCountsTheMemoryOfTheNewVM(t *testing.T) {
	m, fl, _, logs := newManager(t, memYAML)
	// 5 GiB is above the 2 GiB reserve, but a 4 GiB VM would leave 1 GiB.
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 5, MemAvailable: int64(5 * config.GiB)}}
	pass(t, m)
	if len(fl.vms) != 0 {
		t.Fatalf("no VM may start below the reserve, got calls %v", fl.calls)
	}
	if !strings.Contains(logs.String(), "not enough memory for another 4GiB VM: host.reserve_memory (2GiB) would not stay available") {
		t.Errorf("the reason is logged:\n%s", logs)
	}
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 5, MemAvailable: int64(6 * config.GiB)}}
	pass(t, m)
	if vm := fl.vms["packmule-build-1"]; vm == nil {
		t.Fatalf("6 GiB fits a 4 GiB VM and the 2 GiB reserve, got calls %v\nlog:\n%s", fl.calls, logs)
	}
}

func TestMaxVMMemoryCoversAllPools(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1, max_vm_memory: 6GiB}
pools:
  - name: a
    kind: buildbox
    vms: {min: 1, max: 1}
    memory: 4GiB
    buildbox: {port: 2222}
  - name: b
    kind: buildbox
    vms: {min: 1, max: 1}
    memory: 4GiB
    buildbox: {port: 2300}
`)
	pass(t, m)
	pass(t, m)
	if fl.vms["packmule-a-1"] == nil || fl.vms["packmule-b-1"] != nil {
		t.Fatalf("6 GiB holds one 4 GiB VM: want only packmule-a-1, got calls %v", fl.calls)
	}
	if !strings.Contains(logs.String(), "packmule VMs would have more than host.max_vm_memory (6GiB)") {
		t.Errorf("the reason is logged:\n%s", logs)
	}
}

func TestCoordinatedReportsVMsThatDoNotFitAsUnavailable(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	pool := runnerPool(0, 2, 1)
	pool.Memory = 4 * config.GiB
	cs := &coordPoolState{pool: pool, views: []VMView{runnerVM(1, "empty")}, verdict: allow, baseValid: true}
	m.mu.Lock()
	m.mem = memBudget{limited: true, left: int64(3 * config.GiB), why: "test"}
	m.mu.Unlock()
	if r, _ := m.buildPoolReport(cs, false); r.UnavailableSlots != 1 || r.WarmIdleSlots != 1 {
		t.Fatalf("the second VM does not fit: want its slot unavailable, got %+v", r)
	}
	m.mu.Lock()
	m.mem.left = int64(4 * config.GiB)
	m.mu.Unlock()
	if r, _ := m.buildPoolReport(cs, false); r.UnavailableSlots != 0 {
		t.Fatalf("the second VM fits: want no unavailable slot, got %+v", r)
	}
}

// The real case: 10 GiB VMs, a 6 GiB reserve and 12 GiB available. The pool
// still takes work, but the coordinator must say why its slots are gone.
func TestCoordinatedReportSaysWhyMemoryMakesSlotsUnavailable(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	pool := runnerPool(0, 2, 1)
	pool.Memory = 10 * config.GiB
	cs := &coordPoolState{pool: pool, verdict: allow, baseValid: true}
	m.Cfg.Host.ReserveMemory = 6 * config.GiB
	mem := m.newMemBudget(hostload.Load{MemAvailable: int64(12 * config.GiB)}, true, nil)
	m.mu.Lock()
	m.mem = mem
	m.mu.Unlock()
	r, _ := m.buildPoolReport(cs, false)
	want := "not enough memory for another 10GiB VM: host.reserve_memory 6GiB, 12GiB available"
	if r.UnavailableSlots != 2 || !r.AcceptingWork || r.Reason != want {
		t.Fatalf("want 2 unavailable slots, accepting work and reason %q, got %+v", want, r)
	}
	// Room for one of the two.
	mem = m.newMemBudget(hostload.Load{MemAvailable: int64(20 * config.GiB)}, true, nil)
	m.mu.Lock()
	m.mem = mem
	m.mu.Unlock()
	r, _ = m.buildPoolReport(cs, false)
	want = "memory for 1 of 2 more 10GiB VMs: host.reserve_memory 6GiB, 20GiB available"
	if r.UnavailableSlots != 1 || r.Reason != want {
		t.Fatalf("want 1 unavailable slot and reason %q, got %+v", want, r)
	}

	m.Cfg.Host.MaxVMMemory = 15 * config.GiB
	mem = m.newMemBudget(hostload.Load{MemAvailable: int64(64 * config.GiB)}, true,
		[]vm.Instance{{Name: "packmule-ci-1", Status: vm.StatusRunning, Memory: int64(10 * config.GiB)}})
	m.mu.Lock()
	m.mem = mem
	m.mu.Unlock()
	cs.views = []VMView{runnerVM(1, "empty")}
	r, _ = m.buildPoolReport(cs, false)
	want = "not enough memory for another 10GiB VM: host.max_vm_memory 15GiB, packmule VMs have 10GiB"
	if r.UnavailableSlots != 1 || !r.AcceptingWork || r.Reason != want {
		t.Fatalf("want 1 unavailable slot, accepting work and reason %q, got %+v", want, r)
	}

	// No reason when the VMs fit.
	m.mu.Lock()
	m.mem.left = int64(10 * config.GiB)
	m.mu.Unlock()
	if r, _ = m.buildPoolReport(cs, false); r.UnavailableSlots != 0 || r.Reason != "" {
		t.Fatalf("the second VM fits: want no unavailable slot and no reason, got %+v", r)
	}

	// A VM the planner started in this pass counts in the numbers too.
	mem = m.newMemBudget(hostload.Load{MemAvailable: int64(64 * config.GiB)}, true, nil)
	m.mu.Lock()
	m.mem = mem
	m.mu.Unlock()
	m.takeMem(1, &pool)
	cs.views = nil
	r, _ = m.buildPoolReport(cs, false)
	want = "not enough memory for another 10GiB VM: host.max_vm_memory 15GiB, packmule VMs have 10GiB"
	if r.Reason != want {
		t.Fatalf("after a start in this pass: want reason %q, got %q", want, r.Reason)
	}

	// The T480: a 6GiB ci VM and host.max_vm_memory 10GiB. A base VM that is
	// still physically running (for example if cleanup failed or before cleanup
	// runs) still counts against max_vm_memory so the host is not overcommitted.
	cs.pool.Memory = 6 * config.GiB
	m.Cfg.Host.MaxVMMemory = 10 * config.GiB
	mem = m.newMemBudget(hostload.Load{MemAvailable: int64(64 * config.GiB)}, true,
		[]vm.Instance{{Name: "packmule-ci-base", Status: vm.StatusRunning, Memory: int64(6 * config.GiB)}})
	m.mu.Lock()
	m.mem = mem
	m.mu.Unlock()
	r, _ = m.buildPoolReport(cs, false)
	want = "not enough memory for another 6GiB VM: host.max_vm_memory 10GiB, packmule VMs have 6GiB; the base image VM of pool ci runs"
	if r.Reason != want {
		t.Fatalf("a running base VM must count and explain why: want reason %q, got %q", want, r.Reason)
	}
	// A stopped base VM does not count against max_vm_memory.
	mem = m.newMemBudget(hostload.Load{MemAvailable: int64(64 * config.GiB)}, true,
		[]vm.Instance{{Name: "packmule-ci-base", Status: vm.StatusStopped, Memory: int64(6 * config.GiB)}})
	if mem.taken != 0 || mem.left != int64(10*config.GiB) {
		t.Fatalf("stopped base VM must not count against max_vm_memory: %+v", mem)
	}
	// When a build IS actively in progress (holding BaseBuildLock / StartLock),
	// the running base VM reports that the base image is being built.
	lock, ok, err := m.Store.TryLock(BaseBuildLock("ci"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer lock.Release()
	mem = m.newMemBudget(hostload.Load{MemAvailable: int64(64 * config.GiB)}, true,
		[]vm.Instance{{Name: "packmule-ci-base", Status: vm.StatusRunning, Memory: int64(6 * config.GiB)}})
	m.mu.Lock()
	m.mem = mem
	m.mu.Unlock()
	r, _ = m.buildPoolReport(cs, false)
	want = "not enough memory for another 6GiB VM: host.max_vm_memory 10GiB, packmule VMs have 6GiB; the base image of pool ci is being built"
	if r.Reason != want {
		t.Fatalf("while a base VM is built and running: want reason %q, got %q", want, r.Reason)
	}
	// While its start downloads the OS image, the base VM is still Stopped.
	mem = m.newMemBudget(hostload.Load{MemAvailable: int64(64 * config.GiB)}, true,
		[]vm.Instance{{Name: "packmule-ci-base", Status: vm.StatusStopped, Memory: int64(6 * config.GiB)}})
	mem.taken += int64(6 * config.GiB) // the create in flight
	mem.left -= int64(6 * config.GiB)
	m.mu.Lock()
	m.mem = mem
	m.mu.Unlock()
	r, _ = m.buildPoolReport(cs, false)
	want = "not enough memory for another 6GiB VM: host.max_vm_memory 10GiB, packmule VMs have 6GiB; the base image of pool ci is being built"
	if r.Reason != want {
		t.Fatalf("while the base image is built: want reason %q, got %q", want, r.Reason)
	}
}

func TestStoppedVMsAboveMaxAreNotColdCapacity(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	p := runnerPool(0, 1, 1)
	p.Memory = 4 * config.GiB
	stopped := func(n int) VMView { return VMView{Name: vmspec.VMName("ci", n), N: n, Status: vm.StatusStopped} }
	cs := &coordPoolState{pool: p, views: []VMView{stopped(1), stopped(2), stopped(3)}, verdict: allow, baseValid: true}
	m.mu.Lock()
	m.mem = memBudget{limited: true, left: int64(4 * config.GiB)}
	m.mu.Unlock()
	if r, _ := m.buildPoolReport(cs, false); r.UnavailableSlots != 0 {
		t.Fatalf("vms.max 1 and room for one VM: want no unavailable slot, got %+v", r)
	}
}

func TestMemoryCountsAStartThatEndedAfterTheList(t *testing.T) {
	m, _, _, _ := newManager(t, memYAML)
	m.init()
	m.listedInflight = map[string]string{"packmule-build-1": "start"}
	_, starting, _ := m.vmMemory([]vm.Instance{{Name: "packmule-build-1", Status: vm.StatusStopped}})
	if starting != int64(4*config.GiB) {
		t.Fatalf("starting = %d, want the 4 GiB of the VM whose start ended after the list", starting)
	}
	// A build box that restarts for a closed port keeps its memory while it
	// is stopped.
	m.listedInflight = map[string]string{}
	m.inflight = map[string]string{"packmule-build-1": "restart"}
	if _, starting, _ = m.vmMemory([]vm.Instance{{Name: "packmule-build-1", Status: vm.StatusStopped}}); starting != int64(4*config.GiB) {
		t.Fatalf("starting = %d, want the 4 GiB of the VM that restarts", starting)
	}
}

// A running VM that does not use its memory yet will: the next VM must leave
// room for that too, not only for itself.
func TestReserveCountsTheMemoryRunningVMsWillUse(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1, reserve_memory: 2GiB}
pools:
  - name: build
    kind: buildbox
    vms: {min: 2, max: 2}
    memory: 4GiB
    buildbox: {port: 2222}
`)
	// Room for one VM: 7 GiB available, 4 GiB for the VM, 2 GiB reserve.
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 5, MemAvailable: int64(7 * config.GiB)}}
	m.RSS = func(int) int64 { return int64(config.GiB) }
	pass(t, m)
	vm := fl.vms["packmule-build-1"]
	if vm == nil || fl.vms["packmule-build-2"] != nil {
		t.Fatalf("pass 1 starts one VM, got calls %v", fl.calls)
	}
	// The VM runs on QEMU and uses 1 GiB so far: available hardly drops.
	fl.mu.Lock()
	vm.inst.VMType, vm.inst.TracksRSS, vm.inst.DriverPID = "qemu", true, 4242
	fl.mu.Unlock()
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 5, MemAvailable: int64(6.5 * float64(config.GiB))}}
	pass(t, m)
	if fl.vms["packmule-build-2"] != nil {
		t.Fatalf("the first VM will still take 3 GiB more: no second VM, got calls %v\nlog:\n%s", fl.calls, logs)
	}
	// Once it uses its whole memory, available shows it.
	m.RSS = func(int) int64 { return int64(4 * config.GiB) }
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 5, MemAvailable: int64(6 * config.GiB)}}
	pass(t, m)
	if fl.vms["packmule-build-2"] == nil {
		t.Fatalf("6 GiB available, nothing more promised: the second VM fits, got calls %v\nlog:\n%s", fl.calls, logs)
	}
}

func TestPendingReservationFailsWhenNoVMFitsInMemory(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	pool := runnerPool(0, 1, 1)
	pool.Memory = 4 * config.GiB
	cs := &coordPoolState{pool: pool, verdict: allow, baseValid: true}
	m.mu.Lock()
	m.mem = memBudget{limited: true, left: int64(3 * config.GiB), why: "test"}
	lr := &localReservation{ID: "r1", Pool: "ci", Repo: "acme/app", Labels: pool.Runner.Labels, State: coordinator.StatePending}
	m.reservations["r1"] = lr
	m.mu.Unlock()
	m.validatePendingReservations(cs, allow)
	if lr.State != coordinator.StateFailed || !strings.Contains(lr.Error, "not enough memory") {
		t.Fatalf("no VM runs and none fits: want the reservation failed, got %s %q", lr.State, lr.Error)
	}
}

func TestBaseBuildCoversOneCreateOnly(t *testing.T) {
	m, _, _, _ := newManager(t, memYAML)
	m.init()
	m.inflight = map[string]string{"packmule-build-1": "create", "packmule-build-2": "create"}
	m.RSS = func(int) int64 { return int64(1 * config.GiB) }
	base := vm.Instance{Name: vmspec.BaseName("build"), Status: vm.StatusRunning, Memory: int64(4 * config.GiB), VMType: "qemu", TracksRSS: true, DriverPID: 42}
	running, starting, unused := m.vmMemory([]vm.Instance{base})
	if running != int64(4*config.GiB) || starting != int64(4*config.GiB) || unused != int64(3*config.GiB) {
		t.Fatalf("the base VM stands for one create, the other still counts: running %d, starting %d, unused %d", running, starting, unused)
	}
	// On vz what the base VM still takes is unknown: both creates count as
	// starting, so the reserve stays.
	base.VMType, base.TracksRSS, base.DriverPID = "vz", false, 0
	running, starting, _ = m.vmMemory([]vm.Instance{base})
	if running != 0 || starting != int64(8*config.GiB) {
		t.Fatalf("a vz base VM leaves its creates counted: running %d, starting %d", running, starting)
	}
	// While a running base VM has not yet been stopped (for example if cleanup
	// failed or before cleanup runs), it still counts so max_vm_memory is never
	// exceeded; once stopped, it counts as 0.
	m.inflight = map[string]string{}
	running, starting, _ = m.vmMemory([]vm.Instance{base})
	if running != int64(4*config.GiB) || starting != 0 {
		t.Fatalf("a running vz base VM with no create counts as running until stopped: running %d, starting %d", running, starting)
	}
	base.Status = vm.StatusStopped
	running, starting, _ = m.vmMemory([]vm.Instance{base})
	if running != 0 || starting != 0 {
		t.Fatalf("stopped base VM must not count: running %d, starting %d", running, starting)
	}
}

// A base built in the background while old VMs serve has no VM create of its
// own. On vz its memory is unknown and must still count as starting.
func TestBackgroundBaseBuildCountsAsStarting(t *testing.T) {
	m, _, _, _ := newManager(t, memYAML)
	m.init()
	base := vm.Instance{Name: vmspec.BaseName("build"), Status: vm.StatusRunning, Memory: int64(4 * config.GiB), VMType: "vz"}
	m.inflight = map[string]string{base.Name: "create"}
	if running, starting, _ := m.vmMemory([]vm.Instance{base}); running != 0 || starting != int64(4*config.GiB) {
		t.Fatalf("running %d, starting %d; want the base's 4 GiB as starting", running, starting)
	}
	// A VM create that waits for the build clones once the base stops.
	m.inflight["packmule-build-1"] = "create"
	if running, starting, _ := m.vmMemory([]vm.Instance{base}); running != 0 || starting != int64(4*config.GiB) {
		t.Fatalf("running %d, starting %d; want 4 GiB starting in all", running, starting)
	}
}

func TestPendingReservationWaitsForItsOwnCreate(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	pool := runnerPool(0, 1, 1)
	pool.Memory = 4 * config.GiB
	cs := &coordPoolState{pool: pool, verdict: allow, baseValid: true}
	m.mu.Lock()
	m.mem = memBudget{limited: true, left: 0, why: "test"}
	m.inflight["packmule-ci-1"] = "create" // the base image builds; Lima lists no packmule-ci-1 yet
	lr := &localReservation{ID: "r1", Pool: "ci", Repo: "acme/app", Labels: pool.Runner.Labels, State: coordinator.StatePending}
	m.reservations["r1"] = lr
	m.mu.Unlock()
	m.validatePendingReservations(cs, allow)
	if lr.State != coordinator.StatePending {
		t.Fatalf("its VM is being made: the reservation waits, got %s %q", lr.State, lr.Error)
	}
}

// Two idle pools both offer the VM that fits: neither starves the other. If
// both get a job, the one that cannot start fails at once.
func TestCoordinatedPoolsOfferWhatFitsOnTheirOwn(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	pool := func(name string) config.Pool {
		p := runnerPool(0, 2, 1)
		p.Name, p.Memory = name, 4*config.GiB
		return p
	}
	m.mu.Lock()
	m.mem = memBudget{limited: true, left: int64(4 * config.GiB)}
	m.mu.Unlock()
	for _, name := range []string{"a", "b"} {
		cs := &coordPoolState{pool: pool(name), verdict: allow, baseValid: true}
		if r, _ := m.buildPoolReport(cs, false); r.UnavailableSlots != 1 {
			t.Fatalf("pool %s: one of its 2 VMs fits, want 1 unavailable slot, got %+v", name, r)
		}
	}
}

func TestBootingVZVMCountsAsStarting(t *testing.T) {
	m, _, _, _ := newManager(t, memYAML)
	m.init()
	m.inflight = map[string]string{"packmule-build-1": "start"}
	inst := vm.Instance{Name: "packmule-build-1", Status: vm.StatusBroken, VMType: "vz", DriverPID: 99, Memory: int64(4 * config.GiB)}
	if _, starting, _ := m.vmMemory([]vm.Instance{inst}); starting != int64(4*config.GiB) {
		t.Fatalf("a vz VM that boots has a process but unknown memory use: want it starting, got %d", starting)
	}
}

func TestPendingReservationFailsWhenTheRunningVMsAreFull(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	pool := runnerPool(0, 2, 1)
	pool.Memory = 4 * config.GiB
	cs := &coordPoolState{pool: pool, views: []VMView{runnerVM(1, "busy")}, verdict: allow, baseValid: true}
	m.mu.Lock()
	m.mem = memBudget{limited: true, left: 0, why: "not enough memory for another VM"}
	lr := &localReservation{ID: "r1", Pool: "ci", Repo: "acme/app", Labels: pool.Runner.Labels, State: coordinator.StatePending}
	m.reservations["r1"] = lr
	m.mu.Unlock()
	m.validatePendingReservations(cs, allow)
	if lr.State != coordinator.StateFailed {
		t.Fatalf("the only VM is busy and no VM fits: want the reservation failed, got %s", lr.State)
	}
	lr.State = coordinator.StatePending
	cs.views = []VMView{runnerVM(1, "empty")}
	m.validatePendingReservations(cs, allow)
	if lr.State != coordinator.StatePending {
		t.Fatalf("a running VM has a free slot: want the reservation pending, got %s", lr.State)
	}
	// While the owner is active, jobs above slots_when_active do not fill
	// the slots that may take work.
	cs.pool.Slots, cs.pool.SlotsWhenActive = 4, 2
	active := poolVerdict(&cs.pool, hostload.Verdict{Reason: "someone used this machine", UserActive: true})
	cs.verdict = active
	cs.views = []VMView{runnerVM(1, "empty", "empty", "busy", "busy")}
	m.validatePendingReservations(cs, active)
	if lr.State != coordinator.StatePending {
		t.Fatalf("slots 1 and 2 are free: want the reservation pending, got %s", lr.State)
	}
	cs.views = []VMView{runnerVM(1, "busy", "busy", "empty", "empty")}
	m.validatePendingReservations(cs, active)
	if lr.State != coordinator.StateFailed {
		t.Fatalf("the active slots are full: want the reservation failed, got %s", lr.State)
	}
}
