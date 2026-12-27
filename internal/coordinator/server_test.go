package coordinator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestCoordinator(t *testing.T, tweak func(*ServerConfig)) (*Server, *Client, *Client, *fakeClock, *bytes.Buffer) {
	t.Helper()
	clk := newClock()
	var logs bytes.Buffer
	cfg := ServerConfig{
		AgentToken:            "agent-secret-token-12345",
		RouterToken:           "router-secret-token-67890",
		HostTTL:               45 * time.Second,
		DefaultReservationTTL: 5 * time.Minute,
		MinReservationTTL:     10 * time.Second,
		MaxReservationTTL:     15 * time.Minute,
		Retention:             time.Hour,
		Log:                   log.New(&logs, "", 0),
		Now:                   clk.Now,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	agent := &Client{BaseURL: ts.URL, Token: func(context.Context) (string, error) { return cfg.AgentToken, nil }}
	router := &Client{BaseURL: ts.URL, Token: func(context.Context) (string, error) { return cfg.RouterToken, nil }}
	return srv, agent, router, clk, &logs
}

func TestAuthSeparationAndNoSecretsInLogs(t *testing.T) {
	if _, err := NewServer(ServerConfig{AgentToken: "same", RouterToken: "same"}); err == nil {
		t.Fatal("identical agent and router tokens must be rejected")
	}
	if _, err := NewServer(ServerConfig{AgentToken: "", RouterToken: "r"}); err == nil {
		t.Fatal("empty agent token must be rejected")
	}
	if _, err := NewServer(ServerConfig{AgentToken: "a", RouterToken: ""}); err == nil {
		t.Fatal("empty router token must be rejected")
	}

	_, agent, router, _, logs := newTestCoordinator(t, nil)
	ctx := context.Background()

	if err := agent.Healthz(ctx); err != nil {
		t.Fatalf("healthz failed: %v", err)
	}

	// Router token must be rejected on agent endpoints.
	if _, err := router.Heartbeat(ctx, HeartbeatRequest{Host: "h1"}); err == nil {
		t.Fatal("router token accepted on heartbeat")
	}
	if _, err := router.Status(ctx); err == nil {
		t.Fatal("router token accepted on status")
	}

	// Agent token must be rejected on router endpoints.
	if _, code, err := agent.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "k1", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	}); err == nil || code != http.StatusUnauthorized {
		t.Fatalf("agent token on reserve = code %d, err %v; want 401", code, err)
	}

	// Unauthenticated request rejected.
	unauth := &Client{BaseURL: agent.BaseURL, Token: func(context.Context) (string, error) { return "wrong", nil }}
	if _, err := unauth.Heartbeat(ctx, HeartbeatRequest{Host: "h1"}); err == nil {
		t.Fatal("wrong token accepted")
	}

	// Verify secrets never appear in logs.
	if strings.Contains(logs.String(), "agent-secret-token") || strings.Contains(logs.String(), "router-secret-token") {
		t.Fatalf("secret leaked in coordinator logs:\n%s", logs.String())
	}
}

