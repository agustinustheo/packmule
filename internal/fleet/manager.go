package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/github"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

// GitHubAPI is what the manager needs from GitHub. Tests use a fake.
type GitHubAPI interface {
	GenerateJITConfig(ctx context.Context, scope, name string, labels []string, group int, workFolder string) (*github.JITConfig, error)
	GetRunner(ctx context.Context, scope string, id int64) (github.Runner, error)
	ListRunners(ctx context.Context, scope string) ([]github.Runner, error)
	DeleteRunner(ctx context.Context, scope string, id int64) error
	QueuedJobs(ctx context.Context, repo string, maxRuns int) ([]github.Job, error)
	Repo(ctx context.Context, repo string) (*github.Repository, error)
	LatestRunnerVersion(ctx context.Context) (string, error)
}

// Manager runs passes that make the VMs match the config.
type Manager struct {
	Cfg         *config.Config
	VM          vm.Driver
	GH          GitHubAPI
	Coordinator *coordinator.Client
	Store       *state.Store
	Sampler     hostload.Sampler
	Log         *log.Logger
	// Foreground is set by packmule up and scale. No agent keeps state between
	// their runs, so they act on a Broken VM at once.
	Foreground bool
	// Wait makes long actions such as creating a VM finish inside the pass.
	// The agent leaves it off so one slow VM does not hold up the others.
	Wait bool
	// Now is the clock. Tests replace it.
	Now func() time.Time
	// RSS returns the memory a process uses. Tests replace it; nil is
	// hostload.ProcessRSS.
	RSS func(pid int) int64
	// DialPort connects to the forwarded SSH port of a build box. Tests
	// replace it.
	DialPort func(ctx context.Context, addr string) error

	mu       sync.Mutex
	inflight map[string]string
	// listedInflight is inflight as it was just before this pass listed the
	// VMs: an action that ended since still shows in the list.
	listedInflight map[string]string
	lastBusy       map[string]time.Time
	backoff        map[string]time.Time
	baseFail       map[string]time.Time
	vmCreateFail   map[string]time.Time
	baseLocks      map[string]*sync.Mutex
	repoChecks     map[string]repoCheck
	lastNotes      map[string]string
	// diskErr is the last disk limit error logged per VM, so it is logged once.
	diskErr map[string]string
	// diskSet holds the VMs this agent gave disk limits, so it removes them
	// when the config drops disk_io. diskSynced tracks VMs whose persisted
	// disk limits have been verified clear after an agent restart on backends
	// that store limits on the VM (such as Incus).
	diskSet        map[string]bool
	diskSynced     map[string]bool
	nextStandalone time.Time
	lastPrune      map[string]time.Time
	versionAt      time.Time
	latestVer      string
	updating       map[string]bool
	// cleaning holds the slot that slot-clean wipes now in each VM, cleanRetry
	// when a slot whose clean failed may be cleaned again.
	cleaning   map[string]int
	cleanRetry map[string]time.Time
	// warm holds the warm-up of each pool with runner.warm and warmFetching
	// the pools whose warm files are read now. warmBusy is the slot that
	// slot-warm warms now (one per host), warmSeed the slot whose caches it
	// copies, and warmFail the failed warm-ups of each slot.
	warm         map[string]*warmInput
	warmFetching map[string]bool
	warmBusy     string
	warmSeed     string
	warmFail     map[string]warmFailure
	// coordWarmCache says whether the coordinator coordWarmOf reads
	// warm_cache_slots in heartbeats.
	coordWarmCache bool
	coordWarmOf    *coordinator.Client
	// warmCancel stops the warm-up that runs now; warmPoolName is its pool.
	warmCancel   context.CancelFunc
	warmPoolName string
	// stopPaused holds when scale-down paused each idle build box that it
	// pass before it stops them.
	stopPaused  map[string]time.Time
	wg          sync.WaitGroup
	lastVerdict *hostload.Verdict
	lastLoad    hostload.Load
	lastLoadOK  bool
	// Memory admission hysteresis state: once closed for low memory or pressure,
	// stays closed until memory stays above the reopen margin for memReopenDwell.
	memBlocked         bool
	memLastBadAt       time.Time
	memLastCause       string
	buildboxPauseDirty bool
	// mem is the memory new VMs may still take in this pass.
	mem memBudget
	// Page-cache reclaim tracking for Linux QEMU VMs with virtio-balloon.
	balloonState    map[string]balloonInfo
	reclaiming      map[string]bool
	lastReclaim     map[string]time.Time
	reclaimDoneIdle map[string]bool
	lastReclaimRSS  map[string]int64
	busyReclaimRSS  map[string]int64
	displayAwakeAt  time.Time
	// While the host refuses work only because the owner uses it,
	// ownerFirstAt and ownerLastAt are the first and the last owner activity
	// seen. Both are zero when it does not.
	ownerFirstAt, ownerLastAt time.Time
	// lastJobAt is the last pass that saw a job run in a VM of this host.
	lastJobAt  time.Time
	vmBusy     map[string]bool
	pinnedKeys map[string]bool
	// brokenAt is when a VM was first seen Broken in a row; brokenStopped
	// holds the VMs the agent stopped because they were Broken.
	brokenAt      map[string]time.Time
	brokenStopped map[string]bool
	// portClosedAt is when the forwarded port of a running build box was
	// first seen closed in a row.
	portClosedAt map[string]time.Time
	// unreadyAt is when a running non-InFlight VM was first seen with
	// Guest.Ready == false in a row.
	unreadyAt  map[string]time.Time
	awdlDown   bool
	awdlFailed bool
	// AWDL turns the awdl0 interface off (up false) or on. Tests replace it.
	AWDL         func(ctx context.Context, up bool) error
	reservations map[string]*localReservation
	lastReports  map[string]coordinator.PoolReport
	wakeCh       chan struct{}
}

type repoCheck struct {
	block string
	at    time.Time
}

func (m *Manager) init() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inflight != nil {
		return
	}
	m.inflight = map[string]string{}
	m.lastBusy = map[string]time.Time{}
	m.backoff = map[string]time.Time{}
	m.baseFail = map[string]time.Time{}
	m.vmCreateFail = map[string]time.Time{}
	m.baseLocks = map[string]*sync.Mutex{}
	m.repoChecks = map[string]repoCheck{}
	m.lastNotes = map[string]string{}
	m.diskErr = map[string]string{}
	m.diskSet = map[string]bool{}
	m.diskSynced = map[string]bool{}
	m.lastPrune = map[string]time.Time{}
	m.updating = map[string]bool{}
	m.cleaning = map[string]int{}
	m.cleanRetry = map[string]time.Time{}
	m.warm = map[string]*warmInput{}
	m.warmFetching = map[string]bool{}
	m.stopPaused = map[string]time.Time{}
	m.warmFail = map[string]warmFailure{}
	m.vmBusy = map[string]bool{}
	m.pinnedKeys = map[string]bool{}
	m.brokenAt = map[string]time.Time{}
	m.brokenStopped = map[string]bool{}
	m.portClosedAt = map[string]time.Time{}
	m.unreadyAt = map[string]time.Time{}
	m.reservations = map[string]*localReservation{}
	m.lastReports = map[string]coordinator.PoolReport{}
	m.balloonState = map[string]balloonInfo{}
	m.reclaiming = map[string]bool{}
	m.lastReclaim = map[string]time.Time{}
	m.reclaimDoneIdle = map[string]bool{}
	m.lastReclaimRSS = map[string]int64{}
	m.busyReclaimRSS = map[string]int64{}
	m.wakeCh = make(chan struct{}, 1)
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.DialPort == nil {
		m.DialPort = dialPort
	}
	if m.Log == nil {
		m.Log = log.New(os.Stderr, "", log.LstdFlags)
	}
}

// WaitIdle waits for long actions started by earlier passes.
func (m *Manager) WaitIdle() { m.wg.Wait() }

// Busy reports whether long actions are still running.
func (m *Manager) Busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.inflight) > 0 || len(m.updating) > 0 || len(m.cleaning) > 0 || len(m.reclaiming) > 0
}

// EffectivePool applies a `packmule scale` override to a pool.
func EffectivePool(p config.Pool, o state.Override) (config.Pool, bool) {
	if o.Min != nil {
		// A scale pin holds at all times, also while nobody uses the host.
		p.VMs.Min = *o.Min
		p.MinVMsWhenIdle = nil
	}
	if o.Max != nil {
		p.VMs.Max = *o.Max
	}
	if p.VMs.Max < p.VMs.Min {
		p.VMs.Max = p.VMs.Min
	}
	if o.Slots != nil && *o.Slots > 0 {
		p.Slots = *o.Slots
	}
	return p, o.Pinned()
}

// PassResult summarizes one pass.
type PassResult struct {
	Verdict hostload.Verdict
	Plans   map[string]Plan
}

