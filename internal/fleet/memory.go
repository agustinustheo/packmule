package fleet

import (
	"fmt"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/lima"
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
}

// vmMemory returns the memory of the packmule VMs that run, and of those
// whose start or create runs but that do not run yet. A start that ended
// after the VMs were listed still counts: the list shows it as stopped.
func (m *Manager) vmMemory(insts []lima.Instance) (running, starting int64) {
	m.mu.Lock()
	inflight := make(map[string]string, len(m.inflight)+len(m.listedInflight))
	for k, v := range m.listedInflight {
		inflight[k] = v
	}
	for k, v := range m.inflight {
		inflight[k] = v
	}
	m.mu.Unlock()
	listed := map[string]bool{}
	for _, in := range insts {
		listed[in.Name] = true
		switch a := inflight[in.Name]; {
		case in.Status == lima.StatusRunning:
			running += in.Memory
		case a == "start" || a == "create" || a == "recycle":
			starting += m.poolMemory(in.Name)
		}
	}
	for name, a := range inflight {
		if !listed[name] && (a == "create" || a == "recycle") {
			starting += m.poolMemory(name)
		}
	}
	return running, starting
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
	running, starting := m.vmMemory(insts)
	var b memBudget
	if loadOK {
		b = memBudget{limited: true,
			left: load.MemAvailable - starting - int64(m.Cfg.Host.ReserveMemory),
			why: fmt.Sprintf("%s is available, %s of it for VMs that start now, and %s stays free (host.reserve_memory)",
				config.Size(load.MemAvailable), config.Size(starting), m.Cfg.Host.ReserveMemory)}
	}
	if max := int64(m.Cfg.Host.MaxVMMemory); max > 0 {
		left := max - running - starting
		if !b.limited || left < b.left {
			b = memBudget{limited: true, left: left,
				why: fmt.Sprintf("packmule VMs have %s of the %s host.max_vm_memory", config.Size(running+starting), config.Size(max))}
		}
	}
	return b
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

// takeMem counts the memory of VMs the planner just started.
func (m *Manager) takeMem(n int, pool *config.Pool) {
	m.mu.Lock()
	m.mem.left -= int64(n) * int64(pool.Memory)
	m.mu.Unlock()
}
