package fleet

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
	"github.com/agustinustheo/packmule/internal/github"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

type coordPoolInput struct {
	pool   config.Pool
	pinned bool
}

type coordPoolState struct {
	pool        config.Pool
	pinned      bool
	spec        string
	views       []VMView
	runnerBlock string
	baseValid   bool
	// verdict is the host verdict for this pool (see poolVerdict).
	verdict hostload.Verdict
}

type localReservation struct {
	ID          string
	Pool        string
	Repo        string
	Labels      []string
	Label       string
	State       string
	VM          string
	Slot        int
	RunnerID    int64
	RunnerName  string
	Error       string
	ExpiresAt   time.Time
	Cancel      bool
	NeedsReport bool
}

// WakeCh returns a channel signaled when a background VM operation finishes
// so the agent can run the next pass immediately without waiting for host.interval.
func (m *Manager) WakeCh() <-chan struct{} {
	m.init()
	return m.wakeCh
}

func (m *Manager) signalWake() {
	m.mu.Lock()
	ch := m.wakeCh
	m.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// HasCoordinatedPools reports whether this manager has at least one coordinated
// runner pool and a coordinator client configured.
func (m *Manager) HasCoordinatedPools() bool {
	return m.Coordinator != nil && m.Cfg != nil && m.Cfg.HasCoordinatedPools()
}

// HasActiveCoordination reports whether any coordinated reservation is in-flight
// (pending, provisioning, or awaiting cancellation cleanup) and benefits from
// fast polling.
func (m *Manager) HasActiveCoordination() bool {
	m.init()
	return m.anyReservation(func(lr *localReservation) bool {
		return lr.NeedsReport || lr.Cancel || lr.State == coordinator.StatePending || lr.State == coordinator.StateProvisioning
	})
}

// HeartbeatOnly posts the last observed coordinated pool snapshot to keep the
// host heartbeat fresh and detect newly arrived or cancelled reservations
// without invoking Lima or GitHub. It returns true when the agent should run a
// full Pass immediately.
func (m *Manager) HeartbeatOnly(ctx context.Context) bool {
	m.init()
	if !m.HasCoordinatedPools() {
		return false
	}
	// Check live host memory and pressure before posting cached capacity: if
	// the admission gate just closed or stayed past its reopen hysteresis
	// margin for memReopenDwell, run a full Pass immediately so the coordinator
	// and build boxes react within one heartbeat tick.
	if ms, ok := m.Sampler.(hostload.MemorySampler); ok {
		if load, err := ms.SampleMemory(ctx); err == nil {
			now := m.Now()
			m.mu.Lock()
			last := m.lastVerdict
			memBlocked := m.memBlocked
			memLastBadAt := m.memLastBadAt
			m.mu.Unlock()
			if last != nil {
				if memBlocked {
					mv := hostload.DecideMemoryWithHysteresis(load, m.Cfg.Host, true)
					if !mv.Allow {
						m.mu.Lock()
						m.memLastBadAt = now
						m.memLastCause = mv.Cause
						m.mu.Unlock()
					} else if now.Sub(memLastBadAt) >= memReopenDwell {
						return true
					}
				} else if last.Allow || last.UserActive {
					if mv := hostload.DecideMemory(load, m.Cfg.Host); !mv.Allow {
						return true
					}
				}
			}
		}
	}
	m.mu.Lock()
	if len(m.lastReports) == 0 {
		m.mu.Unlock()
		return true
	}
	pools := make([]coordinator.PoolReport, 0, len(m.lastReports))
	for _, rep := range m.lastReports {
		cp := rep
		cp.Reservations = nil
		pools = append(pools, cp)
	}
	sort.Slice(pools, func(i, j int) bool { return pools[i].Pool < pools[j].Pool })
	m.mu.Unlock()

	c := m.Coordinator
	resp, err := c.Heartbeat(ctx, coordinator.HeartbeatRequest{
		Host:  m.Cfg.Host.Name,
		Pools: m.heartbeatPools(pools),
	})
	if m.noteHeartbeat(c, resp, err) {
		resp, err = c.Heartbeat(ctx, coordinator.HeartbeatRequest{Host: m.Cfg.Host.Name, Pools: m.heartbeatPools(pools)})
		m.noteHeartbeat(c, resp, err)
	}
	if err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ar := range resp.Reservations {
		if ar.Cancel {
			return true
		}
		if ar.State == coordinator.StatePending {
			lr, ok := m.reservations[ar.ID]
			if !ok || lr.State == coordinator.StatePending {
				return true
			}
		}
	}
	return false
}

func (m *Manager) passCoordinatedPools(ctx context.Context, inputs []coordPoolInput, insts []vm.Instance, verdict hostload.Verdict, res *PassResult) {
	states := make([]*coordPoolState, 0, len(inputs))
	byPool := map[string]*coordPoolState{}

	// Phase A: observe VMs, run maintenance, and reconcile existing local reservations.
	for _, in := range inputs {
		pool := in.pool
		pv := poolVerdict(&pool, verdict)
		spec, views, block, err := m.observeAndMaintain(ctx, &pool, insts, pv)
		if err != nil {
			m.Log.Printf("pool %s: %v", pool.Name, err)
			continue
		}
		_, base := poolInstances(pool.Name, insts)
		cs := &coordPoolState{
			pool:        pool,
			pinned:      in.pinned,
			spec:        spec,
			views:       views,
			runnerBlock: block,
			baseValid:   m.baseValid(pool.Name, spec, base),
			verdict:     pv,
		}
		states = append(states, cs)
		byPool[pool.Name] = cs
		m.reconcileLocalReservations(ctx, cs)
	}
	if len(states) == 0 {
		return
	}

	// Phase B: heartbeat with coordinator to deliver status updates and pull new/cancelled work.
	if m.Coordinator != nil {
		if resp, err := m.sendHeartbeat(ctx, states); err != nil {
			m.Log.Printf("coordinator heartbeat failed: %v", err)
			// Never provision a cached request without reconfirming its lease.
			for _, cs := range states {
				m.processPoolCancellations(ctx, cs)
			}
			return
		} else {
			m.mergeCoordinatorReservations(resp.Reservations, byPool)
			m.cleanupOrphanedCoordinatedListeners(ctx, states, resp.Reservations)
		}
	}

	// Phase C: execute cancellations, scale via Decide, and start JIT runners for pending reservations.
	for _, cs := range states {
		m.processPoolCancellations(ctx, cs)
		m.validatePendingReservations(cs, cs.verdict)
		m.applyReservedViews(cs)

		plan := m.planAndApply(ctx, &cs.pool, cs.pinned, cs.views, m.pendingCount(cs.pool.Name), cs.verdict, cs.runnerBlock)
		res.Plans[cs.pool.Name] = plan

		acted := map[string]bool{}
		leaving := map[string]bool{}
		for _, n := range slices.Concat(plan.Delete, plan.Stop) {
			acted[n], leaving[n] = true, true
		}
		for _, n := range plan.Recycle {
			acted[n] = true
		}
		for i := range cs.views {
			if acted[cs.views[i].Name] {
				cs.views[i].InFlight = true
				cs.views[i].Leaving = leaving[cs.views[i].Name]
			}
		}
		startedAny := m.provisionPendingReservations(ctx, cs, acted, plan, cs.verdict)
		m.cleanSlots(ctx, cs, acted)
		m.warmSlots(ctx, &cs.pool, cs.views, cs.verdict, m.boundSlots(cs.pool.Name), acted)
		m.reclaimPoolMemory(ctx, cs.views, insts, planActed(plan))
		// The planner charged the memory of the VMs it starts: the next
		// reports must count them as starting, not as cold VMs again.
		for i := range cs.views {
			if slices.Contains(plan.Start, cs.views[i].Name) {
				cs.views[i].InFlight = true
			}
		}
		for _, n := range plan.Create {
			cs.views = append(cs.views, VMView{Name: vmspec.VMName(cs.pool.Name, n), N: n, InFlight: true})
		}
		if startedAny {
			// Check GitHub once immediately in case a runner came online quickly.
			m.checkProvisioningOnline(ctx, cs)
		}
	}

	// Update cached pool reports for lightweight HeartbeatOnly ticks.
	m.cachePoolReports(states)

	// Phase D: send immediate follow-up heartbeat if any reservation changed state during this pass.
	if m.Coordinator != nil && m.hasPendingReports() {
		if resp, err := m.sendHeartbeat(ctx, states); err != nil {
			m.Log.Printf("coordinator follow-up heartbeat failed: %v", err)
		} else {
			before := m.countPendingOrCancel()
			m.mergeCoordinatorReservations(resp.Reservations, byPool)
			if m.countPendingOrCancel() > before {
				m.signalWake()
			}
		}
	}
}

func (m *Manager) baseInBackoff(pool string) bool {
	_, ok := m.baseBackoffAge(pool)
	return ok
}

func (m *Manager) anyReservation(match func(*localReservation) bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, lr := range m.reservations {
		if match(lr) {
			return true
		}
	}
	return false
}

func (m *Manager) poolReservations(pool string, match func(*localReservation) bool) []*localReservation {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*localReservation
	for _, lr := range m.reservations {
		if lr.Pool == pool && (match == nil || match(lr)) {
			out = append(out, lr)
		}
	}
	return out
}

func (m *Manager) setReservationState(lr *localReservation, state, errMsg string) {
	m.mu.Lock()
	lr.State = state
	if errMsg != "" {
		lr.Error = errMsg
	}
	lr.NeedsReport = true
	m.mu.Unlock()
}

func (m *Manager) failOrCompleteReservation(lr *localReservation, errMsg string) {
	m.mu.Lock()
	if lr.State == coordinator.StateRunning {
		lr.State = coordinator.StateCompleted
	} else {
		lr.State = coordinator.StateFailed
		lr.Error = errMsg
	}
	lr.NeedsReport = true
	m.mu.Unlock()
}

func (m *Manager) reconcileLocalReservations(ctx context.Context, cs *coordPoolState) {
	byVM := map[string]VMView{}
	for _, v := range cs.views {
		byVM[v.Name] = v
	}
	now := m.Now()

	for _, lr := range m.poolReservations(cs.pool.Name, nil) {
		m.mu.Lock()
		if lr.State == coordinator.StatePending && !lr.ExpiresAt.IsZero() && now.After(lr.ExpiresAt.Add(30*time.Second)) {
			lr.Cancel = true
		}
		if lr.Cancel || lr.State == coordinator.StatePending || lr.State == coordinator.StateCompleted || lr.State == coordinator.StateFailed || lr.State == coordinator.UpdateCleaned {
			m.mu.Unlock()
			continue
		}
		vmName, slotNum, runnerID, curState, expiresAt := lr.VM, lr.Slot, lr.RunnerID, lr.State, lr.ExpiresAt
		m.mu.Unlock()

		v, ok := byVM[vmName]
		if !ok || v.Status != vm.StatusRunning {
			m.failOrCompleteReservation(lr, "assigned VM is no longer running")
			continue
		}
		sl, found := v.Guest.Slot(slotNum)
		if !found {
			continue
		}
		if runnerID > 0 && sl.RunnerID > 0 && sl.RunnerID != runnerID {
			m.failOrCompleteReservation(lr, "slot runner replaced")
			continue
		}
		if sl.Worker {
			if curState != coordinator.StateRunning {
				m.setReservationState(lr, coordinator.StateRunning, "")
			}
			continue
		}
		if !sl.Listener {
			if sl.Ran || curState == coordinator.StateRunning {
				m.setReservationState(lr, coordinator.StateCompleted, "")
			} else {
				// Runner exited before taking a job.
				m.deleteRunnerBestEffort(ctx, cs.pool.Runner.Scope(), runnerID)
				m.putSlotBackoff(vmName, slotNum, 5*time.Minute)
				m.setReservationState(lr, coordinator.StateFailed, "runner exited before taking a job")
			}
			continue
		}
		// Listener is alive and Worker is false.
		if curState != coordinator.StateRunning && !expiresAt.IsZero() && now.After(expiresAt.Add(30*time.Second)) {
			// Local safety valve if coordinator is unreachable past TTL + grace.
			m.mu.Lock()
			lr.Cancel = true
			m.mu.Unlock()
		}
	}

	m.checkProvisioningOnline(ctx, cs)
}

func (m *Manager) checkProvisioningOnline(ctx context.Context, cs *coordPoolState) {
	if m.GH == nil || cs.runnerBlock != "" {
		return
	}
	prov := m.poolReservations(cs.pool.Name, func(lr *localReservation) bool {
		return !lr.Cancel && lr.State == coordinator.StateProvisioning && lr.RunnerID > 0
	})
	if len(prov) == 0 {
		return
	}
	scope := cs.pool.Runner.Scope()
	byID := map[int64]github.Runner{}
	if len(prov) <= 3 {
		for _, lr := range prov {
			r, err := m.GH.GetRunner(ctx, scope, lr.RunnerID)
			if err != nil {
				m.Log.Printf("pool %s: checking runner %d: %v", cs.pool.Name, lr.RunnerID, err)
				continue
			}
			byID[r.ID] = r
		}
	} else {
		runners, err := m.GH.ListRunners(ctx, scope)
		if err != nil {
			m.Log.Printf("pool %s: cannot check runner online status: %v", cs.pool.Name, err)
			return
		}
		for _, r := range runners {
			byID[r.ID] = r
		}
	}
	for _, lr := range prov {
		m.mu.Lock()
		rid, vmName, slotNum, rName, resID := lr.RunnerID, lr.VM, lr.Slot, lr.RunnerName, lr.ID
		m.mu.Unlock()
		r, ok := byID[rid]
		if !ok {
			continue
		}
		if r.Status == "online" {
			m.mu.Lock()
			if lr.Cancel {
				m.mu.Unlock()
				continue
			}
			if r.Busy {
				lr.State = coordinator.StateRunning
			} else {
				lr.State = coordinator.StateReady
			}
			lr.NeedsReport = true
			m.mu.Unlock()
			m.Log.Printf("%s: slot %d: runner %s is online for reservation %s", vmName, slotNum, rName, resID)
		}
	}
}

func (m *Manager) buildPoolReport(cs *coordPoolState, includeUpdates bool) (coordinator.PoolReport, []string) {
	pool := cs.pool
	verdict := cs.verdict
	limit := activeSlots(&pool, verdict)
	recycleVM := pool.Runner != nil && pool.Runner.Recycle == config.RecycleVM
	boundSlot := map[string]bool{}
	runningSlot := map[string]bool{}
	var updates []coordinator.ReservationUpdate
	var sentIDs, boundIDs []string

	m.mu.Lock()
	for _, lr := range m.reservations {
		if lr.Pool != pool.Name {
			continue
		}
		if lr.VM != "" && lr.Slot > 0 {
			if lr.State == coordinator.StateRunning {
				runningSlot[slotKey(lr.VM, lr.Slot)] = true
			}
			if lr.State == coordinator.StateProvisioning || lr.State == coordinator.StateReady || (lr.Cancel && lr.State != coordinator.UpdateCleaned && lr.State != coordinator.StateRunning) {
				boundSlot[slotKey(lr.VM, lr.Slot)] = true
				boundIDs = append(boundIDs, lr.ID)
			}
		}
		if includeUpdates && lr.NeedsReport {
			updates = append(updates, coordinator.ReservationUpdate{
				ID:         lr.ID,
				State:      lr.State,
				VM:         lr.VM,
				Slot:       lr.Slot,
				RunnerID:   lr.RunnerID,
				RunnerName: lr.RunnerName,
				Error:      lr.Error,
			})
			sentIDs = append(sentIDs, lr.ID)
		}
	}
	m.mu.Unlock()
	sort.Slice(updates, func(i, j int) bool { return updates[i].ID < updates[j].ID })

	runningVMs := 0
	inFlightVMs := 0
	warmIdleSlots := 0
	cacheWarmSlots := 0
	busySlots := 0
	unavailableSlots := 0
	existingUsableVMs := 0
	brokenVMs := 0
	stoppedVMs := 0

	for _, v := range cs.views {
		switch {
		case v.Status == vm.StatusBroken && (!v.InFlight || v.Leaving):
			// Also while its stop or delete runs: it takes no jobs. A VM
			// that still boots shows as Broken too; it counts below.
			unavailableSlots += limit
			brokenVMs++
		case v.InFlight:
			inFlightVMs++
			existingUsableVMs++
		case v.Status == vm.StatusRunning:
			runningVMs++
			existingUsableVMs++
			if v.Guest == nil {
				// The coordinator already holds the slots bound to a
				// reservation.
				for slot := 1; slot <= limit; slot++ {
					if !boundSlot[slotKey(v.Name, slot)] {
						unavailableSlots++
					}
				}
				continue
			}
			if !v.Guest.Ready {
				inFlightVMs++
				continue
			}
			for slot := 1; slot <= pool.Slots; slot++ {
				s, _ := v.Guest.Slot(slot)
				bound := boundSlot[slotKey(v.Name, slot)]
				if slot > limit {
					// Above slots_when_active, a job that still runs
					// finishes outside the reported slots. A reservation
					// bound here that has not started yet still counts in
					// the coordinator's held count until it starts.
					continue
				}
				switch {
				case s.Worker || runningSlot[slotKey(v.Name, slot)]:
					busySlots++
				case bound:
					// Accounted in coordinator InFlightReservations.
				case s.Listener:
					// Unowned listener occupies the slot until cleaned up.
					busySlots++
				case v.Outdated:
					unavailableSlots++
				case m.inBackoff(v.Name, slot):
					unavailableSlots++
				case recycleVM && s.Used:
					// Needs VM recycle; available as cold capacity, not warm-idle.
				case m.warmHeld(v.Name, slot):
					// A warm-up uses the slot now.
					unavailableSlots++
				default:
					warmIdleSlots++
					if m.warmCurrent(&pool, s) {
						cacheWarmSlots++
					}
				}
			}
		default:
			if !v.Outdated {
				existingUsableVMs++
				stoppedVMs++
			}
		}
	}

	// cold are the VMs up to vms.max that do not run: stopped ones and those
	// that would have to be made. A Broken VM's slots are already
	// unavailable above.
	cold := max(0, pool.VMs.Max-(existingUsableVMs-stoppedVMs)-brokenVMs)
	if !cs.baseValid && m.baseInBackoff(pool.Name) {
		creatable := max(0, pool.VMs.Max-existingUsableVMs-brokenVMs)
		unavailableSlots += creatable * limit
		cold = max(0, cold-creatable)
	}
	// Cold VMs need memory to start: the slots of those that do not fit now
	// are unavailable, so the coordinator places the job on another host.
	// Each pool offers what fits on its own; when jobs for two pools need the
	// same memory, the second one's reservation fails at once, and the routing
	// action falls back (packmule-preferred) or reserves again (packmule-only).
	noMem, memFits, memWant := false, 0, 0
	if room, limited, _ := m.memRoom(&pool); limited && cold > room {
		unavailableSlots += (cold - room) * limit
		noMem, memFits, memWant = true, room, cold
	}

	accepting := verdict.Allow && cs.runnerBlock == "" && pool.VMs.Max > 0
	if !accepting {
		warmIdleSlots, cacheWarmSlots = 0, 0
	}
	// An older coordinator rejects a heartbeat with a field it does not know:
	// the count goes only to a coordinator that says it reads it.
	var warmCacheSlots *int
	if m.sendsWarmCache() && warmPool(&pool) {
		warmCacheSlots = &cacheWarmSlots
	}
	reason := ""
	switch {
	case !verdict.Allow:
		reason = verdict.Reason
	case cs.runnerBlock != "":
		reason = cs.runnerBlock
	case pool.VMs.Max == 0:
		reason = "pool scaled to 0"
	case noMem:
		// Says why slots are unavailable; the pool still takes work.
		reason = m.memReason(&pool, memFits, memWant)
	}

	return coordinator.PoolReport{
		Pool:             pool.Name,
		Scope:            pool.Runner.Scope(),
		Repos:            pool.Runner.QueueRepos(),
		Labels:           append([]string(nil), pool.Runner.Labels...),
		AcceptingWork:    accepting,
		Reason:           reason,
		MaxVMs:           pool.VMs.Max,
		SlotsPerVM:       limit,
		RunningVMs:       runningVMs,
		InFlightVMs:      inFlightVMs,
		WarmIdleSlots:    warmIdleSlots,
		WarmCacheSlots:   warmCacheSlots,
		BusySlots:        busySlots,
		UnavailableSlots: unavailableSlots,
		Reservations:     updates,
		BoundIDs:         boundIDs,
	}, sentIDs
}

// noteHeartbeat remembers whether the coordinator reads warm_cache_slots,
// and returns whether it stopped sending them. A rejected heartbeat sends
// none again until the coordinator says so, as after a downgrade of the
// coordinator.
func (m *Manager) noteHeartbeat(c *coordinator.Client, resp *coordinator.HeartbeatResponse, err error) (dropped bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	was := m.coordWarmCache && m.coordWarmOf == c
	var apiErr *coordinator.APIError
	switch {
	case err == nil && resp != nil:
		m.coordWarmCache = slices.Contains(resp.Features, coordinator.FeatureWarmCacheSlots)
		m.coordWarmOf = c
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest:
		m.coordWarmCache = false
	}
	return was && !m.coordWarmCache
}

// sendsWarmCache says whether heartbeats to the current coordinator carry
// warm_cache_slots. A new coordinator, as after a config reload, gets none
// until it says that it reads them.
func (m *Manager) sendsWarmCache() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.coordWarmCache && m.coordWarmOf == m.Coordinator
}