// Pass observes all pools once and acts on the plan.
func (m *Manager) Pass(ctx context.Context) (*PassResult, error) {
	m.init()
	overrides, err := m.Store.Overrides()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.listedInflight = maps.Clone(m.inflight)
	m.mu.Unlock()
	insts, err := m.VM.List(ctx)
	if err != nil {
		return nil, err
	}
	insts, err = m.cleanupLeftoverBases(ctx, insts)
	if err != nil {
		return nil, err
	}
	verdict, verdictChanged := m.verdict(ctx, insts)
	m.forgetGone(insts)
	res := &PassResult{Verdict: verdict, Plans: map[string]Plan{}}
	// Coordinated provisioning wakes the agent more often than host.interval.
	// Keep standalone GitHub queue polling on the configured cadence, except
	// when the host admission verdict just flipped so build boxes pause or
	// resume immediately.
	standalone := m.Wait || m.Coordinator == nil || !m.Now().Before(m.nextStandalone)
	if standalone {
		m.nextStandalone = m.Now().Add(m.Cfg.Host.Interval.D())
	}
	m.mu.Lock()
	retryBuildbox := m.buildboxPauseDirty
	m.buildboxPauseDirty = false
	m.mu.Unlock()
	memClosed := !verdict.Allow && (verdict.Cause == "low memory" || verdict.Cause == "memory pressure")
	var coordPools []coordPoolInput
	for i := range m.Cfg.Pools {
		pool, pinned := EffectivePool(m.Cfg.Pools[i], overrides[m.Cfg.Pools[i].Name])
		if pool.IsCoordinatedRunner() {
			coordPools = append(coordPools, coordPoolInput{pool: pool, pinned: pinned})
			continue
		}
		if !standalone {
			runBuildbox := pool.Kind == config.KindBuildbox && (verdictChanged || retryBuildbox)
			runStandaloneDrain := pool.Kind == config.KindRunner && verdictChanged && memClosed
			if !runBuildbox && !runStandaloneDrain {
				continue
			}
		}
		plan, err := m.passPool(ctx, &pool, pinned, insts, verdict)
		if err != nil {
			m.Log.Printf("pool %s: %v", pool.Name, err)
			if !standalone && pool.Kind == config.KindBuildbox {
				m.mu.Lock()
				m.buildboxPauseDirty = true
				m.mu.Unlock()
			}
			continue
		}
		res.Plans[pool.Name] = plan
	}
	if len(coordPools) > 0 {
		m.passCoordinatedPools(ctx, coordPools, insts, verdict, res)
	}
	m.syncAWDL(ctx)
	if m.Wait {
		m.wg.Wait()
	}
	return res, nil
}

func (m *Manager) sampleLoad(ctx context.Context, insts []vm.Instance) (hostload.Load, error) {
	var pids []int
	for _, in := range insts {
		if strings.HasPrefix(in.Name, vmspec.Prefix) && in.Status == vm.StatusRunning && in.DriverPID > 0 {
			pids = append(pids, in.DriverPID)
		}
	}
	return m.Sampler.Sample(ctx, pids)
}

func (m *Manager) verdict(ctx context.Context, insts []vm.Instance) (hostload.Verdict, bool) {
	load, err := m.sampleLoad(ctx, insts)
	mem := m.newMemBudget(load, err == nil, insts)
	m.mu.Lock()
	m.mem = mem
	m.lastLoad = load
	m.lastLoadOK = err == nil
	m.mu.Unlock()
	var v hostload.Verdict
	now := m.Now()
	if err != nil {
		v = hostload.Verdict{Reason: "cannot measure the host load: " + err.Error(), Cause: "load unknown"}
	} else {
		m.mu.Lock()
		// The idle time starts again when an app stops keeping the display
		// awake, as it does after keyboard or mouse input.
		if load.DisplayAwake {
			m.displayAwakeAt = now
		} else if !m.displayAwakeAt.IsZero() && load.IdleKnown {
			load.UserIdle = min(load.UserIdle, now.Sub(m.displayAwakeAt))
		}
		memBlocked := m.memBlocked
		memLastBadAt := m.memLastBadAt
		memLastCause := m.memLastCause
		m.mu.Unlock()
		if memBlocked {
			mv := hostload.DecideMemoryWithHysteresis(load, m.Cfg.Host, true)
			switch {
			case !mv.Allow:
				v = mv
				m.mu.Lock()
				m.memLastBadAt = now
				m.memLastCause = mv.Cause
				m.mu.Unlock()
			case now.Sub(memLastBadAt) < memReopenDwell:
				cause := memLastCause
				if cause == "" {
					cause = "low memory"
				}
				v = hostload.Verdict{
					Reason: fmt.Sprintf("waiting for host memory to stay steady before resuming (%s)", cause),
					Cause:  cause,
				}
			default:
				m.mu.Lock()
				m.memBlocked = false
				m.memLastBadAt = time.Time{}
				m.memLastCause = ""
				m.mu.Unlock()
				v = hostload.Decide(load, m.Cfg.Host)
			}
		} else {
			v = hostload.Decide(load, m.Cfg.Host)
			if !v.Allow && (v.Cause == "low memory" || v.Cause == "memory pressure") {
				m.mu.Lock()
				m.memBlocked = true
				m.memLastBadAt = now
				m.memLastCause = v.Cause
				m.mu.Unlock()
			}
		}
	}
	m.mu.Lock()
	if !v.Allow && v.UserActive {
		active := now
		if !load.DisplayAwake {
			active = now.Add(-load.UserIdle)
		}
		if m.ownerFirstAt.IsZero() {
			m.ownerFirstAt = active
		}
		if active.After(m.ownerLastAt) {
			m.ownerLastAt = active
		}
	} else {
		m.ownerFirstAt, m.ownerLastAt = time.Time{}, time.Time{}
	}
	logChanged := m.lastVerdict == nil || m.lastVerdict.Allow != v.Allow || m.lastVerdict.Cause != v.Cause
	changed := logChanged || m.lastVerdict.UserActive != v.UserActive
	m.lastVerdict = &v
	m.mu.Unlock()
	if logChanged {
		if v.Allow {
			m.Log.Printf("host accepts new work")
		} else {
			m.Log.Printf("host takes no new work: %s", v.Reason)
		}
	}
	return v, changed
}

// memReopenDwell is how long host memory and PSI must stay past the hysteresis
// reopen margin before the memory admission gate reopens. Tests may adjust it.
var memReopenDwell = 15 * time.Second

// stopIdleAfter is how long the owner must use the host before
// stop_vms_when_busy stops idle VMs, so a short visit does not stop them.
const stopIdleAfter = 5 * time.Minute