func TestAtomicIdempotentReservationAndConcurrency(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := context.Background()

	_, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "host1",
		Pools: []PoolReport{{
			Pool:          "ci",
			Scope:         "repos/acme/app",
			Repos:         []string{"acme/app"},
			Labels:        []string{"self-hosted", "linux", "x64", "packmule"},
			AcceptingWork: true,
			MaxVMs:        2,
			SlotsPerVM:    2,
			RunningVMs:    1,
			WarmIdleSlots: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Idempotent reserve returns the same reservation without double-booking.
	res1, code1, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "acme/app:10:1:test",
		Repo:           "acme/app",
		Labels:         []string{"self-hosted", "packmule"},
		TTLSeconds:     120,
	})
	if err != nil || code1 != http.StatusCreated {
		t.Fatalf("first reserve = %d, %v", code1, err)
	}
	if !strings.HasPrefix(res1.Label, ReservationLabelPrefix) {
		t.Fatalf("unexpected label %q", res1.Label)
	}

	res2, code2, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "acme/app:10:1:test",
		Repo:           "acme/app",
		Labels:         []string{"Packmule", "SELF-HOSTED"}, // same set, different order/case
		TTLSeconds:     120,
	})
	if err != nil || code2 != http.StatusOK || res2.ID != res1.ID || res2.Label != res1.Label {
		t.Fatalf("idempotent retry got code=%d res=%+v err=%v", code2, res2, err)
	}

	// Same key with different repo or labels conflicts.
	if _, code, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "acme/app:10:1:test",
		Repo:           "acme/other",
		Labels:         []string{"self-hosted", "packmule"},
	}); err == nil || code != http.StatusConflict {
		t.Fatalf("conflicting idempotency key got code=%d err=%v; want 409", code, err)
	}

	// Concurrent burst of 10 unique requests for the remaining 3 slots must grant exactly 3.
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := map[string]bool{}
	fullCount := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, code, err := router.Reserve(ctx, ReserveRequest{
				IdempotencyKey: fmt.Sprintf("burst-%d", i),
				Repo:           "acme/app",
				Labels:         []string{"self-hosted", "packmule"},
			})
			mu.Lock()
			defer mu.Unlock()
			if err == nil && code == http.StatusCreated {
				if granted[r.Label] {
					t.Errorf("duplicate unique label %q", r.Label)
				}
				granted[r.Label] = true
				return
			}
			var ae *APIError
			if errors.As(err, &ae) && ae.StatusCode == http.StatusConflict && ae.Code == "full" {
				fullCount++
			} else {
				t.Errorf("unexpected error: code=%d err=%v", code, err)
			}
		}(i)
	}
	wg.Wait()
	if len(granted) != 3 || fullCount != 7 {
		t.Fatalf("granted=%d full=%d; want 3 granted and 7 full", len(granted), fullCount)
	}
}