// heartbeatPools drops warm_cache_slots from cached pool reports when the
// coordinator does not read them.
func (m *Manager) heartbeatPools(pools []coordinator.PoolReport) []coordinator.PoolReport {
	if m.sendsWarmCache() {
		return pools
	}
	for i := range pools {
		pools[i].WarmCacheSlots = nil
	}
	return pools
}

func (m *Manager) sendHeartbeat(ctx context.Context, states []*coordPoolState) (*coordinator.HeartbeatResponse, error) {
	reports := make([]coordinator.PoolReport, 0, len(states))
	var allSent []string
	for _, cs := range states {
		rep, sent := m.buildPoolReport(cs, true)
		reports = append(reports, rep)
		allSent = append(allSent, sent...)
	}
	c := m.Coordinator
	resp, err := c.Heartbeat(ctx, coordinator.HeartbeatRequest{
		Host:  m.Cfg.Host.Name,
		Pools: reports,
	})
	if m.noteHeartbeat(c, resp, err) {
		// The coordinator does not read warm_cache_slots: send the same
		// reports again at once without them.
		resp, err = c.Heartbeat(ctx, coordinator.HeartbeatRequest{Host: m.Cfg.Host.Name, Pools: m.heartbeatPools(reports)})
		m.noteHeartbeat(c, resp, err)
	}
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	for _, id := range allSent {
		lr, ok := m.reservations[id]
		if !ok {
			continue
		}
		lr.NeedsReport = false
		if lr.State == coordinator.StateCompleted || lr.State == coordinator.StateFailed || lr.State == coordinator.UpdateCleaned {
			delete(m.reservations, id)
		}
	}
	m.mu.Unlock()
	return resp, nil
}

