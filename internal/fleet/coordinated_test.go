package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
	"github.com/agustinustheo/packmule/internal/github"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
)

type coordHarness struct {
	srv    *coordinator.Server
	agent  *coordinator.Client
	router *coordinator.Client
	now    time.Time
	mu     sync.Mutex
}

func newCoordHarness(t *testing.T) *coordHarness {
	t.Helper()
	h := &coordHarness{now: time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)}
	srv, err := coordinator.NewServer(coordinator.ServerConfig{
		AgentToken:            "agent-tok-test",
		RouterToken:           "router-tok-test",
		HostTTL:               60 * time.Second,
		DefaultReservationTTL: 5 * time.Minute,
		MinReservationTTL:     10 * time.Second,
		MaxReservationTTL:     15 * time.Minute,
		Now:                   h.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	h.srv = srv
	h.agent = &coordinator.Client{BaseURL: ts.URL, Token: func(context.Context) (string, error) { return "agent-tok-test", nil }}
	h.router = &coordinator.Client{BaseURL: ts.URL, Token: func(context.Context) (string, error) { return "router-tok-test", nil }}
	return h
}

func (h *coordHarness) Now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *coordHarness) Advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = h.now.Add(d)
}

func newCoordinatedManager(t *testing.T, h *coordHarness, yml string) (*Manager, *fakeLima, *fakeGitHub, *bytes.Buffer) {
	t.Helper()
	cfg, err := config.Parse([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fl, gh := newFakeLima(), &fakeGitHub{}
	var logs bytes.Buffer
	m := &Manager{
		Cfg:         cfg,
		VM:          fl,
		GH:          gh,
		Coordinator: h.agent,
		Store:       st,
		Sampler:     fixedLoad{plenty},
		Log:         log.New(&logs, "", 0),
		Wait:        true,
		Now:         h.Now,
		DialPort:    fl.dialPort,
	}
	return m, fl, gh, &logs
}

func coordinatedYAML(coordURL string) string {
	return `
host: {name: host1}
coordinator:
  url: ` + coordURL + `
pools:
  - name: ci
    kind: runner
    vms: {min: 0, max: 2}
    slots: 2
    idle_timeout: 5m
    runner:
      repo: acme/app
      labels: [packmule]
      coordinated: true
`
}

func TestCoordinatedScaleFromZeroOnlineGateAndLifecycle(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	ctx := context.Background()

	// Even if GitHub has queued jobs, coordinated pool MUST NOT poll QueuedJobs or start VMs unrequested.
	gh.queued = []github.Job{{Status: "queued", Labels: []string{"self-hosted", "packmule"}}}
	pass(t, m)
	if gh.queuedCalls != 0 {
		t.Fatalf("coordinated pool must not poll QueuedJobs, got %d calls", gh.queuedCalls)
	}
	if len(fl.calls) != 0 || len(gh.jits) != 0 {
		t.Fatalf("idle scale-from-zero pool must create no VMs or generic runners: lima=%v jits=%v", fl.calls, gh.jits)
	}

	// Coordinator sees 4 cold available slots.
	st, err := h.agent.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Hosts) != 1 || st.Hosts[0].Pools[0].AvailableSlots != 4 || st.Hosts[0].Pools[0].WarmAvailableSlots != 0 {
		t.Fatalf("unexpected status: %+v", st.Hosts)
	}

	// Router reserves 1 slot.
	res, _, err := h.router.Reserve(ctx, coordinator.ReserveRequest{
		IdempotencyKey: "run-1-job-test",
		Repo:           "acme/app",
		Labels:         []string{"self-hosted", "packmule"},
		TTLSeconds:     180,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pass 1: scales VM 1 from zero via existing planner.
	pass(t, m)
	joined := strings.Join(fl.calls, "|")
	if !strings.Contains(joined, "clone packmule-ci-base packmule-ci-1") || !strings.Contains(joined, "start packmule-ci-1") {
		t.Fatalf("expected scale from zero of packmule-ci-1, calls=%v\nlogs:\n%s", fl.calls, logs)
	}

	// Pass 2: VM 1 is ready -> registers ONE JIT runner with the unique reservation label; slot 2 stays empty.
	// GitHub runner is still offline -> must NOT report ready yet!
	gh.runners = []github.Runner{{ID: 1, Name: "host1-ci-1-1-pending", Status: "offline"}}
	pass(t, m)
	if len(gh.jits) != 1 {
		t.Fatalf("must register exactly 1 reserved JIT runner, got %v", gh.jits)
	}
	if !slices.Equal(gh.jitLabels[0], []string{res.Label}) {
		t.Fatalf("JIT labels %v missing unique reservation label %q", gh.jitLabels[0], res.Label)
	}
	got, err := h.router.GetReservation(ctx, res.ID)
	if err != nil || got.State != coordinator.StateProvisioning {
		t.Fatalf("offline runner must stay provisioning, got state=%q err=%v", got.State, err)
	}

	// GitHub marks runner online -> next pass reports ready!
	gh.mu.Lock()
	gh.runners = []github.Runner{{ID: 1, Name: gh.jits[0], Status: "online"}}
	gh.mu.Unlock()
	pass(t, m)
	got, err = h.router.GetReservation(ctx, res.ID)
	if err != nil || got.State != coordinator.StateReady {
		t.Fatalf("online runner must report ready, got state=%q err=%v\nlogs:\n%s", got.State, err, logs)
	}

	// Verify capacity accounting: 1 reserved, 1 warm idle, 3 total available.
	st, _ = h.agent.Status(ctx)
	ps := st.Hosts[0].Pools[0]
	if ps.AvailableSlots != 3 || ps.WarmAvailableSlots != 1 || ps.InFlightReservations != 1 || ps.BusySlots != 0 {
		t.Fatalf("ready accounting wrong: %+v", ps)
	}

	// Job starts on slot 1 -> state becomes running, busy=1, inFlight=0, available still 3.
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1].worker = true
	fl.mu.Unlock()
	pass(t, m)
	got, _ = h.router.GetReservation(ctx, res.ID)
	if got.State != coordinator.StateRunning {
		t.Fatalf("expected running, got %q", got.State)
	}
	st, _ = h.agent.Status(ctx)
	ps = st.Hosts[0].Pools[0]
	if ps.AvailableSlots != 3 || ps.BusySlots != 1 || ps.InFlightReservations != 0 {
		t.Fatalf("running accounting wrong: %+v", ps)
	}

	// Job completes -> state becomes completed, available=4, warm=2.
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1].worker = false
	fl.vms["packmule-ci-1"].slots[1].listener = false
	fl.vms["packmule-ci-1"].slots[1].ran = true
	fl.mu.Unlock()
	pass(t, m)
	got, _ = h.router.GetReservation(ctx, res.ID)
	if got.State != coordinator.StateCompleted {
		t.Fatalf("expected completed, got %q", got.State)
	}
	st, _ = h.agent.Status(ctx)
	ps = st.Hosts[0].Pools[0]
	if ps.AvailableSlots != 4 || ps.WarmAvailableSlots != 2 || ps.BusySlots != 0 {
		t.Fatalf("completed accounting wrong: %+v", ps)
	}

	// Advance past idle_timeout (5m) -> scales back down to 0!
	h.Advance(6 * time.Minute)
	fl.calls = nil
	pass(t, m)
	if !slices.Contains(fl.calls, "stop packmule-ci-1") {
		t.Fatalf("expected idle VM to stop, calls=%v", fl.calls)
	}
}

func TestCoordinatedCancelCleanupAndProtectRunningJob(t *testing.T) {
	h := newCoordHarness(t)
	yml := `
host: {name: host1}
coordinator:
  url: ` + h.agent.BaseURL + `
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    slots: 1
    runner:
      repo: acme/app
      labels: [packmule]
      coordinated: true
`
	m, fl, gh, _ := newCoordinatedManager(t, h, yml)
	ctx := context.Background()

	// Boot warm min=1 VM.
	pass(t, m)
	pass(t, m)

	// 1) Reserve, bring online, then cancel before job starts -> must delete runner and slot-stop.
	res1, _, err := h.router.Reserve(ctx, coordinator.ReserveRequest{
		IdempotencyKey: "cancel-idle", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gh.runners = []github.Runner{{ID: 1, Status: "online"}}
	pass(t, m)
	if got, _ := h.router.GetReservation(ctx, res1.ID); got.State != coordinator.StateReady {
		t.Fatalf("want ready, got %q", got.State)
	}
	if _, _, err := h.router.CancelReservation(ctx, res1.ID); err != nil {
		t.Fatal(err)
	}
	fl.calls = nil
	pass(t, m)
	if !slices.Contains(gh.deleted, int64(1)) || !slices.Contains(fl.calls, "slot-stop packmule-ci-1 1") {
		t.Fatalf("cancelled idle runner must be deleted and stopped: deleted=%v calls=%v", gh.deleted, fl.calls)
	}

	// Slot is now free again!
	// 2) Reserve again, bring online, cancel RIGHT as GitHub rejects delete with 422 (job landed!).
	res2, _, err := h.router.Reserve(ctx, coordinator.ReserveRequest{
		IdempotencyKey: "cancel-race-busy", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gh.mu.Lock()
	gh.runners = []github.Runner{{ID: 2, Status: "online"}}
	gh.mu.Unlock()
	pass(t, m)
	if got, _ := h.router.GetReservation(ctx, res2.ID); got.State != coordinator.StateReady {
		t.Fatalf("want ready for res2, got %q", got.State)
	}
	if _, _, err := h.router.CancelReservation(ctx, res2.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate GitHub returning 422 Runner is busy on DeleteRunner!
	gh.mu.Lock()
	gh.deleteErr = map[int64]error{2: &github.APIError{Method: "DELETE", Status: 422, Message: "Runner is busy"}}
	gh.mu.Unlock()
	fl.calls = nil
	pass(t, m)
	if slices.Contains(fl.calls, "slot-stop packmule-ci-1 1") {
		t.Fatalf("MUST NOT stop slot when GitHub reports runner busy! calls=%v", fl.calls)
	}
	// Now Worker appears locally -> must protect job and clear cleanupPending while BusySlots holds the slot.
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1].worker = true
	fl.mu.Unlock()
	pass(t, m)
	if slices.Contains(fl.calls, "slot-stop packmule-ci-1 1") {
		t.Fatalf("MUST NOT stop slot with running worker! calls=%v", fl.calls)
	}
	st, _ := h.agent.Status(ctx)
	if st.Hosts[0].Pools[0].BusySlots != 1 || st.Hosts[0].Pools[0].AvailableSlots != 0 {
		t.Fatalf("running job must occupy slot: %+v", st.Hosts[0].Pools[0])
	}
}

func TestCoordinatedSlotStartFailureFailsReservationImmediately(t *testing.T) {
	h := newCoordHarness(t)
	yml := `
host: {name: host1}
coordinator:
  url: ` + h.agent.BaseURL + `
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    slots: 1
    runner:
      repo: acme/app
      labels: [packmule]
      coordinated: true
`
	m, fl, _, _ := newCoordinatedManager(t, h, yml)
	ctx := context.Background()
	pass(t, m)
	pass(t, m)

	fl.failSlot = true
	res, _, err := h.router.Reserve(ctx, coordinator.ReserveRequest{
		IdempotencyKey: "fail-slot", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pass(t, m)
	got, err := h.router.GetReservation(ctx, res.ID)
	if err != nil || got.State != coordinator.StateFailed {
		t.Fatalf("failed slot-start must mark reservation failed immediately, got %q %v", got.State, err)
	}
	// Backoff slot must report unavailable=1 so available=0.
	st, _ := h.agent.Status(ctx)
	if st.Hosts[0].Pools[0].AvailableSlots != 0 || st.Hosts[0].Pools[0].UnavailableSlots != 1 {
		t.Fatalf("backoff slot must be unavailable: %+v", st.Hosts[0].Pools[0])
	}
}

func TestPlanProtectsReservedVMsAndSkipsGenericFill(t *testing.T) {
	pool := runnerPool(0, 2, 2)
	pool.Runner.Coordinated = true

	// Reserved VM must not be stopped even when idle past IdleTimeout or StopWhenBusy or Outdated.
	vm := runnerVM(1, "idle", "empty")
	vm.IdleFor = time.Hour
	vm.Outdated = true
	vm.Reserved = 1

	plan := Decide(Input{
		Pool:         pool,
		Pinned:       true,
		VMs:          []VMView{vm},
		Queued:       1,
		Verdict:      hostload.Verdict{Reason: "busy"},
		StopWhenBusy: true,
	})
	if len(plan.Stop)+len(plan.Delete)+len(plan.Fill) != 0 {
		t.Fatalf("reserved VM must not be stopped/deleted/filled: %+v", plan)
	}

	// Coordinated pool with empty warm VM must not produce generic Fill actions.
	vm2 := runnerVM(1, "empty", "empty")
	plan2 := Decide(Input{Pool: pool, VMs: []VMView{vm2}, Verdict: allow})
	if len(plan2.Fill) != 0 {
		t.Fatalf("coordinated pool must not fill generic runners: %+v", plan2.Fill)
	}
}

func TestStandaloneAndCoordinatedPoolsCoexist(t *testing.T) {
	h := newCoordHarness(t)
	yml := `
host: {name: host1}
coordinator:
  url: ` + h.agent.BaseURL + `
pools:
  - name: solo
    kind: runner
    vms: {min: 1, max: 1}
    slots: 1
    runner:
      repo: acme/solo
      labels: [solo]
  - name: routed
    kind: runner
    vms: {min: 1, max: 1}
    slots: 1
    runner:
      repo: acme/routed
      labels: [routed]
      coordinated: true
`
	m, _, gh, _ := newCoordinatedManager(t, h, yml)
	pass(t, m)
	pass(t, m)
	// Only solo pool polls QueuedJobs (2 passes -> 2 calls, never 4).
	if gh.queuedCalls != 2 {
		t.Fatalf("expected 2 QueuedJobs calls (solo only), got %d", gh.queuedCalls)
	}
	// Only solo pool registers a generic runner.
	if len(gh.jits) != 1 || !strings.HasPrefix(gh.jits[0], "host1-solo-") {
		t.Fatalf("expected only solo generic runner, got %v", gh.jits)
	}
}

func TestCoordinatedAgentRestartRecovery(t *testing.T) {
	h := newCoordHarness(t)
	yml := `
host: {name: host1}
coordinator:
  url: ` + h.agent.BaseURL + `
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    slots: 1
    runner:
      repo: acme/app
      labels: [packmule]
      coordinated: true
`
	m1, fl, gh, _ := newCoordinatedManager(t, h, yml)
	ctx := context.Background()
	pass(t, m1)
	pass(t, m1)

	res, _, err := h.router.Reserve(ctx, coordinator.ReserveRequest{
		IdempotencyKey: "restart-rec", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gh.runners = []github.Runner{{ID: 1, Status: "online"}}
	pass(t, m1)
	if got, _ := h.router.GetReservation(ctx, res.ID); got.State != coordinator.StateReady {
		t.Fatalf("want ready before restart, got %q", got.State)
	}

	// Simulate agent restart: fresh Manager with empty in-memory reservation map, same Lima + GitHub + Coordinator.
	m2 := &Manager{
		Cfg:         m1.Cfg,
		VM:          fl,
		GH:          gh,
		Coordinator: h.agent,
		Store:       m1.Store,
		Sampler:     fixedLoad{plenty},
		Log:         log.New(&bytes.Buffer{}, "", 0),
		Wait:        true,
		Now:         h.Now,
		DialPort:    fl.dialPort,
	}
	// Job starts right after restart.
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1].worker = true
	fl.mu.Unlock()
	pass(t, m2)
	// Wait another pass so reconciled state updates coordinator.
	pass(t, m2)
	if got, _ := h.router.GetReservation(ctx, res.ID); got.State != coordinator.StateRunning {
		t.Fatalf("restarted agent must re-attach and report running, got %q", got.State)
	}
	if len(gh.deleted) != 0 {
		t.Fatalf("restarted agent must not delete active runner, deleted=%v", gh.deleted)
	}
}

func TestCoordinatorRestartDropsUndispatchedWork(t *testing.T) {
	h := newCoordHarness(t)
	m, _, gh, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	_, _, err := h.router.Reserve(t.Context(), coordinator.ReserveRequest{Repo: "acme/app", Labels: []string{"packmule"}, IdempotencyKey: "restart"})
	if err != nil {
		t.Fatal(err)
	}
	pass(t, m) // VM is booted, but JIT registration has not started yet.
	m.Coordinator = newCoordHarness(t).agent
	pass(t, m)
	if len(gh.jits) != 0 || len(m.reservations) != 0 {
		t.Fatalf("lost lease retained: registrations=%v reservations=%v", gh.jits, m.reservations)
	}
}

func TestCoordinatedScalePastUnavailableSlot(t *testing.T) {
	pool := runnerPool(0, 2, 1)
	pool.Runner.Coordinated = true
	for _, reason := range []string{"backoff", "unresponsive", "listener", "cleanup"} {
		t.Run(reason, func(t *testing.T) {
			vm := runnerVM(1, "empty")
			switch reason {
			case "unresponsive":
				vm.Guest = nil
			case "listener":
				vm = runnerVM(1, "idle")
			case "cleanup":
				vm.Reserved = 1
			}
			p := Decide(Input{Pool: pool, VMs: []VMView{vm}, Queued: 1, Verdict: allow, InBackoff: func(string, int) bool { return reason == "backoff" }})
			if !slices.Equal(p.Create, []int{2}) {
				t.Fatalf("expected second VM: %+v", p)
			}
		})
	}
}

func TestCoordinatedBusyBeforeGuestRefreshAndDrain(t *testing.T) {
	h := newCoordHarness(t)
	m, _, gh, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	cs := &coordPoolState{pool: runnerPool(0, 1, 1), views: []VMView{runnerVM(1, "empty")}, verdict: allow}
	lr := &localReservation{ID: "r", Pool: "ci", VM: cs.views[0].Name, Slot: 1, RunnerID: 1, State: coordinator.StateRunning, NeedsReport: true}
	m.reservations[lr.ID] = lr
	if !m.HasActiveCoordination() {
		t.Fatal("unsent update must trigger fast retry")
	}
	r, _ := m.buildPoolReport(cs, true)
	if r.BusySlots != 1 || r.WarmIdleSlots != 0 {
		t.Fatalf("stale guest snapshot advertised busy slot: %+v", r)
	}
	lr.State = coordinator.StateReady
	lr.Cancel = true
	cs.views[0].Guest = nil
	m.processPoolCancellations(t.Context(), cs)
	if lr.State != coordinator.StateReady || len(gh.deleted) != 0 {
		t.Fatal("missing guest observation caused premature cleanup")
	}
	m.DrainCoordinator()
	if _, code, _ := h.router.Reserve(t.Context(), coordinator.ReserveRequest{IdempotencyKey: "drained", Repo: "acme/app", Labels: []string{"packmule"}}); code != 409 {
		t.Fatalf("drained host still accepts reservations: %d", code)
	}
}

// While the owner uses the host, a coordinated pool with slots_when_active
// reports only those slots per VM, leaves jobs above them out of the report,
// and gives reservations only slots within them.
func TestCoordinatedSlotsWhenActive(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	pool := runnerPool(1, 2, 4)
	pool.SlotsWhenActive = 2
	active := poolVerdict(&pool, hostload.Verdict{Reason: "someone used this machine", UserActive: true})
	cs := &coordPoolState{pool: pool, views: []VMView{runnerVM(1, "empty", "empty", "empty", "busy")}, verdict: active}
	r, _ := m.buildPoolReport(cs, false)
	if !r.AcceptingWork || r.SlotsPerVM != 2 || r.BusySlots != 0 || r.WarmIdleSlots != 2 || r.UnavailableSlots != 0 {
		t.Fatalf("owner active: want 2 slots per VM, 0 busy (slot 4 is above the limit), 2 warm; got %+v", r)
	}
	cs.verdict = allow
	if r, _ = m.buildPoolReport(cs, false); r.SlotsPerVM != 4 || r.WarmIdleSlots != 3 {
		t.Fatalf("owner away: want 4 slots per VM, 3 warm; got %+v", r)
	}
	// Jobs from before the owner came back run in slots 3 and 4 of the only
	// VM. Slots 1 and 2 are free: the coordinator must see 2 available slots.
	pool.VMs.Max = 1
	cs = &coordPoolState{pool: pool, views: []VMView{runnerVM(1, "empty", "empty", "busy", "busy")}, verdict: active}
	r, _ = m.buildPoolReport(cs, false)
	if available := r.MaxVMs*r.SlotsPerVM - r.BusySlots - r.UnavailableSlots; available != 2 || r.WarmIdleSlots != 2 {
		t.Fatalf("owner active, jobs above the limit: want 2 available and warm slots, got %d in %+v", available, r)
	}
	// The agent tells the planner which reservations run above the limit.
	m.mu.Lock()
	m.reservations["above"] = &localReservation{ID: "above", Pool: "ci", VM: "packmule-ci-1", Slot: 3, State: coordinator.StateRunning}
	m.reservations["within"] = &localReservation{ID: "within", Pool: "ci", VM: "packmule-ci-1", Slot: 1, State: coordinator.StateReady}
	m.mu.Unlock()
	m.applyReservedViews(cs)
	if v := cs.views[0]; v.Reserved != 2 || v.ReservedAbove != 1 {
		t.Fatalf("want 2 reserved, 1 above the limit; got %d and %d", v.Reserved, v.ReservedAbove)
	}
}

// While the base image is in backoff, a Broken VM's slots count as
// unavailable once, not again as a VM that cannot be created.
func TestCoordinatedBrokenVMDuringBaseBackoff(t *testing.T) {
	h := newCoordHarness(t)
	m, _, _, _ := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	pass(t, m)
	m.mu.Lock()
	m.baseFail["ci"] = m.Now()
	m.mu.Unlock()
	broken := VMView{Name: "packmule-ci-1", N: 1, Status: vm.StatusBroken}
	cs := &coordPoolState{pool: runnerPool(1, 2, 1), views: []VMView{broken, runnerVM(2, "empty")}, verdict: allow}
	r, _ := m.buildPoolReport(cs, false)
	if r.UnavailableSlots != 1 || r.WarmIdleSlots != 1 {
		t.Fatalf("want 1 unavailable (the Broken VM) and 1 warm slot, got %+v", r)
	}
	// A VM that still boots shows as Broken too: its slots will take jobs.
	cs.views[0].InFlight = true
	if r, _ = m.buildPoolReport(cs, false); r.UnavailableSlots != 0 || r.InFlightVMs != 1 {
		t.Fatalf("a booting VM: want no unavailable slots and 1 VM in flight, got %+v", r)
	}
	// While its stop runs, the Broken VM still takes no jobs.
	cs.views[0].Leaving = true
	if r, _ = m.buildPoolReport(cs, false); r.UnavailableSlots != 1 || r.WarmIdleSlots != 1 || r.InFlightVMs != 0 {
		t.Fatalf("a Broken VM being stopped: want 1 unavailable and 1 warm slot, got %+v", r)
	}
	// An unreachable VM whose slot is bound to a reservation: the
	// coordinator already holds that slot, so it is not unavailable too.
	m.mu.Lock()
	delete(m.baseFail, "ci")
	m.reservations["bound"] = &localReservation{ID: "bound", Pool: "ci", VM: "packmule-ci-2", Slot: 1, State: coordinator.StateReady}
	m.mu.Unlock()
	mute := runnerVM(2, "empty")
	mute.Guest = nil
	cs.views = []VMView{mute}
	if r, _ = m.buildPoolReport(cs, false); r.UnavailableSlots != 0 {
		t.Fatalf("a bound slot of an unreachable VM: want 0 unavailable, got %+v", r)
	}
}

func TestCoordinatedSlotCleanAfterJob(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, coordinatedYAML(h.agent.BaseURL))
	ctx := context.Background()
	reserve := func(key string) {
		t.Helper()
		if _, _, err := h.router.Reserve(ctx, coordinator.ReserveRequest{IdempotencyKey: key, Repo: "acme/app", Labels: []string{"self-hosted", "packmule"}, TTLSeconds: 180}); err != nil {
			t.Fatal(err)
		}
	}
	pass(t, m) // reports the pool to the coordinator
	reserve("run-1-job-a")
	pass(t, m) // creates and starts VM 1
	fl.calls = nil
	pass(t, m)
	// Slot 1 takes the reservation; the unused slot 2 is prepared for the next one.
	if !slices.Contains(fl.calls, "slot-start packmule-ci-1 1") || !slices.Contains(fl.calls, "slot-clean packmule-ci-1 2") || slices.Contains(fl.calls, "slot-clean packmule-ci-1 1") {
		t.Fatalf("want slot 1 started and only slot 2 cleaned, calls=%v\nlogs:\n%s", fl.calls, logs)
	}

	// The runner exits before the reservation is settled: no clean, so the
	// agent can still read whether it ran a job.
	gh.mu.Lock()
	gh.runners = []github.Runner{{ID: 1, Name: gh.jits[0], Status: "online"}}
	gh.mu.Unlock()
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1].worker = true
	fl.mu.Unlock()
	fl.calls = nil
	pass(t, m)
	if slices.Contains(fl.calls, "slot-clean packmule-ci-1 1") {
		t.Fatalf("a slot that runs a job must not be cleaned, calls=%v", fl.calls)
	}

	// The job ends: the agent cleans the slot in the same pass.
	fl.mu.Lock()
	*fl.vms["packmule-ci-1"].slots[1] = fakeSlot{used: true, ran: true, runnerID: 1}
	fl.mu.Unlock()
	fl.calls = nil
	pass(t, m)
	if !slices.Contains(fl.calls, "slot-clean packmule-ci-1 1") {
		t.Fatalf("want slot 1 cleaned after its job, calls=%v\nlogs:\n%s", fl.calls, logs)
	}

	// A reservation does not take a slot that slot-clean wipes now: its
	// slot-start would block the pass, and with it the heartbeat.
	m.mu.Lock()
	m.cleaning["packmule-ci-1"] = 1
	m.mu.Unlock()
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[2] = &fakeSlot{listener: true, worker: true, runnerID: 99}
	fl.mu.Unlock()
	// Even while the base image is in backoff, the reservation waits for
	// the slot instead of failing.
	m.mu.Lock()
	m.baseFail["ci"] = m.Now()
	m.mu.Unlock()
	bases := filepath.Join(m.Store.Dir, "bases")
	if err := os.Rename(bases, bases+".off"); err != nil { // the base is not ready
		t.Fatal(err)
	}
	m.Cfg.Pools[0].VMs.Max = 1 // and no other VM can take the job
	reserve("run-3-job-c")
	fl.calls = nil
	pass(t, m)
	if slices.ContainsFunc(fl.calls, func(c string) bool { return strings.HasPrefix(c, "slot-start") }) {
		t.Fatalf("no slot is free but the one being cleaned: want no slot-start, calls=%v", fl.calls)
	}
	m.mu.Lock()
	delete(m.baseFail, "ci")
	m.mu.Unlock()
	if err := os.Rename(bases+".off", bases); err != nil {
		t.Fatal(err)
	}
	m.Cfg.Pools[0].VMs.Max = 2
	m.mu.Lock()
	delete(m.cleaning, "packmule-ci-1")
	m.mu.Unlock()
	// A clean that this agent did not start, as after a restart, shows in
	// the guest status: the slot is neither started nor cleaned again.
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1].locked = true
	fl.mu.Unlock()
	fl.calls = nil
	pass(t, m)
	if len(fl.calls) != 0 {
		t.Fatalf("a locked slot: want no slot-start or slot-clean, calls=%v", fl.calls)
	}
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1].locked = false
	fl.mu.Unlock()
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[2] = &fakeSlot{clean: true}
	fl.mu.Unlock()

	// A cleaned slot takes the next reservation before one that still needs
	// a wipe.
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1] = &fakeSlot{used: true}
	fl.mu.Unlock()
	// The reservation that waited takes it: it did not fail.
	fl.calls = nil
	pass(t, m)
	if !slices.Contains(fl.calls, "slot-start packmule-ci-1 2") {
		t.Fatalf("want the clean slot 2 started, calls=%v\nlogs:\n%s", fl.calls, logs)
	}
}

// Per-job admission gate: when available memory falls below min_available_memory
// or PSI exceeds max_memory_psi, HeartbeatOnly wakes immediately, the
// coordinator sees AcceptingWork=false with 0 warm slots, and build boxes pause
// immediately even between standalone intervals.
func TestAdmissionGateCoordinatedAndBuildbox(t *testing.T) {
	h := newCoordHarness(t)
	yml := fmt.Sprintf(`
host:
  name: t480
  reserve_memory: 2GiB
  min_available_memory: 3GiB
  max_memory_psi: 5
  interval: 15s
coordinator:
  url: %s
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    slots: 2
    memory: 4GiB
    runner: {repo: acme/app, labels: [packmule], coordinated: true}
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 1
    memory: 3GiB
`, h.agent.BaseURL)
	m, fl, _, logs := newCoordinatedManager(t, h, yml)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(12 * config.GiB), MemPSI: 1}}

	pass(t, m)
	if fl.vms["packmule-build-1"].paused {
		t.Fatalf("build box should accept jobs with 12GiB free\n%s", logs)
	}
	// While memory stays above min_available_memory and PSI below max_memory_psi,
	// HeartbeatOnly keeps the cached report without waking a full Pass.
	if m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must not wake while admission gate is unchanged")
	}

	// Host memory dips below min_available_memory (2.5GiB < 3GiB, still above 2GiB reserve).
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(2500 * config.MiB), MemPSI: 1}}
	if !m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must wake immediately when live memory drops below min_available_memory")
	}

	// Simulate a fast coordinated pass (m.Wait=false, before nextStandalone):
	// both coordinator capacity AND buildbox pause must react immediately.
	m.Wait = false
	now = now.Add(2 * time.Second)
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if !fl.vms["packmule-build-1"].paused || fl.vms["packmule-build-1"].pauseReason != "low memory" {
		t.Fatalf("build box must pause immediately on admission gate drop: paused=%v reason=%q", fl.vms["packmule-build-1"].paused, fl.vms["packmule-build-1"].pauseReason)
	}
	if _, code, _ := h.router.Reserve(context.Background(), coordinator.ReserveRequest{IdempotencyKey: "low-mem", Repo: "acme/app", Labels: []string{"packmule"}}); code != 409 {
		t.Fatalf("coordinator must report no capacity below min_available_memory, got HTTP %d", code)
	}
	m.mu.Lock()
	rep := m.lastReports["ci"]
	m.mu.Unlock()
	if rep.AcceptingWork || rep.WarmIdleSlots != 0 {
		t.Fatalf("closed gate report must have AcceptingWork=false and WarmIdleSlots=0, got %+v", rep)
	}

	// Hysteresis: rising to 3.2GiB (< 3GiB + 512MiB = 3.5GiB) keeps the gate closed.
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(3200 * config.MiB), MemPSI: 1.0}}
	now = now.Add(2 * time.Second)
	if m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must not reopen below hysteresis margin (3.5GiB)")
	}

	// Rising to 6GiB still waits for the 15s steady dwell before reopening.
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(6 * config.GiB), MemPSI: 1.0}}
	now = now.Add(5 * time.Second)
	if m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must not reopen before dwell time elapses")
	}

	// Once past dwell (15s steady above 3.5GiB), HeartbeatOnly wakes and buildbox unpauses.
	now = now.Add(12 * time.Second)
	if !m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must wake after dwell once memory stays above hysteresis margin")
	}
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if fl.vms["packmule-build-1"].paused {
		t.Fatal("build box must unpause immediately when memory recovers past dwell")
	}

	// PSI spikes above 5% while memory is plentiful: gate closes immediately.
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(6 * config.GiB), MemPSI: 7.5}}
	now = now.Add(2 * time.Second)
	if !m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must wake immediately when PSI exceeds max_memory_psi")
	}
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if !fl.vms["packmule-build-1"].paused || fl.vms["packmule-build-1"].pauseReason != "memory pressure" {
		t.Fatalf("build box must pause for PSI > 5%%: paused=%v reason=%q", fl.vms["packmule-build-1"].paused, fl.vms["packmule-build-1"].pauseReason)
	}
	if _, code, _ := h.router.Reserve(context.Background(), coordinator.ReserveRequest{IdempotencyKey: "high-psi", Repo: "acme/app", Labels: []string{"packmule"}}); code != 409 {
		t.Fatalf("coordinator must report no capacity above max_memory_psi, got HTTP %d", code)
	}

	// PSI dropping only to 3.5% (> 5% * 0.5 = 2.5%) stays closed under hysteresis.
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(6 * config.GiB), MemPSI: 3.5}}
	now = now.Add(20 * time.Second)
	if m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must not reopen while PSI > half max_memory_psi")
	}

	// PSI drops to 1% and stays steady for 15s: HeartbeatOnly wakes and buildbox unpauses.
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(6 * config.GiB), MemPSI: 1.0}}
	now = now.Add(16 * time.Second)
	if !m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must wake after dwell once PSI stays <= half limit")
	}
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if fl.vms["packmule-build-1"].paused {
		t.Fatal("build box must unpause immediately when admission gate reopens")
	}

	// slots_when_active interaction: when owner is active (UserActive=true),
	// pools with slots_when_active still take work. A memory dip must STILL
	// wake HeartbeatOnly and pause build boxes immediately.
	m.Cfg.Host.IdleSeconds = 600
	m.Cfg.Pools[0].SlotsWhenActive = 1
	m.Cfg.Pools[1].SlotsWhenActive = 1
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(6 * config.GiB), MemPSI: 1.0, UserIdle: time.Second, IdleKnown: true}}
	now = now.Add(2 * time.Second)
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if fl.vms["packmule-build-1"].paused {
		t.Fatal("build box with slots_when_active should stay unpaused on user activity alone")
	}
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(2500 * config.MiB), MemPSI: 1.0, UserIdle: time.Second, IdleKnown: true}}
	now = now.Add(2 * time.Second)
	if !m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must wake on low memory even while owner is active (slots_when_active)")
	}
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if !fl.vms["packmule-build-1"].paused || fl.vms["packmule-build-1"].pauseReason != "low memory" {
		t.Fatalf("build box with slots_when_active must pause on low memory: paused=%v reason=%q", fl.vms["packmule-build-1"].paused, fl.vms["packmule-build-1"].pauseReason)
	}
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(6 * config.GiB), MemPSI: 1.0, UserIdle: time.Second, IdleKnown: true}}
	now = now.Add(16 * time.Second)
	if !m.HeartbeatOnly(context.Background()) {
		t.Fatal("HeartbeatOnly must wake after dwell to restore slots_when_active")
	}
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if fl.vms["packmule-build-1"].paused {
		t.Fatal("build box with slots_when_active must unpause when memory recovers")
	}
}