func TestCapacityAccountingWarmPreferenceAndTransitions(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := context.Background()

	// host1 is cold (0 running VMs, max 2x1=2); host2 has 1 warm idle slot (max 1x2=2, 1 busy).
	if _, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "host1",
		Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
			Labels: []string{"self-hosted", "linux", "x64", "packmule"}, AcceptingWork: true,
			MaxVMs: 2, SlotsPerVM: 1, RunningVMs: 0, WarmIdleSlots: 0,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "host2",
		Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
			Labels: []string{"self-hosted", "linux", "x64", "packmule"}, AcceptingWork: true,
			MaxVMs: 1, SlotsPerVM: 2, RunningVMs: 1, WarmIdleSlots: 1, BusySlots: 1,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// First reservation should prefer warm host2.
	r1, _, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "k1", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	})
	if err != nil || r1.Host != "host2" {
		t.Fatalf("first reservation = %+v, %v; want host2 (warm)", r1, err)
	}
	// Second reservation must go to cold host1 (host2 now has 1 busy + 1 in-flight = 2/2).
	r2, _, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "k2", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	})
	if err != nil || r2.Host != "host1" {
		t.Fatalf("second reservation = %+v, %v; want host1 (cold)", r2, err)
	}

	// host2 heartbeats provisioning -> ready -> running -> completed, verifying no slot flicker.
	for _, step := range []struct {
		state      string
		warm, busy int
		wantAvail  int
		wantFlight int
	}{
		{StateProvisioning, 0, 1, 0, 1},
		{StateReady, 0, 1, 0, 1},
		{StateRunning, 0, 2, 0, 0},
		{StateCompleted, 1, 1, 1, 0},
	} {
		_, err := agent.Heartbeat(ctx, HeartbeatRequest{
			Host: "host2",
			Pools: []PoolReport{{
				Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
				Labels: []string{"self-hosted", "linux", "x64", "packmule"}, AcceptingWork: true,
				MaxVMs: 1, SlotsPerVM: 2, RunningVMs: 1, WarmIdleSlots: step.warm, BusySlots: step.busy,
				Reservations: []ReservationUpdate{{
					ID: r1.ID, State: step.state, VM: "packmule-ci-1", Slot: 2, RunnerID: 99, RunnerName: "host2-ci-1-2-1",
				}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		st, err := agent.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var h2 PoolStatus
		for _, h := range st.Hosts {
			if h.Host == "host2" {
				h2 = h.Pools[0]
			}
		}
		if h2.AvailableSlots != step.wantAvail || h2.InFlightReservations != step.wantFlight {
			t.Fatalf("at %s: avail=%d inFlight=%d; want avail=%d inFlight=%d",
				step.state, h2.AvailableSlots, h2.InFlightReservations, step.wantAvail, step.wantFlight)
		}
		got, err := router.GetReservation(ctx, r1.ID)
		if err != nil || got.State != step.state {
			t.Fatalf("reservation state = %q, %v; want %q", got.State, err, step.state)
		}
	}
}

func TestStaleHostExpiryAndFailure(t *testing.T) {
	_, agent, router, clk, _ := newTestCoordinator(t, nil)
	ctx := context.Background()

	_, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "host1",
		Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
			Labels: []string{"self-hosted", "packmule"}, AcceptingWork: true,
			MaxVMs: 1, SlotsPerVM: 2, RunningVMs: 1, WarmIdleSlots: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "stale-test", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Advance past HostTTL (45s).
	clk.Advance(46 * time.Second)

	// Existing pending reservation on stale host must fail immediately.
	got, err := router.GetReservation(ctx, res.ID)
	if err != nil || got.State != StateFailed {
		t.Fatalf("state = %q, %v; want failed", got.State, err)
	}
	// New reservation must see full (no fresh hosts).
	if _, code, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "after-stale", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"},
	}); err == nil || code != http.StatusConflict {
		t.Fatalf("reserve on stale host = %d, %v; want 409", code, err)
	}
}

func TestCancellationExpirationAndRunningJobProtection(t *testing.T) {
	_, agent, router, clk, _ := newTestCoordinator(t, nil)
	ctx := context.Background()

	hb := func(busy, warm int, updates ...ReservationUpdate) *HeartbeatResponse {
		t.Helper()
		resp, err := agent.Heartbeat(ctx, HeartbeatRequest{
			Host: "host1",
			Pools: []PoolReport{{
				Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
				Labels: []string{"self-hosted", "packmule"}, AcceptingWork: true,
				MaxVMs: 1, SlotsPerVM: 1, RunningVMs: 1, WarmIdleSlots: warm, BusySlots: busy,
				Reservations: updates,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	hb(0, 1)

	// 1) Undelivered pending reservation cancelled frees slot immediately.
	r1, _, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "c1", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"}})
	if err != nil {
		t.Fatal(err)
	}
	c1, code, err := router.CancelReservation(ctx, r1.ID)
	if err != nil || code != http.StatusOK || c1.State != StateCancelled {
		t.Fatalf("cancel c1 = %d %+v %v", code, c1, err)
	}

	// 2) Delivered/ready reservation cancelled holds slot until agent confirms cleaned.
	r2, _, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "c2", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"}})
	if err != nil {
		t.Fatal(err)
	}
	resp := hb(0, 1)
	if len(resp.Reservations) != 1 || resp.Reservations[0].ID != r2.ID {
		t.Fatalf("heartbeat did not deliver r2: %+v", resp.Reservations)
	}
	if _, code, err := router.CancelReservation(ctx, r2.ID); err != nil || code != http.StatusOK {
		t.Fatalf("cancel r2 = %d %v", code, err)
	}
	// Slot must still be held while cleanup is pending.
	if _, code, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "c3", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"}}); err == nil || code != http.StatusConflict {
		t.Fatalf("slot leaked before cleanup confirmation: code=%d err=%v", code, err)
	}
	// Heartbeat instructs agent to cancel.
	resp = hb(0, 0)
	if len(resp.Reservations) != 1 || !resp.Reservations[0].Cancel {
		t.Fatalf("expected cancel instruction, got %+v", resp.Reservations)
	}
	// Agent confirms cleaned -> slot is free again!
	hb(0, 1, ReservationUpdate{ID: r2.ID, State: UpdateCleaned})

	// 3) Running job is immune to both cancel and TTL expiry.
	r3, _, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "run1", Repo: "acme/app", Labels: []string{"self-hosted", "packmule"}, TTLSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	hb(0, 0, ReservationUpdate{ID: r3.ID, State: StateReady, RunnerID: 77, RunnerName: "host1-ci-1-1-1"})
	hb(1, 0, ReservationUpdate{ID: r3.ID, State: StateRunning, RunnerID: 77})
	if _, code, err := router.CancelReservation(ctx, r3.ID); code != http.StatusConflict {
		t.Fatalf("running job must refuse cancel with 409, got code=%d err=%v", code, err)
	}
	// Advance far beyond TTL while host keeps heartbeating.
	for i := 0; i < 10; i++ {
		clk.Advance(20 * time.Second)
		hb(1, 0)
	}
	got, err := router.GetReservation(ctx, r3.ID)
	if err != nil || got.State != StateRunning {
		t.Fatalf("running reservation expired or changed: %+v, %v", got, err)
	}
}

func TestRepoAndLabelScoping(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, func(cfg *ServerConfig) {
		cfg.AllowedRepos = []string{"acme/app"}
	})
	ctx := context.Background()

	_, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "host1",
		Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
			Labels: []string{"self-hosted", "linux", "x64", "packmule"}, AcceptingWork: true,
			MaxVMs: 1, SlotsPerVM: 1, RunningVMs: 1, WarmIdleSlots: 1,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Disallowed repo gets 403.
	if _, code, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "bad-repo", Repo: "evil/repo", Labels: []string{"self-hosted", "packmule"},
	}); err == nil || code != http.StatusForbidden {
		t.Fatalf("disallowed repo got code=%d err=%v; want 403", code, err)
	}

	// Reserved label prefix gets 400.
	if _, code, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "spoof", Repo: "acme/app", Labels: []string{"self-hosted", "packmule-res-deadbeef"},
	}); err == nil || code != http.StatusBadRequest {
		t.Fatalf("spoofed reservation label got code=%d err=%v; want 400", code, err)
	}

	// Unmatched label gets 409 full.
	if _, code, err := router.Reserve(ctx, ReserveRequest{
		IdempotencyKey: "gpu", Repo: "acme/app", Labels: []string{"self-hosted", "gpu"},
	}); err == nil || code != http.StatusConflict {
		t.Fatalf("unmatched label got code=%d err=%v; want 409", code, err)
	}
}

func TestReadyRunnerHasDispatchWindow(t *testing.T) {
	_, agent, router, clk, _ := newTestCoordinator(t, nil)
	pool := PoolReport{Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"}, Labels: []string{"packmule"}, AcceptingWork: true, MaxVMs: 1, SlotsPerVM: 1}
	heartbeat := func() {
		if _, err := agent.Heartbeat(t.Context(), HeartbeatRequest{Host: "host1", Pools: []PoolReport{pool}}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat()
	r, _, err := router.Reserve(t.Context(), ReserveRequest{Repo: "acme/app", Labels: []string{"packmule"}, IdempotencyKey: "dispatch", TTLSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(29 * time.Second)
	pool.Reservations = []ReservationUpdate{{ID: r.ID, State: StateReady, RunnerID: 45, VM: "packmule-ci-1", Slot: 1}}
	heartbeat()
	clk.Advance(3 * time.Second)
	got, err := router.GetReservation(t.Context(), r.ID)
	if err != nil || got.State != StateReady {
		t.Fatalf("lost ready runner during dispatch: %v %v", got, err)
	}
	clk.Advance(28 * time.Second)
	got, err = router.GetReservation(t.Context(), r.ID)
	if err != nil || got.State != StateExpired {
		t.Fatalf("unclaimed runner did not expire: %v %v", got, err)
	}
}

func TestAgentRejectsRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			t.Error("agent followed redirect")
			return
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client := Client{BaseURL: server.URL, Token: func(context.Context) (string, error) { return "agent-token", nil }}
	if _, err := client.Status(context.Background()); err == nil {
		t.Fatal("redirect accepted")
	}
}

// A router that lost the reply to its reservation request has no ID, only its key.
func TestCancelByKeyFreesTheSlot(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := t.Context()
	labels := []string{"packmule"}
	if _, err := agent.Heartbeat(ctx, HeartbeatRequest{Host: "host", Pools: []PoolReport{{Pool: "ci", Repos: []string{"acme/app"}, Labels: labels, AcceptingWork: true, MaxVMs: 1, SlotsPerVM: 1}}}); err != nil {
		t.Fatal(err)
	}
	reserve := func(key string, want int) {
		t.Helper()
		if _, code, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: key, Repo: "acme/app", Labels: labels}); code != want {
			t.Fatalf("reserve %s: want %d got %d: %v", key, want, code, err)
		}
	}
	cancel := func(key string, want int) {
		t.Helper()
		var res ReservationResponse
		code, err := router.do(ctx, http.MethodPost, "/v1/reservations/cancel-by-key", true, 5*time.Second, map[string]string{"idempotency_key": key}, &res)
		if code != want || (want == http.StatusOK && res.State != StateCancelled) {
			t.Fatalf("cancel %s: want %d got %d, state %q: %v", key, want, code, res.State, err)
		}
	}
	reserve("lost", http.StatusCreated)
	reserve("next", http.StatusConflict)
	cancel("unknown", http.StatusNotFound)
	cancel("lost", http.StatusOK)
	reserve("next", http.StatusCreated)
}

func TestWarmOnlyAndUnknownBindings(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := t.Context()
	p := PoolReport{Pool: "ci", Repos: []string{"acme/app"}, Labels: []string{"packmule"}, AcceptingWork: true, MaxVMs: 1, SlotsPerVM: 1}
	request := ReserveRequest{IdempotencyKey: "warm", Repo: "acme/app", Labels: p.Labels, WarmOnly: true}
	check := func(want int) {
		t.Helper()
		if _, err := agent.Heartbeat(ctx, HeartbeatRequest{Host: "host", Pools: []PoolReport{p}}); err != nil {
			t.Fatal(err)
		}
		if _, code, err := router.Reserve(ctx, request); code != want {
			t.Fatalf("want %d got %d: %v", want, code, err)
		}
	}
	check(409)
	p.BoundIDs = []string{"forgotten"}
	request.WarmOnly = false
	check(409)
	p.BoundIDs = nil
	p.WarmIdleSlots = 1
	request.WarmOnly = true
	check(201)
}

// A pool that takes work but has no room says why, in /v1/status and in the
// 409 "full" reply; a pool for another repo does not.
func TestFullReplyNamesWhyMatchingPoolsHaveNoRoom(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := context.Background()
	const why = "not enough memory for another 10GiB VM: host.reserve_memory 6GiB, 12GiB available"
	for _, hb := range []HeartbeatRequest{
		{Host: "host1", Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"}, Labels: []string{"self-hosted", "packmule"},
			AcceptingWork: true, Reason: why, MaxVMs: 2, SlotsPerVM: 1, UnavailableSlots: 2,
		}}},
		{Host: "host2", Pools: []PoolReport{{
			Pool: "other", Scope: "repos/acme/other", Repos: []string{"acme/other"}, Labels: []string{"self-hosted", "packmule"},
			AcceptingWork: false, Reason: "pool scaled to 0", SlotsPerVM: 1,
		}}},
		// A pool that does not take work keeps its reason, which can quote
		// a failed token command, out of the reply to routers.
		{Host: "host3", Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"}, Labels: []string{"self-hosted", "packmule"},
			AcceptingWork: false, Reason: "no GitHub token: op read SECRET failed", SlotsPerVM: 1,
		}}},
	} {
		if _, err := agent.Heartbeat(ctx, hb); err != nil {
			t.Fatal(err)
		}
	}
	st, err := agent.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range st.Hosts {
		if p := h.Pools[0]; h.Host == "host1" && (!p.AcceptingWork || p.Reason != why || p.AvailableSlots != 0) {
			t.Fatalf("status of host1/ci = %+v; want accepting work, no slot and the memory reason", p)
		}
	}
	_, code, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "k", Repo: "acme/app", Labels: []string{"packmule"}})
	var ae *APIError
	if !errors.As(err, &ae) || code != http.StatusConflict || ae.Code != "full" {
		t.Fatalf("reserve = code %d, err %v; want 409 full", code, err)
	}
	want := "no available runner capacity for requested repository and labels: host1/ci: " + why
	if ae.Message != want {
		t.Fatalf("message = %q, want %q", ae.Message, want)
	}

	// The reply names at most maxFullReasons pools.
	for i := 0; i < maxFullReasons+2; i++ {
		hb := HeartbeatRequest{Host: fmt.Sprintf("more%d", i), Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"}, Labels: []string{"self-hosted", "packmule"},
			AcceptingWork: true, Reason: why, MaxVMs: 1, SlotsPerVM: 1, UnavailableSlots: 1,
		}}}
		if _, err := agent.Heartbeat(ctx, hb); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err = router.Reserve(ctx, ReserveRequest{IdempotencyKey: "k2", Repo: "acme/app", Labels: []string{"packmule"}})
	if !errors.As(err, &ae) || strings.Count(ae.Message, "acme") != 0 || strings.Count(ae.Message, "/ci: ") != maxFullReasons || !strings.HasSuffix(ae.Message, "; and 3 more") {
		t.Fatalf("message = %q; want %d reasons and \"and 3 more\"", ae.Message, maxFullReasons)
	}

	// A warm-only request skips a pool with cold room but no warm slot: that
	// pool has room, so its reason is not why the reply is full.
	if _, err := agent.Heartbeat(ctx, HeartbeatRequest{Host: "aaa-warm", Pools: []PoolReport{{
		Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"}, Labels: []string{"self-hosted", "packmule"},
		AcceptingWork: true, Reason: "memory for 1 of 2 more 10GiB VMs", MaxVMs: 2, SlotsPerVM: 1, UnavailableSlots: 1,
	}}}); err != nil {
		t.Fatal(err)
	}
	_, _, err = router.Reserve(ctx, ReserveRequest{IdempotencyKey: "k3", Repo: "acme/app", Labels: []string{"packmule"}, WarmOnly: true})
	if !errors.As(err, &ae) || strings.Contains(ae.Message, "aaa-warm") {
		t.Fatalf("warm-only reply = %v; want 409 without the pool that has cold room", err)
	}
}

