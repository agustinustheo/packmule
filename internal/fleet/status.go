package fleet

import (
	"context"
	"net"
	"os"
	"sort"
	"strconv"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

// VMReport is one VM in `packmule status`.
type VMReport struct {
	VMView
	CPUs     int    `json:"cpus"`
	Memory   int64  `json:"memory"`
	Endpoint string `json:"endpoint,omitempty"`
	// Disk is the disk caps and priority the running VM has now.
	Disk *vm.DiskState `json:"disk,omitempty"`
}

// StatusStarting is the VM status `packmule status` shows while the agent
// runs limactl start.
const StatusStarting = "Starting"

// PoolReport is one pool in `packmule status`.
type PoolReport struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Coordinated bool   `json:"coordinated,omitempty"`
	Min         int    `json:"min"`
	Max         int    `json:"max"`
	Slots       int    `json:"slots"`
	// SlotsWhenActive is the slot cap while the owner uses the host.
	SlotsWhenActive int        `json:"slots_when_active,omitempty"`
	Pinned          bool       `json:"pinned"`
	Base            string     `json:"base"`
	VMs             []VMReport `json:"vms"`
	Running         int        `json:"running"`
	Busy            int        `json:"busy"`
	Capacity        int        `json:"capacity"`
	// MinWhenIdle is min_vms_when_idle, when set.
	MinWhenIdle *int `json:"min_vms_when_idle,omitempty"`
	// With runner.warm, Warmed counts the slots of running VMs that were
	// warmed and Cold those that never were. The agent warms idle cold
	// slots one at a time.
	Warm   bool `json:"warm,omitempty"`
	Warmed int  `json:"warmed,omitempty"`
	Cold   int  `json:"cold,omitempty"`
}

// Report is the whole `packmule status` output.
type Report struct {
	Host    string           `json:"host"`
	Verdict hostload.Verdict `json:"verdict"`
	Pools   []PoolReport     `json:"pools"`
	// Strays are packmule VMs whose pool is no longer in the config.
	Strays []string `json:"strays,omitempty"`
	// StrayDisks are Lima cache disks that belong to no configured pool VM.
	StrayDisks []string `json:"stray_disks,omitempty"`
	// LeftoverBases are pool base image VMs left running, broken, or
	// half-provisioned with no build in progress.
	LeftoverBases []BaseLeftover `json:"leftover_bases,omitempty"`
	// DiskPressure is the host's disk pressure. Only Linux reports it.
	DiskPressure *diskio.Pressure `json:"disk_pressure,omitempty"`
	Memory       *MemoryReport    `json:"memory,omitempty"`
}

