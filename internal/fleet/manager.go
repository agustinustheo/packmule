package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/agustinustheo/packmule/internal/remoterun"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

// GitHubAPI is what the manager needs from GitHub.
type GitHubAPI interface {
	GenerateJITConfig(ctx context.Context, scope, name string, labels []string, group int, workFolder string) (*github.JITConfig, error)
	GetRunner(ctx context.Context, scope string, id int64) (github.Runner, error)
	ListRunners(ctx context.Context, scope string) ([]github.Runner, error)
	DeleteRunner(ctx context.Context, scope string, id int64) error
	QueuedJobs(ctx context.Context, repo string, maxRuns int) ([]github.Job, error)
	Repo(ctx context.Context, repo string) (*github.Repository, error)
	LatestRunnerVersion(ctx context.Context) (string, error)
}

type appliedDisk struct {
	pid  int
	lim  diskio.Limits
	prio string
}

type vmState struct {
	lastBusy        time.Time
	createFail      time.Time
	diskErr         string
	diskSet         bool
	diskSynced      bool
	diskApplied     appliedDisk
	updating        bool
	stopPaused      time.Time
	balloon         balloonInfo
	balloonKnown    bool
	lastReclaim     time.Time
	reclaimDoneIdle bool
	lastReclaimRSS  int64
	busyReclaimRSS  int64
	busy            bool
	pinnedKey       bool
	brokenAt        time.Time
	brokenStopped   bool
	unreadyAt       time.Time
}

type poolState struct {
	baseLock      *sync.RWMutex
	baseReadySpec string
	lastNotes     string
	lastPrune     time.Time
	warmFetching  bool
}

type slotState struct {
	backoff    time.Time
	cleanRetry time.Time
}

type repoCheck struct {
	block string
	at    time.Time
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
	Foreground  bool
	Wait        bool
	Now         func() time.Time
	RSS         func(pid int) int64
	DialPort    func(ctx context.Context, addr string) error
	AWDL        func(ctx context.Context, up bool) error

	mu             sync.Mutex
	inflight       map[string]string
	listedInflight map[string]string
	baseFail       map[string]time.Time
	cleaning       map[string]int
	reclaiming     map[string]bool
	portClosedAt   map[string]time.Time
	warm           map[string]*warmInput
	warmBusy       string
	warmSeed       string
	warmFail       map[string]warmFailure
	warmCancel     context.CancelFunc
	warmPoolName   string
	reservations   map[string]*localReservation
	lastReports    map[string]coordinator.PoolReport
	lastViews      map[string][]VMView
	lastInsts      []vm.Instance
	lastOverrides  map[string]state.Override
	lastDisks      []vm.Disk
	lastDisksAt    time.Time

	vms             map[string]*vmState
	pools           map[string]*poolState
	slots           map[string]*slotState
	repoChecks      map[string]repoCheck
	coordFeatures   map[string]bool
	coordFeaturesOf *coordinator.Client

	nextStandalone     time.Time
	versionAt          time.Time
	latestVer          string
	wg                 sync.WaitGroup
	lastVerdict        *hostload.Verdict
	lastLoad           hostload.Load
	lastLoadOK         bool
	memBlocked         bool
	memLastBadAt       time.Time
	memLastCause       string
	buildboxPauseDirty bool
	mem                memBudget
	displayAwakeAt     time.Time
	ownerFirstAt       time.Time
	ownerLastAt        time.Time
	lastJobAt          time.Time
	awdlDown           bool
	awdlFailed         bool
	wakeCh             chan struct{}
}

func (m *Manager) init() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inflight != nil {
		return
	}
	m.inflight = map[string]string{}
	m.baseFail = map[string]time.Time{}
	m.cleaning = map[string]int{}
	m.reclaiming = map[string]bool{}
	m.portClosedAt = map[string]time.Time{}
	m.warm = map[string]*warmInput{}
	m.warmFail = map[string]warmFailure{}
	m.reservations = map[string]*localReservation{}
	m.lastReports = map[string]coordinator.PoolReport{}
	m.lastViews = map[string][]VMView{}
	m.vms = map[string]*vmState{}
	m.pools = map[string]*poolState{}
	m.slots = map[string]*slotState{}
	m.repoChecks = map[string]repoCheck{}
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

func (m *Manager) vmStateLocked(name string) *vmState {
	s := m.vms[name]
	if s == nil {
		s = &vmState{}
		m.vms[name] = s
	}
	return s
}

func (m *Manager) poolStateLocked(name string) *poolState {
	s := m.pools[name]
	if s == nil {
		s = &poolState{baseLock: &sync.RWMutex{}}
		m.pools[name] = s
	}
	return s
}

func (m *Manager) slotStateLocked(key string) *slotState {
	s := m.slots[key]
	if s == nil {
		s = &slotState{}
		m.slots[key] = s
	}
	return s
}

func (m *Manager) spawn(fn func()) {
	if m.Wait {
		fn()
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		fn()
	}()
}

func (m *Manager) WaitIdle() { m.wg.Wait() }

func (m *Manager) Busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.inflight) > 0 || len(m.cleaning) > 0 || len(m.reclaiming) > 0 {
		return true
	}
	for _, vs := range m.vms {
		if vs.updating {
			return true
		}
	}
	return false
}

