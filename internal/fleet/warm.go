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
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/vm"
)

// The warm-up of runner slot caches (runner.warm). Tests lower the intervals.
var (
	// warmPollInterval is how often the agent checks the warm files on the
	// default branch.
	warmPollInterval = 10 * time.Minute
	// warmFetchRetry is how soon a failed check runs again.
	warmFetchRetry = 2 * time.Minute
	// warmFetchTimeout bounds one check of the warm files.
	warmFetchTimeout = 2 * time.Minute
	// warmRetryAfter is how long after a failed warm-up the agent warms the
	// slot again. It doubles with each failure in a row, up to warmRetryMax.
	warmRetryAfter = 30 * time.Minute
	warmRetryMax   = 6 * time.Hour
	// warmTimeout bounds one slot-warm: the guest waits up to 30 seconds for
	// the slot lock, copies the caches of the seed slot, and stops the script
	// after 30 minutes.
	warmTimeout = 45 * time.Minute
	// warmStopTimeout bounds the slot-warm-stop of a warm-up that the host
	// stopped.
	warmStopTimeout = 30 * time.Second
)

// warmFailure is the last failed warm-up of a slot: the warm key it ran
// for, how many warm-ups failed in a row, and when the next one may start.
type warmFailure struct {
	key   string
	n     int
	until time.Time
}

// WarmReader reads files of the default branch of a repository. The GitHub
// client implements it.
type WarmReader interface {
	FileSHAs(ctx context.Context, repo string, paths []string) (map[string]string, error)
	Blob(ctx context.Context, repo, sha string) ([]byte, error)
}

// warmInput is what the slots of a pool are warmed with: the key that names
// the script and the files, and the tar file that slot-warm reads.
type warmInput struct {
	// spec names the warm settings of the config it was read for.
	spec   string
	key    string
	tar    []byte
	shas   map[string]string
	next   time.Time
	logged string
}

func warmPool(pool *config.Pool) bool {
	return pool.IsCoordinatedRunner() && pool.Runner.Warm != nil
}

// warmSpecID names the warm settings of a pool. A config change of them
// makes the agent read the warm files again at once.
func warmSpecID(pool *config.Pool) string {
	w := pool.Runner.Warm
	return pool.Runner.WarmRepo() + "\x00" + w.Script + "\x00" + strings.Join(w.Files, "\x00")
}

// warmKey names a warm-up: the script and the blob of each warm file.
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

// warmTar packs warm.sh and the files for slot-warm.
func warmTar(script string, files map[string][]byte) ([]byte, error) {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	dirs := map[string]bool{}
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
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for d := path.Dir(name); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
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

// refreshWarm starts a check of the warm files of a pool on the default
// branch when one is due, at most every warmPollInterval and at once after
// the warm settings change. The check runs in the background, so a slow
// GitHub API does not hold up the heartbeat. A failed check keeps the last
// warm-up.
func (m *Manager) refreshWarm(ctx context.Context, pool *config.Pool) {
	if !warmPool(pool) {
		return
	}
	reader, ok := m.GH.(WarmReader)
	if !ok {
		return
	}
	spec := warmSpecID(pool)
	m.mu.Lock()
	cur := m.warm[pool.Name]
	if cur != nil && cur.spec != spec {
		cur = nil
	}
	due := (cur == nil || !m.Now().Before(cur.next)) && !m.warmFetching[pool.Name]
	if due {
		m.warmFetching[pool.Name] = true
	}
	m.mu.Unlock()
	if !due {
		return
	}
	if m.Foreground {
		// packmule up does not warm slots: it reads no warm files.
		m.mu.Lock()
		delete(m.warmFetching, pool.Name)
		m.mu.Unlock()
		return
	}
	p := *pool
	fetch := func() {
		fctx, cancel := context.WithTimeout(ctx, warmFetchTimeout)
		defer cancel()
		next, err := m.fetchWarm(fctx, &p, reader, cur)
		m.storeWarm(&p, spec, next, err)
	}
	if m.Wait {
		fetch()
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		fetch()
		m.signalWake()
	}()
}

func (m *Manager) storeWarm(pool *config.Pool, spec string, next *warmInput, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.warmFetching, pool.Name)
	cur := m.warm[pool.Name]
	if cur != nil && cur.spec != spec {
		cur = nil
	}
	if err != nil {
		msg := err.Error()
		if cur == nil {
			cur = &warmInput{spec: spec}
			m.warm[pool.Name] = cur
		}
		if cur.logged != msg {
			m.Log.Printf("pool %s: cannot read the warm files of %s: %v", pool.Name, pool.Runner.WarmRepo(), err)
			cur.logged = msg
		}
		cur.next = m.Now().Add(warmFetchRetry)
		return
	}
	if cur != nil && cur.key != "" && cur.key != next.key {
		m.Log.Printf("pool %s: the warm files changed; warming the slots again", pool.Name)
	}
	next.spec = spec
	next.next = m.Now().Add(warmPollInterval)
	m.warm[pool.Name] = next
}