// stopWhenBusy says whether idle VMs stop now. Low memory or high CPU stop
// them at once. Owner activity stops them only when the first and the last
// activity seen while the host refuses work are stopIdleAfter apart: one key
// press followed by the idle_seconds cooldown does not.
func (m *Manager) stopWhenBusy(v hostload.Verdict) bool {
	if !m.Cfg.Host.StopVMsWhenBusy {
		return false
	}
	if !v.UserActive {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.ownerFirstAt.IsZero() && m.ownerLastAt.Sub(m.ownerFirstAt) >= stopIdleAfter
}

// poolVerdict lets a pool with slots_when_active keep taking jobs when the
// only reason the host refuses work is that the owner uses it. The verdict
// then allows work and keeps UserActive set, and activeSlots caps the slots.
func poolVerdict(pool *config.Pool, v hostload.Verdict) hostload.Verdict {
	if !v.Allow && v.UserActive && pool.SlotsWhenActive > 0 {
		return hostload.Verdict{Allow: true, UserActive: true, Reason: v.Reason}
	}
	return v
}

func (m *Manager) specHash(pool *config.Pool) (string, error) {
	if m.VM == nil {
		return "", errors.New("no VM driver configured")
	}
	return m.VM.SpecHash(m.Cfg, pool)
}

func (m *Manager) observeAndMaintain(ctx context.Context, pool *config.Pool, insts []vm.Instance, verdict hostload.Verdict) (spec string, views []VMView, block string, err error) {
	spec, err = m.specHash(pool)
	if err != nil {
		return "", nil, "", err
	}
	views = m.observe(ctx, pool, insts, spec, verdict, true)
	// The warm files are read in the background; the pass does not wait.
	m.refreshWarm(ctx, pool)
	m.serveUntilNewBase(ctx, pool, insts, spec, views, verdict)
	m.applyDiskIO(ctx, pool, views, insts)
	if pool.Kind == config.KindRunner {
		block = m.runnerBlock(ctx, pool)
		if block == "" {
			m.pruneRunners(ctx, pool)
			m.updateRunners(ctx, pool, views)
		}
	}
	return spec, views, block, nil
}

// serveUntilNewBase keeps the running VMs of an older config taking jobs
// while the base image of the new config is built in the background: the
// pool is replaced only once that base is ready, instead of having no VM for
// the build, the clone and the start. With no memory for the build next to
// the old VMs, they are replaced at once, as the build needs their memory.
// Stopped old VMs are replaced as before: their memory is not the pool's.
func (m *Manager) serveUntilNewBase(ctx context.Context, pool *config.Pool, insts []vm.Instance, spec string, views []VMView, verdict hostload.Verdict) {
	_, base := poolInstances(pool.Name, insts)
	serving := func(v VMView) bool { return v.Outdated && v.Status == vm.StatusRunning }
	if pool.VMs.Max == 0 || m.baseValid(pool.Name, spec, base) || !slices.ContainsFunc(views, serving) {
		return
	}
	name := vmspec.BaseName(pool.Name)
	m.mu.Lock()
	_, building := m.inflight[name]
	_, listed := m.listedInflight[name]
	m.mu.Unlock()
	if !building && !listed && verdict.Allow && !m.baseInBackoff(pool.Name) {
		if room, limited, _ := m.memRoom(pool); limited && room < 1 {
			return
		}
		if !m.Wait {
			// packmule up builds and stops the base before it plans.
			m.takeMem(1, pool)
		}
		m.Log.Printf("pool %s: building the base image of the new config; the VMs of the old config take jobs until it is ready", pool.Name)
		p := *pool
		var err error
		// "create" makes the memory budget count the build as a starting VM.
		m.long(ctx, name, "create", func(ctx context.Context) error {
			lock := m.baseLock(p.Name)
			lock.Lock()
			defer lock.Unlock()
			err = m.ensureBase(ctx, &p)
			return err
		})
		if m.Wait && err == nil {
			// The base is ready: packmule up replaces the old VMs now.
			return
		}
	}
	for i := range views {
		if serving(views[i]) {
			views[i].Outdated = false
		}
	}
}

func (m *Manager) planAndApply(ctx context.Context, pool *config.Pool, pinned bool, views []VMView, queued int, verdict hostload.Verdict, runnerBlock string) Plan {
	room, limited, why := m.memRoom(pool)
	plan := Decide(Input{
		MemLimited:     limited,
		MemRoom:        room,
		MemNote:        why,
		Pool:           *pool,
		Pinned:         pinned,
		VMs:            views,
		Queued:         queued,
		Verdict:        verdict,
		StopWhenBusy:   m.stopWhenBusy(verdict),
		RunnerBlock:    runnerBlock,
		InBackoff:      m.slotUnavailable,
		ProvisionGrace: m.provisionGrace(),
	})
	m.logNotes(pool.Name, plan.Notes)
	// A create or start that already runs is counted as starting.
	m.mu.Lock()
	n := 0
	for _, name := range plan.Start {
		if m.inflight[name] == "" {
			n++
		}
	}
	for _, i := range plan.Create {
		if m.inflight[vmspec.VMName(pool.Name, i)] == "" {
			n++
		}
	}
	m.mu.Unlock()
	m.takeMem(n, pool)
	m.apply(ctx, pool, plan, views, verdict)
	return plan
}

func (m *Manager) passPool(ctx context.Context, pool *config.Pool, pinned bool, insts []vm.Instance, verdict hostload.Verdict) (Plan, error) {
	verdict = poolVerdict(pool, verdict)
	_, views, block, err := m.observeAndMaintain(ctx, pool, insts, verdict)
	if err != nil {
		return Plan{}, err
	}
	queued := 0
	if pool.Kind == config.KindRunner && block == "" {
		queued = m.queued(ctx, pool)
	}
	plan := m.planAndApply(ctx, pool, pinned, views, queued, verdict, block)
	if pool.Kind == config.KindBuildbox {
		for _, v := range views {
			if v.InFlight && v.Status == vm.StatusRunning {
				m.mu.Lock()
				m.buildboxPauseDirty = true
				m.mu.Unlock()
				break
			}
		}
	}
	acted := planActed(plan)
	m.reclaimPoolMemory(ctx, views, insts, acted)
	return plan, nil
}

func planActed(plan Plan) map[string]bool {
	acted := map[string]bool{}
	for _, n := range slices.Concat(plan.Delete, plan.Stop, plan.Recycle, plan.Restart, plan.Start) {
		acted[n] = true
	}
	return acted
}

// poolLimits returns the pool's disk limits and whether its config sets any.
func (m *Manager) poolLimits(pool *config.Pool) (diskio.Limits, string, bool) {
	d := m.Cfg.PoolDiskIO(pool)
	lim := diskio.Limits{
		ReadBps: int64(d.ReadBandwidth), WriteBps: int64(d.WriteBandwidth),
		ReadIOPS: int64(d.ReadIOPS), WriteIOPS: int64(d.WriteIOPS),
	}
	return lim, d.Priority, lim != (diskio.Limits{}) || d.Priority != "normal"
}

// applyDiskIO gives each running VM of the pool, its base image VM included,
// the pool's disk caps and disk priority. QEMU forgets the caps when the VM
// stops, so every pass applies them again; a VM that already has them is left
// alone. This also covers VMs that ran before the caps were set: they need no
// restart. A pool without disk_io leaves its VMs alone, unless this agent set
// limits on them before.
func (m *Manager) applyDiskIO(ctx context.Context, pool *config.Pool, views []VMView, insts []vm.Instance) {
	var names []string
	for _, v := range views {
		// A VM that boots or syncs its guest is in flight, and writes a lot.
		if v.Status == vm.StatusRunning && !v.Leaving {
			names = append(names, v.Name)
		}
	}
	if _, base := poolInstances(pool.Name, insts); base != nil && base.Status == vm.StatusRunning {
		names = append(names, base.Name)
	}
	lim, prio, configured := m.poolLimits(pool)
	poller, polls := m.VM.(vm.LiveDiskIOPoller)
	persistedLimits := !polls || !poller.PollsDiskIODuringStart()
	for _, name := range names {
		m.mu.Lock()
		set := m.diskSet[name]
		synced := m.diskSynced[name]
		m.mu.Unlock()
		if configured || set || (persistedLimits && !synced) {
			if err := m.setDiskIO(ctx, pool.Name, name, lim, prio, configured, true); err == nil && !configured && persistedLimits {
				m.mu.Lock()
				m.diskSynced[name] = true
				m.mu.Unlock()
			}
		}
	}
}

// setDiskIO applies the limits to one VM and logs what changed. With
// logErr it logs an error once until it changes.
func (m *Manager) setDiskIO(ctx context.Context, pool, name string, lim diskio.Limits, prio string, configured, logErr bool) error {
	changed, err := m.VM.SetDiskIO(ctx, name, lim, prio)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	m.mu.Lock()
	same := m.diskErr[name] == msg
	if logErr || err == nil {
		m.diskErr[name] = msg
	}
	// The agent owns the VM's limits once it set them, and until it removed
	// them without an error.
	if configured || err == nil {
		m.diskSet[name] = configured
	}
	if configured {
		delete(m.diskSynced, name)
	}
	m.mu.Unlock()
	if err != nil && logErr && !same {
		m.Log.Printf("pool %s: %s: disk limits: %v", pool, name, err)
	}
	if len(changed) > 0 {
		m.Log.Printf("pool %s: %s: set %s", pool, name, strings.Join(changed, ", "))
	}
	return err
}

// diskPoll is how often startVM tries to give a booting VM its disk limits.
var diskPoll = 2 * time.Second

// startVM runs limactl start. A guest that stops booting is handled as a
// Broken VM.
func (m *Manager) startVM(ctx context.Context, pool *config.Pool, name string) error {
	err := m.startWithDiskIO(ctx, pool, name)
	var be *vm.BootError
	if errors.As(err, &be) {
		m.bootFailed(ctx, name, be)
	}
	return err
}

// bootFailed handles a VM whose guest stopped booting, as in the initramfs
// shell or at a manual fsck, the way the agent handles a Broken VM: it saves
// the backend logs and stops the VM, so the next start boots it from its own
// disk. A VM that stops booting again before it has worked is deleted, so the
// next pass replaces it.
func (m *Manager) bootFailed(ctx context.Context, name string, be *vm.BootError) {
	m.Log.Printf("%s: the guest stopped booting (its serial log shows %q); handling it as Broken", name, be.Line)
	m.saveLogs(ctx, name)
	if err := m.VM.ForceStop(ctx, name); err != nil {
		m.Log.Printf("%s: cannot stop it: %v", name, err)
		return
	}
	// ensureBase deletes a base image that does not boot itself.
	if _, _, pooled := vmspec.ParseVMName(name); !pooled {
		return
	}
	m.mu.Lock()
	again := m.brokenStopped[name]
	m.brokenStopped[name] = true
	m.mu.Unlock()
	if !again {
		return
	}
	m.Log.Printf("%s: it stopped booting again before it worked; deleting it", name)
	m.clearPinnedKey(name)
	m.mu.Lock()
	delete(m.brokenStopped, name)
	m.mu.Unlock()
	if err := m.VM.Delete(ctx, name); err != nil {
		m.Log.Printf("%s: cannot delete it: %v", name, err)
	}
}

// saveLogs keeps the backend's logs of a VM in the broken folder.
func (m *Manager) saveLogs(ctx context.Context, name string) {
	if dir, err := m.VM.SaveLogs(ctx, name); err != nil {
		m.Log.Printf("%s: cannot save its VM logs: %v", name, err)
	} else if dir != "" {
		m.Log.Printf("%s: saved its VM logs in %s", name, dir)
	}
}

// startWithDiskIO starts the VM. With disk_io set, backends that implement
// vm.LiveDiskIOPoller poll limits into the booting VM during Start so boot and
// provisioning are capped too; backends with declarative persisted limits
// (such as Incus) sync their limits before Start so boot I/O is capped and
// removed caps are cleared before QEMU launches.
func (m *Manager) startWithDiskIO(ctx context.Context, pool *config.Pool, name string) error {
	lim, prio, configured := m.poolLimits(pool)
	poller, polls := m.VM.(vm.LiveDiskIOPoller)
	if !polls || !poller.PollsDiskIODuringStart() {
		// Apply or clear persisted limits before boot so changed or removed
		// disk_io takes effect from the start of QEMU. If the backend only
		// accepts live limits after Start, fall back to applying right after.
		preErr := m.setDiskIO(ctx, pool.Name, name, lim, prio, configured, false)
		if preErr == nil && !configured {
			m.mu.Lock()
			m.diskSynced[name] = true
			m.mu.Unlock()
		}
		err := m.VM.Start(ctx, name)
		if err == nil && preErr != nil && configured {
			m.setDiskIO(ctx, pool.Name, name, lim, prio, true, true)
		}
		return err
	}
	if !configured {
		return m.VM.Start(ctx, name)
	}
	pollCtx, cancelPoll := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(diskPoll)
		defer t.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-t.C:
			}
			// Before the hypervisor starts there is no monitor yet: try again quietly.
			if m.setDiskIO(pollCtx, pool.Name, name, lim, prio, true, false) == nil {
				return
			}
		}
	}()
	err := m.VM.Start(ctx, name)
	cancelPoll()
	<-finished
	if err == nil {
		m.setDiskIO(ctx, pool.Name, name, lim, prio, true, true)
	}
	return err
}

func (m *Manager) logNotes(pool string, notes []string) {
	joined := strings.Join(notes, "; ")
	m.mu.Lock()
	same := m.lastNotes[pool] == joined
	m.lastNotes[pool] = joined
	m.mu.Unlock()
	if !same && joined != "" {
		for _, n := range notes {
			if !strings.HasPrefix(n, "host takes no new work") {
				m.Log.Printf("pool %s: %s", pool, n)
			}
		}
	}
}

