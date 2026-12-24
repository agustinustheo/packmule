package fleet

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/vm"
)

var (
	warmPollInterval = 10 * time.Minute
	warmFetchRetry   = 2 * time.Minute
	warmFetchTimeout = 2 * time.Minute
	warmRetryAfter   = 30 * time.Minute
	warmRetryMax     = 6 * time.Hour
	warmTimeout      = 45 * time.Minute
	warmStopTimeout  = 30 * time.Second
)

type warmFailure struct {
	key   string
	n     int
	until time.Time
}

// WarmReader reads files from a repository's default branch.
type WarmReader interface {
	FileSHAs(ctx context.Context, repo string, paths []string) (map[string]string, error)
	Blob(ctx context.Context, repo, sha string) ([]byte, error)
}

type warmInput struct {
	spec, key, logged string
	tar               []byte
	shas              map[string]string
	next              time.Time
}

func warmPool(pool *config.Pool) bool { return pool.IsCoordinatedRunner() && pool.Runner.Warm != nil }

func warmSpecID(pool *config.Pool) string {
	w := pool.Runner.Warm
	return pool.Runner.WarmRepo() + "\x00" + w.Script + "\x00" + strings.Join(w.Files, "\x00")
}

func warmKey(w *config.WarmSpec, shas map[string]string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", w.Script)
	files := slices.Clone(w.Files)
	sort.Strings(files)
	for _, f := range files {
		sha := shas[f]
		if sha == "" {
			sha = "-"
		}
		fmt.Fprintf(h, "%s\x00%s\x00", f, sha)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func warmTar(script string, files map[string][]byte) ([]byte, error) {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	add := func(name string, mode int64, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	if err := add("warm.sh", 0o755, []byte(script)); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	dirs := map[string]bool{}
	for name := range files {
		names = append(names, name)
		for d := path.Dir(name); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	sort.Strings(names)
	dirList := make([]string, 0, len(dirs))
	for d := range dirs {
		dirList = append(dirList, d)
	}
	sort.Strings(dirList)
	for _, d := range dirList {
		if err := tw.WriteHeader(&tar.Header{Name: d + "/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
			return nil, err
		}
	}
	for _, name := range names {
		if err := add(name, 0o644, files[name]); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (m *Manager) refreshWarm(ctx context.Context, pool *config.Pool) {
	if m.Foreground || !warmPool(pool) {
		return
	}
	reader, ok := m.GH.(WarmReader)
	if !ok {
		return
	}
	spec := warmSpecID(pool)
	m.mu.Lock()
	ps := m.poolStateLocked(pool.Name)
	cur := m.warm[pool.Name]
	if cur != nil && cur.spec != spec {
		cur = nil
	}
	due := (cur == nil || !m.Now().Before(cur.next)) && !ps.warmFetching
	if due {
		ps.warmFetching = true
	}
	m.mu.Unlock()
	if !due {
		return
	}
	p := *pool
	m.spawn(func() {
		fctx, cancel := context.WithTimeout(ctx, warmFetchTimeout)
		defer cancel()
		next, err := m.fetchWarm(fctx, &p, reader, cur)
		m.storeWarm(&p, spec, next, err)
		m.signalWake()
	})
}

func (m *Manager) storeWarm(pool *config.Pool, spec string, next *warmInput, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.poolStateLocked(pool.Name).warmFetching = false
	cur := m.warm[pool.Name]
	if cur != nil && cur.spec != spec {
		cur = nil
	}
	if err != nil {
		if cur == nil {
			cur = &warmInput{spec: spec}
			m.warm[pool.Name] = cur
		}
		if msg := err.Error(); cur.logged != msg {
			m.Log.Printf("pool %s: cannot read the warm files of %s: %v", pool.Name, pool.Runner.WarmRepo(), err)
			cur.logged = msg
		}
		cur.next = m.Now().Add(warmFetchRetry)
		return
	}
	if cur != nil && cur.key != "" && cur.key != next.key {
		m.Log.Printf("pool %s: the warm files changed; warming the slots again", pool.Name)
	}
	if cur == nil || cur.key != next.key {
		var missing []string
		for _, f := range pool.Runner.Warm.Files {
			if next.shas[f] == "" {
				missing = append(missing, f)
			}
		}
		if len(missing) > 0 {
			m.Log.Printf("pool %s: runner.warm.files not found on the default branch of %s: %s; the warm script runs without them", pool.Name, pool.Runner.WarmRepo(), strings.Join(missing, ", "))
		}
	}
	next.spec, next.next = spec, m.Now().Add(warmPollInterval)
	m.warm[pool.Name] = next
}

func (m *Manager) fetchWarm(ctx context.Context, pool *config.Pool, reader WarmReader, cur *warmInput) (*warmInput, error) {
	w, repo := pool.Runner.Warm, pool.Runner.WarmRepo()
	shas := map[string]string{}
	if len(w.Files) > 0 {
		var err error
		if shas, err = reader.FileSHAs(ctx, repo, w.Files); err != nil {
			return nil, err
		}
	}
	key := warmKey(w, shas)
	if cur != nil && cur.key == key {
		return &warmInput{key: key, tar: cur.tar, shas: shas}, nil
	}
	files := make(map[string][]byte, len(shas))
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
		sem      = make(chan struct{}, 8)
	)
	for _, f := range w.Files {
		sha, ok := shas[f]
		if !ok {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(f, sha string) {
			defer wg.Done()
			defer func() { <-sem }()
			data, err := reader.Blob(ctx, repo, sha)
			mu.Lock()
			if err != nil && firstErr == nil {
				firstErr = err
			} else if err == nil {
				files[f] = data
			}
			mu.Unlock()
		}(f, sha)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	tb, err := warmTar(w.Script, files)
	if err != nil {
		return nil, err
	}
	if len(tb) > 60<<20 {
		return nil, fmt.Errorf("the warm files are %d MiB together, more than 60 MiB", len(tb)>>20)
	}
	return &warmInput{key: key, tar: tb, shas: shas}, nil
}

func (m *Manager) currentWarm(pool *config.Pool) *warmInput {
	if !warmPool(pool) {
		return nil
	}
	spec := warmSpecID(pool)
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.warm[pool.Name]; w != nil && w.key != "" && w.spec == spec {
		return w
	}
	return nil
}

func (m *Manager) warmHeld(vmName string, slot int) bool {
	key := slotKey(vmName, slot)
	m.mu.Lock()
	defer m.mu.Unlock()
	return key == m.warmBusy || key == m.warmSeed
}

func (m *Manager) warmCurrent(pool *config.Pool, s guest.Slot) bool {
	w := m.currentWarm(pool)
	return w == nil || !s.WarmKnown || s.Warm == w.key
}

func (m *Manager) warmSlots(ctx context.Context, pool *config.Pool, views []VMView, verdict hostload.Verdict, bound, acted map[string]bool) {
	if m.Foreground || !warmPool(pool) {
		return
	}
	if !verdict.Allow {
		m.mu.Lock()
		if m.warmCancel != nil && m.warmPoolName == pool.Name {
			m.warmCancel()
		}
		m.mu.Unlock()
		return
	}
	w := m.currentWarm(pool)
	if w == nil {
		return
	}
	m.mu.Lock()
	busy := m.warmBusy != ""
	m.mu.Unlock()
	if busy {
		return
	}
	type cand struct {
		vm         string
		slot, seed int
		cold       bool
	}
	var cands []cand
	limit := activeSlots(pool, verdict)
	for _, v := range views {
		if v.InFlight || v.Status != vm.StatusRunning || v.Outdated || acted[v.Name] || v.Guest == nil || !v.Guest.Ready || v.Guest.Version != guest.Version {
			continue
		}
		m.mu.Lock()
		cleaning := m.cleaning[v.Name]
		m.mu.Unlock()
		free := func(s guest.Slot) bool {
			return !s.Listener && !s.Worker && !s.Locked && !bound[slotKey(v.Name, s.Number)] && cleaning != s.Number
		}
		seed := 0
		for _, s := range v.Guest.SlotStates {
			if s.Warm == w.key && free(s) {
				seed = s.Number
				break
			}
		}
		for _, s := range v.Guest.SlotStates {
			key := slotKey(v.Name, s.Number)
			if s.Number > limit || !s.WarmKnown || s.Warm == w.key || !free(s) || m.inBackoff(v.Name, s.Number) {
				continue
			}
			m.mu.Lock()
			f, failed := m.warmFail[key]
			m.mu.Unlock()
			if failed && f.key == w.key && m.Now().Before(f.until) {
				continue
			}
			c := cand{vm: v.Name, slot: s.Number, cold: s.Warm == ""}
			if c.cold {
				c.seed = seed
			}
			cands = append(cands, c)
		}
	}
	if len(cands) == 0 {
		return
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].cold && !cands[j].cold })
	c := cands[0]
	key := slotKey(c.vm, c.slot)
	m.mu.Lock()
	if m.warmBusy != "" {
		m.mu.Unlock()
		return
	}
	m.warmBusy = key
	if c.seed > 0 {
		m.warmSeed = slotKey(c.vm, c.seed)
	}
	wctx, cancel := context.WithTimeout(ctx, warmTimeout)
	stopped := false
	m.warmCancel = func() { stopped = true; cancel() }
	m.warmPoolName = pool.Name
	m.mu.Unlock()

	drv, logger := m.VM, m.Log
	m.spawn(func() {
		defer func() {
			cancel()
			m.mu.Lock()
			m.warmBusy, m.warmSeed, m.warmCancel, m.warmPoolName = "", "", nil, ""
			m.mu.Unlock()
			m.signalWake()
		}()
		what := "warming its caches"
		if !c.cold {
			what = "warming its caches again for the new warm files"
		}
		logger.Printf("%s: slot %d: %s", c.vm, c.slot, what)
		start := time.Now()
		if c.seed > 0 {
			if _, err := drv.Shell(wctx, c.vm, nil, "sudo", guest.GuestPath, "slot-seed", strconv.Itoa(c.slot), strconv.Itoa(c.seed), w.key); err != nil {
				logger.Printf("%s: slot %d: cannot copy the caches of slot %d; the warm-up downloads them: %v", c.vm, c.slot, c.seed, err)
			}
			m.mu.Lock()
			m.warmSeed = ""
			m.mu.Unlock()
			m.signalWake()
		}
		shellDone, stopDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopDone)
			select {
			case <-shellDone:
			case <-wctx.Done():
			}
			if wctx.Err() == nil {
				return
			}
			sctx, scancel := context.WithTimeout(context.Background(), warmStopTimeout)
			defer scancel()
			if _, err := drv.Shell(sctx, c.vm, nil, "sudo", guest.GuestPath, "slot-warm-stop", strconv.Itoa(c.slot)); err != nil {
				logger.Printf("%s: slot %d: cannot stop the warm script in the VM: %v", c.vm, c.slot, err)
			}
		}()
		_, err := drv.Shell(wctx, c.vm, bytes.NewReader(w.tar), "sudo", guest.GuestPath, "slot-warm", strconv.Itoa(c.slot), w.key, "0")
		close(shellDone)
		<-stopDone
		m.mu.Lock()
		halted := stopped
		m.mu.Unlock()
		if err != nil && (halted || ctx.Err() != nil) {
			logger.Printf("%s: slot %d: the warm-up stopped because the host takes no new work", c.vm, c.slot)
			return
		}
		if err != nil {
			m.mu.Lock()
			f := m.warmFail[key]
			if f.key != w.key {
				f = warmFailure{key: w.key}
			}
			f.n++
			wait := min(warmRetryAfter<<min(f.n-1, 10), warmRetryMax)
			f.until = m.Now().Add(wait)
			m.warmFail[key] = f
			m.mu.Unlock()
			logger.Printf("%s: slot %d: the warm-up failed; the slot takes jobs with the caches it has and is warmed again in %s: %v", c.vm, c.slot, wait, err)
			return
		}
		logger.Printf("%s: slot %d: caches warmed in %s", c.vm, c.slot, time.Since(start).Round(time.Second))
		m.mu.Lock()
		delete(m.warmFail, key)
		m.mu.Unlock()
	})
}

func (m *Manager) slotUnavailable(name string, slot int) bool {
	return m.inBackoff(name, slot) || m.warmHeld(name, slot)
}
