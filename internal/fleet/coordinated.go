package fleet

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	verdict     hostload.Verdict
}

type localReservation struct {
	ID, Pool, Repo, Label, State, VM, RunnerName, Error string
	Labels                                              []string
	Slot                                                int
	RunnerID                                            int64
	ExpiresAt, StartedAt                                time.Time
	Cancel, NeedsReport                                 bool
}

func (m *Manager) WakeCh() <-chan struct{} {
	m.init()
	return m.wakeCh
}

func (m *Manager) signalWake() {
	m.mu.Lock()
	ch := m.wakeCh
	m.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (m *Manager) HasCoordinatedPools() bool {
	return m.Coordinator != nil && m.Cfg != nil && m.Cfg.HasCoordinatedPools()
}

func (m *Manager) HasActiveCoordination() bool {
	m.init()
	return m.anyReservation(func(lr *localReservation) bool {
		return lr.NeedsReport || lr.Cancel || lr.State == coordinator.StatePending || lr.State == coordinator.StateProvisioning
	})
}

func (m *Manager) SupportsLongPoll() bool { return m.coordHas(coordinator.FeatureLongPoll) }

// HeartbeatOnly posts the cached coordinated snapshot immediately.
func (m *Manager) HeartbeatOnly(ctx context.Context) bool {
	return m.heartbeatTick(ctx, 0)
}

// HeartbeatWait posts the cached coordinated snapshot, long-polling up to wait
// when the coordinator supports FeatureLongPoll and no reservation is active.
func (m *Manager) HeartbeatWait(ctx context.Context, wait time.Duration) bool {
	return m.heartbeatTick(ctx, wait)
}

// MemoryGateFlipped checks whether host memory has crossed the admission gate
// since the last Pass, without running a full CPU sample or VM probe.
func (m *Manager) MemoryGateFlipped(ctx context.Context) bool {
	m.init()
	ms, ok := m.Sampler.(hostload.MemorySampler)
	if !ok {
		return false
	}
	load, err := ms.SampleMemory(ctx)
	return err == nil && m.memoryGateFlipped(load, m.Now())
}

func (m *Manager) heartbeatTick(ctx context.Context, wait time.Duration) bool {
	m.init()
	if !m.HasCoordinatedPools() {
		return false
	}
	if m.MemoryGateFlipped(ctx) {
		return true
	}
	m.mu.Lock()
	if len(m.lastReports) == 0 {
		m.mu.Unlock()
		return true
	}
	pools := make([]coordinator.PoolReport, 0, len(m.lastReports))
	for _, rep := range m.lastReports {
		rep.Reservations = nil
		pools = append(pools, rep)
	}
	sort.Slice(pools, func(i, j int) bool { return pools[i].Pool < pools[j].Pool })
	m.mu.Unlock()

	c := m.Coordinator
	send := func(req coordinator.HeartbeatRequest) (*coordinator.HeartbeatResponse, error) {
		if wait > 0 && m.SupportsLongPoll() && !m.HasActiveCoordination() {
			return c.HeartbeatWait(ctx, req, wait)
		}
		return c.Heartbeat(ctx, req)
	}
	resp, err := send(m.buildHeartbeatReq(pools))
	if m.noteHeartbeat(c, resp, err) {
		resp, err = send(m.buildHeartbeatReq(pools))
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
			if lr, ok := m.reservations[ar.ID]; !ok || lr.State == coordinator.StatePending {
				return true
			}
		}
	}
	return false
}