func EffectivePool(p config.Pool, o state.Override) (config.Pool, bool) {
	if o.Min != nil {
		p.VMs.Min, p.MinVMsWhenIdle = *o.Min, nil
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

type PassResult struct {
	Verdict hostload.Verdict
	Plans   map[string]Plan
}

func (m *Manager) Pass(ctx context.Context) (*PassResult, error) {
	m.init()
	ovMod := fileModTime(m.Store.Path("overrides.json"))
	overrides, err := m.Store.Overrides()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.listedInflight = maps.Clone(m.inflight)
	m.mu.Unlock()
	var (
		insts    []vm.Instance
		listErr  error
		fgDisks  []vm.Disk
		fgDiskOK bool
	)
	if m.Foreground {
		var wgFetch sync.WaitGroup
		wgFetch.Add(2)
		go func() { defer wgFetch.Done(); insts, listErr = m.VM.List(ctx) }()
		go func() {
			defer wgFetch.Done()
			if d, derr := m.VM.ListDisks(ctx); derr == nil {
				fgDisks, fgDiskOK = d, true
			}
		}()
		wgFetch.Wait()
	} else {
		insts, listErr = m.VM.List(ctx)
	}
	if listErr != nil {
		return nil, listErr
	}
	if fgDiskOK {
		m.mu.Lock()
		m.lastDisks, m.lastDisksAt = fgDisks, m.Now()
		m.mu.Unlock()
	}
	if insts, err = m.cleanupLeftoverBases(ctx, insts); err != nil {
		return nil, err
	}
	verdict, verdictChanged := m.verdict(ctx, insts)
	m.forgetGone(insts)
	res := &PassResult{Verdict: verdict, Plans: map[string]Plan{}}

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
	observed := map[string][]VMView{}
	for i := range m.Cfg.Pools {
		pool, pinned := EffectivePool(m.Cfg.Pools[i], overrides[m.Cfg.Pools[i].Name])
		if pool.IsCoordinatedRunner() {
			coordPools = append(coordPools, coordPoolInput{pool: pool, pinned: pinned})
			continue
		}
		if !standalone {
			runBuildbox := pool.Kind == config.KindBuildbox && (verdictChanged || retryBuildbox)
			runDrain := pool.Kind == config.KindRunner && verdictChanged && memClosed
			if !runBuildbox && !runDrain {
				continue
			}
		}
		plan, views, err := m.passPool(ctx, &pool, pinned, insts, verdict)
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
		observed[pool.Name] = views
	}
	if len(coordPools) > 0 {
		m.passCoordinatedPools(ctx, coordPools, insts, verdict, res, observed)
	}
	m.syncAWDL(ctx)
	if m.Wait {
		m.wg.Wait()
	}
	m.mu.Lock()
	m.lastInsts, m.lastOverrides = insts, overrides
	for k, v := range observed {
		m.lastViews[k] = v
	}
	m.mu.Unlock()
	m.publishCache(ctx, insts, overrides, verdict, observed, ovMod)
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

var memReopenDwell = 15 * time.Second

const stopIdleAfter = 5 * time.Minute

func (m *Manager) memoryGateFlipped(load hostload.Load, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastVerdict == nil {
		return false
	}
	if m.memBlocked {
		mv := hostload.DecideMemoryWithHysteresis(load, m.Cfg.Host, true)
		if !mv.Allow {
			m.memLastBadAt, m.memLastCause = now, mv.Cause
			return false
		}
		return now.Sub(m.memLastBadAt) >= memReopenDwell
	}
	return (m.lastVerdict.Allow || m.lastVerdict.UserActive) && !hostload.DecideMemory(load, m.Cfg.Host).Allow
}

func (m *Manager) verdict(ctx context.Context, insts []vm.Instance) (hostload.Verdict, bool) {
	load, err := m.sampleLoad(ctx, insts)
	mem := m.newMemBudget(load, err == nil, insts)
	m.mu.Lock()
	m.mem, m.lastLoad, m.lastLoadOK = mem, load, err == nil
	m.mu.Unlock()

	var v hostload.Verdict
	now := m.Now()
	if err != nil {
		v = hostload.Verdict{Reason: "cannot measure the host load: " + err.Error(), Cause: "load unknown"}
	} else {
		m.mu.Lock()
		if load.DisplayAwake {
			m.displayAwakeAt = now
		} else if !m.displayAwakeAt.IsZero() && load.IdleKnown {
			load.UserIdle = min(load.UserIdle, now.Sub(m.displayAwakeAt))
		}
		if m.memBlocked {
			mv := hostload.DecideMemoryWithHysteresis(load, m.Cfg.Host, true)
			switch {
			case !mv.Allow:
				v = mv
				m.memLastBadAt, m.memLastCause = now, mv.Cause
			case now.Sub(m.memLastBadAt) < memReopenDwell:
				cause := m.memLastCause
				if cause == "" {
					cause = "low memory"
				}
				v = hostload.Verdict{Reason: fmt.Sprintf("waiting for host memory to stay steady before resuming (%s)", cause), Cause: cause}
			default:
				m.memBlocked, m.memLastBadAt, m.memLastCause = false, time.Time{}, ""
				v = hostload.Decide(load, m.Cfg.Host)
			}
		} else {
			v = hostload.Decide(load, m.Cfg.Host)
			if !v.Allow && (v.Cause == "low memory" || v.Cause == "memory pressure") {
				m.memBlocked, m.memLastBadAt, m.memLastCause = true, now, v.Cause
			}
		}
		m.mu.Unlock()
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
	if spec, err = m.specHash(pool); err != nil {
		return "", nil, "", err
	}
	views = m.observe(ctx, pool, insts, spec, verdict, true)
	m.refreshWarm(ctx, pool)
	m.serveUntilNewBase(ctx, pool, insts, spec, views, verdict)
	m.applyDiskIO(ctx, pool, views, insts)
	if pool.Kind == config.KindRunner {
		if block = m.runnerBlock(ctx, pool); block == "" {
			m.pruneRunners(ctx, pool)
			m.updateRunners(ctx, pool, views)
		}
	}
	return spec, views, block, nil
}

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
			m.takeMem(1, pool)
		}
		m.Log.Printf("pool %s: building the base image of the new config; the VMs of the old config take jobs until it is ready", pool.Name)
		p := *pool
		var err error
		m.long(ctx, name, "create", func(ctx context.Context) error {
			lock := m.baseLock(p.Name)
			lock.Lock()
			defer lock.Unlock()
			err = m.ensureBase(ctx, &p)
			return err
		})
		if m.Wait && err == nil {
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
		MemLimited: limited, MemRoom: room, MemNote: why,
		Pool: *pool, Pinned: pinned, VMs: views, Queued: queued, Verdict: verdict,
		StopWhenBusy: m.stopWhenBusy(verdict), RunnerBlock: runnerBlock,
		InBackoff: m.slotUnavailable, ProvisionGrace: m.provisionGrace(),
	})
	m.logNotes(pool.Name, plan.Notes)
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

func (m *Manager) passPool(ctx context.Context, pool *config.Pool, pinned bool, insts []vm.Instance, verdict hostload.Verdict) (Plan, []VMView, error) {
	verdict = poolVerdict(pool, verdict)
	_, views, block, err := m.observeAndMaintain(ctx, pool, insts, verdict)
	if err != nil {
		return Plan{}, nil, err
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
	m.reclaimPoolMemory(ctx, views, insts, planActed(plan))
	return plan, views, nil
}

func planActed(plan Plan) map[string]bool {
	acted := map[string]bool{}
	for _, n := range slices.Concat(plan.Delete, plan.Stop, plan.Recycle, plan.Restart, plan.Start) {
		acted[n] = true
	}
	return acted
}

func (m *Manager) poolLimits(pool *config.Pool) (diskio.Limits, string, bool) {
	d := m.Cfg.PoolDiskIO(pool)
	lim := diskio.Limits{
		ReadBps: int64(d.ReadBandwidth), WriteBps: int64(d.WriteBandwidth),
		ReadIOPS: int64(d.ReadIOPS), WriteIOPS: int64(d.WriteIOPS),
	}
	return lim, d.Priority, lim != (diskio.Limits{}) || d.Priority != "normal"
}

func (m *Manager) applyDiskIO(ctx context.Context, pool *config.Pool, views []VMView, insts []vm.Instance) {
	byName := make(map[string]vm.Instance, len(insts))
	for _, in := range insts {
		byName[in.Name] = in
	}
	var names []string
	for _, v := range views {
		if v.Status == vm.StatusRunning && !v.Leaving {
			names = append(names, v.Name)
		}
	}
	if _, base := poolInstances(pool.Name, insts); base != nil && base.Status == vm.StatusRunning {
		names = append(names, base.Name)
	}
	lim, prio, configured := m.poolLimits(pool)
	poller, polls := m.VM.(vm.LiveDiskIOPoller)
	persisted := !polls || !poller.PollsDiskIODuringStart()
	for _, name := range names {
		pid := byName[name].DriverPID
		m.mu.Lock()
		vs := m.vmStateLocked(name)
		set, synced := vs.diskSet, vs.diskSynced
		cached := pid > 0 && vs.diskApplied == (appliedDisk{pid: pid, lim: lim, prio: prio})
		m.mu.Unlock()
		if cached && (configured || !set) {
			continue
		}
		if configured || set || (persisted && !synced) {
			if err := m.setDiskIO(ctx, pool.Name, name, pid, lim, prio, configured, true); err == nil && !configured && persisted {
				m.mu.Lock()
				m.vmStateLocked(name).diskSynced = true
				m.mu.Unlock()
			}
		}
	}
}

func (m *Manager) setDiskIO(ctx context.Context, pool, name string, pid int, lim diskio.Limits, prio string, configured, logErr bool) error {
	changed, err := m.VM.SetDiskIO(ctx, name, lim, prio)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	m.mu.Lock()
	vs := m.vmStateLocked(name)
	same := vs.diskErr == msg
	if logErr || err == nil {
		vs.diskErr = msg
	}
	if configured || err == nil {
		vs.diskSet = configured
	}
	if configured {
		vs.diskSynced = false
	}
	if err == nil && pid > 0 {
		vs.diskApplied = appliedDisk{pid: pid, lim: lim, prio: prio}
	} else if err != nil {
		vs.diskApplied = appliedDisk{}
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

var diskPoll = 2 * time.Second

func (m *Manager) startVM(ctx context.Context, pool *config.Pool, name string) error {
	err := m.startWithDiskIO(ctx, pool, name)
	var be *vm.BootError
	if errors.As(err, &be) {
		m.bootFailed(ctx, name, be)
	}
	return err
}

func (m *Manager) bootFailed(ctx context.Context, name string, be *vm.BootError) {
	m.Log.Printf("%s: the guest stopped booting (its serial log shows %q); handling it as Broken", name, be.Line)
	m.saveLogs(ctx, name)
	if err := m.VM.ForceStop(ctx, name); err != nil {
		m.Log.Printf("%s: cannot stop it: %v", name, err)
		return
	}
	m.closeBuildboxMux(name)
	if _, _, pooled := vmspec.ParseVMName(name); !pooled {
		return
	}
	m.mu.Lock()
	vs := m.vmStateLocked(name)
	again := vs.brokenStopped
	vs.brokenStopped = true
	m.mu.Unlock()
	if !again {
		return
	}
	m.Log.Printf("%s: it stopped booting again before it worked; deleting it", name)
	m.clearPinnedKey(name)
	m.mu.Lock()
	m.vmStateLocked(name).brokenStopped = false
	m.mu.Unlock()
	if err := m.VM.Delete(ctx, name); err != nil {
		m.Log.Printf("%s: cannot delete it: %v", name, err)
	}
	m.closeBuildboxMux(name)
}

func (m *Manager) saveLogs(ctx context.Context, name string) {
	if dir, err := m.VM.SaveLogs(ctx, name); err != nil {
		m.Log.Printf("%s: cannot save its VM logs: %v", name, err)
	} else if dir != "" {
		m.Log.Printf("%s: saved its VM logs in %s", name, dir)
	}
}

func (m *Manager) startWithDiskIO(ctx context.Context, pool *config.Pool, name string) error {
	lim, prio, configured := m.poolLimits(pool)
	poller, polls := m.VM.(vm.LiveDiskIOPoller)
	if !polls || !poller.PollsDiskIODuringStart() {
		preErr := m.setDiskIO(ctx, pool.Name, name, 0, lim, prio, configured, false)
		if preErr == nil && !configured {
			m.mu.Lock()
			m.vmStateLocked(name).diskSynced = true
			m.mu.Unlock()
		}
		err := m.VM.Start(ctx, name)
		if err == nil && preErr != nil && configured {
			_ = m.setDiskIO(ctx, pool.Name, name, 0, lim, prio, true, true)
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
			if m.setDiskIO(pollCtx, pool.Name, name, 0, lim, prio, true, false) == nil {
				return
			}
		}
	}()
	err := m.VM.Start(ctx, name)
	cancelPoll()
	<-finished
	if err == nil {
		_ = m.setDiskIO(ctx, pool.Name, name, 0, lim, prio, true, true)
	}
	return err
}

func (m *Manager) logNotes(pool string, notes []string) {
	joined := strings.Join(notes, "; ")
	m.mu.Lock()
	ps := m.poolStateLocked(pool)
	same := ps.lastNotes == joined
	ps.lastNotes = joined
	m.mu.Unlock()
	if !same && joined != "" {
		for _, n := range notes {
			if !strings.HasPrefix(n, "host takes no new work") {
				m.Log.Printf("pool %s: %s", pool, n)
			}
		}
	}
}

func poolInstances(pool string, insts []vm.Instance) (map[int]vm.Instance, *vm.Instance) {
	vms := map[int]vm.Instance{}
	var base *vm.Instance
	for i := range insts {
		in := insts[i]
		if in.Name == vmspec.BaseName(pool) {
			base = &insts[i]
			continue
		}
		if p, n, ok := vmspec.ParseVMName(in.Name); ok && p == pool {
			vms[n] = in
		}
	}
	return vms, base
}

func viewsByName(views []VMView) map[string]VMView {
	out := make(map[string]VMView, len(views))
	for _, v := range views {
		out[v.Name] = v
	}
	return out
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
	var haveHash bool
	var toProbe []int

	for i, n := range nums {
		in := vms[n]
		cacheDisk := in.Meta(vmspec.ParamCacheDisk)
		v := VMView{
			Name: in.Name, N: n, Status: in.Status,
			Outdated:  in.Meta(vmspec.ParamSpec) != spec || cacheDisk != vmspec.CacheDiskFor(pool, n),
			CacheDisk: cacheDisk, Address: in.Address,
		}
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
		vs := m.vmStateLocked(in.Name)
		if mutate && in.Status != vm.StatusRunning {
			vs.busy, vs.stopPaused = false, time.Time{}
			delete(m.portClosedAt, in.Name)
		}
		if in.Status == vm.StatusBroken && !v.InFlight {
			if vs.brokenAt.IsZero() && mutate {
				vs.brokenAt = now
			}
			if !vs.brokenAt.IsZero() {
				v.BrokenFor = now.Sub(vs.brokenAt)
			}
			if m.Foreground {
				v.BrokenFor = max(v.BrokenFor, brokenAfter)
			}
			v.BrokenStopped = vs.brokenStopped
		} else if mutate {
			vs.brokenAt = time.Time{}
		}
		m.mu.Unlock()
		views[i] = v
		if !v.InFlight && in.Status == vm.StatusRunning {
			if !haveHash {
				wantHash, haveHash = m.settingsHash(pool, verdict, ""), true
			}
			toProbe = append(toProbe, i)
		}
	}

	if len(toProbe) > 0 {
		sem := make(chan struct{}, min(len(toProbe), 8))
		var wg sync.WaitGroup
		for _, idx := range toProbe {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int) {
				defer wg.Done()
				defer func() { <-sem }()
				name := views[idx].Name
				var portWg sync.WaitGroup
				if pool.Kind == config.KindBuildbox {
					portWg.Add(1)
					go func() {
						defer portWg.Done()
						m.checkPort(ctx, pool, &views[idx], now, mutate)
					}()
				}
				m.trustHostKey(pool, name, false)
				st, err := m.guestStatus(ctx, name)
				if err != nil {
					m.clearPinnedKey(name)
					if mutate {
						m.mu.Lock()
						m.vmStateLocked(name).stopPaused = time.Time{}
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
				portWg.Wait()
				if err == nil {
					views[idx].Guest = &st
					if mutate {
						m.mu.Lock()
						vs := m.vmStateLocked(name)
						vs.busy, vs.brokenStopped = st.Busy() > 0, false
						m.mu.Unlock()
					}
				} else if mutate {
					m.Log.Printf("%s: cannot read its state: %v", name, err)
				}
			}(idx)
		}
		wg.Wait()
	}

	grace := m.provisionGrace()
	m.mu.Lock()
	for i := range views {
		v := &views[i]
		vs := m.vmStateLocked(v.Name)
		if v.Status == vm.StatusRunning && !v.InFlight && v.Guest != nil && !v.Guest.Ready {
			if vs.unreadyAt.IsZero() && mutate {
				vs.unreadyAt = now
			}
			if !vs.unreadyAt.IsZero() {
				v.UnreadyFor = now.Sub(vs.unreadyAt)
			}
		} else if mutate {
			vs.unreadyAt = time.Time{}
		}
		v.Warming = strings.HasPrefix(m.warmBusy, v.Name+"/")
		if !vs.stopPaused.IsZero() && pool.Kind == config.KindBuildbox {
			v.StopPaused = true
			v.PausedToStop = now.Sub(vs.stopPaused) >= m.Cfg.Host.Interval.D()
		}
		if v.InFlight || v.Warming || v.Status != vm.StatusRunning || vs.lastBusy.IsZero() ||
			(v.Guest != nil && (v.Guest.Busy() > 0 || (!v.Guest.Ready && v.UnreadyFor < grace))) {
			vs.lastBusy = now
		}
		v.IdleFor = now.Sub(vs.lastBusy)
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

var (
	shellProbeTimeout = 30 * time.Second
	shellOpTimeout    = 3 * time.Minute
	shellSlowTimeout  = 5 * time.Minute
)

func (m *Manager) shellWithTimeout(ctx context.Context, timeout time.Duration, name string, stdin io.Reader, args ...string) ([]byte, error) {
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return m.VM.Shell(sctx, name, stdin, args...)
}

func (m *Manager) guestStatus(ctx context.Context, name string) (guest.Status, error) {
	out, err := m.shellWithTimeout(ctx, shellProbeTimeout, name, nil, "sudo", guest.GuestPath, "status")
	if err != nil {
		return guest.Status{}, err
	}
	return guest.ParseStatus(out)
}

func (m *Manager) settings(pool *config.Pool, verdict hostload.Verdict) (guest.Settings, error) {
	s := guest.Settings{Kind: pool.Kind, Slots: pool.Slots}
	if pool.Runner != nil {
		s.Sudo, s.KeepCache = pool.Runner.Sudo, pool.Runner.KeepCache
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
		priv, _, err := m.Store.HostKey(pool.Name)
		if err != nil {
			return s, err
		}
		s.AuthorizedKeys, s.HostKey = keys, priv
	}
	return s, nil
}

func (m *Manager) settingsHash(pool *config.Pool, verdict hostload.Verdict, name string) string {
	s, err := m.vmSettings(pool, verdict, name)
	if err != nil {
		return "error"
	}
	_, h := guest.ConfigureInput(s)
	return h
}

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
	vs := m.vms[name]
	return vs != nil && !vs.stopPaused.IsZero()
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

func (m *Manager) trustHostKey(pool *config.Pool, name string, pin bool) {
	if pool.Kind != config.KindBuildbox {
		return
	}
	truster, ok := m.VM.(vm.HostKeyTruster)
	if !ok {
		return
	}
	m.mu.Lock()
	already := m.vms[name] != nil && m.vms[name].pinnedKey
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
		m.vmStateLocked(name).pinnedKey = true
		m.mu.Unlock()
	}
}

func (m *Manager) clearPinnedKey(name string) {
	m.mu.Lock()
	if vs := m.vms[name]; vs != nil {
		vs.pinnedKey = false
	}
	m.mu.Unlock()
}

func (m *Manager) syncGuest(ctx context.Context, pool *config.Pool, name string, verdict hostload.Verdict, observedVersion string) error {
	m.trustHostKey(pool, name, false)
	if observedVersion != guest.Version {
		if out, err := m.shellWithTimeout(ctx, shellProbeTimeout, name, nil, "sudo", guest.GuestPath, "version"); err != nil || strings.TrimSpace(string(out)) != guest.Version {
			if _, err := m.shellWithTimeout(ctx, shellOpTimeout, name, strings.NewReader(guest.InstallScript()), "sudo", "bash", "-s"); err != nil {
				return fmt.Errorf("cannot install the packmule scripts: %w", err)
			}
		}
	}
	s, err := m.vmSettings(pool, verdict, name)
	if err != nil {
		return err
	}
	input, hash := guest.ConfigureInput(s)
	if _, err := m.shellWithTimeout(ctx, shellOpTimeout, name, bytes.NewReader(input), "sudo", guest.GuestPath, "configure", hash); err != nil {
		return fmt.Errorf("cannot write the VM settings: %w", err)
	}
	m.trustHostKey(pool, name, true)
	return nil
}

func (m *Manager) noteQuickExits(vmName string, st *guest.Status) {
	now := m.Now()
	for _, s := range st.SlotStates {
		if s.Listener || s.Ran || s.Started == 0 {
			continue
		}
		if started := time.Unix(s.Started, 0); now.Sub(started) < 90*time.Second {
			key := slotKey(vmName, s.Number)
			m.mu.Lock()
			ss := m.slotStateLocked(key)
			if ss.backoff.IsZero() {
				ss.backoff = started.Add(5 * time.Minute)
				m.Log.Printf("%s: the runner in slot %d stopped within 90 seconds without a job. The slot waits 5 minutes. See `packmule logs %s %d`.", vmName, s.Number, vmName, s.Number)
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) inBackoff(vmName string, slot int) bool {
	key := slotKey(vmName, slot)
	m.mu.Lock()
	defer m.mu.Unlock()
	ss := m.slots[key]
	if ss == nil || ss.backoff.IsZero() {
		return false
	}
	if m.Now().After(ss.backoff) {
		ss.backoff = time.Time{}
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
	ps := m.poolStateLocked(pool.Name)
	if m.Now().Sub(ps.lastPrune) < time.Minute {
		m.mu.Unlock()
		return
	}
	ps.lastPrune = m.Now()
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
		if ts, err := strconv.ParseInt(parts[len(parts)-1], 10, 64); err == nil && ts <= cutoff {
			if m.GH.DeleteRunner(ctx, scope, r.ID) == nil {
				m.Log.Printf("pool %s: removed offline runner %s", pool.Name, r.Name)
			}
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
		vs := m.vmStateLocked(v.Name)
		if vs.updating {
			m.mu.Unlock()
			continue
		}
		vs.updating = true
		m.mu.Unlock()
		name := v.Name
		m.spawn(func() {
			defer func() {
				m.mu.Lock()
				if vs := m.vms[name]; vs != nil {
					vs.updating = false
				}
				m.mu.Unlock()
			}()
			if _, err := m.shellWithTimeout(ctx, shellSlowTimeout, name, nil, "sudo", guest.GuestPath, "runner-update", want); err != nil {
				m.Log.Printf("%s: cannot update the GitHub runner to %s: %v", name, want, err)
				return
			}
			m.Log.Printf("%s: GitHub runner is now %s; new jobs use it", name, want)
		})
	}
}

func (m *Manager) apply(ctx context.Context, pool *config.Pool, plan Plan, views []VMView, verdict hostload.Verdict) {
	byName := viewsByName(views)
	m.mu.Lock()
	for _, name := range slices.Concat(plan.Stop, plan.Delete) {
		if vs := m.vms[name]; vs != nil {
			vs.stopPaused = time.Time{}
		}
	}
	m.mu.Unlock()

	for _, name := range plan.Delete {
		v := byName[name]
		m.long(ctx, name, "delete", func(ctx context.Context) error {
			if err := m.removeIdleRunners(ctx, pool, v); err != nil {
				return err
			}
			if v.Status == vm.StatusBroken {
				m.saveLogs(ctx, name)
			}
			m.Log.Printf("%s: deleting", name)
			m.clearPinnedKey(name)
			m.mu.Lock()
			m.vmStateLocked(name).brokenStopped = false
			m.mu.Unlock()
			return m.deleteVM(ctx, name, v.Status, v.CacheDisk != "" && v.Guest != nil)
		})
	}
	for _, name := range plan.Stop {
		v := byName[name]
		m.long(ctx, name, "stop", func(ctx context.Context) error {
			if err := m.removeIdleRunners(ctx, pool, v); err != nil {
				return err
			}
			m.Log.Printf("%s: stopping", name)
			defer m.closeBuildboxMux(name)
			if v.Status == vm.StatusBroken {
				m.mu.Lock()
				m.vmStateLocked(name).brokenStopped = true
				m.mu.Unlock()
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
			m.clearPinnedKey(name)
			m.trustHostKey(pool, name, true)
			if err := m.startVM(ctx, pool, name); err != nil {
				return err
			}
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
			m.closeBuildboxMux(name)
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

	var wg sync.WaitGroup
	for _, ref := range plan.Drain {
		s, _ := byName[ref.VM].Guest.Slot(ref.Slot)
		why := "slots_when_active"
		if !verdict.Allow {
			why = "host busy"
		}
		wg.Add(1)
		go func(ref SlotRef, rid int64, why string) {
			defer wg.Done()
			if m.teardownIdleSlot(ctx, pool.Runner.Scope(), views, ref.VM, ref.Slot, rid, why) {
				if !verdict.Allow {
					m.Log.Printf("%s: slot %d: removed the idle runner because the host takes no new work (%s)", ref.VM, ref.Slot, verdict.Reason)
				} else {
					m.Log.Printf("%s: slot %d: removed the idle runner while the owner uses the host", ref.VM, ref.Slot)
				}
			}
		}(ref, s.RunnerID, why)
	}
	for vmName, paused := range plan.Pause {
		wg.Add(1)
		go func(vmName string, paused bool) {
			defer wg.Done()
			s, err := m.settings(pool, verdict)
			if err != nil {
				m.Log.Printf("%s: %v", vmName, err)
				return
			}
			s.Paused = paused
			if g := byName[vmName].Guest; g == nil || g.Version != guest.Version {
				s.PauseReason, s.JobMemory = "", 0
			} else if !paused {
				s.PauseReason = ""
			}
			input, hash := guest.ConfigureInput(s)
			if _, err := m.shellWithTimeout(ctx, shellProbeTimeout, vmName, bytes.NewReader(input), "sudo", guest.GuestPath, "configure", hash); err != nil {
				m.Log.Printf("%s: cannot change the paused flag: %v", vmName, err)
				m.mu.Lock()
				m.buildboxPauseDirty = true
				m.mu.Unlock()
				return
			}
			m.mu.Lock()
			vs := m.vmStateLocked(vmName)
			if paused && verdict.Allow {
				if vs.stopPaused.IsZero() {
					vs.stopPaused = m.Now()
				}
				m.Log.Printf("%s: idle for %s; it takes no new job now and stops at the next pass", vmName, pool.IdleTimeout.D())
			} else if !paused {
				vs.stopPaused = time.Time{}
			}
			m.mu.Unlock()
		}(vmName, paused)
	}
	for _, ref := range plan.Fill {
		if m.Wait {
			if err := m.startRunner(ctx, pool, ref); err != nil {
				m.Log.Printf("%s: slot %d: %v", ref.VM, ref.Slot, err)
				m.putSlotBackoff(ref.VM, ref.Slot, 2*time.Minute)
			}
			continue
		}
		wg.Add(1)
		go func(ref SlotRef) {
			defer wg.Done()
			if err := m.startRunner(ctx, pool, ref); err != nil {
				m.Log.Printf("%s: slot %d: %v", ref.VM, ref.Slot, err)
				m.putSlotBackoff(ref.VM, ref.Slot, 2*time.Minute)
			}
		}(ref)
	}
	wg.Wait()
}

func (m *Manager) long(ctx context.Context, vmName, action string, fn func(context.Context) error) {
	m.mu.Lock()
	if _, busy := m.inflight[vmName]; busy {
		m.mu.Unlock()
		return
	}
	m.inflight[vmName] = action
	m.mu.Unlock()
	m.spawn(func() {
		defer func() {
			m.mu.Lock()
			delete(m.inflight, vmName)
			m.mu.Unlock()
			m.signalWake()
		}()
		if err := fn(ctx); err != nil {
			m.Log.Printf("%s: %s failed: %v", vmName, action, err)
		}
	})
}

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

func (m *Manager) RemoveVM(ctx context.Context, name string, insts []vm.Instance) error {
	m.init()
	if insts == nil {
		var err error
		if insts, err = m.VM.List(ctx); err != nil {
			return err
		}
	}
	var vmStatus string
	var hasCacheDisk bool
	for _, in := range insts {
		if in.Name == name {
			vmStatus, hasCacheDisk = in.Status, in.Meta(vmspec.ParamCacheDisk) != ""
			break
		}
	}
	responsive := true
	if poolName, _, ok := vmspec.ParseVMName(name); ok {
		if pool, ok := m.Cfg.Pool(poolName); ok && pool.Kind == config.KindRunner && vmStatus == vm.StatusRunning {
			if st, err := m.guestStatus(ctx, name); err != nil {
				responsive = false
			} else if err := m.removeIdleRunners(ctx, pool, VMView{Name: name, Guest: &st}); err != nil {
				return err
			}
		}
	}
	if pool, ok := baseNamePool(name); ok {
		m.mu.Lock()
		m.poolStateLocked(pool).baseReadySpec = ""
		m.mu.Unlock()
		matches, _ := filepath.Glob(filepath.Join(m.Store.Dir, "bases", pool+".*.ok"))
		for _, f := range matches {
			_ = os.Remove(f)
		}
	}
	m.clearPinnedKey(name)
	return m.deleteVM(ctx, name, vmStatus, hasCacheDisk && responsive)
}

func (m *Manager) closeBuildboxMux(name string) {
	if m.Cfg == nil || m.Store == nil {
		return
	}
	poolName, _, ok := vmspec.ParseVMName(name)
	if !ok {
		return
	}
	pool, ok := m.Cfg.Pool(poolName)
	if !ok || pool.Kind != config.KindBuildbox {
		return
	}
	pub, err := os.ReadFile(m.Store.Path("keys", "host-"+poolName+".pub"))
	if err != nil {
		return
	}
	remoterun.ClosePoolMux(string(pub))
}

func (m *Manager) deleteVM(ctx context.Context, name, status string, graceful bool) error {
	defer m.closeBuildboxMux(name)
	if graceful && status == vm.StatusRunning {
		if err := m.VM.Stop(ctx, name); err != nil {
			m.Log.Printf("%s: graceful stop before delete failed (%v); deleting with --force", name, err)
		}
	}
	return m.VM.Delete(ctx, name)
}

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
	if found.Size < pool.CacheDiskSize().MiB()*int64(config.MiB) {
		m.Log.Printf("%s: growing cache disk %s from %s to %s", vmName, diskName, config.Size(found.Size), pool.CacheDiskSize())
		return m.VM.ResizeDisk(ctx, diskName, pool.CacheDiskSize())
	}
	return nil
}

const vmCreateBackoff = 2 * time.Minute

func (m *Manager) vmCreateInBackoff(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	vs := m.vms[name]
	if vs == nil || vs.createFail.IsZero() {
		return false
	}
	if m.Now().Sub(vs.createFail) >= vmCreateBackoff {
		vs.createFail = time.Time{}
		return false
	}
	return true
}

func (m *Manager) markVMCreateFailed(name string) {
	m.mu.Lock()
	m.vmStateLocked(name).createFail = m.Now()
	m.mu.Unlock()
}

func (m *Manager) baseLock(pool string) *sync.RWMutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.poolStateLocked(pool).baseLock
}

func BaseBuildLock(pool string) string { return "base-" + pool }

func (m *Manager) baseMarker(pool, spec string) string { return baseMarkerPath(m.Store.Dir, pool, spec) }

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

func (m *Manager) tryBaseBuildLock(ctx context.Context, pool string) (*state.Lock, bool, error) {
	if m.Store == nil || m.Store.Dir == "" {
		return nil, true, nil
	}
	name := BaseBuildLock(pool)
	for try := range 5 {
		lock, ok, err := m.Store.TryLock(name)
		if err != nil || ok || try == 4 {
			return lock, ok, err
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil, false, nil
}

func (m *Manager) cleanupLeftoverBases(ctx context.Context, insts []vm.Instance) ([]vm.Instance, error) {
	m.mu.Lock()
	inflight := m.allInflightLocked()
	m.mu.Unlock()

	stateDir := ""
	if m.Store != nil {
		stateDir = m.Store.Dir
	}
	changed := false
	for i := range m.Cfg.Pools {
		pool := &m.Cfg.Pools[i]
		_, base := poolInstances(pool.Name, insts)
		if base == nil || inflight[base.Name] != "" || hasInflightPoolCreate(inflight, pool.Name) || m.baseBuilding(base) {
			continue
		}
		spec, err := m.specHash(pool)
		if err != nil {
			continue
		}
		if _, pre := BaseStatus(stateDir, pool.Name, spec, base, false); pre == nil {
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
			if m.Store != nil && m.Store.Dir != "" {
				if locked, _ := m.Store.Locked(vm.StartLock(base.Name)); locked {
					return
				}
			}
			fresh, err := m.VM.List(ctx)
			if err != nil {
				return
			}
			_, cur := poolInstances(pool.Name, fresh)
			if cur == nil {
				return
			}
			_, leftover := BaseStatus(stateDir, pool.Name, spec, cur, false)
			if leftover == nil {
				return
			}
			if m.baseValid(pool.Name, spec, cur) && (cur.Status == vm.StatusRunning || cur.DriverPID > 0) {
				m.Log.Printf("%s: stopping leftover running base image VM", cur.Name)
				if err := m.VM.Stop(ctx, cur.Name); err != nil {
					m.Log.Printf("%s: stop failed (%v); forcing stop", cur.Name, err)
					if ferr := m.VM.ForceStop(ctx, cur.Name); ferr != nil {
						m.Log.Printf("%s: cannot stop leftover base image VM: %v", cur.Name, ferr)
						return
					}
				}
				changed = true
				return
			}
			m.Log.Printf("%s: deleting leftover base image VM (%s)", cur.Name, leftover.Reason)
			m.mu.Lock()
			m.poolStateLocked(pool.Name).baseReadySpec = ""
			m.mu.Unlock()
			if baseSpec := cur.Meta(vmspec.ParamSpec); baseSpec != "" {
				_ = os.Remove(m.baseMarker(pool.Name, baseSpec))
			}
			_ = os.Remove(m.baseMarker(pool.Name, spec))
			if err := m.VM.Delete(ctx, cur.Name); err != nil {
				m.Log.Printf("%s: cannot delete leftover base image VM: %v", cur.Name, err)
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

func (m *Manager) cleanupAbortedVM(name string) {
	cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if derr := m.VM.Delete(cleanCtx, name); derr != nil && !strings.Contains(strings.ToLower(derr.Error()), "not found") {
		m.Log.Printf("%s: cleanup delete failed: %v", name, derr)
	}
}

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
			m.mu.Lock()
			m.poolStateLocked(pool.Name).baseReadySpec = spec
			m.mu.Unlock()
			return nil
		case good && (base.Status == vm.StatusRunning || base.DriverPID > 0):
			if err := m.VM.Stop(ctx, name); err != nil {
				if ctx.Err() != nil {
					return err
				}
				m.Log.Printf("%s: stop failed (%v); forcing stop", name, err)
				if err := m.VM.ForceStop(ctx, name); err != nil {
					return err
				}
			}
			m.mu.Lock()
			m.poolStateLocked(pool.Name).baseReadySpec = spec
			m.mu.Unlock()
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
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m.Log.Printf("%s: building the base image for pool %s. The first build downloads an OS image and packages, which can take several minutes.", name, pool.Name)
	if err := m.VM.CreateBase(ctx, name, vm.BaseSpec{Config: m.Cfg, Pool: pool}); err != nil {
		if ctx.Err() == nil {
			m.markBaseFailed(pool.Name)
		}
		m.cleanupAbortedVM(name)
		return err
	}
	if err := m.startVM(ctx, pool, name); err != nil {
		detail := ""
		if ctx.Err() == nil {
			detail = m.provisionError(ctx, name)
			m.markBaseFailed(pool.Name)
		}
		m.cleanupAbortedVM(name)
		return fmt.Errorf("provisioning the base image failed: %v%s", err, detail)
	}
	if err := m.VM.Stop(ctx, name); err != nil {
		if ctx.Err() == nil {
			m.markBaseFailed(pool.Name)
		}
		m.cleanupAbortedVM(name)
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
	m.poolStateLocked(pool.Name).baseReadySpec = spec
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
	if s := strings.TrimSpace(string(out)); s != "" {
		return "\n    " + strings.ReplaceAll(s, "\n", "\n    ")
	}
	return ""
}

func (m *Manager) create(ctx context.Context, pool *config.Pool, n int, verdict hostload.Verdict) error {
	m.init()
	name := vmspec.VMName(pool.Name, n)
	m.clearPinnedKey(name)
	if err := m.ensureCacheDisk(ctx, pool, n); err != nil {
		return err
	}
	spec, err := m.specHash(pool)
	if err != nil {
		return err
	}
	lock := m.baseLock(pool.Name)
	cloneSpec := vm.CloneSpec{Config: m.Cfg, Pool: pool, N: n}
	if m.Cfg.IsIncus() {
		// Parallel clone fast path on Incus when base is already known valid.
		cloned := false
		lock.RLock()
		m.mu.Lock()
		ready := m.poolStateLocked(pool.Name).baseReadySpec == spec
		m.mu.Unlock()
		if ready {
			if _, statErr := os.Stat(m.baseMarker(pool.Name, spec)); statErr == nil {
				m.Log.Printf("%s: creating from the base image", name)
				if cerr := m.VM.Clone(ctx, vmspec.BaseName(pool.Name), name, cloneSpec); cerr == nil {
					cloned = true
				}
			}
		}
		lock.RUnlock()
		if !cloned {
			lock.Lock()
			m.mu.Lock()
			m.poolStateLocked(pool.Name).baseReadySpec = ""
			m.mu.Unlock()
			err := m.ensureBase(ctx, pool)
			lock.Unlock()
			if err != nil {
				return err
			}
			lock.RLock()
			m.Log.Printf("%s: creating from the base image", name)
			err = m.VM.Clone(ctx, vmspec.BaseName(pool.Name), name, cloneSpec)
			lock.RUnlock()
			if err != nil {
				return err
			}
		}
	} else {
		// Serialize base verification and clone on Lima so concurrent limactl
		// clones never contend on the shared base instance directory.
		lock.Lock()
		err := m.ensureBase(ctx, pool)
		if err == nil {
			m.Log.Printf("%s: creating from the base image", name)
			err = m.VM.Clone(ctx, vmspec.BaseName(pool.Name), name, cloneSpec)
		}
		lock.Unlock()
		if err != nil {
			return err
		}
	}

	m.Log.Printf("%s: starting", name)
	if err := m.startVM(ctx, pool, name); err != nil {
		if ctx.Err() != nil {
			m.cleanupAbortedVM(name)
			return err
		}
		var be *vm.BootError
		if !errors.As(err, &be) {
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
	m.vmStateLocked(name).createFail = time.Time{}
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
	start := time.Now()
	jit, err := m.GH.GenerateJITConfig(ctx, scope, name, labels, pool.Runner.Group, "_work")
	if err != nil {
		return 0, "", fmt.Errorf("cannot register a runner: %w", err)
	}
	if _, err := m.shellWithTimeout(ctx, shellOpTimeout, ref.VM, strings.NewReader(jit.EncodedJITConfig+"\n"), "sudo", guest.GuestPath, "slot-start", strconv.Itoa(ref.Slot), strconv.FormatInt(jit.Runner.ID, 10)); err != nil {
		if derr := m.GH.DeleteRunner(ctx, scope, jit.Runner.ID); derr != nil {
			m.Log.Printf("%s: cannot remove runner %s after it failed to start: %v", ref.VM, name, derr)
		}
		return 0, "", fmt.Errorf("cannot start the runner: %w", err)
	}
	m.Log.Printf("%s: slot %d: runner %s is waiting for a job (in %s)", ref.VM, ref.Slot, name, time.Since(start).Round(10*time.Millisecond))
	return jit.Runner.ID, name, nil
}

func (m *Manager) forgetGone(insts []vm.Instance) {
	have, running := make(map[string]bool, len(insts)), make(map[string]bool, len(insts))
	for _, in := range insts {
		have[in.Name] = true
		if in.Status == vm.StatusRunning {
			running[in.Name] = true
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Now()
	for name, vs := range m.vms {
		if !have[name] {
			delete(m.portClosedAt, name)
			if !vs.createFail.IsZero() && now.Sub(vs.createFail) < vmCreateBackoff {
				*vs = vmState{createFail: vs.createFail}
				continue
			}
			delete(m.vms, name)
			continue
		}
		if !running[name] {
			vs.balloonKnown, vs.lastReclaim, vs.reclaimDoneIdle, vs.lastReclaimRSS, vs.busyReclaimRSS = false, time.Time{}, false, 0, 0
		}
	}
	for name := range m.portClosedAt {
		if !have[name] {
			delete(m.portClosedAt, name)
		}
	}
	for key := range m.slots {
		if vmName, _, _ := strings.Cut(key, "/"); !have[vmName] {
			delete(m.slots, key)
		}
	}
}

const awdlOnAfter = 2 * time.Minute

func (m *Manager) syncAWDL(ctx context.Context) {
	if !m.Cfg.Host.AWDLOffWhileBusy || (runtime.GOOS != "darwin" && m.AWDL == nil) {
		m.RestoreAWDL(ctx)
		return
	}
	m.mu.Lock()
	busy := false
	for _, vs := range m.vms {
		busy = busy || vs.busy
	}
	if busy {
		m.lastJobAt = m.Now()
	}
	down := m.awdlDown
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
	cmd := "down"
	if up {
		cmd = "up"
	}
	out, err := exec.CommandContext(ctx, "sudo", "-n", "/sbin/ifconfig", "awdl0", cmd).CombinedOutput()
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
