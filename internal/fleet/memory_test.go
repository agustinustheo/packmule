package fleet

import (
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/hostload"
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
	if !strings.Contains(logs.String(), "not enough memory for another 4GiB VM: 5GiB is available") {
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
	if !strings.Contains(logs.String(), "packmule VMs have 4GiB of the 6GiB host.max_vm_memory") {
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