func TestHostPreferenceRouting(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := t.Context()
	intPtr := func(v int) *int { return &v }
	warm := 1

	// Mini has a warm cached slot, but negative preference (-10).
	// Fast host has only a cold slot, with default preference (omitted = 0).
	hbResp, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "mini", Preference: intPtr(-10),
		Pools: []PoolReport{{
			Pool: "ci", Repos: []string{"acme/app"}, Labels: []string{"packmule"},
			AcceptingWork: true, MaxVMs: 1, SlotsPerVM: 1, WarmIdleSlots: 1, WarmCacheSlots: &warm,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hasPref, hasLP := false, false
	for _, f := range hbResp.Features {
		if f == FeatureHostPreference {
			hasPref = true
		}
		if f == FeatureLongPoll {
			hasLP = true
		}
	}
	if !hasPref || !hasLP {
		t.Fatalf("expected features %q and %q, got %v", FeatureHostPreference, FeatureLongPoll, hbResp.Features)
	}
	if _, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "fast", // nil Preference -> 0
		Pools: []PoolReport{{
			Pool: "ci", Repos: []string{"acme/app"}, Labels: []string{"packmule"},
			AcceptingWork: true, MaxVMs: 1, SlotsPerVM: 1,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// First job must land on fast (preference 0 > -10) despite mini being warm.
	r1, code, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "p1", Repo: "acme/app", Labels: []string{"packmule"}})
	if err != nil || code != http.StatusCreated || r1.Host != "fast" {
		t.Fatalf("r1 = %+v code=%d err=%v; want host fast", r1, code, err)
	}
	// Second job spills over to mini now that fast has no room.
	r2, code, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "p2", Repo: "acme/app", Labels: []string{"packmule"}})
	if err != nil || code != http.StatusCreated || r2.Host != "mini" {
		t.Fatalf("r2 = %+v code=%d err=%v; want host mini", r2, code, err)
	}
	// Status exposes Preference.
	st, err := agent.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range st.Hosts {
		if h.Host == "mini" && h.Preference != -10 {
			t.Fatalf("mini preference = %d, want -10", h.Preference)
		}
		if h.Host == "fast" && h.Preference != 0 {
			t.Fatalf("fast preference = %d, want 0", h.Preference)
		}
	}
}