func (m *Manager) cachePoolReports(states []*coordPoolState) {
	reports := map[string]coordinator.PoolReport{}
	for _, cs := range states {
		rep, _ := m.buildPoolReport(cs, false)
		reports[cs.pool.Name] = rep
	}
	m.mu.Lock()
	m.lastReports = reports
	m.mu.Unlock()
}

func (m *Manager) mergeCoordinatorReservations(remote []coordinator.AgentReservation, byPool map[string]*coordPoolState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A successful heartbeat is the full assignment set. A coordinator
	// restart or stale host can invalidate work while the agent is offline.
	assigned := make(map[string]bool, len(remote))
	for _, ar := range remote {
		assigned[ar.ID] = true
		lr, ok := m.reservations[ar.ID]
		if !ok {
			lr = &localReservation{
				ID:         ar.ID,
				Pool:       ar.Pool,
				Repo:       ar.Repo,
				Labels:     append([]string(nil), ar.Labels...),
				Label:      ar.Label,
				State:      ar.State,
				VM:         ar.VM,
				Slot:       ar.Slot,
				RunnerID:   ar.RunnerID,
				RunnerName: ar.RunnerName,
				ExpiresAt:  ar.ExpiresAt,
				Cancel:     ar.Cancel,
			}
			// Re-attach slot binding after an agent restart by matching RunnerID.
			if lr.RunnerID > 0 && (lr.VM == "" || lr.Slot == 0) {
				if cs, exists := byPool[ar.Pool]; exists {
					if vm, slot, found := findRunnerID(cs.views, lr.RunnerID); found {
						lr.VM, lr.Slot = vm, slot
					}
				}
			}
			m.reservations[ar.ID] = lr
			continue
		}
		lr.ExpiresAt = ar.ExpiresAt
		if ar.Cancel && lr.State != coordinator.StateRunning && lr.State != coordinator.StateCompleted && lr.State != coordinator.UpdateCleaned {
			lr.Cancel = true
		}
	}
	for id, lr := range m.reservations {
		if !assigned[id] && lr.State != coordinator.StateRunning {
			lr.Cancel = true
		}
	}
}

