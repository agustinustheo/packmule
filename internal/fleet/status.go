package fleet

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

type VMReport struct {
	VMView
	CPUs     int           `json:"cpus"`
	Memory   int64         `json:"memory"`
	Endpoint string        `json:"endpoint,omitempty"`
	Disk     *vm.DiskState `json:"disk,omitempty"`
}

const StatusStarting = "Starting"

type PoolReport struct {
	Name            string     `json:"name"`
	Kind            string     `json:"kind"`
	Coordinated     bool       `json:"coordinated,omitempty"`
	Min             int        `json:"min"`
	Max             int        `json:"max"`
	Slots           int        `json:"slots"`
	SlotsWhenActive int        `json:"slots_when_active,omitempty"`
	Pinned          bool       `json:"pinned"`
	Base            string     `json:"base"`
	VMs             []VMReport `json:"vms"`
	Running         int        `json:"running"`
	Busy            int        `json:"busy"`
	Capacity        int        `json:"capacity"`
	MinWhenIdle     *int       `json:"min_vms_when_idle,omitempty"`
	Warm            bool       `json:"warm,omitempty"`
	Warmed          int        `json:"warmed,omitempty"`
	Cold            int        `json:"cold,omitempty"`
	// Outdated counts the slots warmed for an older script or older files.
	Outdated int `json:"outdated,omitempty"`
	// WarmUnchecked: the current warm files are not known, because only the
	// agent reads them, so Warmed can include outdated slots.
	WarmUnchecked bool `json:"warm_unchecked,omitempty"`
}

type Report struct {
	Host          string           `json:"host"`
	Verdict       hostload.Verdict `json:"verdict"`
	Pools         []PoolReport     `json:"pools"`
	Strays        []string         `json:"strays,omitempty"`
	StrayDisks    []string         `json:"stray_disks,omitempty"`
	LeftoverBases []BaseLeftover   `json:"leftover_bases,omitempty"`
	DiskPressure  *diskio.Pressure `json:"disk_pressure,omitempty"`
	Memory        *MemoryReport    `json:"memory,omitempty"`
}

