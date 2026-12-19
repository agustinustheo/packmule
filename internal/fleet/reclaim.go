package fleet

import (
	"context"
	"runtime"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/vm"
)

var (
	reclaimIdleAfter       = 5 * time.Minute
	reclaimIdleTightAfter  = time.Minute
	reclaimBusyInterval    = 2 * time.Minute
	reclaimBusyBackoff     = 5 * time.Minute
	reclaimMinDrop         = int64(64 * config.MiB)
	reclaimGrowthThreshold = int64(128 * config.MiB)
	reclaimTimeout         = 20 * time.Second
)

type balloonInfo struct {
	pid int
	has bool
}

func (m *Manager) hasBalloon(in vm.Instance) bool {
	if !in.TracksRSS || in.Status != vm.StatusRunning {
		return false
	}
	prober, ok := m.VM.(vm.BalloonProber)
	if !ok {
		return true
	}
	m.mu.Lock()
	vs := m.vms[in.Name]
	cached := vs != nil && vs.balloonKnown && (in.DriverPID == 0 || vs.balloon.pid == in.DriverPID)
	hasCached := cached && vs.balloon.has
	m.mu.Unlock()
	if cached {
		return hasCached
	}
	has, err := prober.HasBalloon(in.Name)
	if err != nil {
		return false
	}
	m.mu.Lock()
	vs = m.vmStateLocked(in.Name)
	warn := !has && runtime.GOOS == "linux" && (!vs.balloonKnown || vs.balloon.pid != in.DriverPID || vs.balloon.has)
	vs.balloon, vs.balloonKnown = balloonInfo{pid: in.DriverPID, has: has}, true
	m.mu.Unlock()
	if warn {
		m.Log.Printf("%s: no active virtio-balloon device; stop the VM and let packmule start it to reclaim memory", in.Name)
	}
	return has
}

func (m *Manager) processRSS(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	if m.RSS != nil {
		return m.RSS(pid)
	}
	return hostload.ProcessRSS(pid)
}

func (m *Manager) reclaimPoolMemory(ctx context.Context, views []VMView, insts []vm.Instance, acted map[string]bool) {
	if m.Foreground {
		return
	}
	m.mu.Lock()
	load, loadOK := m.lastLoad, m.lastLoadOK
	m.mu.Unlock()
	if !loadOK {
		return
	}
	memDenied := !hostload.DecideMemory(load, m.Cfg.Host).Allow
	hostTight := load.MemAvailable < int64(m.Cfg.Host.JobMemoryFloor()) || memDenied
	idleTight := load.MemAvailable < int64(m.Cfg.Host.ReclaimThreshold()) || memDenied

	byName := make(map[string]vm.Instance, len(insts))
	for _, in := range insts {
		byName[in.Name] = in
	}
	now := m.Now()
	for _, v := range views {
		if acted[v.Name] || v.InFlight || v.Leaving || v.Status != vm.StatusRunning || v.Guest == nil || v.Guest.Version != guest.Version || !v.Guest.Balloon {
			continue
		}
		in, ok := byName[v.Name]
		if !ok || !m.hasBalloon(in) {
			continue
		}
		rss, busy := m.processRSS(in.DriverPID), v.activeWork()
		shouldRun, busyMode := false, false

		m.mu.Lock()
		if m.reclaiming[v.Name] || m.inflight[v.Name] != "" {
			m.mu.Unlock()
			continue
		}
		vs := m.vmStateLocked(v.Name)
		if busy {
			vs.reclaimDoneIdle, vs.lastReclaimRSS = false, 0
			if hostTight {
				interval := reclaimBusyInterval
				if vs.busyReclaimRSS > 0 && rss > 0 && vs.busyReclaimRSS-rss < reclaimMinDrop {
					interval = reclaimBusyBackoff
				}
				if vs.lastReclaim.IsZero() || now.Sub(vs.lastReclaim) >= interval {
					shouldRun, busyMode = true, true
				}
			}
		} else {
			vs.busyReclaimRSS = 0
			if vs.reclaimDoneIdle && vs.lastReclaimRSS == 0 && rss > 0 && !vs.lastReclaim.IsZero() && now.Sub(vs.lastReclaim) >= 10*time.Second {
				vs.lastReclaimRSS = rss
			}
			grew := rss > 0 && vs.lastReclaimRSS > 0 && rss >= vs.lastReclaimRSS+reclaimGrowthThreshold
			idleAfter := reclaimIdleAfter
			if idleTight {
				idleAfter = reclaimIdleTightAfter
			}
			cooldown := !vs.lastReclaim.IsZero() && now.Sub(vs.lastReclaim) < reclaimIdleTightAfter
			if !cooldown && v.IdleFor >= idleAfter && (!vs.reclaimDoneIdle || grew) {
				shouldRun = true
			}
		}
		if shouldRun {
			m.reclaiming[v.Name] = true
		}
		m.mu.Unlock()
		if !shouldRun {
			continue
		}

		name, wasIdle, preRSS := v.Name, !busy, rss
		args := []string{"sudo", guest.GuestPath, "drop-caches"}
		if busyMode {
			args = append(args, "--busy")
		}
		m.spawn(func() {
			defer func() {
				m.mu.Lock()
				delete(m.reclaiming, name)
				m.mu.Unlock()
			}()
			rctx, cancel := context.WithTimeout(ctx, reclaimTimeout)
			defer cancel()
			_, err := m.VM.Shell(rctx, name, nil, args...)
			m.mu.Lock()
			vs := m.vmStateLocked(name)
			vs.lastReclaim = m.Now()
			if err == nil {
				if wasIdle {
					vs.reclaimDoneIdle, vs.lastReclaimRSS = true, 0
				} else if preRSS > 0 {
					vs.busyReclaimRSS = preRSS
				}
			}
			m.mu.Unlock()
			if err != nil {
				m.Log.Printf("%s: cannot drop guest page cache: %v", name, err)
			}
		})
	}
}
