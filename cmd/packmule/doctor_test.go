package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/config"
)

func TestSSHHint(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if h := sshHint("darwin", getenv, nil); h != "" {
		t.Errorf("no SSH session, no hint: %q", h)
	}
	env["SSH_CONNECTION"] = "10.0.0.2 50000 10.0.0.1 22"
	if h := sshHint("linux", getenv, nil); h != "" {
		t.Errorf("only macOS needs the hint: %q", h)
	}
	cfg, err := config.Parse([]byte("pools: [{name: build, kind: buildbox}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	h := sshHint("darwin", getenv, cfg)
	for _, want := range []string{"this is an SSH session", "PATH from its launchd job", "runs `gh auth token` in the login session", "security unlock-keychain"} {
		if !strings.Contains(h, want) {
			t.Errorf("hint lacks %q: %q", want, h)
		}
	}
	// A custom command may carry a secret in its arguments: the hint names
	// the field only.
	cfg.GitHub.TokenCommand = []string{"op", "read", "op://vault/SECRET-ITEM"}
	if h := sshHint("darwin", getenv, cfg); strings.Contains(h, "SECRET-ITEM") || !strings.Contains(h, "runs github.token_command in the login session") {
		t.Errorf("hint must name github.token_command, not its arguments: %q", h)
	}
	delete(env, "SSH_CONNECTION")
	env["SSH_TTY"] = "/dev/ttys001"
	if sshHint("darwin", getenv, nil) == "" {
		t.Error("SSH_TTY alone marks an SSH session")
	}
}

// Over SSH, limactl is not on the short PATH: the Lima check fails, and on
// macOS the hint follows it.
func TestDoctorHintsAfterAFailedCheckOverSSH(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", filepath.Join(dir, "bin"))
	cfgPath := filepath.Join(dir, "packmule.yaml")
	if err := os.WriteFile(cfgPath, []byte("host: {state_dir: state}\npools: [{name: build, kind: buildbox, buildbox: {port: 47222}}]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	doctor := func() string {
		var out bytes.Buffer
		code, _ := run([]string{"--config", cfgPath, "doctor"}, &out, &out)
		if code == 0 {
			t.Fatalf("the Lima check still fails:\n%s", out.String())
		}
		return out.String()
	}
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_TTY", "")
	if out := doctor(); strings.Contains(out, "this is an SSH session") {
		t.Errorf("no SSH session, no hint:\n%s", out)
	}
	t.Setenv("SSH_CONNECTION", "10.0.0.2 50000 10.0.0.1 22")
	out := doctor()
	_, rest, failed := strings.Cut(out, "FAIL  Lima: ")
	_, rest, _ = strings.Cut(rest, "\n")
	hinted := strings.HasPrefix(rest, "note  this is an SSH session")
	if !failed || hinted != (runtime.GOOS == "darwin") || strings.Count(out, "this is an SSH session") > 1 {
		t.Errorf("want the hint once, right after the Lima failure, only on macOS:\n%s", out)
	}
}

func TestUFWBlocksBridge(t *testing.T) {
	if ufwBlocksBridge("ENABLED=no\n", "Status: inactive", "incusbr0") {
		t.Error("disabled UFW must not warn")
	}
	if !ufwBlocksBridge("ENABLED=yes\n", "22/tcp ALLOW Anywhere\n", "incusbr0") {
		t.Error("enabled UFW without bridge rule must warn")
	}
	if !ufwBlocksBridge("ENABLED=yes\n", "Anywhere on incusbr0 ALLOW Anywhere\n", "incusbr0") {
		t.Error("enabled UFW with only input rule (missing route rule) must warn")
	}
	if ufwBlocksBridge("ENABLED=yes\n", "67/udp on incusbr0 ALLOW Anywhere\nAnywhere ALLOW FWD Anywhere on incusbr0\n", "incusbr0") {
		t.Error("enabled UFW with both input and route bridge rules must not warn")
	}
	if ufwBlocksBridge("ENABLED=yes\n", "-A ufw-user-input -i incusbr0 -p udp --dport 67 -j ACCEPT\n-A ufw-user-forward -i incusbr0 -j ACCEPT\n", "incusbr0") {
		t.Error("user.rules with both input and forward rules must not warn")
	}
	if ufwBlocksBridge("ENABLED=yes\n", "", "incusbr0") {
		t.Error("empty rules string must not trigger false positive")
	}
}

func TestLoopStorageSource(t *testing.T) {
	if !isLoopStorageSource("/var/lib/incus/disks/default.img") {
		t.Error("expected loop image under /var/lib/incus/disks to be flagged")
	}
	if isLoopStorageSource("/dev/sda3") || isLoopStorageSource("tank/incus") || isLoopStorageSource("") {
		t.Error("real block/dataset storage source must not be flagged as loop")
	}
}

func TestIncusInfraChanged(t *testing.T) {
	a := &config.Config{Host: config.Host{Backend: config.BackendIncus}, Incus: config.Incus{Project: "default", StoragePool: "default", Network: "incusbr0"}}
	b := &config.Config{Host: config.Host{Backend: config.BackendIncus}, Incus: config.Incus{Project: "default", StoragePool: "default", Network: "incusbr0"}}
	if incusInfraChanged(a, b) {
		t.Error("identical Incus configs must not trigger reload refusal")
	}
	b.Incus.Project = "ci"
	if !incusInfraChanged(a, b) {
		t.Error("project change must trigger reload refusal")
	}
	b.Incus.Project = "default"
	b.Incus.StoragePool = "fast"
	if !incusInfraChanged(a, b) {
		t.Error("storage_pool change must trigger reload refusal")
	}
}

func TestDefaultInitBackend(t *testing.T) {
	if got := defaultInitBackend("linux"); got != config.BackendIncus {
		t.Errorf("linux default backend = %q, want %q", got, config.BackendIncus)
	}
	if got := defaultInitBackend("darwin"); got != config.BackendLima {
		t.Errorf("darwin default backend = %q, want %q", got, config.BackendLima)
	}
}