// poolInstances returns the VMs of a pool, keyed by number, and its base VM.
func poolInstances(pool string, insts []vm.Instance) (map[int]vm.Instance, *vm.Instance) {
	vms := map[int]vm.Instance{}
	var base *vm.Instance
	for i := range insts {
		in := insts[i]
		if in.Name == vmspec.BaseName(pool) {
			base = &insts[i]
			continue
		}
		p, n, ok := vmspec.ParseVMName(in.Name)
		if ok && p == pool {
			vms[n] = in
		}
	}
	return vms, base
}

func (m *Manager) observe(ctx context.Context, pool *config.Pool, insts []vm.Instance, spec string, verdict hostload.Verdict, mutate bool) []VMView {
	vms, _ := poolInstances(pool.Name, insts)
	nums := make([]int, 0, len(vms))
	for n := range vms {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	now := m.Now()
	views := make([]VMView, len(nums))
	var wantHash string
	haveHash := false
	var toProbe []int
	for i, n := range nums {
		in := vms[n]
		cacheDisk := in.Meta(vmspec.ParamCacheDisk)
		outdated := in.Meta(vmspec.ParamSpec) != spec || cacheDisk != vmspec.CacheDiskFor(pool, n)
		v := VMView{Name: in.Name, N: n, Status: in.Status, Outdated: outdated, CacheDisk: cacheDisk, Address: in.Address}
		m.mu.Lock()
		action, inFlight := m.inflight[in.Name]
		if !inFlight {
			action, inFlight = m.listedInflight[in.Name]
		}
		if mutate && !inFlight && m.Store.Dir != "" {
			if locked, _ := m.Store.Locked(vm.StartLock(in.Name)); locked {
				inFlight = true
			}
		}
		v.InFlight, v.Leaving = inFlight, action == "stop" || action == "delete"
		if mutate && in.Status != vm.StatusRunning {
			m.vmBusy[in.Name] = false
			// A new start opens the port again: count from zero.
			delete(m.portClosedAt, in.Name)
		}
		if in.Status == vm.StatusBroken && !v.InFlight {
			at, ok := m.brokenAt[in.Name]
			if !ok && mutate {
				at = now
				m.brokenAt[in.Name] = at
			}
			if ok {
				v.BrokenFor = now.Sub(at)
			}
			if m.Foreground {
				v.BrokenFor = max(v.BrokenFor, brokenAfter)
			}
			v.BrokenStopped = m.brokenStopped[in.Name]
		} else if mutate {
			delete(m.brokenAt, in.Name)
		}
		m.mu.Unlock()
		views[i] = v
		if mutate && in.Status != vm.StatusRunning {
			m.mu.Lock()
			delete(m.stopPaused, in.Name)
			m.mu.Unlock()
		}
		if !v.InFlight && in.Status == vm.StatusRunning {
			if !haveHash {
				wantHash = m.settingsHash(pool, verdict, "")
				haveHash = true
			}
			toProbe = append(toProbe, i)
		}
	}
	if len(toProbe) > 0 {
		const maxProbe = 8
		sem := make(chan struct{}, min(len(toProbe), maxProbe))
		var wg sync.WaitGroup
		for _, idx := range toProbe {
			idx := idx
			name := views[idx].Name
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				if pool.Kind == config.KindBuildbox {
					m.checkPort(ctx, pool, &views[idx], now, mutate)
				}
				m.trustHostKey(pool, name, false)
				st, err := m.guestStatus(ctx, name)
				if err != nil {
					// Lima's known_hosts may be new or reset: check it again.
					m.clearPinnedKey(name)
					if mutate {
						// The planner cannot stop a box it cannot read: it
						// takes jobs again rather than stay paused.
						m.mu.Lock()
						delete(m.stopPaused, name)
						m.mu.Unlock()
					}
				}
				want := wantHash
				if m.isStopPaused(pool, name) {
					want = m.settingsHash(pool, verdict, name)
				}
				if err == nil && st.Settings == want {
					m.trustHostKey(pool, name, true)
				}
				if mutate && (err != nil || st.Version != guest.Version || st.Settings != want) {
					obsVer := ""
					if err == nil {
						obsVer = st.Version
					}
					if serr := m.syncGuest(ctx, pool, name, verdict, obsVer); serr != nil {
						m.Log.Printf("%s: %v", name, serr)
					} else {
						st, err = m.guestStatus(ctx, name)
					}
				}
				if err == nil {
					views[idx].Guest = &st
					if mutate {
						m.mu.Lock()
						m.vmBusy[name] = st.Busy() > 0
						// It runs again: a later Broken gets a stop first.
						delete(m.brokenStopped, name)
						m.mu.Unlock()
					}
				} else if mutate {
					m.Log.Printf("%s: cannot read its state: %v", name, err)
				}
			}()
		}
		wg.Wait()
	}
	grace := m.provisionGrace()
	m.mu.Lock()
	for i := range views {
		v := &views[i]
		if v.Status == vm.StatusRunning && !v.InFlight && v.Guest != nil && !v.Guest.Ready {
			at, ok := m.unreadyAt[v.Name]
			if !ok && mutate {
				at = now
				m.unreadyAt[v.Name] = at
			}
			if ok {
				v.UnreadyFor = now.Sub(at)
			}
		} else if mutate {
			delete(m.unreadyAt, v.Name)
		}
		v.Warming = strings.HasPrefix(m.warmBusy, v.Name+"/")
		if at, ok := m.stopPaused[v.Name]; ok && pool.Kind == config.KindBuildbox {
			// A full pass interval, also when a pass runs early.
			v.StopPaused = true
			v.PausedToStop = now.Sub(at) >= m.Cfg.Host.Interval.D()
		}
		if v.InFlight || v.Warming || (v.Guest != nil && (v.Guest.Busy() > 0 || (!v.Guest.Ready && v.UnreadyFor < grace))) {
			m.lastBusy[v.Name] = now
		}
		if _, ok := m.lastBusy[v.Name]; !ok || v.Status != vm.StatusRunning {
			m.lastBusy[v.Name] = now
		}
		v.IdleFor = now.Sub(m.lastBusy[v.Name])
	}
	m.mu.Unlock()
	if mutate {
		for i := range views {
			if views[i].Guest != nil {
				m.noteQuickExits(views[i].Name, views[i].Guest)
			}
		}
	}
	return views
}

func (m *Manager) guestStatus(ctx context.Context, name string) (guest.Status, error) {
	out, err := m.VM.Shell(ctx, name, nil, "sudo", guest.GuestPath, "status")
	if err != nil {
		return guest.Status{}, err
	}
	return guest.ParseStatus(out)
}

func (m *Manager) settings(pool *config.Pool, verdict hostload.Verdict) (guest.Settings, error) {
	s := guest.Settings{Kind: pool.Kind, Slots: pool.Slots}
	if pool.Runner != nil {
		s.Sudo = pool.Runner.Sudo
		s.KeepCache = pool.Runner.KeepCache
	}
	if pool.Kind == config.KindBuildbox {
		s.Paused = !verdict.Allow
		if s.Paused {
			s.PauseReason = verdict.Cause
		}
		s.Slots = activeSlots(pool, verdict)
		if pool.Buildbox != nil {
			s.JobMemory = int64(pool.Buildbox.JobMemory)
		}
		keys, err := m.authorizedKeys(pool)
		if err != nil {
			return s, err
		}
		s.AuthorizedKeys = keys
		priv, _, err := m.Store.HostKey(pool.Name)
		if err != nil {
			return s, err
		}
		s.HostKey = priv
	}
	return s, nil
}

// settingsHash is the hash of the settings of VM name, or of every VM of the
// pool when name is "".
func (m *Manager) settingsHash(pool *config.Pool, verdict hostload.Verdict, name string) string {
	s, err := m.vmSettings(pool, verdict, name)
	if err != nil {
		return "error"
	}
	_, h := guest.ConfigureInput(s)
	return h
}

// vmSettings is settings for VM name: a build box that scale-down paused
// stays paused.
func (m *Manager) vmSettings(pool *config.Pool, verdict hostload.Verdict, name string) (guest.Settings, error) {
	s, err := m.settings(pool, verdict)
	if err == nil && name != "" && m.isStopPaused(pool, name) && !s.Paused {
		s.Paused = true
	}
	return s, err
}

