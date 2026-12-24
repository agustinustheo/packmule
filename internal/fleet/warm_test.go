package fleet

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
	"github.com/agustinustheo/packmule/internal/hostload"
)

func warmYAML(coordURL string) string {
	return `
host: {name: host1}
coordinator:
  url: ` + coordURL + `
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    slots: 2
    idle_timeout: 5m
    runner:
      repo: acme/app
      labels: [packmule]
      coordinated: true
      keep_cache: true
      warm:
        files: [pnpm-lock.yaml, .nvmrc]
        script: pnpm fetch
`
}

func coordPool(t *testing.T, h *coordHarness) coordinator.PoolStatus {
	t.Helper()
	st, err := h.agent.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, hs := range st.Hosts {
		for _, p := range hs.Pools {
			if p.Pool == "ci" {
				return p
			}
		}
	}
	t.Fatalf("no pool ci in %+v", st)
	return coordinator.PoolStatus{}
}

func tarNames(t *testing.T, b []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[hd.Name] = string(body)
	}
}

// The agent warms the cold slots one at a time, the next one from the caches
// of a warm slot; a change of the warm files warms the slots again; the
// coordinator learns how many slots are warm for the current files.
func TestWarmWarmsColdSlotsAndWarmsThemAgainAfterAChange(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, warmYAML(h.agent.BaseURL))
	gh.files = map[string]string{"pnpm-lock.yaml": "lock v1\n"}
	calls := func(prefix string) []string {
		var out []string
		for _, c := range fl.calls {
			if strings.HasPrefix(c, prefix) {
				out = append(out, c)
			}
		}
		return out
	}

	pass(t, m) // creates and starts VM 1
	fl.calls = nil
	pass(t, m)
	if got := calls("slot-warm"); len(got) != 1 || got[0] != "slot-warm packmule-ci-1 1 seed=0" {
		t.Fatalf("want one slot-warm of slot 1, got %v\nlogs:\n%s", fl.calls, logs)
	}
	files := tarNames(t, fl.warmIn)
	if files["warm.sh"] != "pnpm fetch" || files["pnpm-lock.yaml"] != "lock v1\n" {
		t.Fatalf("warm input: %v", files)
	}
	if _, ok := files[".nvmrc"]; ok {
		t.Fatalf("a file the branch does not have must not be sent: %v", files)
	}
	// A cold slot is not held: both slots take jobs. The next pass warms
	// slot 2 from the caches of slot 1.
	fl.calls = nil
	pass(t, m)
	if p := coordPool(t, h); p.AvailableSlots != 2 || p.UnavailableSlots != 0 {
		t.Fatalf("a cold slot still takes jobs: %+v", p)
	}
	if got := append(calls("slot-seed"), calls("slot-warm")...); !slices.Equal(got, []string{"slot-seed packmule-ci-1 2 from=1", "slot-warm packmule-ci-1 2 seed=0"}) {
		t.Fatalf("want slot 2 seeded from slot 1 and then warmed, got %v\nlogs:\n%s", fl.calls, logs)
	}
	pass(t, m)
	if p := coordPool(t, h); p.AvailableSlots != 2 || p.CacheWarmSlots != 2 {
		t.Fatalf("both slots warm: %+v", p)
	}

	// The lockfile changes: after the next check, the slots still take
	// jobs, but count as warm for older files until they are warmed again.
	gh.files["pnpm-lock.yaml"] = "lock v2\n"
	h.Advance(warmPollInterval)
	fl.calls = nil
	pass(t, m)
	if got := calls("slot-warm"); len(got) != 1 || !strings.Contains(logs.String(), "the warm files changed") || len(calls("slot-seed")) != 0 {
		t.Fatalf("want one slot warmed again, with no seed, got %v\nlogs:\n%s", fl.calls, logs)
	}
	pass(t, m)
	if p := coordPool(t, h); p.AvailableSlots != 2 || p.CacheWarmSlots != 1 {
		t.Fatalf("one slot warm for the new files: %+v", p)
	}

	// A failed warm-up leaves the slot to jobs; the next one waits twice as
	// long after each failure in a row.
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[1] = &fakeSlot{clean: true}
	fl.vms["packmule-ci-1"].slots[2] = &fakeSlot{clean: true}
	fl.failWarm = true
	fl.mu.Unlock()
	fl.calls = nil
	pass(t, m) // slot 1 fails
	pass(t, m) // slot 2 fails
	if got := calls("slot-warm"); len(got) != 2 || !strings.Contains(logs.String(), "is warmed again in 30m0s") {
		t.Fatalf("want two failed warm-ups, got %v\nlogs:\n%s", fl.calls, logs)
	}
	if p := coordPool(t, h); p.UnavailableSlots != 0 || p.AvailableSlots != 2 {
		t.Fatalf("the failed slots take jobs: %+v", p)
	}
	fl.calls = nil
	pass(t, m)
	if got := calls("slot-warm"); len(got) != 0 {
		t.Fatalf("no warm-up before the retry time, got %v", got)
	}
	h.Advance(warmRetryAfter)
	pass(t, m)
	if !strings.Contains(logs.String(), "is warmed again in 1h0m0s") {
		t.Fatalf("the second failure in a row waits 1h\nlogs:\n%s", logs)
	}
	// A fixed script warms the slot at the next try, and the count resets.
	fl.mu.Lock()
	fl.failWarm = false
	fl.mu.Unlock()
	h.Advance(warmRetryAfter)
	pass(t, m)
	m.mu.Lock()
	nFail := len(m.warmFail)
	m.mu.Unlock()
	if !strings.Contains(logs.String(), "caches warmed in") || nFail != 1 {
		t.Fatalf("want slot 2 warmed and only slot 1 still failed, %d failed\nlogs:\n%s", nFail, logs)
	}
}

