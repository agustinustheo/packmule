package fleet

import (
	"fmt"
	"slices"
	"strings"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

// memBudget tracks how much memory new VMs may still claim in one pass.
type memBudget struct {
	limited            bool
	left               int64
	why                string
	maxVM, avail, taken int64
	bases              []string
	// together is how much more memory VMs may have while every running VM
	// keeps its own. It stays 0 when a stop of an idle VM would not help.
	together int64
}

func (m *Manager) allInflightLocked() map[string]string {
	out := make(map[string]string, len(m.inflight)+len(m.listedInflight))
	for k, v := range m.listedInflight {
		out[k] = v
	}
	for k, v := range m.inflight {
		out[k] = v
	}
	return out
}

func isStartingAction(a string) bool {
	return a == "start" || a == "restart" || a == "create" || a == "recycle"
}

func (m *Manager) vmMemory(insts []vm.Instance) (running, starting, unused int64) {
	m.mu.Lock()
	inflight := m.allInflightLocked()
	m.mu.Unlock()
	listed, baseRuns, baseUnknown := map[string]bool{}, map[string]bool{}, map[string]int64{}
	for _, in := range insts {
		listed[in.Name] = true
		a := inflight[in.Name]
		switch {
		case in.Status != vm.StatusRunning && !in.TracksRSS && isStartingAction(a):
			starting += m.poolMemory(in.Name)
		case in.Status == vm.StatusRunning || in.DriverPID > 0:
			var used int64
			if in.TracksRSS && in.DriverPID > 0 {
				used = m.processRSS(in.DriverPID)
			}
			if pool, ok := baseNamePool(in.Name); ok {
				if used <= 0 && a == "create" {
					baseRuns[pool] = true
					starting += in.Memory
					continue
				}
				if used <= 0 {
					baseUnknown[pool] = in.Memory
					continue
				}
				baseRuns[pool] = true
			}
			running += in.Memory
			if used > 0 {
				unused += max(0, in.Memory-used)
			}
		case isStartingAction(a):
			starting += m.poolMemory(in.Name)
		}
	}
	for name, a := range inflight {
		if listed[name] || (a != "create" && a != "recycle") {
			continue
		}
		if pool, _, ok := vmspec.ParseVMName(name); ok {
			if baseRuns[pool] {
				baseRuns[pool] = false
				continue
			}
			delete(baseUnknown, pool)
		}
		starting += m.poolMemory(name)
	}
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
		if act == "create" || act == "recycle" {
			if p, _, ok := vmspec.ParseVMName(name); ok && p == pool {
				return true
			}
		}
	}
	return false
}

func (m *Manager) poolMemory(vmName string) int64 {
	for i := range m.Cfg.Pools {
		p := &m.Cfg.Pools[i]
		if name, _, ok := vmspec.ParseVMName(vmName); (ok && name == p.Name) || vmName == vmspec.BaseName(p.Name) {
			return int64(p.Memory)
		}
	}
	return 0
}

func (m *Manager) newMemBudget(load hostload.Load, loadOK bool, insts []vm.Instance) memBudget {
	running, starting, unused := m.vmMemory(insts)
	var b memBudget
	if loadOK {
		b = memBudget{
			limited: true,
			left:    load.MemAvailable - unused - starting - int64(m.Cfg.Host.ReserveMemory),
			why:     fmt.Sprintf("host.reserve_memory (%s) would not stay available once the VMs use their memory", m.Cfg.Host.ReserveMemory),
			avail:   load.MemAvailable, taken: unused + starting,
		}
	}
	if maxVM := int64(m.Cfg.Host.MaxVMMemory); maxVM > 0 {
		if left := maxVM - running - starting; !b.limited || left < b.left {
			b = memBudget{
				limited: true, left: left,
				why:   fmt.Sprintf("packmule VMs would have more than host.max_vm_memory (%s)", config.Size(maxVM)),
				maxVM: maxVM, taken: running + starting,
			}
		}
	}
	if b.limited {
		for _, in := range insts {
			pool, ok := baseNamePool(in.Name)
			if !ok {
				continue
			}
			if m.baseBuilding(&in) {
				b.bases = append(b.bases, fmt.Sprintf("the base image of pool %s is being built", pool))
			} else if in.Status == vm.StatusRunning || in.DriverPID > 0 {
				b.bases = append(b.bases, fmt.Sprintf("the base image VM of pool %s runs", pool))
			}
		}
	}
	// QEMU returns the memory of an idle VM, so a stop only helps with vz.
	tracksRSS := slices.ContainsFunc(insts, func(in vm.Instance) bool { return in.TracksRSS && in.Status == vm.StatusRunning })
	if loadOK && !tracksRSS && len(b.bases) == 0 {
		b.together = load.MemTotal - int64(m.Cfg.Host.ReserveMemory) - running - starting
		if maxVM := int64(m.Cfg.Host.MaxVMMemory); maxVM > 0 {
			b.together = min(b.together, maxVM-running-starting)
		}
	}
	return b
}

func (m *Manager) baseBuilding(base *vm.Instance) bool { return BaseBuilding(m.Store, base) }

// BaseBuilding reports whether a base image VM holds a build or start lock.
func BaseBuilding(st *state.Store, base *vm.Instance) bool {
	if st == nil || st.Dir == "" || base == nil {
		return false
	}
	if pool, ok := baseNamePool(base.Name); ok {
		if locked, _ := st.Locked(BaseBuildLock(pool)); locked {
			return true
		}
	}
	locked, _ := st.Locked(vm.StartLock(base.Name))
	return locked
}

func (m *Manager) memRoom(pool *config.Pool) (room int, limited bool, why string) {
	m.mu.Lock()
	b := m.mem
	m.mu.Unlock()
	if wait := m.yieldWait(pool.Name); wait != "" {
		return 0, true, wait
	}
	if !b.limited || pool.Memory <= 0 {
		return 0, false, ""
	}
	room = int(max(0, b.left) / int64(pool.Memory))
	if room == 0 && m.yieldBack(pool) {
		room = 1
	}
	return room, true,
		fmt.Sprintf("not enough memory for another %s VM: %s", pool.Memory, b.why)
}

func (m *Manager) memReason(pool *config.Pool, room, want int) string {
	if wait := m.yieldWait(pool.Name); wait != "" {
		return wait
	}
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

func (m *Manager) takeMem(n int, pool *config.Pool) {
	delta := int64(n) * int64(pool.Memory)
	m.mu.Lock()
	m.mem.left -= delta
	m.mem.together -= delta
	m.mem.taken += delta
	m.mu.Unlock()
}
