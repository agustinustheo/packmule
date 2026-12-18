package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func routeDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve test path")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "route")
}

func runRouteAction(t *testing.T, extraEnv map[string]string) (outputs map[string]string, stderr string, err error) {
	t.Helper()
	if _, lookErr := exec.LookPath("python3"); lookErr != nil {
		t.Skip("python3 not installed")
	}
	dir := routeDir(t)
	outFile := filepath.Join(t.TempDir(), "github_output")

	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"GITHUB_OUTPUT=" + outFile,
		"GITHUB_REPOSITORY=acme/app",
		"GITHUB_RUN_ID=12345",
		"GITHUB_RUN_ATTEMPT=1",
		"GITHUB_JOB=test",
	}
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd := exec.Command("python3", filepath.Join(dir, "route.py"))
	cmd.Env = env
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err = cmd.Run()

	outputs = map[string]string{}
	if b, rerr := os.ReadFile(outFile); rerr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if line == "" {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				t.Fatalf("malformed GITHUB_OUTPUT line %q", line)
			}
			outputs[k] = v
		}
	}
	return outputs, stderrBuf.String(), err
}

func TestRouteActionYAMLStructureAndNoRunInterpolation(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(routeDir(t), "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Inputs  map[string]struct{ Default string } `yaml:"inputs"`
		Outputs map[string]struct{ Value string }   `yaml:"outputs"`
		Runs    struct {
			Using string `yaml:"using"`
			Steps []struct {
				ID  string            `yaml:"id"`
				Env map[string]string `yaml:"env"`
				Run string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("invalid action.yml: %v", err)
	}
	if doc.Runs.Using != "composite" {
		t.Fatalf("runs.using = %q, want composite", doc.Runs.Using)
	}
	if doc.Inputs["policy"].Default != "packmule-preferred" {
		t.Fatalf("policy default = %q, want packmule-preferred", doc.Inputs["policy"].Default)
	}
	if doc.Outputs["runner"].Value == "" {
		t.Fatal("missing runner output")
	}
	if doc.Outputs["run_attempt"].Value != "${{ steps.route.outputs.run_attempt }}" {
		t.Fatalf("run_attempt output value = %q, want ${{ steps.route.outputs.run_attempt }}", doc.Outputs["run_attempt"].Value)
	}
	for _, step := range doc.Runs.Steps {
		if strings.Contains(step.Run, "${{") {
			t.Fatalf("step %q run script must not interpolate ${{ }} expressions: %s", step.ID, step.Run)
		}
	}
}

func TestRouteActionPoliciesAndSecurity(t *testing.T) {
	// 1) Unknown policies are rejected with non-zero exit and no runner output.
	for _, bad := range []string{"invalid", "packmule", "blacksmith", "auto", "   "} {
		outs, stderr, err := runRouteAction(t, map[string]string{"INPUT_POLICY": bad})
		if err == nil {
			t.Fatalf("policy %q must be rejected, outputs=%v", bad, outs)
		}
		if len(outs) != 0 {
			t.Fatalf("rejected policy %q must not emit outputs: %v", bad, outs)
		}
		if !strings.Contains(stderr, "invalid policy") {
			t.Fatalf("unexpected stderr for %q: %s", bad, stderr)
		}
	}

	// 2) blacksmith-only: immediate, no coordinator access or secrets required.
	var hits atomic.Int32
	spy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer spy.Close()

	outs, stderr, err := runRouteAction(t, map[string]string{
		"INPUT_POLICY":          "blacksmith-only",
		"INPUT_COORDINATOR_URL": spy.URL, // even if set, MUST NOT be contacted!
	})
	if err != nil {
		t.Fatalf("blacksmith-only failed: %v\nstderr: %s", err, stderr)
	}
	if hits.Load() != 0 {
		t.Fatalf("blacksmith-only must not contact coordinator, got %d requests", hits.Load())
	}
	var fbRunner string
	if err := json.Unmarshal([]byte(outs["runner"]), &fbRunner); err != nil || fbRunner != "blacksmith-4vcpu-ubuntu-2404" {
		t.Fatalf("blacksmith-only runner JSON = %q, err=%v", outs["runner"], err)
	}
	if outs["target"] != "fallback" || outs["policy"] != "blacksmith-only" || outs["run_attempt"] != "1" {
		t.Fatalf("unexpected outputs: %v", outs)
	}
	outsAttempt, stderr, err := runRouteAction(t, map[string]string{
		"INPUT_POLICY":       "blacksmith-only",
		"GITHUB_RUN_ATTEMPT": "3",
	})
	if err != nil || outsAttempt["run_attempt"] != "3" {
		t.Fatalf("GITHUB_RUN_ATTEMPT=3: outs=%v err=%v stderr=%s", outsAttempt, err, stderr)
	}

	// 3) packmule-preferred: immediate fallback when full (must not wait for timeout).
	_, agent, _, _, _ := newTestCoordinator(t, nil)
	ctx := context.Background()

	// No hosts yet -> full!
	start := time.Now()
	outs, stderr, err = runRouteAction(t, map[string]string{
		"INPUT_POLICY":                    "packmule-preferred",
		"INPUT_COORDINATOR_URL":           agent.BaseURL,
		"INPUT_COORDINATOR_TOKEN":         "router-secret-token-67890",
		"INPUT_PROVISION_TIMEOUT_SECONDS": "30",
	})
	if err != nil {
		t.Fatalf("packmule-preferred full fallback failed: %v\n%s", err, stderr)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("packmule-preferred full fallback was not immediate: took %s", elapsed)
	}
	if outs["target"] != "fallback" || outs["reason"] != "full" || outs["runner"] != `"blacksmith-4vcpu-ubuntu-2404"` {
		t.Fatalf("unexpected full fallback outputs: %v", outs)
	}
	if strings.Contains(stderr, "router-secret-token") {
		t.Fatalf("secret leaked in stderr:\n%s", stderr)
	}

	// 4) packmule-preferred: immediate fallback when unreachable.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	ln.Close()

	start = time.Now()
	outs, stderr, err = runRouteAction(t, map[string]string{
		"INPUT_POLICY":                    "packmule-preferred",
		"INPUT_COORDINATOR_URL":           "http://" + closedAddr,
		"INPUT_COORDINATOR_TOKEN":         "router-secret-token-67890",
		"INPUT_PROVISION_TIMEOUT_SECONDS": "30",
		"INPUT_HTTP_TIMEOUT_SECONDS":      "2",
	})
	if err != nil {
		t.Fatalf("packmule-preferred unreachable fallback failed: %v\n%s", err, stderr)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("unreachable fallback was not immediate: took %s", elapsed)
	}
	if outs["target"] != "fallback" || outs["reason"] != "unreachable" {
		t.Fatalf("unexpected unreachable outputs: %v", outs)
	}

	// 5) Register a host and test packmule-preferred happy path + injection resistance!
	_, err = agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "host1",
		Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
			Labels: []string{"self-hosted", "linux", "x64", "packmule"}, AcceptingWork: true,
			MaxVMs: 1, SlotsPerVM: 2, RunningVMs: 1, WarmIdleSlots: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Background fake agent marks any pending reservation ready quickly.
	stopAgent := make(chan struct{})
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		for {
			select {
			case <-stopAgent:
				return
			case <-time.After(40 * time.Millisecond):
				resp, herr := agent.Heartbeat(ctx, HeartbeatRequest{
					Host: "host1",
					Pools: []PoolReport{{
						Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
						Labels: []string{"self-hosted", "linux", "x64", "packmule"}, AcceptingWork: true,
						MaxVMs: 1, SlotsPerVM: 2, RunningVMs: 1, WarmIdleSlots: 1,
					}},
				})
				if herr != nil {
					continue
				}
				var ups []ReservationUpdate
				for _, r := range resp.Reservations {
					if r.State == StatePending || r.State == StateProvisioning {
						ups = append(ups, ReservationUpdate{
							ID: r.ID, State: StateReady, VM: "packmule-ci-1", Slot: 1, RunnerID: 101, RunnerName: "host1-ci-1-1-1",
						})
					}
				}
				if len(ups) > 0 {
					_, _ = agent.Heartbeat(ctx, HeartbeatRequest{
						Host: "host1",
						Pools: []PoolReport{{
							Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
							Labels: []string{"self-hosted", "linux", "x64", "packmule"}, AcceptingWork: true,
							MaxVMs: 1, SlotsPerVM: 2, RunningVMs: 1, WarmIdleSlots: 1,
							Reservations: ups,
						}},
					})
				}
			}
		}
	}()

	outs, stderr, err = runRouteAction(t, map[string]string{
		"INPUT_COORDINATOR_URL":           agent.BaseURL,
		"INPUT_COORDINATOR_TOKEN":         "router-secret-token-67890",
		"INPUT_JOB_KEY":                   "build $(echo pwned)\nrunner=evil",
		"INPUT_PROVISION_TIMEOUT_SECONDS": "5",
		"INPUT_POLL_INTERVAL_SECONDS":     "0.05",
	})
	close(stopAgent)
	<-agentDone
	if err != nil {
		t.Fatalf("packmule-preferred happy path failed: %v\nstderr:\n%s", err, stderr)
	}
	if outs["target"] != "packmule" || !strings.HasPrefix(outs["reservation_id"], "res_") || outs["run_attempt"] != "1" {
		t.Fatalf("unexpected happy path outputs: %v", outs)
	}
	var runnerLabels []string
	if err := json.Unmarshal([]byte(outs["runner"]), &runnerLabels); err != nil {
		t.Fatalf("runner output is not valid JSON array: %q (%v)", outs["runner"], err)
	}
	hasUnique := false
	for _, l := range runnerLabels {
		if strings.HasPrefix(l, ReservationLabelPrefix) {
			hasUnique = true
		}
	}
	if !hasUnique {
		t.Fatalf("runner labels %v missing unique reservation label", runnerLabels)
	}
}

func TestRouteActionProvisionTimeoutCancelsReservation(t *testing.T) {
	_, agent, router, _, _ := newTestCoordinator(t, nil)
	ctx := context.Background()

	// Host accepts work, but never marks reservation ready.
	_, err := agent.Heartbeat(ctx, HeartbeatRequest{
		Host: "host1",
		Pools: []PoolReport{{
			Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
			Labels: []string{"self-hosted", "packmule"}, AcceptingWork: true,
			MaxVMs: 1, SlotsPerVM: 1, RunningVMs: 1, WarmIdleSlots: 1,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	outs, stderr, err := runRouteAction(t, map[string]string{
		"INPUT_POLICY":                    "packmule-preferred",
		"INPUT_COORDINATOR_URL":           agent.BaseURL,
		"INPUT_COORDINATOR_TOKEN":         "router-secret-token-67890",
		"INPUT_PROVISION_TIMEOUT_SECONDS": "0.3",
		"INPUT_POLL_INTERVAL_SECONDS":     "0.05",
		"GITHUB_JOB":                      "timeout-job",
	})
	if err != nil {
		t.Fatalf("timeout fallback failed: %v\n%s", err, stderr)
	}
	if outs["target"] != "fallback" || outs["reason"] != "timeout" {
		t.Fatalf("unexpected outputs: %v", outs)
	}

	// Verify coordinator reservation was cancelled!
	st, err := agent.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Reservations) != 1 || st.Reservations[0].State != StateCancelled {
		t.Fatalf("expected timed-out reservation to be cancelled, got %+v", st.Reservations)
	}
	_ = router
}

func TestRouteActionPackmuleOnlyPolicy(t *testing.T) {
	_, agent, _, _, _ := newTestCoordinator(t, nil)
	ctx := context.Background()

	// 1) Missing coordinator config must fail explicitly, never fallback.
	outs, _, err := runRouteAction(t, map[string]string{"INPUT_POLICY": "packmule-only"})
	if err == nil || len(outs) != 0 {
		t.Fatalf("packmule-only without config must fail with no outputs: err=%v outs=%v", err, outs)
	}

	// 2) Pool full until timeout -> retries then fails explicitly, never external.
	outs, stderr, err := runRouteAction(t, map[string]string{
		"INPUT_POLICY":                    "packmule-only",
		"INPUT_COORDINATOR_URL":           agent.BaseURL,
		"INPUT_COORDINATOR_TOKEN":         "router-secret-token-67890",
		"INPUT_PROVISION_TIMEOUT_SECONDS": "0.3",
		"INPUT_POLL_INTERVAL_SECONDS":     "0.05",
		"GITHUB_JOB":                      "packmule-only-timeout",
	})
	if err == nil || len(outs) != 0 {
		t.Fatalf("packmule-only full timeout must fail with no outputs: err=%v outs=%v", err, outs)
	}
	if !strings.Contains(stderr, "timed out") || strings.Contains(stderr, "router-secret-token") {
		t.Fatalf("bad stderr:\n%s", stderr)
	}

	// 3) Pool starts full, then capacity opens up mid-retry -> succeeds on Packmule!
	go func() {
		time.Sleep(150 * time.Millisecond)
		for i := 0; i < 30; i++ {
			resp, herr := agent.Heartbeat(ctx, HeartbeatRequest{
				Host: "host1",
				Pools: []PoolReport{{
					Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
					Labels: []string{"self-hosted", "packmule"}, AcceptingWork: true,
					MaxVMs: 1, SlotsPerVM: 1, RunningVMs: 1, WarmIdleSlots: 1,
				}},
			})
			if herr == nil && len(resp.Reservations) > 0 {
				var ups []ReservationUpdate
				for _, r := range resp.Reservations {
					if r.State == StatePending || r.State == StateProvisioning {
						ups = append(ups, ReservationUpdate{
							ID: r.ID, State: StateReady, VM: "packmule-ci-1", Slot: 1, RunnerID: 55, RunnerName: "host1-ci-1-1-55",
						})
					}
				}
				if len(ups) > 0 {
					_, _ = agent.Heartbeat(ctx, HeartbeatRequest{
						Host: "host1",
						Pools: []PoolReport{{
							Pool: "ci", Scope: "repos/acme/app", Repos: []string{"acme/app"},
							Labels: []string{"self-hosted", "packmule"}, AcceptingWork: true,
							MaxVMs: 1, SlotsPerVM: 1, RunningVMs: 1, WarmIdleSlots: 0,
							Reservations: ups,
						}},
					})
					return
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
	}()

	outs, stderr, err = runRouteAction(t, map[string]string{
		"INPUT_POLICY":                    "packmule-only",
		"INPUT_COORDINATOR_URL":           agent.BaseURL,
		"INPUT_COORDINATOR_TOKEN":         "router-secret-token-67890",
		"INPUT_PROVISION_TIMEOUT_SECONDS": "3",
		"INPUT_POLL_INTERVAL_SECONDS":     "0.05",
		"GITHUB_JOB":                      "packmule-only-wait-success",
	})
	if err != nil {
		t.Fatalf("packmule-only retry success failed: %v\nstderr:\n%s", err, stderr)
	}
	if outs["target"] != "packmule" || outs["policy"] != "packmule-only" || !strings.HasPrefix(outs["reservation_id"], "res_") {
		t.Fatalf("unexpected outputs: %v", outs)
	}
}

func TestPackmuleOnlyContinuesPollingSameLease(t *testing.T) {
	var posts, polls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts.Add(1)
			w.Write([]byte(`{"id":"res_0123456789abcdef01234567","state":"pending"}`))
		} else if polls.Add(1) <= 3 {
			w.WriteHeader(503)
		} else {
			w.Write([]byte(`{"id":"res_0123456789abcdef01234567","state":"ready","label":"packmule-res-1234","runner_labels":["packmule-res-1234"]}`))
		}
	}))
	defer s.Close()
	out, log, err := runRouteAction(t, map[string]string{"INPUT_POLICY": "packmule-only", "INPUT_COORDINATOR_URL": s.URL, "INPUT_COORDINATOR_TOKEN": "token", "INPUT_PROVISION_TIMEOUT_SECONDS": "2", "INPUT_POLL_INTERVAL_SECONDS": "0.02"})
	if err != nil || out["target"] != "packmule" || posts.Load() != 1 {
		t.Fatalf("posts=%d output=%v err=%v %s", posts.Load(), out, err, log)
	}
}

func TestActionInterruptCancelsActiveLease(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	polling := make(chan struct{}, 1)
	var cancelled atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			select {
			case polling <- struct{}{}:
			default:
			}
		}
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelled.Store(true)
		}
		w.Write([]byte(`{"id":"res_0123456789abcdef01234567","state":"pending"}`))
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", filepath.Join(routeDir(t), "route.py"))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GITHUB_REPOSITORY=acme/app", "INPUT_COORDINATOR_URL=" + s.URL, "INPUT_COORDINATOR_TOKEN=test", "INPUT_POLL_INTERVAL_SECONDS=0.05"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-polling:
		_ = cmd.Process.Signal(os.Interrupt)
	case <-ctx.Done():
	}
	if err := cmd.Wait(); err == nil || !cancelled.Load() {
		t.Fatalf("interrupt did not cancel active lease: %v", err)
	}
}

func TestActionLostReservationResponse(t *testing.T) {
	srv, agent, _, _, _ := newTestCoordinator(t, nil)
	_, err := agent.Heartbeat(t.Context(), HeartbeatRequest{Host: "host", Pools: []PoolReport{{Pool: "ci", Repos: []string{"acme/app"}, Labels: []string{"self-hosted", "packmule"}, AcceptingWork: true, MaxVMs: 1, SlotsPerVM: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/reservations" {
			srv.ServeHTTP(httptest.NewRecorder(), r)
			<-r.Context().Done()
			return
		}
		srv.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	out, log, err := runRouteAction(t, map[string]string{"INPUT_COORDINATOR_URL": proxy.URL, "INPUT_COORDINATOR_TOKEN": "router-secret-token-67890", "INPUT_HTTP_TIMEOUT_SECONDS": "0.2"})
	if err != nil || out["target"] != "fallback" {
		t.Fatalf("%v: %v %s", err, out, log)
	}
	status, err := agent.Status(t.Context())
	if err != nil || len(status.Reservations) != 1 || status.Reservations[0].State != StateCancelled {
		t.Fatalf("leaked lease after timeout: %+v %v", status, err)
	}
}