// teardownIdleSlot removes an idle runner from GitHub first (protecting any
// job that just started if GitHub rejects deletion), then stops the guest slot
// and clears it from views.
func (m *Manager) teardownIdleSlot(ctx context.Context, scope string, views []VMView, vmName string, slotNum int, runnerID int64, what string) bool {
	if err := m.deleteRunner(ctx, scope, runnerID); err != nil {
		m.Log.Printf("%s: slot %d: cannot delete runner %d for %s (may have taken a job): %v", vmName, slotNum, runnerID, what, err)
		return false
	}
	if _, err := m.VM.Shell(ctx, vmName, nil, "sudo", guest.GuestPath, "slot-stop", strconv.Itoa(slotNum)); err != nil {
		m.Log.Printf("%s: slot %d: cannot stop %s runner: %v", vmName, slotNum, what, err)
		return false
	}
	clearViewSlot(views, vmName, slotNum)
	return true
}

func (m *Manager) cleanupOrphanedCoordinatedListeners(ctx context.Context, states []*coordPoolState, remote []coordinator.AgentReservation) {
	if m.GH == nil {
		return
	}
	ownedRunners := map[int64]bool{}
	for _, ar := range remote {
		if ar.RunnerID > 0 {
			ownedRunners[ar.RunnerID] = true
		}
	}
	m.mu.Lock()
	for _, lr := range m.reservations {
		if lr.RunnerID > 0 {
			ownedRunners[lr.RunnerID] = true
		}
	}
	m.mu.Unlock()

	for _, cs := range states {
		scope := cs.pool.Runner.Scope()
		for _, v := range cs.views {
			if v.InFlight || v.Status != vm.StatusRunning || v.Guest == nil {
				continue
			}
			for _, s := range v.Guest.SlotStates {
				if !s.Listener || s.Worker || s.RunnerID == 0 || ownedRunners[s.RunnerID] {
					continue
				}
				if m.teardownIdleSlot(ctx, scope, cs.views, v.Name, s.Number, s.RunnerID, "unowned") {
					m.Log.Printf("%s: slot %d: removed orphaned runner %d", v.Name, s.Number, s.RunnerID)
				}
			}
		}
	}
}