func TestHeartbeatLongPollWakesOnReserve(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := t.Context()
	hb := HeartbeatRequest{
		Host: "h1",
		Pools: []PoolReport{{
			Pool: "ci", Repos: []string{"acme/app"}, Labels: []string{"packmule"},
			AcceptingWork: true, MaxVMs: 1, SlotsPerVM: 1, WarmIdleSlots: 1,
		}},
	}
	if _, err := agent.Heartbeat(ctx, hb); err != nil {
		t.Fatal(err)
	}
	done := make(chan *HeartbeatResponse, 1)
	start := time.Now()
	go func() {
		resp, err := agent.HeartbeatWait(ctx, hb, 5*time.Second)
		if err != nil {
			t.Errorf("HeartbeatWait: %v", err)
			done <- nil
			return
		}
		done <- resp
	}()
	time.Sleep(40 * time.Millisecond)
	res, code, err := router.Reserve(ctx, ReserveRequest{IdempotencyKey: "lp1", Repo: "acme/app", Labels: []string{"packmule"}})
	if err != nil || code != http.StatusCreated {
		t.Fatalf("Reserve: %d %v", code, err)
	}
	resp := <-done
	elapsed := time.Since(start)
	if resp == nil || len(resp.Reservations) != 1 || resp.Reservations[0].ID != res.ID {
		t.Fatalf("long poll returned %+v, want reservation %s", resp, res.ID)
	}
	if elapsed > time.Second {
		t.Fatalf("long poll took %s; expected immediate wakeup", elapsed)
	}
}
