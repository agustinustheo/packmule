package fleet

import (
	"context"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
	"github.com/agustinustheo/packmule/internal/github"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/lima"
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
	if m.Coordinator == nil || m.Cfg == nil {
		return false
	}
	for i := range m.Cfg.Pools {
		if m.Cfg.Pools[i].IsCoordinatedRunner() {
			return true
		}
	}
	return false
}

// HasActiveCoordination reports whether any coordinated reservation is in-flight
// (pending, provisioning, or awaiting cancellation cleanup) and benefits from
// fast polling.
func (m *Manager) HasActiveCoordination() bool {
	m.init()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, lr := range m.reservations {
		if lr.NeedsReport || lr.Cancel || lr.State == coordinator.StatePending || lr.State == coordinator.StateProvisioning {
			return true
		}
	}
	return false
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

	resp, err := m.Coordinator.Heartbeat(ctx, coordinator.HeartbeatRequest{
		Host:  m.Cfg.Host.Name,
		Pools: pools,
	})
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

func (m *Manager) passCoordinatedPools(ctx context.Context, inputs []coordPoolInput, insts []lima.Instance, verdict hostload.Verdict, res *PassResult) {
	states := make([]*coordPoolState, 0, len(inputs))
	byPool := map[string]*coordPoolState{}

	// Phase A: observe VMs, run maintenance, and reconcile existing local reservations.
	for _, in := range inputs {
		pool := in.pool
		_, spec, err := vmspec.Base(m.Cfg, &pool)
		if err != nil {
			m.Log.Printf("pool %s: %v", pool.Name, err)
			continue
		}
		views := m.observe(ctx, &pool, insts, spec, verdict, true)
		block := m.runnerBlock(ctx, &pool)
		if block == "" {
			m.pruneRunners(ctx, &pool)
			m.updateRunners(ctx, &pool, views)
		}
		cs := &coordPoolState{
			pool:        pool,
			pinned:      in.pinned,
			spec:        spec,
			views:       views,
			runnerBlock: block,
			baseValid:   m.hasValidBase(pool.Name, spec, insts),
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
		if resp, err := m.sendHeartbeat(ctx, states, verdict); err != nil {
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
		m.validatePendingReservations(cs, verdict)
		m.applyReservedViews(cs)

		in := Input{
			Pool:         cs.pool,
			Pinned:       cs.pinned,
			VMs:          cs.views,
			Queued:       m.pendingCount(cs.pool.Name),
			Verdict:      verdict,
			StopWhenBusy: m.Cfg.Host.StopVMsWhenBusy,
			RunnerBlock:  cs.runnerBlock,
			InBackoff:    m.inBackoff,
		}
		plan := Decide(in)
		m.logNotes(cs.pool.Name, plan.Notes)
		m.apply(ctx, &cs.pool, plan, cs.views, verdict)
		res.Plans[cs.pool.Name] = plan

		acted := map[string]bool{}
		for _, n := range plan.Delete {
			acted[n] = true
		}
		for _, n := range plan.Stop {
			acted[n] = true
		}
		for _, n := range plan.Recycle {
			acted[n] = true
		}
		for i := range cs.views {
			if acted[cs.views[i].Name] {
				cs.views[i].InFlight = true
			}
		}
		startedAny := m.provisionPendingReservations(ctx, cs, acted, plan, verdict)
		if startedAny {
			// Check GitHub once immediately in case a runner came online quickly.
			m.checkProvisioningOnline(ctx, cs)
		}
	}

	// Update cached pool reports for lightweight HeartbeatOnly ticks.
	m.cachePoolReports(states, verdict)

	// Phase D: send immediate follow-up heartbeat if any reservation changed state during this pass.
	if m.Coordinator != nil && m.hasPendingReports() {
		if resp, err := m.sendHeartbeat(ctx, states, verdict); err != nil {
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

func (m *Manager) hasValidBase(pool, spec string, insts []lima.Instance) bool {
	_, base := poolInstances(pool, insts)
	if base == nil || base.Params()[vmspec.ParamSpec] != spec {
		return false
	}
	_, err := os.Stat(m.baseMarker(pool, spec))
	return err == nil
}

func (m *Manager) baseInBackoff(pool string) bool {
	m.mu.Lock()
	failedAt, ok := m.baseFail[pool]
	m.mu.Unlock()
	return ok && m.Now().Sub(failedAt) < 10*time.Minute
}

func (m *Manager) reconcileLocalReservations(ctx context.Context, cs *coordPoolState) {
	byVM := map[string]VMView{}
	for _, v := range cs.views {
		byVM[v.Name] = v
	}
	now := m.Now()

	m.mu.Lock()
	var list []*localReservation
	for _, lr := range m.reservations {
		if lr.Pool == cs.pool.Name {
			list = append(list, lr)
		}
	}
	m.mu.Unlock()

	for _, lr := range list {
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
		if !ok || v.Status != lima.StatusRunning {
			m.mu.Lock()
			if lr.State == coordinator.StateRunning {
				lr.State = coordinator.StateCompleted
			} else {
				lr.State = coordinator.StateFailed
				lr.Error = "assigned VM is no longer running"
			}
			lr.NeedsReport = true
			m.mu.Unlock()
			continue
		}
		if v.Guest == nil {
			continue
		}
		sl, found := findSlot(v.Guest, slotNum)
		if !found {
			continue
		}
		if runnerID > 0 && sl.RunnerID > 0 && sl.RunnerID != runnerID {
			m.mu.Lock()
			if lr.State == coordinator.StateRunning {
				lr.State = coordinator.StateCompleted
			} else {
				lr.State = coordinator.StateFailed
				lr.Error = "slot runner replaced"
			}
			lr.NeedsReport = true
			m.mu.Unlock()
			continue
		}
		if sl.Worker {
			m.mu.Lock()
			if lr.State != coordinator.StateRunning {
				lr.State = coordinator.StateRunning
				lr.NeedsReport = true
			}
			m.mu.Unlock()
			continue
		}
		if !sl.Listener {
			if sl.Ran || curState == coordinator.StateRunning {
				m.mu.Lock()
				lr.State = coordinator.StateCompleted
				lr.NeedsReport = true
				m.mu.Unlock()
			} else {
				// Runner exited before taking a job.
				m.deleteRunnerBestEffort(ctx, cs.pool.Runner.Scope(), runnerID)
				m.putSlotBackoff(vmName, slotNum, 5*time.Minute)
				m.mu.Lock()
				lr.State = coordinator.StateFailed
				lr.Error = "runner exited before taking a job"
				lr.NeedsReport = true
				m.mu.Unlock()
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
	m.mu.Lock()
	var prov []*localReservation
	for _, lr := range m.reservations {
		if lr.Pool == cs.pool.Name && !lr.Cancel && lr.State == coordinator.StateProvisioning && lr.RunnerID > 0 {
			prov = append(prov, lr)
		}
	}
	m.mu.Unlock()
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

func (m *Manager) buildPoolReport(cs *coordPoolState, verdict hostload.Verdict, includeUpdates bool) (coordinator.PoolReport, []string) {
	pool := cs.pool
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
	busySlots := 0
	unavailableSlots := 0
	existingUsableVMs := 0

	for _, vm := range cs.views {
		switch {
		case vm.InFlight:
			inFlightVMs++
			existingUsableVMs++
		case vm.Status == lima.StatusBroken:
			unavailableSlots += pool.Slots
		case vm.Status == lima.StatusRunning:
			runningVMs++
			existingUsableVMs++
			if vm.Guest == nil {
				unavailableSlots += pool.Slots
				continue
			}
			if !vm.Guest.Ready {
				inFlightVMs++
				continue
			}
			slotStates := map[int]guest.Slot{}
			for _, s := range vm.Guest.SlotStates {
				slotStates[s.Number] = s
			}
			for slot := 1; slot <= pool.Slots; slot++ {
				s := slotStates[slot]
				bound := boundSlot[slotKey(vm.Name, slot)]
				switch {
				case s.Worker || runningSlot[slotKey(vm.Name, slot)]:
					busySlots++
				case bound:
					// Accounted in coordinator InFlightReservations.
				case s.Listener:
					// Unowned listener occupies the slot until cleaned up.
					busySlots++
				case vm.Outdated:
					unavailableSlots++
				case m.inBackoff(vm.Name, slot):
					unavailableSlots++
				case recycleVM && s.Used:
					// Needs VM recycle; available as cold capacity, not warm-idle.
				default:
					warmIdleSlots++
				}
			}
		default:
			if !vm.Outdated {
				existingUsableVMs++
			}
		}
	}

	if !cs.baseValid && m.baseInBackoff(pool.Name) {
		if uncreatable := pool.VMs.Max - existingUsableVMs; uncreatable > 0 {
			unavailableSlots += uncreatable * pool.Slots
		}
	}

	accepting := verdict.Allow && cs.runnerBlock == "" && pool.VMs.Max > 0
	reason := ""
	switch {
	case !verdict.Allow:
		reason = verdict.Reason
	case cs.runnerBlock != "":
		reason = cs.runnerBlock
	case pool.VMs.Max == 0:
		reason = "pool scaled to 0"
	}

	return coordinator.PoolReport{
		Pool:             pool.Name,
		Scope:            pool.Runner.Scope(),
		Repos:            pool.Runner.QueueRepos(),
		Labels:           append([]string(nil), pool.Runner.Labels...),
		AcceptingWork:    accepting,
		Reason:           reason,
		MaxVMs:           pool.VMs.Max,
		SlotsPerVM:       pool.Slots,
		RunningVMs:       runningVMs,
		InFlightVMs:      inFlightVMs,
		WarmIdleSlots:    warmIdleSlots,
		BusySlots:        busySlots,
		UnavailableSlots: unavailableSlots,
		Reservations:     updates,
		BoundIDs:         boundIDs,
	}, sentIDs
}

func (m *Manager) sendHeartbeat(ctx context.Context, states []*coordPoolState, verdict hostload.Verdict) (*coordinator.HeartbeatResponse, error) {
	reports := make([]coordinator.PoolReport, 0, len(states))
	var allSent []string
	for _, cs := range states {
		rep, sent := m.buildPoolReport(cs, verdict, true)
		reports = append(reports, rep)
		allSent = append(allSent, sent...)
	}
	resp, err := m.Coordinator.Heartbeat(ctx, coordinator.HeartbeatRequest{
		Host:  m.Cfg.Host.Name,
		Pools: reports,
	})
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

func (m *Manager) cachePoolReports(states []*coordPoolState, verdict hostload.Verdict) {
	reports := map[string]coordinator.PoolReport{}
	for _, cs := range states {
		rep, _ := m.buildPoolReport(cs, verdict, false)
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
			if v.InFlight || v.Status != lima.StatusRunning || v.Guest == nil {
				continue
			}
			for _, s := range v.Guest.SlotStates {
				if !s.Listener || s.Worker || s.RunnerID == 0 || ownedRunners[s.RunnerID] {
					continue
				}
				// Unowned idle listener on a coordinated pool: remove from GitHub first;
				// if GitHub refuses (e.g. 422 busy), leave it alone to protect the job.
				err := m.GH.DeleteRunner(ctx, scope, s.RunnerID)
				var apiErr *github.APIError
				if errors.As(err, &apiErr) && apiErr.Status == 404 {
					err = nil
				}
				if err != nil {
					m.Log.Printf("%s: slot %d: leaving unowned runner %d alone: %v", v.Name, s.Number, s.RunnerID, err)
					continue
				}
				if _, serr := m.Lima.Shell(ctx, v.Name, nil, "sudo", guest.GuestPath, "slot-stop", strconv.Itoa(s.Number)); serr != nil {
					m.Log.Printf("%s: slot %d: cannot stop orphaned runner: %v", v.Name, s.Number, serr)
					continue
				}
				clearViewSlot(cs.views, v.Name, s.Number)
				m.Log.Printf("%s: slot %d: removed orphaned runner %d", v.Name, s.Number, s.RunnerID)
			}
		}
	}
}

func (m *Manager) processPoolCancellations(ctx context.Context, cs *coordPoolState) {
	byVM := map[string]VMView{}
	for _, v := range cs.views {
		byVM[v.Name] = v
	}
	m.mu.Lock()
	var list []*localReservation
	for _, lr := range m.reservations {
		if lr.Pool == cs.pool.Name && lr.Cancel && lr.State != coordinator.UpdateCleaned {
			list = append(list, lr)
		}
	}
	m.mu.Unlock()

	scope := cs.pool.Runner.Scope()
	for _, lr := range list {
		m.mu.Lock()
		vmName, slotNum, runnerID, resID := lr.VM, lr.Slot, lr.RunnerID, lr.ID
		m.mu.Unlock()

		markCleaned := func() {
			m.mu.Lock()
			lr.State = coordinator.UpdateCleaned
			lr.NeedsReport = true
			m.mu.Unlock()
		}

		if vmName == "" || slotNum == 0 {
			markCleaned()
			continue
		}
		v, ok := byVM[vmName]
		if ok && (v.InFlight || (v.Status == lima.StatusRunning && v.Guest == nil)) {
			continue // No observation yet. A worker could still be running.
		}
		if !ok || v.Status != lima.StatusRunning {
			m.deleteRunnerBestEffort(ctx, scope, runnerID)
			markCleaned()
			continue
		}
		sl, found := findSlot(v.Guest, slotNum)
		if !found || (runnerID > 0 && sl.RunnerID > 0 && sl.RunnerID != runnerID) {
			m.deleteRunnerBestEffort(ctx, scope, runnerID)
			markCleaned()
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
			if runnerID > 0 && m.GH != nil {
				err := m.GH.DeleteRunner(ctx, scope, runnerID)
				var apiErr *github.APIError
				if errors.As(err, &apiErr) && apiErr.Status == 404 {
					err = nil
				}
				if err != nil {
					// GitHub rejected deletion (e.g. 422 Runner is busy): protect the job.
					m.Log.Printf("%s: slot %d: cannot delete runner %d for reservation %s (may have taken a job): %v", vmName, slotNum, runnerID, resID, err)
					continue
				}
			}
			if _, err := m.Lima.Shell(ctx, vmName, nil, "sudo", guest.GuestPath, "slot-stop", strconv.Itoa(slotNum)); err != nil {
				m.Log.Printf("%s: slot %d: cannot stop cancelled runner: %v", vmName, slotNum, err)
				continue
			}
			clearViewSlot(cs.views, vmName, slotNum)
			m.Log.Printf("%s: slot %d: cleaned up cancelled/expired reservation %s", vmName, slotNum, resID)
		} else {
			m.deleteRunnerBestEffort(ctx, scope, runnerID)
		}
		markCleaned()
	}
}

func (m *Manager) validatePendingReservations(cs *coordPoolState, verdict hostload.Verdict) {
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
	}
}

func (m *Manager) applyReservedViews(cs *coordPoolState) {
	now := m.Now()
	reservedByVM := map[string]int{}
	m.mu.Lock()
	for _, lr := range m.reservations {
		if lr.Pool != cs.pool.Name || lr.VM == "" {
			continue
		}
		if lr.State == coordinator.StateRunning || lr.State == coordinator.StateProvisioning || lr.State == coordinator.StateReady || (lr.Cancel && lr.State != coordinator.UpdateCleaned) {
			reservedByVM[lr.VM]++
		}
	}
	for i := range cs.views {
		if n := reservedByVM[cs.views[i].Name]; n > 0 {
			cs.views[i].Reserved = n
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
	m.mu.Lock()
	var pending []*localReservation
	boundSlots := map[string]bool{}
	for _, lr := range m.reservations {
		if lr.Pool != cs.pool.Name {
			continue
		}
		if lr.VM != "" && lr.Slot > 0 && lr.State != coordinator.StateCompleted && lr.State != coordinator.StateFailed && lr.State != coordinator.UpdateCleaned {
			boundSlots[slotKey(lr.VM, lr.Slot)] = true
		}
		if !lr.Cancel && lr.State == coordinator.StatePending {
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
	for _, vm := range cs.views {
		if vm.InFlight || vm.Status != lima.StatusRunning || vm.Outdated || acted[vm.Name] || vm.Guest == nil || !vm.Guest.Ready {
			continue
		}
		states := map[int]guest.Slot{}
		for _, s := range vm.Guest.SlotStates {
			states[s.Number] = s
		}
		for slot := 1; slot <= cs.pool.Slots; slot++ {
			s := states[slot]
			if s.Listener || s.Worker {
				continue
			}
			if recycleVM && s.Used {
				continue
			}
			if m.inBackoff(vm.Name, slot) || boundSlots[slotKey(vm.Name, slot)] {
				continue
			}
			free = append(free, SlotRef{VM: vm.Name, Slot: slot})
		}
	}

	scalingInFlight := len(plan.Start)+len(plan.Create)+len(plan.Recycle) > 0
	for _, vm := range cs.views {
		if vm.InFlight || (vm.Status == lima.StatusRunning && vm.Guest != nil && !vm.Guest.Ready) {
			scalingInFlight = true
		}
	}

	startedAny := false
	for _, lr := range pending {
		if len(free) == 0 {
			if !scalingInFlight && !cs.baseValid && m.baseInBackoff(cs.pool.Name) {
				m.mu.Lock()
				lr.State = coordinator.StateFailed
				lr.Error = "base image build failed recently"
				lr.NeedsReport = true
				m.mu.Unlock()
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
			m.mu.Lock()
			lr.State = coordinator.StateFailed
			lr.Error = err.Error()
			lr.NeedsReport = true
			m.mu.Unlock()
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

func (m *Manager) hasPendingReports() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, lr := range m.reservations {
		if lr.NeedsReport {
			return true
		}
	}
	return false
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
	if runnerID == 0 || m.GH == nil {
		return
	}
	err := m.GH.DeleteRunner(ctx, scope, runnerID)
	var apiErr *github.APIError
	if errors.As(err, &apiErr) && apiErr.Status == 404 {
		return
	}
	if err != nil {
		m.Log.Printf("cannot remove runner %d from %s: %v", runnerID, scope, err)
	}
}

func slotKey(vm string, slot int) string {
	return vm + "/" + strconv.Itoa(slot)
}

func findSlot(st *guest.Status, slot int) (guest.Slot, bool) {
	for _, s := range st.SlotStates {
		if s.Number == slot {
			return s, true
		}
	}
	return guest.Slot{}, false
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
	if m.Coordinator == nil || len(m.lastReports) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req := coordinator.HeartbeatRequest{Host: m.Cfg.Host.Name}
	for _, p := range m.lastReports {
		p.AcceptingWork = false
		p.Reason = "agent stopping"
		p.Reservations = nil
		req.Pools = append(req.Pools, p)
	}
	if _, err := m.Coordinator.Heartbeat(ctx, req); err != nil {
		m.Log.Printf("coordinator drain: %v", err)
	}
}