func (m *Manager) processPoolCancellations(ctx context.Context, cs *coordPoolState) {
	byVM := map[string]VMView{}
	for _, v := range cs.views {
		byVM[v.Name] = v
	}
	list := m.poolReservations(cs.pool.Name, func(lr *localReservation) bool {
		return lr.Cancel && lr.State != coordinator.UpdateCleaned
	})

	scope := cs.pool.Runner.Scope()
	for _, lr := range list {
		m.mu.Lock()
		vmName, slotNum, runnerID, resID := lr.VM, lr.Slot, lr.RunnerID, lr.ID
		m.mu.Unlock()

		if vmName == "" || slotNum == 0 {
			m.setReservationState(lr, coordinator.UpdateCleaned, "")
			continue
		}
		v, ok := byVM[vmName]
		if ok && (v.InFlight || (v.Status == vm.StatusRunning && v.Guest == nil)) {
			continue // No observation yet. A worker could still be running.
		}
		if !ok || v.Status != vm.StatusRunning {
			m.deleteRunnerBestEffort(ctx, scope, runnerID)
			m.setReservationState(lr, coordinator.UpdateCleaned, "")
			continue
		}
		sl, found := v.Guest.Slot(slotNum)
		if !found || (runnerID > 0 && sl.RunnerID > 0 && sl.RunnerID != runnerID) {
			m.deleteRunnerBestEffort(ctx, scope, runnerID)
			m.setReservationState(lr, coordinator.UpdateCleaned, "")
			continue
		}
		if sl.Worker {
			// Protect running job: never kill an active Worker.
			m.mu.Lock()
			lr.State = coordinator.StateRunning
			lr.Cancel = false
			lr.NeedsReport = true
			m.mu.Unlock()
			m.Log.Printf("%s: slot %d: protecting running job for reservation %s despite cancellation/expiry", vmName, slotNum, resID)
			continue
		}
		if sl.Listener {
			if !m.teardownIdleSlot(ctx, scope, cs.views, vmName, slotNum, runnerID, "reservation "+resID) {
				continue
			}
			m.Log.Printf("%s: slot %d: cleaned up cancelled/expired reservation %s", vmName, slotNum, resID)
		} else {
			m.deleteRunnerBestEffort(ctx, scope, runnerID)
		}
		m.setReservationState(lr, coordinator.UpdateCleaned, "")
	}
}

