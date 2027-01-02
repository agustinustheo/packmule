package fleet

import (
	"fmt"
	"slices"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
)

const (
	// yieldAfter is how long a pool is below its minimum, and the VM of the
	// other pool idle, before that VM stops. Most blocked starts clear sooner.
	yieldAfter = 2 * time.Minute
	// yieldHold is how long the stopped pool lets the waiting pool start first.
	yieldHold = 3 * time.Minute
	// yieldEvery is the shortest time between two such stops, and yieldRetry
	// the time after a stop that did not bring both pools back.
	yieldEvery = 30 * time.Minute
	yieldRetry = 4 * time.Hour
)

// memYield is the last time an idle VM of pool from stopped to return its
// memory, so that a VM of pool to could start.
type memYield struct {
	to, from      string
	at, holdUntil time.Time
	holding       bool // to has not started yet
	open          bool // not both pools are back at their minimum
}

// yieldTo returns the pool that waits for memory an idle VM of this pool can
// return to the host, or "".
func (m *Manager) yieldTo(pool *config.Pool) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, wait := m.Now(), yieldEvery
	if m.yield.open {
		wait = yieldRetry
	}
	if m.Foreground || (!m.yield.at.IsZero() && now.Sub(m.yield.at) < wait) {
		return ""
	}
	for i := range m.Cfg.Pools {
		p := &m.Cfg.Pools[i]
		since := m.poolStateLocked(p.Name).shortSince
		if p.Name == pool.Name || since.IsZero() || now.Sub(since) < yieldAfter {
			continue
		}
		// How much an idle VM holds is unknown on vz. Count on half.
		if need := int64(p.Memory); m.mem.left < need && m.mem.together >= need && m.mem.left+int64(pool.Memory)/2 >= need {
			return p.Name
		}
	}
	return ""
}

// noteYield updates what yieldTo and yieldWait need after a pool was planned.
func (m *Manager) noteYield(pool, to string, plan Plan, views []VMView, allow bool) {
	started := len(plan.Start)+len(plan.Create) > 0
	settled := !started && !slices.ContainsFunc(views, func(v VMView) bool { return v.InFlight })
	m.mu.Lock()
	defer m.mu.Unlock()
	now, ps, y := m.Now(), m.poolStateLocked(pool), &m.yield
	switch {
	case !plan.Short:
		ps.shortSince = time.Time{}
	case ps.shortSince.IsZero():
		ps.shortSince = now
	}
	ok := allow && !plan.Short
	switch pool {
	case y.to:
		if started {
			y.holding = false
		} else if ok {
			y.holdUntil = time.Time{} // it needs no more VMs
		}
	case y.from:
		if ok && settled {
			y.holding = y.holding && now.Before(y.holdUntil)
			y.open = y.holding || !m.poolStateLocked(y.to).shortSince.IsZero()
		}
	}
	if plan.Yielded {
		*y = memYield{to: to, from: pool, at: now, holdUntil: now.Add(yieldHold), holding: true, open: true}
		m.Log.Printf("pool %s: stopping an idle VM, because pool %s waits for memory that only a stop returns to the host", pool, to)
	}
}

// yieldScaled runs before the pools are planned. A pool that may not start a VM
// or needs none does not wait for one, and a manual scale ends the hold of its
// pool.
func (m *Manager) yieldScaled(overrides map[string]state.Override, verdict hostload.Verdict) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.Cfg.Pools {
		pool, pinned := EffectivePool(p, overrides[p.Name])
		if v := poolVerdict(&pool, verdict); !v.Allow || pool.MinVMs(v.UserActive) == 0 {
			m.poolStateLocked(pool.Name).shortSince = time.Time{}
		}
		if pinned && m.yield.from == pool.Name {
			m.yield.holdUntil = time.Time{}
		}
	}
}

// yieldWait says why a pool that gave up its memory does not start a VM yet.
func (m *Manager) yieldWait(pool string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if y := m.yield; y.holding && y.from == pool && m.Now().Before(y.holdUntil) {
		return fmt.Sprintf("pool %s starts first in the memory of the VM that stopped", y.to)
	}
	return ""
}

// yieldBack reports whether a pool may start its stopped VM again below the
// reserve: the waiting pool did not start, and without this both would be down.
func (m *Manager) yieldBack(pool *config.Pool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	y := m.yield
	return y.holding && y.from == pool.Name && !m.Now().Before(y.holdUntil) &&
		!m.poolStateLocked(pool.Name).shortSince.IsZero() && m.mem.together >= int64(pool.Memory)
}