// BaseLeftover describes a pool base VM left running, broken, or
// half-provisioned when no build is in progress.
type BaseLeftover struct {
	Pool   string `json:"pool"`
	VM     string `json:"vm"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// BaseStatus returns the human-readable base image state for a pool and, if
// the base VM is a leftover running, broken, or half-provisioned VM with no
// build in progress, describes it.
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
			return "leftover (running)", &BaseLeftover{
				Pool: pool, VM: base.Name, Status: base.Status,
				Reason: "ready base image VM is still running",
			}
		default:
			return "leftover (" + base.Status + ")", &BaseLeftover{
				Pool: pool, VM: base.Name, Status: base.Status,
				Reason: "base image VM is " + base.Status,
			}
		}
	}
	if base.Status == vm.StatusStopped && base.DriverPID == 0 && baseSpec != "" && baseSpec != spec && hasMarker(baseSpec) {
		return "old (rebuilt on next scale-up)", nil
	}
	if base.Status == vm.StatusRunning || base.DriverPID > 0 {
		return "incomplete (running leftover)", &BaseLeftover{
			Pool: pool, VM: base.Name, Status: base.Status,
			Reason: "unfinished base build is still running",
		}
	}
	return "incomplete (leftover)", &BaseLeftover{
		Pool: pool, VM: base.Name, Status: base.Status,
		Reason: "unfinished base build (" + base.Status + ")",
	}
}

// CheckLeftoverBases reports any pool base image VMs left running, broken, or
// half-provisioned when no build is currently running.
func CheckLeftoverBases(cfg *config.Config, st *state.Store, drv vm.Driver, insts []vm.Instance) []BaseLeftover {
	var out []BaseLeftover
	stateDir := ""
	if st != nil {
		stateDir = st.Dir
	}
	if drv == nil {
		return nil
	}
	for i := range cfg.Pools {
		pool := &cfg.Pools[i]
		_, base := poolInstances(pool.Name, insts)
		if base == nil {
			continue
		}
		spec, err := drv.SpecHash(cfg, pool)
		if err != nil {
			continue
		}
		if _, left := BaseStatus(stateDir, pool.Name, spec, base, BaseBuilding(st, base)); left != nil {
			out = append(out, *left)
		}
	}
	return out
}

// MemoryReport is the host's memory in `packmule status`, in bytes.
type MemoryReport struct {
	Total     int64 `json:"total,omitempty"`
	Available int64 `json:"available"`
	Reserve   int64 `json:"reserve"`
	// MinAvailable is host.min_available_memory when set separately from reserve_memory.
	MinAvailable int64 `json:"min_available,omitempty"`
	// VMs is the configured memory of the packmule VMs that run.
	VMs int64 `json:"vms"`
	// Budget is host.max_vm_memory; 0 is no limit.
	Budget int64 `json:"budget,omitempty"`
	// Pressure is normal, warning or critical; PSI is the Linux memory PSI
	// "some avg10" in percent, or -1.
	Pressure string  `json:"pressure,omitempty"`
	PSI      float64 `json:"psi"`
	MaxPSI   float64 `json:"max_psi,omitempty"`
	// Other are VMs that packmule does not run (Linux only).
	Other []hostload.OtherVM `json:"other_vms,omitempty"`
}

// Status observes everything without changing anything.
func (m *Manager) Status(ctx context.Context) (*Report, error) {
	m.init()
	overrides, err := m.Store.Overrides()
	if err != nil {
		return nil, err
	}
	insts, err := m.VM.List(ctx)
	if err != nil {
		return nil, err
	}
	rep := &Report{Host: m.Cfg.Host.Name}
	if p, ok := (diskio.Host{}).ReadPressure(); ok {
		rep.DiskPressure = &p
	}
	if load, err := m.sampleLoad(ctx, insts); err != nil {
		rep.Verdict = hostload.Verdict{Reason: "cannot measure the host load: " + err.Error(), Cause: "load unknown"}
	} else {
		rep.Verdict = hostload.Decide(load, m.Cfg.Host)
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
	known := map[string]bool{}
	for i := range m.Cfg.Pools {
		pool, pinned := EffectivePool(m.Cfg.Pools[i], overrides[m.Cfg.Pools[i].Name])
		known[pool.Name] = true
		spec, err := m.specHash(&pool)
		if err != nil {
			return nil, err
		}
		pr := PoolReport{Name: pool.Name, Kind: pool.Kind, Coordinated: pool.IsCoordinatedRunner(), Min: pool.VMs.Min, Max: pool.VMs.Max, Slots: pool.Slots, SlotsWhenActive: pool.SlotsWhenActive, Pinned: pinned, Base: "none", MinWhenIdle: pool.MinVMsWhenIdle, Warm: pool.Kind == config.KindRunner && pool.Runner != nil && pool.Runner.Warm != nil}
		vms, base := poolInstances(pool.Name, insts)
		baseLabel, leftover := BaseStatus(m.Store.Dir, pool.Name, spec, base, m.baseBuilding(base))
		pr.Base = baseLabel
		if leftover != nil {
			rep.LeftoverBases = append(rep.LeftoverBases, *leftover)
		}
		for _, v := range m.observe(ctx, &pool, insts, spec, poolVerdict(&pool, rep.Verdict), false) {
			in := vms[v.N]
			r := VMReport{VMView: v, CPUs: in.CPUs, Memory: in.Memory}
			if pool.Kind == config.KindBuildbox {
				if ip := net.ParseIP(pool.Buildbox.Listen); ip != nil && ip.IsLoopback() {
					if in.Address != "" {
						r.Endpoint = net.JoinHostPort(in.Address, strconv.Itoa(vmspec.BuilderGuestPort))
					} else if !m.Cfg.IsIncus() {
						r.Endpoint = net.JoinHostPort(pool.Buildbox.Listen, strconv.Itoa(vmspec.BuilderPort(&pool, v.N)))
					}
				} else {
					r.Endpoint = net.JoinHostPort(pool.Buildbox.Listen, strconv.Itoa(vmspec.BuilderPort(&pool, v.N)))
				}
			}
			if v.Status != vm.StatusRunning && !v.InFlight {
				// Lima reports a VM that is still booting as Broken.
				if starting, _ := m.Store.Locked(vm.StartLock(in.Name)); starting {
					r.Status = StatusStarting
				}
			}
			if capped, prio := m.Cfg.DiskLimits(); v.Status == vm.StatusRunning && (capped || prio != "normal") {
				if d, err := m.VM.DiskIO(ctx, in.Name); err == nil {
					r.Disk = &d
				}
			}
			if v.Status == vm.StatusRunning {
				pr.Running++
				// The guest's slots, because slots_when_active can lower them.
				// A runner guest keeps all slots, so its pool's limit counts.
				if pool.Kind == config.KindRunner {
					pr.Capacity += activeSlots(&pool, poolVerdict(&pool, rep.Verdict))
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
						case s.Warm != "":
							pr.Warmed++
						default:
							pr.Cold++
						}
					}
				}
			}
			pr.VMs = append(pr.VMs, r)
		}
		rep.Pools = append(rep.Pools, pr)
	}
	for _, in := range insts {
		if p, _, ok := vmspec.ParseVMName(in.Name); ok && !known[p] {
			rep.Strays = append(rep.Strays, in.Name)
		} else if p, ok := baseNamePool(in.Name); ok && !known[p] {
			rep.Strays = append(rep.Strays, in.Name)
		}
	}
	sort.Strings(rep.Strays)
	if disks, err := m.VM.ListDisks(ctx); err == nil && len(disks) > 0 {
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