func (m *Manager) passCoordinatedPools(ctx context.Context, inputs []coordPoolInput, insts []vm.Instance, verdict hostload.Verdict, res *PassResult, observed map[string][]VMView) {
	states := make([]*coordPoolState, len(inputs))
	var wg sync.WaitGroup
	for i, in := range inputs {
		wg.Add(1)
		go func(i int, in coordPoolInput) {
			defer wg.Done()
			pool := in.pool
			pv := poolVerdict(&pool, verdict)
			spec, views, block, err := m.observeAndMaintain(ctx, &pool, insts, pv)
			if err != nil {
				m.Log.Printf("pool %s: %v", pool.Name, err)
				return
			}
			_, base := poolInstances(pool.Name, insts)
			cs := &coordPoolState{
				pool: pool, pinned: in.pinned, spec: spec, views: views,
				runnerBlock: block, baseValid: m.baseValid(pool.Name, spec, base), verdict: pv,
			}
			m.reconcileLocalReservations(ctx, cs)
			states[i] = cs
		}(i, in)
	}
	wg.Wait()

	byPool := make(map[string]*coordPoolState, len(inputs))
	compact := states[:0]
	for _, cs := range states {
		if cs != nil {
			compact = append(compact, cs)
			byPool[cs.pool.Name] = cs
			if observed != nil {
				observed[cs.pool.Name] = cs.views
			}
		}
	}
	states = compact
	if len(states) == 0 {
		return
	}

	if m.Coordinator != nil {
		resp, err := m.sendHeartbeat(ctx, states)
		if err != nil {
			m.Log.Printf("coordinator heartbeat failed: %v", err)
			for _, cs := range states {
				m.processPoolCancellations(ctx, cs)
				m.noteYield(cs.pool.Name, "", Plan{}, cs.views, false) // not planned, so it waits for no memory
			}
			return
		}
		m.mergeCoordinatorReservations(resp.Reservations, byPool)
		m.cleanupOrphanedCoordinatedListeners(ctx, states, resp.Reservations)
	}

	for _, cs := range states {
		m.processPoolCancellations(ctx, cs)
		m.validatePendingReservations(cs, cs.verdict)
		m.applyReservedViews(cs)

		plan := m.planAndApply(ctx, &cs.pool, cs.pinned, cs.views, m.pendingCount(cs.pool.Name), cs.verdict, cs.runnerBlock)
		res.Plans[cs.pool.Name] = plan

		acted, leaving := map[string]bool{}, map[string]bool{}
		for _, n := range slices.Concat(plan.Delete, plan.Stop) {
			acted[n], leaving[n] = true, true
		}
		for _, n := range plan.Recycle {
			acted[n] = true
		}
		for i := range cs.views {
			if acted[cs.views[i].Name] {
				cs.views[i].InFlight, cs.views[i].Leaving = true, leaving[cs.views[i].Name]
			}
		}
		startedAny := m.provisionPendingReservations(ctx, cs, acted, plan, cs.verdict)
		m.cleanSlots(ctx, cs, acted)
		m.warmSlots(ctx, &cs.pool, cs.views, cs.verdict, m.boundSlots(cs.pool.Name), acted)
		m.reclaimPoolMemory(ctx, cs.views, insts, planActed(plan))
		for i := range cs.views {
			if slices.Contains(plan.Start, cs.views[i].Name) {
				cs.views[i].InFlight = true
			}
		}
		for _, n := range plan.Create {
			cs.views = append(cs.views, VMView{Name: vmspec.VMName(cs.pool.Name, n), N: n, InFlight: true})
		}
		if startedAny {
			m.checkProvisioningOnline(ctx, cs)
		}
	}

	m.cachePoolReports(states)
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

func (m *Manager) setReservationState(lr *localReservation, st, errMsg string) {
	m.mu.Lock()
	lr.State = st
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
		lr.State, lr.Error = coordinator.StateFailed, errMsg
	}
	lr.NeedsReport = true
	m.mu.Unlock()
}