func (m *Manager) validatePendingReservations(cs *coordPoolState, verdict hostload.Verdict) {
	// A pool with no VM that runs or starts needs a new one, and when none
	// fits in memory the reservation fails at once, so the routing action can
	// fall back or reserve again instead of waiting for the provision timeout.
	noMem := ""
	if room, limited, why := m.memRoom(&cs.pool); limited && room == 0 {
		noMem = why
		// A VM that starts, or a running one with a slot left within the
		// active slots, can still take the job.
		limit := activeSlots(&cs.pool, verdict)
		for _, v := range cs.views {
			if v.Leaving {
				continue
			}
			if v.InFlight || (v.Status == vm.StatusRunning && (v.Guest == nil || !v.Guest.Ready || hasOpenSlot(v.Guest, limit))) {
				noMem = ""
			}
		}
		// A create is in flight before Lima lists its VM, while the base
		// image builds; one that ended after the list still counts.
		m.mu.Lock()
		for _, inflight := range []map[string]string{m.inflight, m.listedInflight} {
			for name, a := range inflight {
				if p, _, ok := vmspec.ParseVMName(name); ok && p == cs.pool.Name && a != "stop" && a != "delete" {
					noMem = ""
				}
			}
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, lr := range m.reservations {
		if lr.Pool != cs.pool.Name || lr.Cancel || lr.State != coordinator.StatePending {
			continue
		}
		if !poolServesRepo(&cs.pool, lr.Repo) || !github.MatchesLabels(lr.Labels, cs.pool.Runner.Labels) {
			lr.State = coordinator.StateFailed
			lr.Error = "reservation repository or labels do not match pool"
			lr.NeedsReport = true
			continue
		}
		if !verdict.Allow {
			lr.State = coordinator.StateFailed
			lr.Error = "host takes no new work: " + verdict.Reason
			lr.NeedsReport = true
			continue
		}
		if cs.runnerBlock != "" {
			lr.State = coordinator.StateFailed
			lr.Error = cs.runnerBlock
			lr.NeedsReport = true
			continue
		}
		if noMem != "" {
			lr.State = coordinator.StateFailed
			lr.Error = noMem
			lr.NeedsReport = true
		}
	}
}

func (m *Manager) applyReservedViews(cs *coordPoolState) {
	now := m.Now()
	limit := activeSlots(&cs.pool, cs.verdict)
	reservedByVM := map[string]int{}
	aboveByVM := map[string]int{}
	m.mu.Lock()
	for _, lr := range m.reservations {
		if lr.Pool != cs.pool.Name || lr.VM == "" {
			continue
		}
		if lr.State == coordinator.StateRunning || lr.State == coordinator.StateProvisioning || lr.State == coordinator.StateReady || (lr.Cancel && lr.State != coordinator.UpdateCleaned) {
			reservedByVM[lr.VM]++
			if lr.Slot > limit {
				aboveByVM[lr.VM]++
			}
		}
	}
	for i := range cs.views {
		if n := reservedByVM[cs.views[i].Name]; n > 0 {
			cs.views[i].Reserved = n
			cs.views[i].ReservedAbove = aboveByVM[cs.views[i].Name]
			m.lastBusy[cs.views[i].Name] = now
			cs.views[i].IdleFor = 0
		}
	}
	m.mu.Unlock()
}

func (m *Manager) pendingCount(pool string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, lr := range m.reservations {
		if lr.Pool != pool || lr.Cancel {
			continue
		}
		if lr.State == coordinator.StatePending {
			n++
		}
	}
	return n
}

func (m *Manager) provisionPendingReservations(ctx context.Context, cs *coordPoolState, acted map[string]bool, plan Plan, verdict hostload.Verdict) bool {
	if !verdict.Allow || cs.runnerBlock != "" || m.GH == nil {
		return false
	}
	boundSlots := m.boundSlots(cs.pool.Name)
	m.mu.Lock()
	var pending []*localReservation
	for _, lr := range m.reservations {
		if lr.Pool == cs.pool.Name && !lr.Cancel && lr.State == coordinator.StatePending {
			pending = append(pending, lr)
		}
	}
	m.mu.Unlock()
	if len(pending) == 0 {
		return false
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })

	recycleVM := cs.pool.Runner.Recycle == config.RecycleVM
	var free []SlotRef
	rank := map[SlotRef]int{}
	slotSoon := false
	for _, v := range cs.views {
		if v.InFlight || v.Status != vm.StatusRunning || v.Outdated || acted[v.Name] || v.Guest == nil || !v.Guest.Ready {
			continue
		}
		for slot := 1; slot <= activeSlots(&cs.pool, verdict); slot++ {
			s, _ := v.Guest.Slot(slot)
			if s.Listener || s.Worker {
				continue
			}
			if recycleVM && s.Used {
				continue
			}
			if m.inBackoff(v.Name, slot) || boundSlots[slotKey(v.Name, slot)] {
				continue
			}
			if m.warmHeld(v.Name, slot) {
				// A warm-up uses the slot: the reservation takes another slot
				// or waits for the warm-up.
				slotSoon = true
				continue
			}
			m.mu.Lock()
			cleaning := m.cleaning[v.Name] == slot || s.Locked
			m.mu.Unlock()
			if cleaning {
				// slot-start would wait for the clean inside this pass, and
				// the coordinator would see no heartbeat meanwhile. The
				// reservation waits for a later pass instead.
				slotSoon = true
				continue
			}
			ref := SlotRef{VM: v.Name, Slot: slot}
			free = append(free, ref)
			// A slot with warm caches first, then a cleaned slot: it starts
			// its runner at once, another one is wiped first.
			// Warm for the current files, then for older files, then cold.
			rank[ref] = 0
			switch {
			case m.warmCurrent(&cs.pool, s):
				rank[ref] += 4
			case s.Warm != "":
				rank[ref] += 2
			}
			if s.Clean {
				rank[ref]++
			}
		}
	}
	sort.SliceStable(free, func(i, j int) bool { return rank[free[i]] > rank[free[j]] })

	scalingInFlight := slotSoon || len(plan.Start)+len(plan.Create)+len(plan.Recycle) > 0
	for _, v := range cs.views {
		if v.InFlight || (v.Status == vm.StatusRunning && v.Guest != nil && !v.Guest.Ready) {
			scalingInFlight = true
		}
	}

	startedAny := false
	for _, lr := range pending {
		if len(free) == 0 {
			if !scalingInFlight && !cs.baseValid && m.baseInBackoff(cs.pool.Name) {
				m.setReservationState(lr, coordinator.StateFailed, "base image build failed recently")
			}
			continue
		}
		ref := free[0]
		free = free[1:]
		m.mu.Lock()
		resID, resLabel := lr.ID, lr.Label
		m.mu.Unlock()
		// Pool labels select capacity. Advertising them to GitHub would let
		// an unrelated queued job take this reserved runner.
		labels := []string{resLabel}
		runnerID, rName, err := m.startRunnerWithLabels(ctx, &cs.pool, ref, labels)
		if err != nil {
			m.Log.Printf("%s: slot %d: reservation %s failed: %v", ref.VM, ref.Slot, resID, err)
			m.putSlotBackoff(ref.VM, ref.Slot, 2*time.Minute)
			m.setReservationState(lr, coordinator.StateFailed, err.Error())
			continue
		}
		m.mu.Lock()
		lr.VM = ref.VM
		lr.Slot = ref.Slot
		lr.RunnerID = runnerID
		lr.RunnerName = rName
		lr.State = coordinator.StateProvisioning
		lr.NeedsReport = true
		m.mu.Unlock()
		startedAny = true
	}
	return startedAny
}

// boundSlots returns the slots of the pool's VMs that a reservation holds.
func (m *Manager) boundSlots(pool string) map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	bound := map[string]bool{}
	for _, lr := range m.reservations {
		if lr.Pool == pool && lr.VM != "" && lr.Slot > 0 && lr.State != coordinator.StateCompleted && lr.State != coordinator.StateFailed && lr.State != coordinator.UpdateCleaned {
			bound[slotKey(lr.VM, lr.Slot)] = true
		}
	}
	return bound
}

