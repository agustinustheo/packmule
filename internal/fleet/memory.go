package fleet

import (
	"fmt"
	"strings"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/lima"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

// memBudget is the memory that new VMs may still take in this pass. A VM
// takes its whole configured memory over time, so a start counts it at once.
type memBudget struct {
	limited bool
	// left is the memory new VMs may still take, in bytes.
	left int64
	// why names the limit that left comes from, for the planner's note.
	why string
	// The numbers of this pass, for the coordinator's reason: maxVM is
	// host.max_vm_memory when it is the limit, else 0; avail is what is
	// available; taken is what packmule VMs have (maxVM) or will still take
	// (reserve), new starts and creates of this pass included.
	maxVM, avail, taken int64
	// bases says which base image VMs hold memory: one per pool whose
	// base VM is built or still runs.
	bases []string
}

// vmMemory returns the memory of the packmule VMs whose QEMU or VM process
// runs, of those whose start or create runs but that do not run yet, and the
// part of the running VMs' memory that they do not use yet but will (unused).
// A start that ended after the VMs were listed still counts: the list shows
// it as stopped. unused is known only for QEMU VMs, whose process holds the
// VM's memory.
func (m *Manager) vmMemory(insts []lima.Instance) (running, starting, unused int64) {
	m.mu.Lock()
	inflight := make(map[string]string, len(m.inflight)+len(m.listedInflight))
	for k, v := range m.listedInflight {
		inflight[k] = v
	}
	for k, v := range m.inflight {
		inflight[k] = v
	}
	m.mu.Unlock()
	rss := m.RSS
	if rss == nil {
		rss = hostload.ProcessRSS
	}
	listed := map[string]bool{}
	baseRuns := map[string]bool{}
	baseUnknown := map[string]int64{}
	for _, in := range insts {
		listed[in.Name] = true
		switch a := inflight[in.Name]; {
		case in.Status != lima.StatusRunning && in.VMType != "qemu" && (a == "start" || a == "restart" || a == "create" || a == "recycle"):
			// A vz VM that boots has a process but its memory is unknown:
			// count it as starting until it runs.
			starting += m.poolMemory(in.Name)
		case in.Status == lima.StatusRunning || in.DriverPID > 0:
			// Also a Broken VM whose process still lives.
			var used int64
			if in.VMType == "qemu" && in.DriverPID > 0 {
				used = rss(in.DriverPID)
			}
			if pool, ok := baseNamePool(in.Name); ok {
				// A base VM counts against max_vm_memory only while a build of
				// that base is actively in progress; a leftover base VM from an
				// earlier agent crash or restart must never block new VMs.
				building := a == "create" || m.baseBuilding(&in) || hasInflightPoolCreate(inflight, pool)
				if !building {
					continue
				}
				if used <= 0 && a == "create" {
					// A base built in the background while old VMs serve
					// (vz): its memory is unknown, so it counts as starting,
					// and a VM create that waits for it counts no more.
					baseRuns[pool] = true
					starting += in.Memory
					continue
				}
				if used <= 0 {
					// What a base VM still takes is unknown (vz): the create
					// it builds for counts as starting instead, below.
					baseUnknown[pool] = in.Memory
					continue
				}
				baseRuns[pool] = true
			}
			running += in.Memory
			if used > 0 {
				unused += max(0, in.Memory-used)
			}
		case a == "start" || a == "restart" || a == "create" || a == "recycle":
			starting += m.poolMemory(in.Name)
		}
	}
	for name, a := range inflight {
		if listed[name] || (a != "create" && a != "recycle") {
			continue
		}
		// A create first builds the pool's base image: while that runs, one
		// create's memory is the base VM's, counted above.
		pool, _, ok := vmspec.ParseVMName(name)
		if ok && baseRuns[pool] {
			baseRuns[pool] = false
			continue
		}
		if ok {
			delete(baseUnknown, pool)
		}
		starting += m.poolMemory(name)
	}
	// A base VM being built by another packmule process (holding a build lock)
	// with no local create still holds its memory while that build runs.
	for _, mem := range baseUnknown {
		running += mem
	}
	return running, starting, unused
}

func baseNamePool(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, vmspec.Prefix)
	if !ok {
		return "", false
	}
	pool, ok := strings.CutSuffix(rest, "-base")
	return pool, ok && pool != ""
}

func hasInflightPoolCreate(inflight map[string]string, pool string) bool {
	for name, act := range inflight {
		if act != "create" && act != "recycle" {
			continue
		}
		if p, _, ok := vmspec.ParseVMName(name); ok && p == pool {
			return true
		}
	}
	return false
}

// poolMemory is the configured memory of a VM's pool, its base VM included.
func (m *Manager) poolMemory(vm string) int64 {
	for i := range m.Cfg.Pools {
		p := &m.Cfg.Pools[i]
		if name, _, ok := vmspec.ParseVMName(vm); (ok && name == p.Name) || vm == vmspec.BaseName(p.Name) {
			return int64(p.Memory)
		}
	}
	return 0
}

