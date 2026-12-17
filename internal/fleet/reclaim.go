package fleet

import (
	"context"
	"runtime"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/lima"
)

// Tunable intervals for guest page-cache reclaim on QEMU VMs with virtio-balloon.
// Tests lower them.
var (
	reclaimInterval        = time.Minute
	reclaimIdleAfter       = time.Minute
	reclaimGrowthThreshold = int64(128 * config.MiB)
	reclaimTimeout         = 20 * time.Second
)

type balloonInfo struct {
	pid int
	has bool
}

// hasBalloon reports whether a running QEMU VM has an active virtio-balloon
// device, caching the probe result per QEMU process PID.
func (m *Manager) hasBalloon(in lima.Instance) bool {
	if in.VMType != "qemu" || in.Status != lima.StatusRunning {
		return false
	}
	m.mu.Lock()
	cached, ok := m.balloonState[in.Name]
	m.mu.Unlock()
	if ok && (in.DriverPID == 0 || cached.pid == in.DriverPID) {
		return cached.has
	}
	has, err := m.Lima.HasBalloon(in.Name)
	if err != nil {
		return false
	}
	m.mu.Lock()
	prev, hadPrev := m.balloonState[in.Name]
	m.balloonState[in.Name] = balloonInfo{pid: in.DriverPID, has: has}
	m.mu.Unlock()
	if !has && runtime.GOOS == "linux" && (!hadPrev || prev.pid != in.DriverPID || prev.has) {
		m.Log.Printf("%s: no active virtio-balloon device; restart the VM to reclaim memory", in.Name)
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

// reclaimPoolMemory drops guest page cache on running QEMU VMs that have an
// active virtio-balloon device so free-page-reporting returns unused host RAM:
//   - Idle VMs drop caches (with sync) after reclaimIdleAfter, and again only
//     when host memory is tight or the QEMU process RSS grows by at least 128 MiB.
//   - Busy VMs drop clean caches (--no-sync) at most once per reclaimInterval
//     when host available memory drops below ReclaimThreshold or memory pressure
//     closes the admission gate.
func (m *Manager) reclaimPoolMemory(ctx context.Context, views []VMView, insts []lima.Instance) {
	if m.Foreground {
		return
	}
	m.mu.Lock()
	load, loadOK := m.lastLoad, m.lastLoadOK
	m.mu.Unlock()
	if !loadOK {
		return
	}
	lowHostMem := load.MemAvailable < int64(m.Cfg.Host.ReclaimThreshold()) || !hostload.DecideMemory(load, m.Cfg.Host).Allow

	byName := make(map[string]lima.Instance, len(insts))
	for _, in := range insts {
		byName[in.Name] = in
	}
	now := m.Now()
	for _, v := range views {
		if v.InFlight || v.Leaving || v.Status != lima.StatusRunning || v.Guest == nil || v.Guest.Version != guest.Version {
			continue
		}
		in, ok := byName[v.Name]
		if !ok || !m.hasBalloon(in) {
			continue
		}
		rss := m.processRSS(in.DriverPID)
		busy := v.activeWork()

		shouldRun := false
		noSync := false

		m.mu.Lock()
		if m.reclaiming[v.Name] {
			m.mu.Unlock()
			continue
		}
		lastAt := m.lastReclaim[v.Name]
		cooldown := !lastAt.IsZero() && now.Sub(lastAt) < reclaimInterval
		if busy {
			m.reclaimDoneIdle[v.Name] = false
			m.lastReclaimRSS[v.Name] = 0
			if lowHostMem && !cooldown {
				shouldRun = true
				noSync = true
			}
		} else {
			if m.reclaimDoneIdle[v.Name] && m.lastReclaimRSS[v.Name] == 0 && rss > 0 && !lastAt.IsZero() && now.Sub(lastAt) >= 10*time.Second {
				m.lastReclaimRSS[v.Name] = rss
			}
			grew := rss > 0 && m.lastReclaimRSS[v.Name] > 0 && rss >= m.lastReclaimRSS[v.Name]+reclaimGrowthThreshold
			if !cooldown && (lowHostMem || (v.IdleFor >= reclaimIdleAfter && (!m.reclaimDoneIdle[v.Name] || grew))) {
				shouldRun = true
				noSync = false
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
		args := []string{"sudo", guest.GuestPath, "drop-caches"}
		if noSync {
			args = append(args, "--no-sync")
		}
		run := func() {
			defer func() {
				m.mu.Lock()
				delete(m.reclaiming, name)
				m.mu.Unlock()
			}()
			rctx, cancel := context.WithTimeout(ctx, reclaimTimeout)
			defer cancel()
			_, err := m.Lima.Shell(rctx, name, nil, args...)
			m.mu.Lock()
			m.lastReclaim[name] = m.Now()
			if err == nil && wasIdle {
				m.reclaimDoneIdle[name] = true
				m.lastReclaimRSS[name] = 0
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