func TestHostPreferenceFeatureGating(t *testing.T) {
	var (
		mu       sync.Mutex
		sawPref  []*int
		features = []string{coordinator.FeatureHostPreference}
		reject   bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		if reject {
			if _, has := raw["preference"]; has {
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"unknown field preference"}`))
				return
			}
		}
		var pv *int
		if v, ok := raw["preference"].(float64); ok {
			i := int(v)
			pv = &i
		}
		sawPref = append(sawPref, pv)
		feats := append([]string(nil), features...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(coordinator.HeartbeatResponse{Features: feats})
	}))
	defer srv.Close()

	cfg, err := config.Parse([]byte(`
host:
  name: mini
  preference: -10
coordinator:
  url: ` + srv.URL + `
pools:
  - name: ci
    kind: runner
    vms: {min: 0, max: 1}
    runner:
      repo: acme/app
      labels: [packmule]
      coordinated: true
`))
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{
		Cfg:         cfg,
		VM:          newFakeLima(),
		GH:          &fakeGitHub{},
		Coordinator: &coordinator.Client{BaseURL: srv.URL, Token: func(context.Context) (string, error) { return "tok", nil }},
		Store:       st,
		Sampler:     fixedLoad{hostload.Load{MemAvailable: int64(8 * config.GiB)}},
		Log:         log.New(io.Discard, "", 0),
		Wait:        true,
	}
	// First pass: preference omitted before feature discovery.
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Second pass: coordinator advertised host_preference, so -10 is sent.
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Coordinator downgrades and rejects unknown field -> agent retries without preference.
	mu.Lock()
	reject, features = true, nil
	mu.Unlock()
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sawPref) != 3 || sawPref[0] != nil || sawPref[1] == nil || *sawPref[1] != -10 || sawPref[2] != nil {
		t.Fatalf("sawPref = %+v; want [nil, -10, nil]", sawPref)
	}
}