// When a warm file moves away and the script fails without it, the log names
// the file once, and status does not count the slots as warm.
func TestWarmFileThatMovedAwayShowsInLogAndStatus(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, warmYAML(h.agent.BaseURL))
	gh.files = map[string]string{"pnpm-lock.yaml": "lock\n", ".nvmrc": "24\n"}
	wantStatus := func(warmed, outdated, cold int, unchecked bool) {
		t.Helper()
		rep, err := m.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		p := rep.Pools[0]
		if p.Warmed != warmed || p.Outdated != outdated || p.Cold != cold || p.WarmUnchecked != unchecked {
			t.Fatalf("status: %d warm, %d outdated, %d cold, unchecked %v; want %d, %d, %d, %v\nlogs:\n%s",
				p.Warmed, p.Outdated, p.Cold, p.WarmUnchecked, warmed, outdated, cold, unchecked, logs)
		}
	}
	pass(t, m) // creates and starts VM 1
	pass(t, m)
	wantStatus(1, 0, 1, false)
	pass(t, m)
	wantStatus(2, 0, 0, false)
	if strings.Contains(logs.String(), "not found") {
		t.Fatalf("no file is missing yet\nlogs:\n%s", logs)
	}

	delete(gh.files, ".nvmrc")
	fl.mu.Lock()
	fl.failWarm = true
	fl.mu.Unlock()
	for range 3 { // the last check finds the same files
		h.Advance(warmPollInterval)
		pass(t, m)
	}
	wantStatus(0, 2, 0, false)
	line := "pool ci: runner.warm.files not found on the default branch of acme/app: .nvmrc; the warm script runs without them"
	if n := strings.Count(logs.String(), line); n != 1 {
		t.Fatalf("want one line that names the missing file, got %d\nlogs:\n%s", n, logs)
	}

	// packmule status without the agent does not know the current files.
	m.mu.Lock()
	delete(m.warm, "ci")
	m.mu.Unlock()
	wantStatus(2, 0, 0, true)
}