func (m *Manager) isStopPaused(pool *config.Pool, name string) bool {
	if pool.Kind != config.KindBuildbox {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.stopPaused[name]
	return ok
}

func (m *Manager) authorizedKeys(pool *config.Pool) (string, error) {
	keyPath, err := m.Store.ClientKey()
	if err != nil {
		return "", err
	}
	own, err := state.PublicKey(keyPath)
	if err != nil {
		return "", err
	}
	lines := []string{own}
	for _, k := range pool.Buildbox.AuthorizedKeys {
		k = strings.TrimSpace(k)
		if strings.HasPrefix(k, "ssh-") || strings.HasPrefix(k, "ecdsa-") || strings.HasPrefix(k, "sk-") {
			lines = append(lines, k)
			continue
		}
		b, err := os.ReadFile(config.ExpandHome(k))
		if err != nil {
			return "", fmt.Errorf("pool %s: cannot read authorized key file %s: %w", pool.Name, k, err)
		}
		for _, ln := range strings.Split(string(b), "\n") {
			if ln = strings.TrimSpace(ln); ln != "" && !strings.HasPrefix(ln, "#") {
				lines = append(lines, ln)
			}
		}
	}
	return strings.Join(lines, "\n"), nil
}

// trustHostKey tells backends whose control channel pins SSH host keys (such
// as Lima) about the host key that packmule installs in a build box.
func (m *Manager) trustHostKey(pool *config.Pool, name string, pin bool) {
	if pool.Kind != config.KindBuildbox {
		return
	}
	truster, ok := m.VM.(vm.HostKeyTruster)
	if !ok {
		return
	}
	m.mu.Lock()
	already := m.pinnedKeys[name]
	m.mu.Unlock()
	if already {
		return
	}
	_, pub, err := m.Store.HostKey(pool.Name)
	if err == nil {
		err = truster.TrustHostKey(name, pub, pin)
	}
	if err != nil {
		m.Log.Printf("%s: cannot add its host key to Lima's known_hosts: %v", name, err)
		return
	}
	if pin {
		m.mu.Lock()
		m.pinnedKeys[name] = true
		m.mu.Unlock()
	}
}

func (m *Manager) clearPinnedKey(name string) {
	m.mu.Lock()
	delete(m.pinnedKeys, name)
	m.mu.Unlock()
}

// syncGuest installs the guest scripts if they are old and writes the settings.
// observedVersion is the version reported by a recent status check, or "" if unknown.
func (m *Manager) syncGuest(ctx context.Context, pool *config.Pool, name string, verdict hostload.Verdict, observedVersion string) error {
	m.trustHostKey(pool, name, false)
	if observedVersion != guest.Version {
		out, err := m.VM.Shell(ctx, name, nil, "sudo", guest.GuestPath, "version")
		if err != nil || strings.TrimSpace(string(out)) != guest.Version {
			if _, err := m.VM.Shell(ctx, name, strings.NewReader(guest.InstallScript()), "sudo", "bash", "-s"); err != nil {
				return fmt.Errorf("cannot install the packmule scripts: %w", err)
			}
		}
	}
	s, err := m.vmSettings(pool, verdict, name)
	if err != nil {
		return err
	}
	input, hash := guest.ConfigureInput(s)
	if _, err := m.VM.Shell(ctx, name, bytes.NewReader(input), "sudo", guest.GuestPath, "configure", hash); err != nil {
		return fmt.Errorf("cannot write the VM settings: %w", err)
	}
	// The VM now shows the build box host key, so SSH-based backends must check
	// that key when starting the VM again.
	m.trustHostKey(pool, name, true)
	return nil
}

func (m *Manager) noteQuickExits(vm string, st *guest.Status) {
	now := m.Now()
	for _, s := range st.SlotStates {
		if s.Listener || s.Ran || s.Started == 0 {
			continue
		}
		started := time.Unix(s.Started, 0)
		if now.Sub(started) < 90*time.Second {
			key := slotKey(vm, s.Number)
			m.mu.Lock()
			if _, ok := m.backoff[key]; !ok {
				m.backoff[key] = started.Add(5 * time.Minute)
				m.Log.Printf("%s: the runner in slot %d stopped within 90 seconds without a job. The slot waits 5 minutes. See `packmule logs %s %d`.", vm, s.Number, vm, s.Number)
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) inBackoff(vm string, slot int) bool {
	key := slotKey(vm, slot)
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.backoff[key]
	if !ok {
		return false
	}
	if m.Now().After(until) {
		delete(m.backoff, key)
		return false
	}
	return true
}

func (m *Manager) runnerBlock(ctx context.Context, pool *config.Pool) string {
	if m.GH == nil {
		return "no GitHub client is set up"
	}
	if pool.Runner.AllowPublicRepos {
		return ""
	}
	var blocks []string
	for _, repo := range pool.Runner.QueueRepos() {
		m.mu.Lock()
		c, ok := m.repoChecks[repo]
		m.mu.Unlock()
		if !ok || m.Now().Sub(c.at) > time.Hour || (c.block != "" && m.Now().Sub(c.at) > time.Minute) {
			c = repoCheck{at: m.Now()}
			r, err := m.GH.Repo(ctx, repo)
			switch {
			case err != nil:
				c.block = fmt.Sprintf("cannot check that %s is private: %v", repo, err)
			case !r.Private:
				c.block = fmt.Sprintf("%s is public, so anyone could run code on this machine with a pull request. Set runner.allow_public_repos: true only if you accept that", repo)
			}
			m.mu.Lock()
			m.repoChecks[repo] = c
			m.mu.Unlock()
		}
		if c.block != "" {
			blocks = append(blocks, c.block)
		}
	}
	return strings.Join(blocks, "; ")
}

func (m *Manager) queued(ctx context.Context, pool *config.Pool) int {
	total := 0
	for _, repo := range pool.Runner.QueueRepos() {
		jobs, err := m.GH.QueuedJobs(ctx, repo, 20)
		if err != nil {
			m.Log.Printf("pool %s: cannot read the job queue of %s: %v", pool.Name, repo, err)
			continue
		}
		for _, j := range jobs {
			if github.MatchesLabels(j.Labels, pool.Runner.Labels) {
				total++
			}
		}
	}
	return total
}

// RunnerPrefix starts the names of the runners of a pool on this host.
func RunnerPrefix(host, pool string) string { return host + "-" + pool + "-" }

func runnerName(host, pool string, n, slot int, now time.Time) string {
	name := fmt.Sprintf("%s%d-%d-%d", RunnerPrefix(host, pool), n, slot, now.Unix())
	if len(name) > 64 {
		name = name[len(name)-64:]
	}
	return name
}

func (m *Manager) pruneRunners(ctx context.Context, pool *config.Pool) {
	m.mu.Lock()
	last := m.lastPrune[pool.Name]
	if m.Now().Sub(last) < time.Minute {
		m.mu.Unlock()
		return
	}
	m.lastPrune[pool.Name] = m.Now()
	m.mu.Unlock()
	scope := pool.Runner.Scope()
	runners, err := m.GH.ListRunners(ctx, scope)
	if err != nil {
		m.Log.Printf("pool %s: cannot list runners: %v", pool.Name, err)
		return
	}
	prefix := RunnerPrefix(m.Cfg.Host.Name, pool.Name)
	cutoff := m.Now().Add(-10 * time.Minute).Unix()
	for _, r := range runners {
		if !strings.HasPrefix(r.Name, prefix) || r.Status != "offline" || r.Busy {
			continue
		}
		parts := strings.Split(r.Name, "-")
		ts, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		if err != nil || ts > cutoff {
			continue
		}
		if err := m.GH.DeleteRunner(ctx, scope, r.ID); err == nil {
			m.Log.Printf("pool %s: removed offline runner %s", pool.Name, r.Name)
		}
	}
}

func (m *Manager) updateRunners(ctx context.Context, pool *config.Pool, views []VMView) {
	want := pool.Runner.Version
	if want == "latest" {
		m.mu.Lock()
		stale := m.Now().Sub(m.versionAt) > 24*time.Hour
		m.mu.Unlock()
		if stale {
			v, err := m.GH.LatestRunnerVersion(ctx)
			m.mu.Lock()
			m.versionAt = m.Now()
			if err == nil && v != "" {
				m.latestVer = v
			}
			m.mu.Unlock()
			if err != nil {
				m.Log.Printf("cannot read the latest GitHub runner version: %v", err)
			}
		}
		m.mu.Lock()
		want = m.latestVer
		m.mu.Unlock()
	}
	if want == "" {
		return
	}
	for _, v := range views {
		if v.Guest == nil || v.Guest.RunnerVersion == want || v.Guest.RunnerVersion == "none" {
			continue
		}
		m.mu.Lock()
		if m.updating[v.Name] {
			m.mu.Unlock()
			continue
		}
		m.updating[v.Name] = true
		m.mu.Unlock()
		name := v.Name
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer func() { m.mu.Lock(); delete(m.updating, name); m.mu.Unlock() }()
			if _, err := m.VM.Shell(ctx, name, nil, "sudo", guest.GuestPath, "runner-update", want); err != nil {
				m.Log.Printf("%s: cannot update the GitHub runner to %s: %v", name, want, err)
				return
			}
			m.Log.Printf("%s: GitHub runner is now %s; new jobs use it", name, want)
		}()
	}
}

func (m *Manager) apply(ctx context.Context, pool *config.Pool, plan Plan, views []VMView, verdict hostload.Verdict) {
	byName := map[string]VMView{}
	for _, v := range views {
		byName[v.Name] = v
	}
	m.mu.Lock()
	for _, name := range slices.Concat(plan.Stop, plan.Delete) {
		delete(m.stopPaused, name)
	}
	m.mu.Unlock()
	for _, name := range plan.Delete {
		v := byName[name]
		m.long(ctx, name, "delete", func(ctx context.Context) error {
			if err := m.removeIdleRunners(ctx, pool, v); err != nil {
				return err
			}
			if v.Status == vm.StatusBroken {
				// Keep backend logs: the delete removes them.
				m.saveLogs(ctx, name)
			}
			m.Log.Printf("%s: deleting", name)
			m.clearPinnedKey(name)
			m.mu.Lock()
			delete(m.brokenStopped, name)
			m.mu.Unlock()
			return m.deleteVM(ctx, name, v.Status, v.CacheDisk != "" && v.Guest != nil)
		})
	}
	for _, ref := range plan.Drain {
		s, _ := byName[ref.VM].Guest.Slot(ref.Slot)
		why := "slots_when_active"
		if !verdict.Allow {
			why = "host busy"
		}
		if m.teardownIdleSlot(ctx, pool.Runner.Scope(), views, ref.VM, ref.Slot, s.RunnerID, why) {
			if !verdict.Allow {
				m.Log.Printf("%s: slot %d: removed the idle runner because the host takes no new work (%s)", ref.VM, ref.Slot, verdict.Reason)
			} else {
				m.Log.Printf("%s: slot %d: removed the idle runner while the owner uses the host", ref.VM, ref.Slot)
			}
		}
	}
	for _, name := range plan.Stop {
		v := byName[name]
		m.long(ctx, name, "stop", func(ctx context.Context) error {
			if err := m.removeIdleRunners(ctx, pool, v); err != nil {
				return err
			}
			m.Log.Printf("%s: stopping", name)
			if v.Status == vm.StatusBroken {
				m.mu.Lock()
				m.brokenStopped[name] = true
				m.mu.Unlock()
				// Lima refuses a plain stop of a Broken VM.
				return m.VM.ForceStop(ctx, name)
			}
			return m.VM.Stop(ctx, name)
		})
	}
	for _, name := range plan.Start {
		m.long(ctx, name, "start", func(ctx context.Context) error {
			if _, n, ok := vmspec.ParseVMName(name); ok {
				if err := m.ensureCacheDisk(ctx, pool, n); err != nil {
					return err
				}
			}
			m.Log.Printf("%s: starting", name)
			// A stopped build box was configured before, so it shows the
			// build box host key.
			m.clearPinnedKey(name)
			m.trustHostKey(pool, name, true)
			if err := m.startVM(ctx, pool, name); err != nil {
				return err
			}
			// Lima writes known_hosts when it starts a VM for the first time,
			// so the pin above may have had no file to change.
			m.clearPinnedKey(name)
			return m.syncGuest(ctx, pool, name, verdict, "")
		})
	}
	for _, name := range plan.Restart {
		addr := buildboxAddr(m.Cfg != nil && m.Cfg.IsIncus(), pool, name, byName[name].Address)
		m.long(ctx, name, "restart", func(ctx context.Context) error {
			m.Log.Printf("%s: its port %s has refused connections for %.0f minutes; restarting it", name, addr, portClosedAfter.Minutes())
			if err := m.VM.Stop(ctx, name); err != nil {
				m.Log.Printf("%s: %v; stopping it with --force", name, err)
				if err := m.VM.ForceStop(ctx, name); err != nil {
					return err
				}
			}
			// The start opens the port again: count from zero.
			m.mu.Lock()
			delete(m.portClosedAt, name)
			m.mu.Unlock()
			m.clearPinnedKey(name)
			m.trustHostKey(pool, name, true)
			if err := m.startVM(ctx, pool, name); err != nil {
				return err
			}
			m.clearPinnedKey(name)
			return m.syncGuest(ctx, pool, name, verdict, "")
		})
	}
	for _, n := range plan.Create {
		name := vmspec.VMName(pool.Name, n)
		if !m.Foreground && m.vmCreateInBackoff(name) {
			continue
		}
		n := n
		m.long(ctx, name, "create", func(ctx context.Context) error {
			return m.create(ctx, pool, n, verdict)
		})
	}
	for _, name := range plan.Recycle {
		v := byName[name]
		_, n, _ := vmspec.ParseVMName(name)
		m.long(ctx, name, "recycle", func(ctx context.Context) error {
			m.Log.Printf("%s: its job finished; replacing the VM with a fresh one", name)
			m.clearPinnedKey(name)
			if err := m.deleteVM(ctx, name, v.Status, v.CacheDisk != "" && v.Guest != nil); err != nil {
				return err
			}
			return m.create(ctx, pool, n, verdict)
		})
	}
	for vm, paused := range plan.Pause {
		s, err := m.settings(pool, verdict)
		if err != nil {
			m.Log.Printf("%s: %v", vm, err)
			continue
		}
		s.Paused = paused
		if g := byName[vm].Guest; g == nil || g.Version != guest.Version {
			// A guest whose scripts could not be updated refuses newer keys.
			s.PauseReason = ""
			s.JobMemory = 0
		} else if !paused {
			s.PauseReason = ""
		}
		input, hash := guest.ConfigureInput(s)
		if _, err := m.VM.Shell(ctx, vm, bytes.NewReader(input), "sudo", guest.GuestPath, "configure", hash); err != nil {
			m.Log.Printf("%s: cannot change the paused flag: %v", vm, err)
			m.mu.Lock()
			m.buildboxPauseDirty = true
			m.mu.Unlock()
			continue
		}
		m.mu.Lock()
		if paused && verdict.Allow {
			// Scale-down: the box stops at the next pass if it stays idle.
			if _, ok := m.stopPaused[vm]; !ok {
				m.stopPaused[vm] = m.Now()
			}
			m.Log.Printf("%s: idle for %s; it takes no new job now and stops at the next pass", vm, pool.IdleTimeout.D())
		} else if !paused {
			delete(m.stopPaused, vm)
		}
		m.mu.Unlock()
	}
	for _, ref := range plan.Fill {
		if err := m.startRunner(ctx, pool, ref); err != nil {
			m.Log.Printf("%s: slot %d: %v", ref.VM, ref.Slot, err)
			m.putSlotBackoff(ref.VM, ref.Slot, 2*time.Minute)
		}
	}
}

// long runs a slow action on a VM, in the background unless Wait is set.
func (m *Manager) long(ctx context.Context, vm, action string, fn func(context.Context) error) {
	m.mu.Lock()
	if _, busy := m.inflight[vm]; busy {
		m.mu.Unlock()
		return
	}
	m.inflight[vm] = action
	m.mu.Unlock()
	run := func() {
		defer func() {
			m.mu.Lock()
			delete(m.inflight, vm)
			m.mu.Unlock()
			m.signalWake()
		}()
		if err := fn(ctx); err != nil {
			m.Log.Printf("%s: %s failed: %v", vm, action, err)
		}
	}
	if m.Wait {
		run()
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		run()
	}()
}

// deleteRunner removes a runner from GitHub, ignoring 404 (already gone).
func (m *Manager) deleteRunner(ctx context.Context, scope string, runnerID int64) error {
	if runnerID == 0 || m.GH == nil {
		return nil
	}
	err := m.GH.DeleteRunner(ctx, scope, runnerID)
	var apiErr *github.APIError
	if errors.As(err, &apiErr) && apiErr.Status == 404 {
		return nil
	}
	return err
}

func (m *Manager) removeIdleRunners(ctx context.Context, pool *config.Pool, v VMView) error {
	if pool.Kind != config.KindRunner || v.Guest == nil || m.GH == nil {
		return nil
	}
	scope := pool.Runner.Scope()
	for _, s := range v.Guest.SlotStates {
		if s.RunnerID == 0 || !s.Listener {
			continue
		}
		if s.Worker {
			return fmt.Errorf("slot %d runs a job; leaving the VM alone", s.Number)
		}
		if err := m.deleteRunner(ctx, scope, s.RunnerID); err != nil {
			return fmt.Errorf("cannot remove the idle runner of slot %d (it may have just taken a job): %w", s.Number, err)
		}
	}
	return nil
}

// RemoveVM deletes one packmule VM. For a runner VM it first removes the idle
// runners from GitHub, and it refuses while a slot runs a job. When insts is
// non-nil, it is used instead of calling Lima.List again.
func (m *Manager) RemoveVM(ctx context.Context, name string, insts []vm.Instance) error {
	m.init()
	if insts == nil {
		var err error
		insts, err = m.VM.List(ctx)
		if err != nil {
			return err
		}
	}
	var vmStatus string
	var hasCacheDisk bool
	for _, in := range insts {
		if in.Name == name {
			vmStatus = in.Status
			hasCacheDisk = in.Meta(vmspec.ParamCacheDisk) != ""
			break
		}
	}
	responsive := true
	if poolName, _, ok := vmspec.ParseVMName(name); ok {
		if pool, ok := m.Cfg.Pool(poolName); ok && pool.Kind == config.KindRunner && vmStatus == vm.StatusRunning {
			st, err := m.guestStatus(ctx, name)
			if err != nil {
				responsive = false
			} else if err := m.removeIdleRunners(ctx, pool, VMView{Name: name, Guest: &st}); err != nil {
				return err
			}
		}
	}
	if strings.HasSuffix(name, "-base") {
		pool := strings.TrimSuffix(strings.TrimPrefix(name, vmspec.Prefix), "-base")
		matches, _ := filepath.Glob(filepath.Join(m.Store.Dir, "bases", pool+".*.ok"))
		for _, f := range matches {
			_ = os.Remove(f)
		}
	}
	m.clearPinnedKey(name)
	return m.deleteVM(ctx, name, vmStatus, hasCacheDisk && responsive)
}

// deleteVM removes a VM. When a running, responsive VM has a persistent cache
// disk, it stops the VM gracefully first so the guest flushes and unmounts the
// cache filesystem instead of taking a forced stop.
func (m *Manager) deleteVM(ctx context.Context, name, status string, graceful bool) error {
	if graceful && status == vm.StatusRunning {
		if err := m.VM.Stop(ctx, name); err != nil {
			m.Log.Printf("%s: graceful stop before delete failed (%v); deleting with --force", name, err)
		}
	}
	return m.VM.Delete(ctx, name)
}

// ensureCacheDisk makes sure the persistent cache disk/volume for VM n of pool
// exists, has no stale lock, and is at least pool.CacheDiskSize().
func (m *Manager) ensureCacheDisk(ctx context.Context, pool *config.Pool, n int) error {
	diskName := vmspec.CacheDiskFor(pool, n)
	if diskName == "" {
		return nil
	}
	vmName := vmspec.VMName(pool.Name, n)
	disks, err := m.VM.ListDisks(ctx)
	if err != nil {
		return err
	}
	var found *vm.Disk
	for i := range disks {
		if disks[i].Name == diskName {
			found = &disks[i]
			break
		}
	}
	if found == nil {
		m.Log.Printf("%s: creating %s cache disk %s", vmName, pool.CacheDiskSize(), diskName)
		return m.VM.CreateDisk(ctx, diskName, pool.CacheDiskSize())
	}
	if found.Instance != "" {
		insts, err := m.VM.List(ctx)
		if err != nil {
			return err
		}
		for _, in := range insts {
			if in.Name == found.Instance && (in.Status == vm.StatusRunning || in.DriverPID > 0) {
				return fmt.Errorf("cache disk %s is still attached to VM %s (%s)", diskName, in.Name, in.Status)
			}
		}
		if unlocker, ok := m.VM.(vm.DiskUnlocker); ok {
			m.Log.Printf("%s: unlocking stale cache disk %s (was attached to %s)", vmName, diskName, found.Instance)
			if err := unlocker.UnlockDisk(ctx, diskName); err != nil {
				return err
			}
		}
	}
	// CreateDisk and ResizeDisk pass whole MiB, so compare on the same boundary.
	wantBytes := pool.CacheDiskSize().MiB() * int64(config.MiB)
	if found.Size < wantBytes {
		m.Log.Printf("%s: growing cache disk %s from %s to %s", vmName, diskName, config.Size(found.Size), pool.CacheDiskSize())
		if err := m.VM.ResizeDisk(ctx, diskName, pool.CacheDiskSize()); err != nil {
			return err
		}
	}
	return nil
}

const vmCreateBackoff = 2 * time.Minute

func (m *Manager) vmCreateInBackoff(name string) bool {
	m.mu.Lock()
	failedAt, ok := m.vmCreateFail[name]
	m.mu.Unlock()
	if !ok {
		return false
	}
	if m.Now().Sub(failedAt) >= vmCreateBackoff {
		m.mu.Lock()
		delete(m.vmCreateFail, name)
		m.mu.Unlock()
		return false
	}
	return true
}

func (m *Manager) markVMCreateFailed(name string) {
	m.mu.Lock()
	m.vmCreateFail[name] = m.Now()
	m.mu.Unlock()
}

func (m *Manager) baseLock(pool string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.baseLocks[pool]
	if !ok {
		l = &sync.Mutex{}
		m.baseLocks[pool] = l
	}
	return l
}

// BaseBuildLock is the state lock held for the full lifetime of a pool's base
// image build (create, start/provision, stop, and marker write).
func BaseBuildLock(pool string) string { return "base-" + pool }

func (m *Manager) baseMarker(pool, spec string) string {
	return baseMarkerPath(m.Store.Dir, pool, spec)
}

func baseMarkerPath(stateDir, pool, spec string) string {
	return filepath.Join(stateDir, "bases", pool+"."+spec+".ok")
}

func (m *Manager) baseValid(pool, spec string, base *vm.Instance) bool {
	if base == nil || base.Meta(vmspec.ParamSpec) != spec {
		return false
	}
	_, err := os.Stat(m.baseMarker(pool, spec))
	return err == nil
}

func (m *Manager) provisionGrace() time.Duration {
	if m.Cfg != nil && m.Cfg.StartTimeout() > 0 {
		return m.Cfg.StartTimeout()
	}
	return defaultProvisionGrace
}

// tryBaseBuildLock acquires the cross-process base build lock for pool,
// retrying briefly when another packmule process (such as packmule status or
// Pass) holds a momentary shared probe lock via Store.Locked.
func (m *Manager) tryBaseBuildLock(ctx context.Context, pool string) (*state.Lock, bool, error) {
	if m.Store == nil || m.Store.Dir == "" {
		return nil, true, nil
	}
	const (
		tries = 5
		retry = 20 * time.Millisecond
	)
	name := BaseBuildLock(pool)
	for try := 0; ; try++ {
		lock, ok, err := m.Store.TryLock(name)
		if err != nil || ok || try == tries-1 {
			return lock, ok, err
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(retry):
		}
	}
}

// cleanupLeftoverBases stops or deletes any pool base VM left running, broken,
// or half-provisioned by an earlier agent restart, SIGKILL, or host reboot,
// whenever no base build is currently in progress. Returns a refreshed instance
// list if any base VM was changed.
func (m *Manager) cleanupLeftoverBases(ctx context.Context, insts []vm.Instance) ([]vm.Instance, error) {
	m.mu.Lock()
	inflight := make(map[string]string, len(m.inflight)+len(m.listedInflight))
	for k, v := range m.listedInflight {
		inflight[k] = v
	}
	for k, v := range m.inflight {
		inflight[k] = v
	}
	m.mu.Unlock()

	stateDir := ""
	if m.Store != nil {
		stateDir = m.Store.Dir
	}
	changed := false
	for i := range m.Cfg.Pools {
		pool := &m.Cfg.Pools[i]
		_, base := poolInstances(pool.Name, insts)
		if base == nil {
			continue
		}
		if inflight[base.Name] != "" || hasInflightPoolCreate(inflight, pool.Name) || m.baseBuilding(base) {
			continue
		}
		spec, err := m.specHash(pool)
		if err != nil {
			continue
		}
		if _, preLeftover := BaseStatus(stateDir, pool.Name, spec, base, false); preLeftover == nil {
			continue
		}
		lock := m.baseLock(pool.Name)
		if !lock.TryLock() {
			continue
		}
		func() {
			defer lock.Unlock()
			buildLock, ok, err := m.tryBaseBuildLock(ctx, pool.Name)
			if err != nil || !ok {
				return
			}
			if buildLock != nil {
				defer buildLock.Release()
			}
			// Re-check StartLock now that we hold BaseBuildLock.
			if m.Store != nil && m.Store.Dir != "" {
				if locked, _ := m.Store.Locked(vm.StartLock(base.Name)); locked {
					return
				}
			}
			// Re-list under the lock so a concurrent packmule CLI that just
			// finished building the base is never mistaken for a leftover.
			freshInsts, err := m.VM.List(ctx)
			if err != nil {
				return
			}
			_, curBase := poolInstances(pool.Name, freshInsts)
			if curBase == nil {
				return
			}
			_, leftover := BaseStatus(stateDir, pool.Name, spec, curBase, false)
			if leftover == nil {
				return
			}
			if m.baseValid(pool.Name, spec, curBase) && (curBase.Status == vm.StatusRunning || curBase.DriverPID > 0) {
				m.Log.Printf("%s: stopping leftover running base image VM", curBase.Name)
				if err := m.VM.Stop(ctx, curBase.Name); err != nil {
					m.Log.Printf("%s: stop failed (%v); forcing stop", curBase.Name, err)
					if ferr := m.VM.ForceStop(ctx, curBase.Name); ferr != nil {
						m.Log.Printf("%s: cannot stop leftover base image VM: %v", curBase.Name, ferr)
						return
					}
				}
				changed = true
				return
			}
			m.Log.Printf("%s: deleting leftover base image VM (%s)", curBase.Name, leftover.Reason)
			if baseSpec := curBase.Meta(vmspec.ParamSpec); baseSpec != "" {
				_ = os.Remove(m.baseMarker(pool.Name, baseSpec))
			}
			_ = os.Remove(m.baseMarker(pool.Name, spec))
			if err := m.VM.Delete(ctx, curBase.Name); err != nil {
				m.Log.Printf("%s: cannot delete leftover base image VM: %v", curBase.Name, err)
				return
			}
			changed = true
		}()
	}
	if !changed {
		return insts, nil
	}
	return m.VM.List(ctx)
}

func (m *Manager) baseBackoffAge(pool string) (time.Duration, bool) {
	m.mu.Lock()
	failedAt, ok := m.baseFail[pool]
	m.mu.Unlock()
	if !ok {
		return 0, false
	}
	age := m.Now().Sub(failedAt)
	return age, age < 10*time.Minute
}

// ensureBase builds the base image VM of a pool if it is missing or old. The
// caller holds the base lock.
func (m *Manager) ensureBase(ctx context.Context, pool *config.Pool) error {
	m.init()
	buildLock, ok, err := m.tryBaseBuildLock(ctx, pool.Name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("base image of pool %s is already being built by another packmule process", pool.Name)
	}
	if buildLock != nil {
		defer buildLock.Release()
	}
	spec, err := m.specHash(pool)
	if err != nil {
		return err
	}
	name := vmspec.BaseName(pool.Name)
	insts, err := m.VM.List(ctx)
	if err != nil {
		return err
	}
	_, base := poolInstances(pool.Name, insts)
	marker := m.baseMarker(pool.Name, spec)
	if base != nil {
		good := m.baseValid(pool.Name, spec, base)
		switch {
		case good && base.Status == vm.StatusStopped && base.DriverPID == 0:
			return nil
		case good && (base.Status == vm.StatusRunning || base.DriverPID > 0):
			if err := m.VM.Stop(ctx, name); err != nil {
				if ctx.Err() != nil {
					return err
				}
				m.Log.Printf("%s: stop failed (%v); forcing stop", name, err)
				return m.VM.ForceStop(ctx, name)
			}
			return nil
		default:
			m.Log.Printf("%s: deleting the old base image", name)
			if err := m.VM.Delete(ctx, name); err != nil {
				return err
			}
		}
	}
	if age, inBackoff := m.baseBackoffAge(pool.Name); inBackoff {
		return fmt.Errorf("building the base image failed %s ago; the next try is after 10 minutes", age.Round(time.Second))
	}
	// A base of this spec built before may have left its marker: it must
	// not make this build look ready before it ends.
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cleanupBase := func() {
		// Use a fresh context so agent shutdown (SIGTERM) still deletes the
		// half-provisioned base VM instead of leaving it running.
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if derr := m.VM.Delete(cleanCtx, name); derr != nil && !strings.Contains(strings.ToLower(derr.Error()), "not found") {
			m.Log.Printf("%s: cleanup delete failed: %v", name, derr)
		}
	}
	m.Log.Printf("%s: building the base image for pool %s. The first build downloads an OS image and packages, which can take several minutes.", name, pool.Name)
	if err := m.VM.CreateBase(ctx, name, vm.BaseSpec{Config: m.Cfg, Pool: pool}); err != nil {
		if ctx.Err() == nil {
			m.markBaseFailed(pool.Name)
		}
		cleanupBase()
		return err
	}
	if err := m.startVM(ctx, pool, name); err != nil {
		detail := ""
		if ctx.Err() == nil {
			detail = m.provisionError(ctx, name)
			m.markBaseFailed(pool.Name)
		}
		cleanupBase()
		return fmt.Errorf("provisioning the base image failed: %v%s", err, detail)
	}
	if err := m.VM.Stop(ctx, name); err != nil {
		if ctx.Err() == nil {
			m.markBaseFailed(pool.Name)
		}
		cleanupBase()
		return err
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(marker, []byte(m.Now().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.baseFail, pool.Name)
	m.mu.Unlock()
	m.Log.Printf("%s: base image is ready", name)
	return nil
}

func (m *Manager) markBaseFailed(pool string) {
	m.mu.Lock()
	m.baseFail[pool] = m.Now()
	m.mu.Unlock()
}

func (m *Manager) provisionError(ctx context.Context, name string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, _ := m.VM.Shell(ctx, name, nil, "sudo", "sh", "-c", "cat /run/packmule/failed 2>/dev/null; if [ -f /etc/systemd/system/packmule-boot.service ]; then journalctl -u packmule-boot.service -n 20 --no-pager 2>/dev/null; else tail -n 15 /var/log/cloud-init-output.log 2>/dev/null; fi")
	s := strings.TrimSpace(string(out))
	if s == "" {
		return ""
	}
	return "\n    " + strings.ReplaceAll(s, "\n", "\n    ")
}

func (m *Manager) create(ctx context.Context, pool *config.Pool, n int, verdict hostload.Verdict) error {
	m.init()
	name := vmspec.VMName(pool.Name, n)
	m.clearPinnedKey(name)
	if err := m.ensureCacheDisk(ctx, pool, n); err != nil {
		return err
	}
	lock := m.baseLock(pool.Name)
	lock.Lock()
	err := m.ensureBase(ctx, pool)
	if err == nil {
		m.Log.Printf("%s: creating from the base image", name)
		err = m.VM.Clone(ctx, vmspec.BaseName(pool.Name), name, vm.CloneSpec{Config: m.Cfg, Pool: pool, N: n})
	}
	lock.Unlock()
	if err != nil {
		return err
	}
	m.Log.Printf("%s: starting", name)
	if err := m.startVM(ctx, pool, name); err != nil {
		if ctx.Err() != nil {
			// On agent shutdown (SIGTERM), delete the half-provisioned VM with
			// a fresh timeout context and do not record a failure backoff.
			cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if derr := m.VM.Delete(cleanCtx, name); derr != nil && !strings.Contains(strings.ToLower(derr.Error()), "not found") {
				m.Log.Printf("%s: cleanup delete failed: %v", name, derr)
			}
			return err
		}
		var be *vm.BootError
		if !errors.As(err, &be) {
			// A provisioning failure (for example a cache disk that did not
			// mount or Docker failing to start) leaves the VM Running with
			// ready=0, which would wedge the pool if kept. Delete it and back
			// off before trying again.
			detail := m.provisionError(ctx, name)
			m.saveLogs(ctx, name)
			m.markVMCreateFailed(name)
			_ = m.VM.Delete(ctx, name)
			return fmt.Errorf("%v%s", err, detail)
		}
		m.markVMCreateFailed(name)
		return err
	}
	if err := m.syncGuest(ctx, pool, name, verdict, ""); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.vmCreateFail, name)
	m.mu.Unlock()
	m.Log.Printf("%s: ready", name)
	return nil
}

func (m *Manager) startRunner(ctx context.Context, pool *config.Pool, ref SlotRef) error {
	_, _, err := m.startRunnerWithLabels(ctx, pool, ref, pool.Runner.Labels)
	return err
}

func (m *Manager) startRunnerWithLabels(ctx context.Context, pool *config.Pool, ref SlotRef, labels []string) (int64, string, error) {
	_, n, _ := vmspec.ParseVMName(ref.VM)
	name := runnerName(m.Cfg.Host.Name, pool.Name, n, ref.Slot, m.Now())
	scope := pool.Runner.Scope()
	jit, err := m.GH.GenerateJITConfig(ctx, scope, name, labels, pool.Runner.Group, "_work")
	if err != nil {
		return 0, "", fmt.Errorf("cannot register a runner: %w", err)
	}
	stdin := strings.NewReader(jit.EncodedJITConfig + "\n")
	if _, err := m.VM.Shell(ctx, ref.VM, stdin, "sudo", guest.GuestPath, "slot-start", strconv.Itoa(ref.Slot), strconv.FormatInt(jit.Runner.ID, 10)); err != nil {
		if derr := m.GH.DeleteRunner(ctx, scope, jit.Runner.ID); derr != nil {
			m.Log.Printf("%s: cannot remove runner %s after it failed to start: %v", ref.VM, name, derr)
		}
		return 0, "", fmt.Errorf("cannot start the runner: %w", err)
	}
	m.Log.Printf("%s: slot %d: runner %s is waiting for a job", ref.VM, ref.Slot, name)
	return jit.Runner.ID, name, nil
}

// forgetGone drops the state of VMs that no longer exist, for example after
// a pool was removed from the config.
func (m *Manager) forgetGone(insts []vm.Instance) {
	have := make(map[string]bool, len(insts))
	for _, in := range insts {
		have[in.Name] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name := range m.vmBusy {
		if !have[name] {
			delete(m.vmBusy, name)
		}
	}
	for name := range m.stopPaused {
		if !have[name] {
			delete(m.stopPaused, name)
		}
	}
	for name := range m.brokenAt {
		if !have[name] {
			delete(m.brokenAt, name)
		}
	}
	for name := range m.brokenStopped {
		if !have[name] {
			delete(m.brokenStopped, name)
		}
	}
	for name := range m.portClosedAt {
		if !have[name] {
			delete(m.portClosedAt, name)
		}
	}
	for name := range m.unreadyAt {
		if !have[name] {
			delete(m.unreadyAt, name)
		}
	}
	for key := range m.cleanRetry {
		if vm, _, _ := strings.Cut(key, "/"); !have[vm] {
			delete(m.cleanRetry, key)
		}
	}
	for name := range m.diskSet {
		if !have[name] {
			delete(m.diskSet, name)
			delete(m.diskErr, name)
		}
	}
	for name := range m.diskSynced {
		if !have[name] {
			delete(m.diskSynced, name)
		}
	}
	running := map[string]bool{}
	for _, in := range insts {
		if in.Status == vm.StatusRunning {
			running[in.Name] = true
		}
	}
	for name := range m.balloonState {
		if !running[name] {
			delete(m.balloonState, name)
			delete(m.lastReclaim, name)
			delete(m.reclaimDoneIdle, name)
			delete(m.lastReclaimRSS, name)
			delete(m.busyReclaimRSS, name)
		}
	}
	for name := range m.lastReclaim {
		if !running[name] {
			delete(m.lastReclaim, name)
			delete(m.reclaimDoneIdle, name)
			delete(m.lastReclaimRSS, name)
			delete(m.busyReclaimRSS, name)
		}
	}
}

// awdlOnAfter is how long no job must run before awdl0 goes on again.
const awdlOnAfter = 2 * time.Minute

// syncAWDL turns awdl0 off while a job runs in any VM of this host and on
// again when none does, if host.awdl_off_while_busy is set. It turns the
// interface on only if it turned it off.
func (m *Manager) syncAWDL(ctx context.Context) {
	if !m.Cfg.Host.AWDLOffWhileBusy || runtime.GOOS != "darwin" && m.AWDL == nil {
		// The option may have been turned off while awdl0 was off.
		m.RestoreAWDL(ctx)
		return
	}
	m.mu.Lock()
	busy := false
	for _, b := range m.vmBusy {
		busy = busy || b
	}
	if busy {
		m.lastJobAt = m.Now()
	}
	down := m.awdlDown
	// Short gaps between jobs keep awdl0 off, so it does not flap.
	wait := !busy && m.Now().Sub(m.lastJobAt) < awdlOnAfter
	m.mu.Unlock()
	if busy == down || wait {
		return
	}
	if err := m.setAWDL(ctx, !busy); err != nil {
		m.mu.Lock()
		failed := m.awdlFailed
		m.awdlFailed = true
		m.mu.Unlock()
		if !failed {
			m.Log.Printf("cannot turn AirDrop (awdl0) %s: %v. host.awdl_off_while_busy needs a sudoers rule for /sbin/ifconfig awdl0 down and up", onOff(!busy), err)
		}
		return
	}
	m.mu.Lock()
	m.awdlDown, m.awdlFailed = busy, false
	m.mu.Unlock()
	if busy {
		m.Log.Printf("a job runs: turned AirDrop (awdl0) off")
	} else {
		m.Log.Printf("no job runs: turned AirDrop (awdl0) on again")
	}
}

// RestoreAWDL turns awdl0 on again if the agent turned it off. The agent calls
// it when it stops.
func (m *Manager) RestoreAWDL(ctx context.Context) {
	m.mu.Lock()
	down := m.awdlDown
	m.mu.Unlock()
	if !down {
		return
	}
	if err := m.setAWDL(ctx, true); err != nil {
		m.Log.Printf("cannot turn AirDrop (awdl0) on again: %v", err)
		return
	}
	m.mu.Lock()
	m.awdlDown = false
	m.mu.Unlock()
	m.Log.Printf("turned AirDrop (awdl0) on again")
}

func (m *Manager) setAWDL(ctx context.Context, up bool) error {
	if m.AWDL != nil {
		return m.AWDL(ctx, up)
	}
	out, err := exec.CommandContext(ctx, "sudo", "-n", "/sbin/ifconfig", "awdl0", map[bool]string{true: "up", false: "down"}[up]).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func onOff(up bool) string {
	if up {
		return "on"
	}
	return "off"
}