func (m *Manager) fetchWarm(ctx context.Context, pool *config.Pool, reader WarmReader, cur *warmInput) (*warmInput, error) {
	w := pool.Runner.Warm
	repo := pool.Runner.WarmRepo()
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
	files := map[string][]byte{}
	for _, f := range w.Files {
		sha, ok := shas[f]
		if !ok {
			// A file the branch does not have: the script sees it missing.
			continue
		}
		data, err := reader.Blob(ctx, repo, sha)
		if err != nil {
			return nil, err
		}
		files[f] = data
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

// currentWarm returns the last known warm-up of a pool, or nil while none
// is known for its current warm settings.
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

// warmHeld says whether a slot takes no job because of a warm-up: slot-warm
// warms it now, or copies its caches into another slot. A cold slot is not
// held: jobs go to warm slots first, and a cold slot takes a job only when
// no warm slot is free, because a job that starts cold is sooner done than a
// job that waits for a warm-up.
func (m *Manager) warmHeld(vmName string, slot int) bool {
	key := slotKey(vmName, slot)
	m.mu.Lock()
	defer m.mu.Unlock()
	return key == m.warmBusy || key == m.warmSeed
}

// warmCurrent says whether a slot's caches are warm for the current warm
// files. Slots of a pool without runner.warm count as warm, and so do the
// slots of a guest older than slot-warm.
func (m *Manager) warmCurrent(pool *config.Pool, s guest.Slot) bool {
	w := m.currentWarm(pool)
	return w == nil || !s.WarmKnown || s.Warm == w.key
}

// warmSlots starts the warm-up of one slot of the pool in the background,
// when no other warm-up runs on this host: a cold slot first, then a slot
// that was warmed for older warm files. It runs only while the host takes
// work, in an idle slot with no runner and no reservation. A cold slot first
// gets the caches of a warm slot of the same VM. packmule up leaves the
// warm-ups to the agent.
func (m *Manager) warmSlots(ctx context.Context, pool *config.Pool, views []VMView, verdict hostload.Verdict, bound map[string]bool, acted map[string]bool) {
	if m.Foreground || !warmPool(pool) {
		return
	}
	if !verdict.Allow {
		// The host takes no new work: a warm-up of the pool stops.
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
				// Only a cold slot gets the caches of another slot.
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
	m.warmCancel = func() {
		stopped = true
		cancel()
	}
	m.warmPoolName = pool.Name
	m.mu.Unlock()
	// A config reload may replace the driver and the logger meanwhile.
	drv, logger := m.VM, m.Log
	run := func() {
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
			// The seed slot is out of use only while its caches are copied.
			if _, err := drv.Shell(wctx, c.vm, nil, "sudo", guest.GuestPath, "slot-seed", strconv.Itoa(c.slot), strconv.Itoa(c.seed), w.key); err != nil {
				logger.Printf("%s: slot %d: cannot copy the caches of slot %d; the warm-up downloads them: %v", c.vm, c.slot, c.seed, err)
			}
			m.mu.Lock()
			m.warmSeed = ""
			m.mu.Unlock()
			m.signalWake()
		}
		// When the warm-up is stopped, the script must end in the VM too: on
		// Lima, the end of limactl shell does not end the command in the VM.
		// The slot stays held until the stop has run.
		shellDone, stopDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopDone)
			select {
			case <-shellDone:
			case <-wctx.Done():
			}
			// Also when slot-warm returned at the same time as the stop.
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
			// Not a failure of the script: the slot is warmed again later.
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
	}
	if m.Wait {
		run()
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		run()
	}()
}

// slotUnavailable is the planner's InBackoff: a slot in backoff, or a slot
// that a warm-up uses now, takes no runner.
func (m *Manager) slotUnavailable(name string, slot int) bool {
	return m.inBackoff(name, slot) || m.warmHeld(name, slot)
}