// cleanSlots wipes the slots of a coordinated pool whose runner has exited,
// in the background, so the next reservation does not wait for the wipe of
// the last job's files. It cleans one slot of a VM at a time, and none while
// the host takes no new work. A pool with runner.recycle vm replaces the VM
// instead.
func (m *Manager) cleanSlots(ctx context.Context, cs *coordPoolState, acted map[string]bool) {
	if cs.pool.Runner.Recycle == config.RecycleVM || !cs.verdict.Allow {
		return
	}
	bound := m.boundSlots(cs.pool.Name)
	for _, v := range cs.views {
		// A guest of another version may not know slot-clean; the agent
		// installs the scripts of this version first.
		if v.InFlight || v.Status != vm.StatusRunning || v.Outdated || acted[v.Name] || v.Guest == nil || !v.Guest.Ready || v.Guest.Version != guest.Version {
			continue
		}
		var dirty []int
		for _, s := range v.Guest.SlotStates {
			if s.Number <= activeSlots(&cs.pool, cs.verdict) && !s.Listener && !s.Worker && !s.Clean && !s.Locked && !bound[slotKey(v.Name, s.Number)] && !m.inBackoff(v.Name, s.Number) {
				dirty = append(dirty, s.Number)
			}
		}
		slot := 0
		m.mu.Lock()
		if m.cleaning[v.Name] == 0 {
			for _, n := range dirty {
				if m.warmBusy != slotKey(v.Name, n) && m.warmSeed != slotKey(v.Name, n) && !m.Now().Before(m.cleanRetry[slotKey(v.Name, n)]) {
					slot = n
					m.cleaning[v.Name] = n
					break
				}
			}
		}
		m.mu.Unlock()
		if slot == 0 {
			continue
		}
		name := v.Name
		run := func() {
			defer func() {
				m.mu.Lock()
				delete(m.cleaning, name)
				m.mu.Unlock()
				// A reservation that waited for this slot takes it now.
				m.signalWake()
			}()
			start := time.Now()
			_, err := m.VM.Shell(ctx, name, nil, "sudo", guest.GuestPath, "slot-clean", strconv.Itoa(slot))
			if err == nil {
				m.Log.Printf("%s: slot %d: cleaned for the next job in %s", name, slot, time.Since(start).Round(time.Second))
			} else {
				// slot-start still wipes the slot itself: the slot stays
				// available, only the next clean waits.
				m.Log.Printf("%s: slot %d: cannot clean the slot for the next job: %v", name, slot, err)
				m.mu.Lock()
				m.cleanRetry[slotKey(name, slot)] = m.Now().Add(2 * time.Minute)
				m.mu.Unlock()
			}
		}
		if m.Wait {
			run()
			continue
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			run()
		}()
	}
}