// newMemBudget works out how much memory new VMs may take: what is available
// above host.reserve_memory, and what host.max_vm_memory still allows.
func (m *Manager) newMemBudget(load hostload.Load, loadOK bool, insts []lima.Instance) memBudget {
	running, starting, unused := m.vmMemory(insts)
	var b memBudget
	// The notes name the limit but no live numbers, so the planner logs
	// them once, not on every pass; packmule status shows the numbers.
	if loadOK {
		b = memBudget{limited: true,
			left:  load.MemAvailable - unused - starting - int64(m.Cfg.Host.ReserveMemory),
			why:   fmt.Sprintf("host.reserve_memory (%s) would not stay available once the VMs use their memory", m.Cfg.Host.ReserveMemory),
			avail: load.MemAvailable, taken: unused + starting}
	}
	if max := int64(m.Cfg.Host.MaxVMMemory); max > 0 {
		left := max - running - starting
		if !b.limited || left < b.left {
			b = memBudget{limited: true, left: left,
				why:   fmt.Sprintf("packmule VMs would have more than host.max_vm_memory (%s)", config.Size(max)),
				maxVM: max, taken: running + starting}
		}
	}
	if b.limited {
		m.mu.Lock()
		inflight := make(map[string]string, len(m.inflight)+len(m.listedInflight))
		for k, v := range m.listedInflight {
			inflight[k] = v
		}
		for k, v := range m.inflight {
			inflight[k] = v
		}
		m.mu.Unlock()
		for _, in := range insts {
			pool, ok := baseNamePool(in.Name)
			if !ok {
				continue
			}
			switch {
			case m.baseBuilding(&in):
				b.bases = append(b.bases, fmt.Sprintf("the base image of pool %s is being built", pool))
			case (in.Status == lima.StatusRunning || in.DriverPID > 0) && (inflight[in.Name] == "create" || hasInflightPoolCreate(inflight, pool)):
				b.bases = append(b.bases, fmt.Sprintf("the base image VM of pool %s runs", pool))
			}
		}
	}
	return b
}

// baseBuilding says whether a base image VM is being built: ensureBase holds
// BaseBuildLock for the full build, and limactl start also holds StartLock.
func (m *Manager) baseBuilding(base *lima.Instance) bool {
	return BaseBuilding(m.Store, base)
}

// BaseBuilding reports whether a base image VM currently holds a build or start lock.
func BaseBuilding(st *state.Store, base *lima.Instance) bool {
	if st == nil || st.Dir == "" || base == nil {
		return false
	}
	if pool, ok := baseNamePool(base.Name); ok {
		if locked, _ := st.Locked(BaseBuildLock(pool)); locked {
			return true
		}
	}
	locked, _ := st.Locked(lima.StartLock(base.Name))
	return locked
}

// memRoom returns how many more VMs of the pool fit in memory now, whether
// memory limits them at all, and why.
func (m *Manager) memRoom(pool *config.Pool) (room int, limited bool, why string) {
	m.mu.Lock()
	b := m.mem
	m.mu.Unlock()
	if !b.limited || pool.Memory <= 0 {
		return 0, false, ""
	}
	return int(max(0, b.left) / int64(pool.Memory)), true,
		fmt.Sprintf("not enough memory for another %s VM: %s", pool.Memory, b.why)
}

// memReason is memRoom's why with the numbers of this pass, for the
// coordinator, which shows it once per heartbeat instead of logging it. room
// of the want more VMs of the pool fit.
func (m *Manager) memReason(pool *config.Pool, room, want int) string {
	m.mu.Lock()
	b := m.mem
	m.mu.Unlock()
	var live string
	if b.maxVM > 0 {
		live = fmt.Sprintf("host.max_vm_memory %s, packmule VMs have %s", config.Size(b.maxVM), config.Size(b.taken))
	} else {
		live = fmt.Sprintf("host.reserve_memory %s, %s available", m.Cfg.Host.ReserveMemory, config.Size(b.avail))
		if b.taken > 0 {
			live += fmt.Sprintf(", of which packmule VMs will still take %s", config.Size(b.taken))
		}
	}
	for _, s := range b.bases {
		live += "; " + s
	}
	if room > 0 {
		return fmt.Sprintf("memory for %d of %d more %s VMs: %s", room, want, pool.Memory, live)
	}
	return fmt.Sprintf("not enough memory for another %s VM: %s", pool.Memory, live)
}

// takeMem counts the memory of VMs the planner just started.
func (m *Manager) takeMem(n int, pool *config.Pool) {
	m.mu.Lock()
	m.mem.left -= int64(n) * int64(pool.Memory)
	m.mem.taken += int64(n) * int64(pool.Memory)
	m.mu.Unlock()
}
