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

// Tunable intervals for guest page-cache reclaim on QEMU VMs with virtio-balloon.
// Tests lower them.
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

// hasBalloon reports whether a running VM has an active virtio-balloon device
// with free-page-reporting enabled. Backends implementing vm.BalloonProber
// (such as Lima) are probed and cached per DriverPID; other RSS-tracking
// backends rely on the guest's reported virtio_balloon feature flag directly.
func (m *Manager) hasBalloon(in vm.Instance) bool {
	if !in.TracksRSS || in.Status != vm.StatusRunning {
		return false
	}
	prober, ok := m.VM.(vm.BalloonProber)
	if !ok {
		// Without a host-side monitor prober, reclaimPoolMemory still gates on
		// v.Guest.Balloon (the guest kernel's virtio_balloon feature flag).
		return true
	}
	m.mu.Lock()
	cached, ok := m.balloonState[in.Name]
	m.mu.Unlock()
	if ok && (in.DriverPID == 0 || cached.pid == in.DriverPID) {
		return cached.has
	}
	has, err := prober.HasBalloon(in.Name)
	if err != nil {
		return false
	}
	m.mu.Lock()
	prev, hadPrev := m.balloonState[in.Name]
	m.balloonState[in.Name] = balloonInfo{pid: in.DriverPID, has: has}
	m.mu.Unlock()
	if !has && runtime.GOOS == "linux" && (!hadPrev || prev.pid != in.DriverPID || prev.has) {
		m.Log.Printf("%s: no active virtio-balloon device; stop the VM and let packmule start it to reclaim memory", in.Name)
	}
	return has
}

func (m *Manager) processRSS(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	rss := m.RSS
	if rss == nil {
		rss = hostload.ProcessRSS
	}
	return rss(pid)
}

// reclaimPoolMemory releases clean guest page cache on running QEMU VMs whose
// host balloon device and guest virtio_balloon driver both support free page
// reporting:
//   - Idle VMs drop caches (without sync) once after reclaimIdleAfter (5 min,
//     or 1 min when host memory is below ReclaimThreshold or pressure triggers),
//     and again only if QEMU RSS grows by at least 128 MiB.
//   - Busy VMs run gentle LRU reclaim (--busy: 512 MiB via cgroup memory.reclaim
//     or page cache only, keeping dentries/inodes hot) only when host memory is
//     below the job admission floor or memory pressure triggers, backing off
//     from 2 min to 5 min if QEMU RSS did not drop by at least 64 MiB.
//
// Callers must pass acted with any VMs scheduled for Stop/Delete/Recycle/Restart
// in this pass so reclaim never races a lifecycle action.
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
		rss := m.processRSS(in.DriverPID)
		busy := v.activeWork()

		shouldRun := false
		busyMode := false

		m.mu.Lock()
		if m.reclaiming[v.Name] || m.inflight[v.Name] != "" {
			m.mu.Unlock()
			continue
		}
		lastAt := m.lastReclaim[v.Name]
		if busy {
			m.reclaimDoneIdle[v.Name] = false
			m.lastReclaimRSS[v.Name] = 0
			if hostTight {
				interval := reclaimBusyInterval
				if prevRSS := m.busyReclaimRSS[v.Name]; prevRSS > 0 && rss > 0 && prevRSS-rss < reclaimMinDrop {
					interval = reclaimBusyBackoff
				}
				if lastAt.IsZero() || now.Sub(lastAt) >= interval {
					shouldRun = true
					busyMode = true
				}
			}
		} else {
			m.busyReclaimRSS[v.Name] = 0
			if m.reclaimDoneIdle[v.Name] && m.lastReclaimRSS[v.Name] == 0 && rss > 0 && !lastAt.IsZero() && now.Sub(lastAt) >= 10*time.Second {
				m.lastReclaimRSS[v.Name] = rss
			}
			grew := rss > 0 && m.lastReclaimRSS[v.Name] > 0 && rss >= m.lastReclaimRSS[v.Name]+reclaimGrowthThreshold
			idleAfter := reclaimIdleAfter
			if idleTight {
				idleAfter = reclaimIdleTightAfter
			}
			cooldown := !lastAt.IsZero() && now.Sub(lastAt) < reclaimIdleTightAfter
			if !cooldown && v.IdleFor >= idleAfter && (!m.reclaimDoneIdle[v.Name] || grew) {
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
		name := v.Name
		wasIdle := !busy
		preRSS := rss
		args := []string{"sudo", guest.GuestPath, "drop-caches"}
		if busyMode {
			args = append(args, "--busy")
		}
		run := func() {
			defer func() {
				m.mu.Lock()
				delete(m.reclaiming, name)
				m.mu.Unlock()
			}()
			rctx, cancel := context.WithTimeout(ctx, reclaimTimeout)
			defer cancel()
			_, err := m.VM.Shell(rctx, name, nil, args...)
			m.mu.Lock()
			m.lastReclaim[name] = m.Now()
			if err == nil {
				if wasIdle {
					m.reclaimDoneIdle[name] = true
					m.lastReclaimRSS[name] = 0
				} else if preRSS > 0 {
					m.busyReclaimRSS[name] = preRSS
				}
			}
			m.mu.Unlock()
			if err != nil {
				m.Log.Printf("%s: cannot drop guest page cache: %v", name, err)
			}
		}
		if m.Wait {
			run()
			continue
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			run()
		}()
	}
}