type BaseLeftover struct {
	Pool   string `json:"pool"`
	VM     string `json:"vm"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// BaseStatus returns the human-readable base image state for a pool and, if
// leftover, describes it.
func BaseStatus(stateDir, pool, spec string, base *vm.Instance, building bool) (string, *BaseLeftover) {
	if base == nil {
		return "none", nil
	}
	if building {
		return "building", nil
	}
	hasMarker := func(s string) bool {
		if stateDir == "" || s == "" {
			return false
		}
		_, err := os.Stat(baseMarkerPath(stateDir, pool, s))
		return err == nil
	}
	baseSpec := base.Meta(vmspec.ParamSpec)
	if baseSpec == spec && hasMarker(spec) {
		switch {
		case base.Status == vm.StatusStopped && base.DriverPID == 0:
			return "ready", nil
		case base.Status == vm.StatusRunning || base.DriverPID > 0:
			return "leftover (running)", &BaseLeftover{Pool: pool, VM: base.Name, Status: base.Status, Reason: "ready base image VM is still running"}
		default:
			return "leftover (" + base.Status + ")", &BaseLeftover{Pool: pool, VM: base.Name, Status: base.Status, Reason: "base image VM is " + base.Status}
		}
	}
	if base.Status == vm.StatusStopped && base.DriverPID == 0 && baseSpec != "" && baseSpec != spec && hasMarker(baseSpec) {
		return "old (rebuilt on next scale-up)", nil
	}
	if base.Status == vm.StatusRunning || base.DriverPID > 0 {
		return "incomplete (running leftover)", &BaseLeftover{Pool: pool, VM: base.Name, Status: base.Status, Reason: "unfinished base build is still running"}
	}
	return "incomplete (leftover)", &BaseLeftover{Pool: pool, VM: base.Name, Status: base.Status, Reason: "unfinished base build (" + base.Status + ")"}
}

func CheckLeftoverBases(cfg *config.Config, st *state.Store, drv vm.Driver, insts []vm.Instance) []BaseLeftover {
	if drv == nil {
		return nil
	}
	stateDir := ""
	if st != nil {
		stateDir = st.Dir
	}
	var out []BaseLeftover
	for i := range cfg.Pools {
		pool := &cfg.Pools[i]
		_, base := poolInstances(pool.Name, insts)
		if base == nil {
			continue
		}
		if spec, err := drv.SpecHash(cfg, pool); err == nil {
			if _, left := BaseStatus(stateDir, pool.Name, spec, base, BaseBuilding(st, base)); left != nil {
				out = append(out, *left)
			}
		}
	}
	return out
}

type MemoryReport struct {
	Total        int64              `json:"total,omitempty"`
	Available    int64              `json:"available"`
	Reserve      int64              `json:"reserve"`
	MinAvailable int64              `json:"min_available,omitempty"`
	VMs          int64              `json:"vms"`
	Budget       int64              `json:"budget,omitempty"`
	Pressure     string             `json:"pressure,omitempty"`
	PSI          float64            `json:"psi"`
	MaxPSI       float64            `json:"max_psi,omitempty"`
	Other        []hostload.OtherVM `json:"other_vms,omitempty"`
}

type LocalTargetEntry struct {
	Name, Pool, Address, HostKey string
	Port, Slots                  int
}

func readCachedJSON[T any](path string, maxAge time.Duration, newerThan ...string) (T, bool) {
	var zero T
	info, err := os.Stat(path)
	if err != nil {
		return zero, false
	}
	for _, ref := range newerThan {
		if ref != "" {
			if ri, err := os.Stat(ref); err == nil && ri.ModTime().After(info.ModTime()) {
				return zero, false
			}
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return zero, false
	}
	var wrap struct {
		GeneratedAt time.Time `json:"generated_at"`
		Data        T         `json:"data"`
	}
	if json.Unmarshal(b, &wrap) != nil || time.Since(wrap.GeneratedAt) > maxAge {
		return zero, false
	}
	return wrap.Data, true
}

func writeCachedJSON[T any](path string, now time.Time, data T) {
	b, err := json.Marshal(struct {
		GeneratedAt time.Time `json:"generated_at"`
		Data        T         `json:"data"`
	}{GeneratedAt: now, Data: data})
	if err == nil {
		_ = state.WriteAtomic(path, b, 0o600)
	}
}

func ReadCachedStatus(stateDir string, maxAge time.Duration, newerThan ...string) (*Report, bool) {
	if stateDir == "" {
		return nil, false
	}
	rep, ok := readCachedJSON[Report](filepath.Join(stateDir, "status.json"), maxAge, newerThan...)
	if !ok {
		return nil, false
	}
	return &rep, true
}

func ReadCachedLocalTargets(stateDir string, maxAge time.Duration, newerThan ...string) ([]LocalTargetEntry, bool) {
	if stateDir == "" {
		return nil, false
	}
	return readCachedJSON[[]LocalTargetEntry](filepath.Join(stateDir, "local-targets.json"), maxAge, newerThan...)
}

func (m *Manager) buildReport(ctx context.Context, insts []vm.Instance, disks []vm.Disk, overrides map[string]state.Override, verdict hostload.Verdict, load hostload.Load, loadOK bool, viewsByPool map[string][]VMView, fetchDiskIO bool) (*Report, error) {
	rep := &Report{Host: m.Cfg.Host.Name, Verdict: verdict}
	if p, ok := (diskio.Host{}).ReadPressure(); ok {
		rep.DiskPressure = &p
	}
	if loadOK {
		running, _, _ := m.vmMemory(insts)
		maxPSI := m.Cfg.Host.MaxMemoryPSI
		if load.MemPSI >= 0 {
			maxPSI = m.Cfg.Host.EffectiveMaxMemoryPSI()
		}
		ownedPIDs := map[int]bool{}
		for _, in := range insts {
			if in.DriverPID > 0 {
				ownedPIDs[in.DriverPID] = true
			}
		}
		limaHome := m.Cfg.Lima.Home
		if m.Cfg.IsIncus() {
			limaHome = ""
		}
		rep.Memory = &MemoryReport{
			Total: load.MemTotal, Available: load.MemAvailable, Reserve: int64(m.Cfg.Host.ReserveMemory),
			MinAvailable: int64(m.Cfg.Host.MinAvailableMemory),
			VMs:          running, Budget: int64(m.Cfg.Host.MaxVMMemory),
			Pressure: load.MemPressure, PSI: load.MemPSI, MaxPSI: maxPSI,
			Other: hostload.OtherVMs("/proc", limaHome, ownedPIDs),
		}
	}
	capped, prio := m.Cfg.DiskLimits()
	wantDisk := fetchDiskIO && (capped || prio != "normal")

	known := map[string]bool{}
	rep.Pools = make([]PoolReport, len(m.Cfg.Pools))
	for i := range m.Cfg.Pools {
		pool, pinned := EffectivePool(m.Cfg.Pools[i], overrides[m.Cfg.Pools[i].Name])
		known[pool.Name] = true
		spec, err := m.specHash(&pool)
		if err != nil {
			return nil, err
		}
		pr := PoolReport{
			Name: pool.Name, Kind: pool.Kind, Coordinated: pool.IsCoordinatedRunner(),
			Min: pool.VMs.Min, Max: pool.VMs.Max, Slots: pool.Slots, SlotsWhenActive: pool.SlotsWhenActive,
			Pinned: pinned, Base: "none", MinWhenIdle: pool.MinVMsWhenIdle,
			Warm: pool.Kind == config.KindRunner && pool.Runner != nil && pool.Runner.Warm != nil,
		}
		vms, base := poolInstances(pool.Name, insts)
		baseLabel, leftover := BaseStatus(m.Store.Dir, pool.Name, spec, base, m.baseBuilding(base))
		pr.Base = baseLabel
		if leftover != nil {
			rep.LeftoverBases = append(rep.LeftoverBases, *leftover)
		}
		views := viewsByPool[pool.Name]
		var diskStates []*vm.DiskState
		if wantDisk {
			diskStates = make([]*vm.DiskState, len(views))
			var wg sync.WaitGroup
			for j, v := range views {
				if v.Status != vm.StatusRunning {
					continue
				}
				wg.Add(1)
				go func(j int, name string) {
					defer wg.Done()
					if d, err := m.VM.DiskIO(ctx, name); err == nil {
						diskStates[j] = &d
					}
				}(j, v.Name)
			}
			wg.Wait()
		}
		pv := poolVerdict(&pool, verdict)
		warm := m.currentWarm(&pool)
		pr.WarmUnchecked = pr.Warm && warm == nil
		for j, v := range views {
			in := vms[v.N]
			r := VMReport{VMView: v, CPUs: in.CPUs, Memory: in.Memory}
			if pool.Kind == config.KindBuildbox {
				r.Endpoint = buildboxHostPort(m.Cfg.IsIncus(), &pool, v.Name, in.Address, false)
			}
			if v.Status != vm.StatusRunning && !v.InFlight {
				if starting, _ := m.Store.Locked(vm.StartLock(in.Name)); starting {
					r.Status = StatusStarting
				}
			}
			if diskStates != nil {
				r.Disk = diskStates[j]
			}
			if v.Status == vm.StatusRunning {
				pr.Running++
				if pool.Kind == config.KindRunner {
					pr.Capacity += activeSlots(&pool, pv)
				} else if v.Guest != nil && v.Guest.Slots > 0 {
					pr.Capacity += v.Guest.Slots
				} else {
					pr.Capacity += pool.Slots
				}
			}
			if v.Guest != nil {
				pr.Busy += v.Guest.Busy()
				if pr.Warm && v.Status == vm.StatusRunning {
					for _, s := range v.Guest.SlotStates {
						switch {
						case !s.WarmKnown:
						case s.Warm == "":
							pr.Cold++
						case warm != nil && s.Warm != warm.key:
							pr.Outdated++
						default:
							pr.Warmed++
						}
					}
				}
			}
			pr.VMs = append(pr.VMs, r)
		}
		rep.Pools[i] = pr
	}
	for _, in := range insts {
		if p, _, ok := vmspec.ParseVMName(in.Name); ok && !known[p] {
			rep.Strays = append(rep.Strays, in.Name)
		} else if p, ok := baseNamePool(in.Name); ok && !known[p] {
			rep.Strays = append(rep.Strays, in.Name)
		}
	}
	sort.Strings(rep.Strays)
	if len(disks) > 0 {
		expected := map[string]bool{}
		for i := range m.Cfg.Pools {
			p := &m.Cfg.Pools[i]
			for n := 1; n <= p.VMs.Max; n++ {
				if d := vmspec.CacheDiskFor(p, n); d != "" {
					expected[d] = true
				}
			}
		}
		for _, d := range disks {
			if !expected[d.Name] {
				rep.StrayDisks = append(rep.StrayDisks, d.Name)
			}
		}
		sort.Strings(rep.StrayDisks)
	}
	return rep, nil
}

// Status observes everything without changing anything.
func (m *Manager) Status(ctx context.Context) (*Report, error) {
	m.init()
	overrides, err := m.Store.Overrides()
	if err != nil {
		return nil, err
	}
	var (
		insts    []vm.Instance
		listErr  error
		disks    []vm.Disk
		wgFetch  sync.WaitGroup
	)
	wgFetch.Add(2)
	go func() { defer wgFetch.Done(); insts, listErr = m.VM.List(ctx) }()
	go func() { defer wgFetch.Done(); disks, _ = m.VM.ListDisks(ctx) }()
	wgFetch.Wait()
	if listErr != nil {
		return nil, listErr
	}

	var (
		load     hostload.Load
		loadErr  error
		verdict  hostload.Verdict
		wgObs    sync.WaitGroup
		obsMu    sync.Mutex
		viewsMap = make(map[string][]VMView, len(m.Cfg.Pools))
		specErr  error
	)
	wgObs.Add(1)
	go func() {
		defer wgObs.Done()
		load, loadErr = m.sampleLoad(ctx, insts)
		if loadErr != nil {
			verdict = hostload.Verdict{Reason: "cannot measure the host load: " + loadErr.Error(), Cause: "load unknown"}
		} else {
			verdict = hostload.Decide(load, m.Cfg.Host)
		}
	}()
	for i := range m.Cfg.Pools {
		pool, _ := EffectivePool(m.Cfg.Pools[i], overrides[m.Cfg.Pools[i].Name])
		spec, err := m.specHash(&pool)
		if err != nil {
			specErr = err
			continue
		}
		wgObs.Add(1)
		go func(pool config.Pool, spec string) {
			defer wgObs.Done()
			v := m.observe(ctx, &pool, insts, spec, hostload.Verdict{Allow: true}, false)
			obsMu.Lock()
			viewsMap[pool.Name] = v
			obsMu.Unlock()
		}(pool, spec)
	}
	wgObs.Wait()
	if specErr != nil {
		return nil, specErr
	}
	return m.buildReport(ctx, insts, disks, overrides, verdict, load, loadErr == nil, viewsMap, true)
}

// LastReport builds a Report from the most recent settled Pass without
// re-listing VMs, re-sampling host load, or re-probing guests.
func (m *Manager) LastReport(ctx context.Context) (*Report, error) {
	m.mu.Lock()
	insts, overrides, load, loadOK := m.lastInsts, m.lastOverrides, m.lastLoad, m.lastLoadOK
	disks, hasDisks := m.lastDisks, !m.lastDisksAt.IsZero()
	var verdict hostload.Verdict
	if m.lastVerdict != nil {
		verdict = *m.lastVerdict
	}
	viewsCopy := make(map[string][]VMView, len(m.lastViews))
	for k, v := range m.lastViews {
		viewsCopy[k] = v
	}
	m.mu.Unlock()
	if len(viewsCopy) < len(m.Cfg.Pools) {
		return m.Status(ctx)
	}
	if !hasDisks {
		disks, _ = m.VM.ListDisks(ctx)
	}
	return m.buildReport(ctx, insts, disks, overrides, verdict, load, loadOK, viewsCopy, true)
}

func fileModTime(path string) time.Time {
	if path == "" {
		return time.Time{}
	}
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

func (m *Manager) publishCache(ctx context.Context, insts []vm.Instance, overrides map[string]state.Override, verdict hostload.Verdict, observed map[string][]VMView, ovMod time.Time) {
	if m.Foreground || m.Store == nil || m.Store.Dir == "" {
		return
	}
	// Only publish status.json when every pool was freshly observed in this
	// pass so generated_at never masks stale pool views from earlier ticks.
	if len(observed) < len(m.Cfg.Pools) {
		return
	}
	for i := range m.Cfg.Pools {
		if _, ok := observed[m.Cfg.Pools[i].Name]; !ok {
			return
		}
	}
	if !fileModTime(m.Store.Path("overrides.json")).Equal(ovMod) {
		return
	}
	m.mu.Lock()
	load, loadOK := m.lastLoad, m.lastLoadOK
	disks := m.lastDisks
	now := m.Now()
	refreshDisks := m.lastDisksAt.IsZero() || now.Sub(m.lastDisksAt) >= time.Minute
	m.mu.Unlock()
	if refreshDisks {
		if d, err := m.VM.ListDisks(ctx); err == nil {
			disks = d
			m.mu.Lock()
			m.lastDisks, m.lastDisksAt = d, now
			m.mu.Unlock()
		}
	}
	if rep, err := m.buildReport(ctx, insts, disks, overrides, verdict, load, loadOK, observed, true); err == nil {
		if fileModTime(m.Store.Path("overrides.json")).Equal(ovMod) {
			writeCachedJSON(filepath.Join(m.Store.Dir, "status.json"), now, *rep)
		}
	}
	var targets []LocalTargetEntry
	for i := range m.Cfg.Pools {
		p := &m.Cfg.Pools[i]
		if p.Kind != config.KindBuildbox {
			continue
		}
		_, pub, err := m.Store.HostKey(p.Name)
		if err != nil {
			continue
		}
		vms, _ := poolInstances(p.Name, insts)
		for _, v := range observed[p.Name] {
			if v.Status != vm.StatusRunning {
				continue
			}
			in := vms[v.N]
			addr, port := p.Buildbox.Listen, vmspec.BuilderPort(p, v.N)
			if addr == "0.0.0.0" || addr == "::" {
				addr = "127.0.0.1"
			}
			if m.Cfg.IsIncus() && in.Address != "" && (addr == "127.0.0.1" || addr == "::1") {
				addr, port = in.Address, vmspec.BuilderGuestPort
			}
			targets = append(targets, LocalTargetEntry{Name: v.Name, Pool: p.Name, Address: addr, Port: port, HostKey: pub, Slots: p.Slots})
		}
	}
	if fileModTime(m.Store.Path("overrides.json")).Equal(ovMod) {
		writeCachedJSON(filepath.Join(m.Store.Dir, "local-targets.json"), now, targets)
	}
}