// A reservation takes a slot with warm caches before a cold one, and takes
// a cold slot rather than wait for a warm-up.
func TestWarmReservationPrefersAWarmSlot(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, warmYAML(h.agent.BaseURL))
	gh.files = map[string]string{"pnpm-lock.yaml": "lock\n"}
	ctx := context.Background()
	pass(t, m) // creates and starts VM 1
	// A warm-up elsewhere on the host runs: no slot of this pool is warmed.
	m.mu.Lock()
	m.warmBusy = slotKey("packmule-other-1", 1)
	m.mu.Unlock()
	pass(t, m)
	w := m.currentWarm(&m.Cfg.Pools[0])
	if w == nil {
		t.Fatalf("the warm files are not known\nlogs:\n%s", logs)
	}
	fl.mu.Lock()
	fl.vms["packmule-ci-1"].slots[2] = &fakeSlot{clean: true, warm: w.key}
	fl.mu.Unlock()
	pass(t, m)
	if p := coordPool(t, h); p.AvailableSlots != 2 || p.CacheWarmSlots != 1 {
		t.Fatalf("one warm and one cold slot: %+v", p)
	}
	for _, id := range []string{"run-1-job-a", "run-1-job-b"} {
		if _, _, err := h.router.Reserve(ctx, coordinator.ReserveRequest{IdempotencyKey: id, Repo: "acme/app", Labels: []string{"self-hosted", "packmule"}, TTLSeconds: 180}); err != nil {
			t.Fatalf("reserve %s: %v\nlogs:\n%s", id, err, logs)
		}
		fl.calls = nil
		pass(t, m)
		want := "slot-start packmule-ci-1 2"
		if id == "run-1-job-b" {
			// No warm slot is free: the cold one takes the job.
			want = "slot-start packmule-ci-1 1"
		}
		if !slices.Contains(fl.calls, want) {
			t.Fatalf("%s: want %q, calls=%v\nlogs:\n%s", id, want, fl.calls, logs)
		}
	}
}

// An agent sends warm_cache_slots only to a coordinator that says it reads
// it: an older coordinator rejects a heartbeat with a field it does not know.
func TestWarmCacheSlotsOnlyForACoordinatorThatReadsThem(t *testing.T) {
	h := newCoordHarness(t)
	var mu sync.Mutex
	var bodies []string
	realURL := h.agent.BaseURL
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		if strings.Contains(string(body), "warm_cache_slots") {
			http.Error(w, `{"error":"invalid JSON body: json: unknown field \"warm_cache_slots\""}`, http.StatusBadRequest)
			return
		}
		// Forward to the real coordinator, and drop the features as an
		// older coordinator does.
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, realURL+r.URL.Path, bytes.NewReader(body))
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		var obj map[string]any
		if json.Unmarshal(out, &obj) == nil {
			delete(obj, "features")
			out, _ = json.Marshal(obj)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(out)
	}))
	t.Cleanup(old.Close)
	m, _, gh, logs := newCoordinatedManager(t, h, warmYAML(old.URL))
	m.Coordinator = &coordinator.Client{BaseURL: old.URL, Token: h.agent.Token}
	gh.files = map[string]string{"pnpm-lock.yaml": "lock\n"}
	for range 3 {
		pass(t, m)
	}
	if strings.Contains(logs.String(), "heartbeat failed") {
		t.Fatalf("an older coordinator must take the heartbeats\nlogs:\n%s", logs)
	}
	mu.Lock()
	n := len(bodies)
	mu.Unlock()
	if n == 0 {
		t.Fatal("no heartbeat")
	}
	// The real coordinator lists the feature: the agent sends the count.
	m.Coordinator = h.agent
	pass(t, m)
	pass(t, m)
	if p := coordPool(t, h); p.CacheWarmSlots != 2 || p.AvailableSlots != 2 {
		t.Fatalf("a coordinator that reads the count gets it: %+v", p)
	}
	if !m.sendsWarmCache() {
		t.Fatal("the agent must send warm_cache_slots to a coordinator that lists it")
	}
	// The coordinator is downgraded at the same address: the first rejected
	// heartbeat is sent again at once without the field.
	logs.Reset()
	h.agent.BaseURL = old.URL
	m.Coordinator = h.agent
	pass(t, m)
	m.HeartbeatOnly(context.Background())
	if strings.Contains(logs.String(), "heartbeat failed") || m.sendsWarmCache() {
		t.Fatalf("a downgraded coordinator must take the heartbeats\nlogs:\n%s", logs)
	}
}

// A VM whose slot is warmed counts as busy: scale-down does not stop it in
// the middle of the warm-up.
func TestWarmUpKeepsTheVMRunning(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, warmYAML(h.agent.BaseURL))
	gh.files = map[string]string{"pnpm-lock.yaml": "lock\n"}
	pass(t, m) // creates and starts VM 1
	pass(t, m)
	m.Cfg.Pools[0].VMs.Min = 0
	m.mu.Lock()
	m.warmBusy = slotKey("packmule-ci-1", 1)
	m.mu.Unlock()
	h.Advance(time.Hour)
	fl.calls = nil
	pass(t, m)
	h.Advance(time.Hour)
	pass(t, m)
	if c := strings.Join(fl.calls, "|"); strings.Contains(c, "stop packmule-ci-1") || strings.Contains(c, "delete packmule-ci-1") {
		t.Fatalf("a VM in a warm-up must keep running, calls=%v\nlogs:\n%s", fl.calls, logs)
	}
}