func (m *Manager) reconcileLocalReservations(ctx context.Context, cs *coordPoolState) {
	byVM := viewsByName(cs.views)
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
				m.deleteRunnerBestEffort(ctx, cs.pool.Runner.Scope(), runnerID)
				m.putSlotBackoff(vmName, slotNum, 5*time.Minute)
				m.setReservationState(lr, coordinator.StateFailed, "runner exited before taking a job")
			}
			continue
		}
		if curState != coordinator.StateRunning && !expiresAt.IsZero() && now.After(expiresAt.Add(30*time.Second)) {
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
	byID := make(map[int64]github.Runner, len(prov))
	if len(prov) <= 3 {
		var (
			mu sync.Mutex
			wg sync.WaitGroup
		)
		for _, lr := range prov {
			m.mu.Lock()
			rid := lr.RunnerID
			m.mu.Unlock()
			wg.Add(1)
			go func(rid int64) {
				defer wg.Done()
				r, err := m.GH.GetRunner(ctx, scope, rid)
				if err != nil {
					m.Log.Printf("pool %s: checking runner %d: %v", cs.pool.Name, rid, err)
					return
				}
				mu.Lock()
				byID[r.ID] = r
				mu.Unlock()
			}(rid)
		}
		wg.Wait()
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
		rid, vmName, slotNum, rName, resID, startedAt := lr.RunnerID, lr.VM, lr.Slot, lr.RunnerName, lr.ID, lr.StartedAt
		m.mu.Unlock()
		r, ok := byID[rid]
		if !ok || r.Status != "online" {
			continue
		}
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
		if !startedAt.IsZero() {
			m.Log.Printf("%s: slot %d: runner %s is online for reservation %s (in %s)", vmName, slotNum, rName, resID, time.Since(startedAt).Round(100*time.Millisecond))
		} else {
			m.Log.Printf("%s: slot %d: runner %s is online for reservation %s", vmName, slotNum, rName, resID)
		}
	}
}

type slotKind int

const (
	slotWarmIdle slotKind = iota
	slotBusy
	slotBound
	slotUnavail
	slotRecycle
)

func (m *Manager) classifySlot(pool *config.Pool, v VMView, s guest.Slot, bound, running, recycleVM bool) (kind slotKind, rank int) {
	switch {
	case s.Worker || running:
		return slotBusy, 0
	case bound:
		return slotBound, 0
	case s.Listener:
		return slotBusy, 0
	case v.Outdated || m.inBackoff(v.Name, s.Number) || m.warmHeld(v.Name, s.Number):
		return slotUnavail, 0
	case recycleVM && s.Used:
		return slotRecycle, 0
	default:
		switch {
		case m.warmCurrent(pool, s):
			rank = 4
		case s.Warm != "":
			rank = 2
		}
		if s.Clean {
			rank++
		}
		return slotWarmIdle, rank
	}
}

