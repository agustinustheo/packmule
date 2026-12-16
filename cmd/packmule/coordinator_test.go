package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/coordinator"
)

func TestCoordinatorCLIRequiresDistinctTokens(t *testing.T) {
	t.Setenv("PACKMULE_COORDINATOR_AGENT_TOKEN", "")
	t.Setenv("PACKMULE_COORDINATOR_ROUTER_TOKEN", "")

	var out, errBuf bytes.Buffer
	code, err := run([]string{"coordinator"}, &out, &errBuf)
	if code == 0 || err == nil || !strings.Contains(err.Error(), "missing agent token") {
		t.Fatalf("missing tokens got code=%d err=%v", code, err)
	}

	t.Setenv("PACKMULE_COORDINATOR_AGENT_TOKEN", "shared-secret")
	t.Setenv("PACKMULE_COORDINATOR_ROUTER_TOKEN", "shared-secret")
	code, err = run([]string{"coordinator"}, &out, &errBuf)
	if code == 0 || err == nil || !strings.Contains(err.Error(), "must be distinct") {
		t.Fatalf("identical tokens got code=%d err=%v", code, err)
	}
}

func TestCoordinatorCLIServesAndShutsDownCleanly(t *testing.T) {
	dir := t.TempDir()
	agentFile := filepath.Join(dir, "agent.tok")
	routerFile := filepath.Join(dir, "router.tok")
	if err := os.WriteFile(agentFile, []byte("agent-file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(routerFile, []byte("router-file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pick an unused loopback port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	a := &app{stdout: &stdout, stderr: &stderr}
	done := make(chan struct{})
	var exitCode int
	var runErr error
	go func() {
		defer close(done)
		exitCode, runErr = a.cmdCoordinator(ctx, []string{
			"--listen", addr,
			"--agent-token-file", agentFile,
			"--router-token-file", routerFile,
			"--allow-repo", "acme/app",
		})
	}()

	agentClient := &coordinator.Client{
		BaseURL: "http://" + addr,
		Token:   func(context.Context) (string, error) { return "agent-file-secret", nil },
	}
	// Wait briefly for server to listen.
	var healthErr error
	for i := 0; i < 40; i++ {
		if healthErr = agentClient.Healthz(context.Background()); healthErr == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if healthErr != nil {
		t.Fatalf("coordinator did not start: %v (stderr: %s)", healthErr, stderr.String())
	}

	if _, err := agentClient.Heartbeat(context.Background(), coordinator.HeartbeatRequest{Host: "box1"}); err != nil {
		t.Fatalf("agent heartbeat failed: %v", err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("coordinator did not shut down cleanly")
	}
	if exitCode != 0 || runErr != nil {
		t.Fatalf("exitCode=%d err=%v stderr=%s", exitCode, runErr, stderr.String())
	}
	if strings.Contains(stderr.String(), "agent-file-secret") || strings.Contains(stderr.String(), "router-file-secret") {
		t.Fatalf("secret leaked in stderr:\n%s", stderr.String())
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	for _, yes := range []string{"127.0.0.1:8787", "[::1]:8787", "localhost:8787"} {
		if !isLoopbackAddr(yes) {
			t.Errorf("isLoopbackAddr(%q) = false, want true", yes)
		}
	}
	for _, no := range []string{"0.0.0.0:8787", "[::]:8787", "100.64.0.1:8787", "192.168.1.5:8787"} {
		if isLoopbackAddr(no) {
			t.Errorf("isLoopbackAddr(%q) = true, want false", no)
		}
	}
}