func (m *Manager) hasPendingReports() bool {
	return m.anyReservation(func(lr *localReservation) bool { return lr.NeedsReport })
}

func (m *Manager) countPendingOrCancel() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, lr := range m.reservations {
		if lr.Cancel || lr.State == coordinator.StatePending {
			n++
		}
	}
	return n
}

func (m *Manager) putSlotBackoff(vm string, slot int, d time.Duration) {
	m.mu.Lock()
	m.backoff[slotKey(vm, slot)] = m.Now().Add(d)
	m.mu.Unlock()
}

func (m *Manager) deleteRunnerBestEffort(ctx context.Context, scope string, runnerID int64) {
	if err := m.deleteRunner(ctx, scope, runnerID); err != nil {
		m.Log.Printf("cannot remove runner %d from %s: %v", runnerID, scope, err)
	}
}

func slotKey(vm string, slot int) string {
	return vm + "/" + strconv.Itoa(slot)
}

func clearViewSlot(views []VMView, vmName string, slot int) {
	for i := range views {
		if views[i].Name != vmName || views[i].Guest == nil {
			continue
		}
		for j := range views[i].Guest.SlotStates {
			if views[i].Guest.SlotStates[j].Number == slot {
				views[i].Guest.SlotStates[j].Listener = false
				views[i].Guest.SlotStates[j].Worker = false
				views[i].Guest.SlotStates[j].Used = false
				views[i].Guest.SlotStates[j].Ran = false
				views[i].Guest.SlotStates[j].RunnerID = 0
				return
			}
		}
	}
}

func findRunnerID(views []VMView, runnerID int64) (string, int, bool) {
	for _, v := range views {
		if v.Guest == nil {
			continue
		}
		for _, s := range v.Guest.SlotStates {
			if s.RunnerID == runnerID {
				return v.Name, s.Number, true
			}
		}
	}
	return "", 0, false
}

func poolServesRepo(pool *config.Pool, repo string) bool {
	want := strings.ToLower(repo)
	for _, r := range pool.Runner.QueueRepos() {
		if strings.ToLower(r) == want {
			return true
		}
	}
	return false
}

// DrainCoordinator withdraws capacity before a graceful agent shutdown.
// Keep the pools present so a restart can recover existing assignments.
func (m *Manager) DrainCoordinator() {
	if m.Coordinator == nil {
		return
	}
	m.mu.Lock()
	if len(m.lastReports) == 0 {
		m.mu.Unlock()
		return
	}
	req := coordinator.HeartbeatRequest{Host: m.Cfg.Host.Name}
	for _, p := range m.lastReports {
		p.AcceptingWork = false
		p.Reason = "agent stopping"
		p.Reservations = nil
		req.Pools = append(req.Pools, p)
	}
	m.mu.Unlock()
	req.Pools = m.heartbeatPools(req.Pools)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := m.Coordinator.Heartbeat(ctx, req); err != nil {
		m.Log.Printf("coordinator drain: %v", err)
	}
}

// hasOpenSlot reports whether one of slots 1..limit has no job and no
// listener: a job in a slot above limit, left from before the owner became
// active, does not fill the slots that may take work.
func hasOpenSlot(g *guest.Status, limit int) bool {
	for slot := 1; slot <= limit; slot++ {
		if s, _ := g.Slot(slot); !s.Worker && !s.Listener {
			return true
		}
	}
	return false
}