func (m *Manager) buildPoolReport(cs *coordPoolState, includeUpdates bool) (coordinator.PoolReport, []string) {
	pool, verdict := cs.pool, cs.verdict
	limit := activeSlots(&pool, verdict)
	recycleVM := pool.Runner != nil && pool.Runner.Recycle == config.RecycleVM
	boundSlot, runningSlot := map[string]bool{}, map[string]bool{}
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
				ID: lr.ID, State: lr.State, VM: lr.VM, Slot: lr.Slot,
				RunnerID: lr.RunnerID, RunnerName: lr.RunnerName, Error: lr.Error,
			})
			sentIDs = append(sentIDs, lr.ID)
		}
	}
	m.mu.Unlock()
	sort.Slice(updates, func(i, j int) bool { return updates[i].ID < updates[j].ID })

	var runningVMs, inFlightVMs, warmIdleSlots, cacheWarmSlots, busySlots, unavailableSlots, existingUsableVMs, brokenVMs, stoppedVMs int
	for _, v := range cs.views {
		switch {
		case v.Status == vm.StatusBroken && (!v.InFlight || v.Leaving):
			unavailableSlots += limit
			brokenVMs++
		case v.InFlight:
			inFlightVMs++
			existingUsableVMs++
		case v.Status == vm.StatusRunning:
			runningVMs++
			existingUsableVMs++
			if v.Guest == nil {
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
			for slot := 1; slot <= limit; slot++ {
				s, _ := v.Guest.Slot(slot)
				key := slotKey(v.Name, slot)
				k, rank := m.classifySlot(&pool, v, s, boundSlot[key], runningSlot[key], recycleVM)
				switch k {
				case slotBusy:
					busySlots++
				case slotUnavail:
					unavailableSlots++
				case slotWarmIdle:
					warmIdleSlots++
					if rank >= 4 {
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

	cold := max(0, pool.VMs.Max-(existingUsableVMs-stoppedVMs)-brokenVMs)
	if !cs.baseValid && m.baseInBackoff(pool.Name) {
		creatable := max(0, pool.VMs.Max-existingUsableVMs-brokenVMs)
		unavailableSlots += creatable * limit
		cold = max(0, cold-creatable)
	}
	noMem, memFits, memWant := false, 0, 0
	if room, limited, _ := m.memRoom(&pool); limited && cold > room {
		unavailableSlots += (cold - room) * limit
		noMem, memFits, memWant = true, room, cold
	}

	accepting := verdict.Allow && cs.runnerBlock == "" && pool.VMs.Max > 0
	if !accepting {
		warmIdleSlots, cacheWarmSlots = 0, 0
	}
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
		reason = m.memReason(&pool, memFits, memWant)
	}

	return coordinator.PoolReport{
		Pool: pool.Name, Scope: pool.Runner.Scope(), Repos: pool.Runner.QueueRepos(),
		Labels: append([]string(nil), pool.Runner.Labels...), AcceptingWork: accepting, Reason: reason,
		MaxVMs: pool.VMs.Max, SlotsPerVM: limit, RunningVMs: runningVMs, InFlightVMs: inFlightVMs,
		WarmIdleSlots: warmIdleSlots, WarmCacheSlots: warmCacheSlots, BusySlots: busySlots,
		UnavailableSlots: unavailableSlots, Reservations: updates, BoundIDs: boundIDs,
	}, sentIDs
}

func (m *Manager) noteHeartbeat(c *coordinator.Client, resp *coordinator.HeartbeatResponse, err error) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	had := m.coordFeaturesOf == c && len(m.coordFeatures) > 0
	var apiErr *coordinator.APIError
	switch {
	case err == nil && resp != nil:
		feats := make(map[string]bool, len(resp.Features))
		for _, f := range resp.Features {
			feats[f] = true
		}
		m.coordFeatures, m.coordFeaturesOf = feats, c
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest:
		m.coordFeatures = nil
	}
	return had && len(m.coordFeatures) == 0
}

func (m *Manager) coordHas(feat string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.coordFeaturesOf == m.Coordinator && m.coordFeatures[feat]
}

func (m *Manager) sendsWarmCache() bool { return m.coordHas(coordinator.FeatureWarmCacheSlots) }

func (m *Manager) buildHeartbeatReq(pools []coordinator.PoolReport) coordinator.HeartbeatRequest {
	req := coordinator.HeartbeatRequest{Host: m.Cfg.Host.Name, Pools: pools}
	if !m.sendsWarmCache() {
		out := make([]coordinator.PoolReport, len(pools))
		for i, p := range pools {
			p.WarmCacheSlots = nil
			out[i] = p
		}
		req.Pools = out
	}
	if m.coordHas(coordinator.FeatureHostPreference) {
		pref := m.Cfg.Host.Preference
		req.Preference = &pref
	}
	return req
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
	resp, err := c.Heartbeat(ctx, m.buildHeartbeatReq(reports))
	if m.noteHeartbeat(c, resp, err) {
		resp, err = c.Heartbeat(ctx, m.buildHeartbeatReq(reports))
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
	reports := make(map[string]coordinator.PoolReport, len(states))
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
	assigned := make(map[string]bool, len(remote))
	for _, ar := range remote {
		assigned[ar.ID] = true
		lr, ok := m.reservations[ar.ID]
		if !ok {
			lr = &localReservation{
				ID: ar.ID, Pool: ar.Pool, Repo: ar.Repo, Labels: append([]string(nil), ar.Labels...),
				Label: ar.Label, State: ar.State, VM: ar.VM, Slot: ar.Slot,
				RunnerID: ar.RunnerID, RunnerName: ar.RunnerName, ExpiresAt: ar.ExpiresAt, Cancel: ar.Cancel,
			}
			if lr.RunnerID > 0 && (lr.VM == "" || lr.Slot == 0) {
				if cs := byPool[ar.Pool]; cs != nil {
					if vmName, slot, found := findRunnerID(cs.views, lr.RunnerID); found {
						lr.VM, lr.Slot = vmName, slot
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

func (m *Manager) teardownIdleSlot(ctx context.Context, scope string, views []VMView, vmName string, slotNum int, runnerID int64, what string) bool {
	if err := m.deleteRunner(ctx, scope, runnerID); err != nil {
		m.Log.Printf("%s: slot %d: cannot delete runner %d for %s (may have taken a job): %v", vmName, slotNum, runnerID, what, err)
		return false
	}
	if _, err := m.shellWithTimeout(ctx, shellProbeTimeout, vmName, nil, "sudo", guest.GuestPath, "slot-stop", strconv.Itoa(slotNum)); err != nil {
		m.Log.Printf("%s: slot %d: cannot stop %s runner: %v", vmName, slotNum, what, err)
		return false
	}
	m.mu.Lock()
	clearViewSlot(views, vmName, slotNum)
	m.mu.Unlock()
	return true
}

func (m *Manager) cleanupOrphanedCoordinatedListeners(ctx context.Context, states []*coordPoolState, remote []coordinator.AgentReservation) {
	if m.GH == nil {
		return
	}
	owned := map[int64]bool{}
	for _, ar := range remote {
		if ar.RunnerID > 0 {
			owned[ar.RunnerID] = true
		}
	}
	m.mu.Lock()
	for _, lr := range m.reservations {
		if lr.RunnerID > 0 {
			owned[lr.RunnerID] = true
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, cs := range states {
		scope := cs.pool.Runner.Scope()
		for _, v := range cs.views {
			if v.InFlight || v.Status != vm.StatusRunning || v.Guest == nil {
				continue
			}
			for _, s := range v.Guest.SlotStates {
				if !s.Listener || s.Worker || s.RunnerID == 0 || owned[s.RunnerID] {
					continue
				}
				wg.Add(1)
				go func(cs *coordPoolState, scope, vmName string, slot int, rid int64) {
					defer wg.Done()
					if m.teardownIdleSlot(ctx, scope, cs.views, vmName, slot, rid, "unowned") {
						m.Log.Printf("%s: slot %d: removed orphaned runner %d", vmName, slot, rid)
					}
				}(cs, scope, v.Name, s.Number, s.RunnerID)
			}
		}
	}
	wg.Wait()
}

func (m *Manager) processPoolCancellations(ctx context.Context, cs *coordPoolState) {
	byVM := viewsByName(cs.views)
	list := m.poolReservations(cs.pool.Name, func(lr *localReservation) bool {
		return lr.Cancel && lr.State != coordinator.UpdateCleaned
	})
	scope := cs.pool.Runner.Scope()
	var wg sync.WaitGroup
	for _, lr := range list {
		wg.Add(1)
		go func(lr *localReservation) {
			defer wg.Done()
			m.mu.Lock()
			vmName, slotNum, runnerID, resID := lr.VM, lr.Slot, lr.RunnerID, lr.ID
			m.mu.Unlock()

			if vmName == "" || slotNum == 0 {
				m.setReservationState(lr, coordinator.UpdateCleaned, "")
				return
			}
			v, ok := byVM[vmName]
			if ok && (v.InFlight || (v.Status == vm.StatusRunning && v.Guest == nil)) {
				return
			}
			if !ok || v.Status != vm.StatusRunning {
				m.deleteRunnerBestEffort(ctx, scope, runnerID)
				m.setReservationState(lr, coordinator.UpdateCleaned, "")
				return
			}
			sl, found := v.Guest.Slot(slotNum)
			if !found || (runnerID > 0 && sl.RunnerID > 0 && sl.RunnerID != runnerID) {
				m.deleteRunnerBestEffort(ctx, scope, runnerID)
				m.setReservationState(lr, coordinator.UpdateCleaned, "")
				return
			}
			if sl.Worker {
				m.mu.Lock()
				lr.State, lr.Cancel, lr.NeedsReport = coordinator.StateRunning, false, true
				m.mu.Unlock()
				m.Log.Printf("%s: slot %d: protecting running job for reservation %s despite cancellation/expiry", vmName, slotNum, resID)
				return
			}
			if sl.Listener {
				if !m.teardownIdleSlot(ctx, scope, cs.views, vmName, slotNum, runnerID, "reservation "+resID) {
					return
				}
				m.Log.Printf("%s: slot %d: cleaned up cancelled/expired reservation %s", vmName, slotNum, resID)
			} else {
				m.deleteRunnerBestEffort(ctx, scope, runnerID)
			}
			m.setReservationState(lr, coordinator.UpdateCleaned, "")
		}(lr)
	}
	wg.Wait()
}

func (m *Manager) validatePendingReservations(cs *coordPoolState, verdict hostload.Verdict) {
	noMem := ""
	if room, limited, why := m.memRoom(&cs.pool); limited && room == 0 {
		noMem = why
		limit := activeSlots(&cs.pool, verdict)
		for _, v := range cs.views {
			if !v.Leaving && (v.InFlight || (v.Status == vm.StatusRunning && (v.Guest == nil || !v.Guest.Ready || hasOpenSlot(v.Guest, limit)))) {
				noMem = ""
			}
		}
		m.mu.Lock()
		for name, a := range m.allInflightLocked() {
			if p, _, ok := vmspec.ParseVMName(name); ok && p == cs.pool.Name && a != "stop" && a != "delete" {
				noMem = ""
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
		errMsg := ""
		switch {
		case !poolServesRepo(&cs.pool, lr.Repo) || !github.MatchesLabels(lr.Labels, cs.pool.Runner.Labels):
			errMsg = "reservation repository or labels do not match pool"
		case !verdict.Allow:
			errMsg = "host takes no new work: " + verdict.Reason
		case cs.runnerBlock != "":
			errMsg = cs.runnerBlock
		case noMem != "":
			errMsg = noMem
		}
		if errMsg != "" {
			lr.State, lr.Error, lr.NeedsReport = coordinator.StateFailed, errMsg, true
		}
	}
}

func (m *Manager) applyReservedViews(cs *coordPoolState) {
	now, limit := m.Now(), activeSlots(&cs.pool, cs.verdict)
	reservedByVM, aboveByVM := map[string]int{}, map[string]int{}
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
			cs.views[i].Reserved, cs.views[i].ReservedAbove = n, aboveByVM[cs.views[i].Name]
			m.vmStateLocked(cs.views[i].Name).lastBusy = now
			cs.views[i].IdleFor = 0
		}
	}
	m.mu.Unlock()
}

func (m *Manager) pendingCount(pool string) int {
	return len(m.poolReservations(pool, func(lr *localReservation) bool {
		return !lr.Cancel && lr.State == coordinator.StatePending
	}))
}

func (m *Manager) provisionPendingReservations(ctx context.Context, cs *coordPoolState, acted map[string]bool, plan Plan, verdict hostload.Verdict) bool {
	if !verdict.Allow || cs.runnerBlock != "" || m.GH == nil {
		return false
	}
	boundSlots := m.boundSlots(cs.pool.Name)
	pending := m.poolReservations(cs.pool.Name, func(lr *localReservation) bool {
		return !lr.Cancel && lr.State == coordinator.StatePending
	})
	if len(pending) == 0 {
		return false
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })

	recycleVM := cs.pool.Runner.Recycle == config.RecycleVM
	type rankedSlot struct {
		ref  SlotRef
		rank int
	}
	var free []rankedSlot
	slotSoon := false
	for _, v := range cs.views {
		if v.InFlight || v.Status != vm.StatusRunning || v.Outdated || acted[v.Name] || v.Guest == nil || !v.Guest.Ready {
			continue
		}
		for slot := 1; slot <= activeSlots(&cs.pool, verdict); slot++ {
			s, _ := v.Guest.Slot(slot)
			if m.warmHeld(v.Name, slot) {
				slotSoon = true
				continue
			}
			k, rank := m.classifySlot(&cs.pool, v, s, boundSlots[slotKey(v.Name, slot)], false, recycleVM)
			if k != slotWarmIdle {
				continue
			}
			m.mu.Lock()
			cleaning := m.cleaning[v.Name] == slot || s.Locked
			m.mu.Unlock()
			if cleaning {
				slotSoon = true
				continue
			}
			free = append(free, rankedSlot{ref: SlotRef{VM: v.Name, Slot: slot}, rank: rank})
		}
	}
	sort.SliceStable(free, func(i, j int) bool { return free[i].rank > free[j].rank })

	scalingInFlight := slotSoon || len(plan.Start)+len(plan.Create)+len(plan.Recycle) > 0
	for _, v := range cs.views {
		if v.InFlight || (v.Status == vm.StatusRunning && v.Guest != nil && !v.Guest.Ready) {
			scalingInFlight = true
		}
	}

	type assignment struct {
		lr  *localReservation
		ref SlotRef
	}
	var jobs []assignment
	for _, lr := range pending {
		if len(free) == 0 {
			if !scalingInFlight && !cs.baseValid && m.baseInBackoff(cs.pool.Name) {
				m.setReservationState(lr, coordinator.StateFailed, "base image build failed recently")
			}
			continue
		}
		jobs = append(jobs, assignment{lr: lr, ref: free[0].ref})
		free = free[1:]
	}
	if len(jobs) == 0 {
		return false
	}

	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		startedAny bool
	)
	for _, j := range jobs {
		wg.Add(1)
		go func(j assignment) {
			defer wg.Done()
			m.mu.Lock()
			resID, resLabel := j.lr.ID, j.lr.Label
			m.mu.Unlock()
			started := time.Now()
			runnerID, rName, err := m.startRunnerWithLabels(ctx, &cs.pool, j.ref, []string{resLabel})
			if err != nil {
				m.Log.Printf("%s: slot %d: reservation %s failed: %v", j.ref.VM, j.ref.Slot, resID, err)
				m.putSlotBackoff(j.ref.VM, j.ref.Slot, 2*time.Minute)
				m.setReservationState(j.lr, coordinator.StateFailed, err.Error())
				return
			}
			m.mu.Lock()
			j.lr.VM, j.lr.Slot, j.lr.RunnerID, j.lr.RunnerName = j.ref.VM, j.ref.Slot, runnerID, rName
			j.lr.State, j.lr.NeedsReport, j.lr.StartedAt = coordinator.StateProvisioning, true, started
			m.mu.Unlock()
			mu.Lock()
			startedAny = true
			mu.Unlock()
		}(j)
	}
	wg.Wait()
	return startedAny
}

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

func (m *Manager) cleanSlots(ctx context.Context, cs *coordPoolState, acted map[string]bool) {
	if cs.pool.Runner.Recycle == config.RecycleVM || !cs.verdict.Allow {
		return
	}
	bound, limit := m.boundSlots(cs.pool.Name), activeSlots(&cs.pool, cs.verdict)
	for _, v := range cs.views {
		if v.InFlight || v.Status != vm.StatusRunning || v.Outdated || acted[v.Name] || v.Guest == nil || !v.Guest.Ready || v.Guest.Version != guest.Version {
			continue
		}
		var dirty []int
		for _, s := range v.Guest.SlotStates {
			if s.Number <= limit && !s.Listener && !s.Worker && !s.Clean && !s.Locked && !bound[slotKey(v.Name, s.Number)] && !m.inBackoff(v.Name, s.Number) {
				dirty = append(dirty, s.Number)
			}
		}
		slot := 0
		m.mu.Lock()
		if m.cleaning[v.Name] == 0 {
			for _, n := range dirty {
				k := slotKey(v.Name, n)
				if m.warmBusy != k && m.warmSeed != k && !m.Now().Before(m.slotStateLocked(k).cleanRetry) {
					slot, m.cleaning[v.Name] = n, n
					break
				}
			}
		}
		m.mu.Unlock()
		if slot == 0 {
			continue
		}
		name := v.Name
		m.spawn(func() {
			defer func() {
				m.mu.Lock()
				delete(m.cleaning, name)
				m.mu.Unlock()
				m.signalWake()
			}()
			start := time.Now()
			if _, err := m.shellWithTimeout(ctx, shellSlowTimeout, name, nil, "sudo", guest.GuestPath, "slot-clean", strconv.Itoa(slot)); err == nil {
				m.Log.Printf("%s: slot %d: cleaned for the next job in %s", name, slot, time.Since(start).Round(time.Second))
			} else {
				m.Log.Printf("%s: slot %d: cannot clean the slot for the next job: %v", name, slot, err)
				m.mu.Lock()
				m.slotStateLocked(slotKey(name, slot)).cleanRetry = m.Now().Add(2 * time.Minute)
				m.mu.Unlock()
			}
		})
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

func (m *Manager) putSlotBackoff(vmName string, slot int, d time.Duration) {
	m.mu.Lock()
	m.slotStateLocked(slotKey(vmName, slot)).backoff = m.Now().Add(d)
	m.mu.Unlock()
}

func (m *Manager) deleteRunnerBestEffort(ctx context.Context, scope string, runnerID int64) {
	if err := m.deleteRunner(ctx, scope, runnerID); err != nil {
		m.Log.Printf("cannot remove runner %d from %s: %v", runnerID, scope, err)
	}
}

func slotKey(vmName string, slot int) string { return vmName + "/" + strconv.Itoa(slot) }

func clearViewSlot(views []VMView, vmName string, slot int) {
	for i := range views {
		if views[i].Name != vmName || views[i].Guest == nil {
			continue
		}
		for j := range views[i].Guest.SlotStates {
			if views[i].Guest.SlotStates[j].Number == slot {
				s := &views[i].Guest.SlotStates[j]
				s.Listener, s.Worker, s.Used, s.Ran, s.RunnerID = false, false, false, false, 0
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

func (m *Manager) DrainCoordinator() {
	if m.Coordinator == nil {
		return
	}
	m.mu.Lock()
	if len(m.lastReports) == 0 {
		m.mu.Unlock()
		return
	}
	pools := make([]coordinator.PoolReport, 0, len(m.lastReports))
	for _, p := range m.lastReports {
		p.AcceptingWork, p.Reason, p.Reservations = false, "agent stopping", nil
		pools = append(pools, p)
	}
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := m.Coordinator.Heartbeat(ctx, m.buildHeartbeatReq(pools)); err != nil {
		m.Log.Printf("coordinator drain: %v", err)
	}
}

func hasOpenSlot(g *guest.Status, limit int) bool {
	for slot := 1; slot <= limit; slot++ {
		if s, _ := g.Slot(slot); !s.Worker && !s.Listener {
			return true
		}
	}
	return false
}