func TestWarmKeyNamesTheScriptAndTheFiles(t *testing.T) {
	w := &config.WarmSpec{Files: []string{"b", "a"}, Script: "x"}
	k1 := warmKey(w, map[string]string{"a": "1", "b": "2"})
	if k1 != warmKey(&config.WarmSpec{Files: []string{"a", "b"}, Script: "x"}, map[string]string{"a": "1", "b": "2"}) {
		t.Fatal("the order of the files must not change the key")
	}
	for name, k := range map[string]string{
		"file change":   warmKey(w, map[string]string{"a": "1", "b": "3"}),
		"missing file":  warmKey(w, map[string]string{"a": "1"}),
		"script change": warmKey(&config.WarmSpec{Files: w.Files, Script: "y"}, map[string]string{"a": "1", "b": "2"}),
	} {
		if k == k1 {
			t.Errorf("%s must change the key", name)
		}
	}
	if len(k1) != 32 {
		t.Fatalf("key %q", k1)
	}
}

// In the agent, the check of the warm files and the warm-up run in the
// background, and neither keeps the agent from reloading its config.
func TestWarmRunsInTheBackground(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, warmYAML(h.agent.BaseURL))
	gh.files = map[string]string{"pnpm-lock.yaml": "lock\n"}
	pass(t, m) // creates and starts VM 1
	m.Wait = false
	m.mu.Lock()
	delete(m.warm, "ci")
	m.mu.Unlock()
	for range 4 {
		pass(t, m)
		m.WaitIdle()
	}
	if m.Busy() {
		t.Fatal("the agent stays busy after the warm-ups")
	}
	n := 0
	for _, c := range fl.calls {
		if strings.HasPrefix(c, "slot-warm packmule-ci-1 ") {
			n++
		}
	}
	if n < 2 {
		t.Fatalf("want both slots warmed in the background, calls=%v\nlogs:\n%s", fl.calls, logs)
	}
}

// On Lima, the end of limactl shell does not end the command in the VM. A
// warm-up that the host stops ends its script in the VM with slot-warm-stop,
// and the slot is not stamped warm and not counted as failed.
func TestWarmStopEndsTheScriptInTheVM(t *testing.T) {
	h := newCoordHarness(t)
	m, fl, gh, logs := newCoordinatedManager(t, h, warmYAML(h.agent.BaseURL))
	gh.files = map[string]string{"pnpm-lock.yaml": "lock\n"}
	pass(t, m) // creates and starts VM 1, reads the warm files
	m.Wait = false
	fl.mu.Lock()
	fl.warmHold, fl.warmStarted, fl.warmStop = true, make(chan struct{}), make(chan struct{})
	fl.vms["packmule-ci-1"].slots[1] = &fakeSlot{clean: true}
	fl.vms["packmule-ci-1"].slots[2] = &fakeSlot{clean: true}
	started := fl.warmStarted
	fl.mu.Unlock()
	pass(t, m)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("no warm-up started\nlogs:\n%s", logs)
	}
	// The owner comes back: the host takes no new work.
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 99, MemAvailable: int64(32 * config.GiB)}}
	pass(t, m)
	done := make(chan struct{})
	go func() { m.WaitIdle(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("the warm script still runs in the VM\ncalls=%v\nlogs:\n%s", fl.calls, logs)
	}
	if !slices.Contains(fl.calls, "slot-warm-stop packmule-ci-1 1") || !strings.Contains(logs.String(), "the warm-up stopped because the host takes no new work") {
		t.Fatalf("want slot-warm-stop for slot 1, calls=%v\nlogs:\n%s", fl.calls, logs)
	}
	m.mu.Lock()
	failed, busy := len(m.warmFail), m.warmBusy
	m.mu.Unlock()
	if failed != 0 || busy != "" {
		t.Fatalf("a stopped warm-up is no failure and frees the slot: %d failed, busy %q", failed, busy)
	}
}
