package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
)

// The VMs run in the agent unit's cgroup. A restart of the agent must not
// kill QEMU, which can corrupt a guest's disk.
func TestSystemdUnitLeavesVMsRunning(t *testing.T) {
	if !strings.Contains(systemdUnit, "\nKillMode=process\n") {
		t.Fatalf("the systemd unit must set KillMode=process:\n%s", systemdUnit)
	}
}

func TestMinimalServicePathDarwinAndLinux(t *testing.T) {
	darwinLook := func(tool string) (string, error) {
		switch tool {
		case "limactl":
			return "/opt/homebrew/bin/limactl", nil
		case "gh":
			return "/opt/homebrew/bin/gh", nil
		case "git":
			// Even if the calling shell has a wrapper earlier in PATH,
			// standard system dirs take precedence for git/ssh/ssh-keygen.
			return "/Users/theo/.claude/rm-guard/abc/git", nil
		default:
			return "", errors.New("not found")
		}
	}
	darwinStat := func(p string) (os.FileInfo, error) {
		switch p {
		case "/usr/bin/ssh", "/usr/bin/ssh-keygen", "/usr/bin/git":
			return fakeFileInfo{dir: false}, nil
		default:
			return nil, os.ErrNotExist
		}
	}
	got := minimalServicePath(nil, "/Users/theo/.local/bin/packmule", "darwin", "arm64", darwinLook, darwinStat)
	want := "/Users/theo/.local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if got != want {
		t.Fatalf("darwin minimalServicePath = %q, want %q", got, want)
	}

	linuxCfg := &config.Config{
		Coordinator: config.Coordinator{TokenCommand: []string{"/opt/custom/bin/get-token"}},
	}
	linuxLook := func(tool string) (string, error) {
		switch tool {
		case "limactl":
			return "/usr/local/bin/limactl", nil
		case "gh":
			return "/usr/bin/gh", nil
		case "qemu-system-x86_64":
			return "/usr/bin/qemu-system-x86_64", nil
		default:
			return "", errors.New("not found")
		}
	}
	linuxStat := func(p string) (os.FileInfo, error) {
		switch p {
		case "/usr/bin/ssh", "/usr/bin/ssh-keygen", "/usr/bin/git", "/usr/bin/qemu-system-x86_64":
			return fakeFileInfo{dir: false}, nil
		default:
			return nil, os.ErrNotExist
		}
	}
	got = minimalServicePath(linuxCfg, "/home/theo/.local/bin/packmule", "linux", "amd64", linuxLook, linuxStat)
	want = "/home/theo/.local/bin:/usr/local/bin:/usr/bin:/opt/custom/bin:/bin:/usr/sbin:/sbin"
	if got != want {
		t.Fatalf("linux minimalServicePath = %q, want %q", got, want)
	}
}

func TestResolveServicePathPreservesExistingAndSupportsOverrides(t *testing.T) {
	dir := t.TempDir()
	look := func(tool string) (string, error) {
		if tool == "limactl" || tool == "gh" {
			return "/opt/homebrew/bin/" + tool, nil
		}
		return "", errors.New("not found")
	}
	stat := func(p string) (os.FileInfo, error) {
		if strings.HasPrefix(p, "/usr/bin/") {
			return fakeFileInfo{dir: false}, nil
		}
		return nil, os.ErrNotExist
	}
	minimal := "/Users/theo/.local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"

	// 1. Fresh install on macOS builds the minimal PATH.
	plist := filepath.Join(dir, "run.packmule.agent.plist")
	got, err := resolveServicePath("", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || got != minimal {
		t.Fatalf("fresh darwin: got %q, %v; want %q", got, err, minimal)
	}

	// 2. Existing plist PATH is preserved when --path is omitted.
	custom := "/Users/theo/.local/bin:/custom/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	rendered, err := renderServiceTemplate(launchdPlist, map[string]string{
		"Exe": "/Users/theo/.local/bin/packmule", "Config": "/etc/packmule.yaml",
		"Path": xmlEscape(custom), "Log": "/tmp/agent.log",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte(rendered), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = resolveServicePath("", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || got != custom {
		t.Fatalf("preserve existing plist PATH: got %q, %v; want %q", got, err, custom)
	}

	// 3. --path auto regenerates the minimal PATH even when an existing plist exists.
	got, err = resolveServicePath("auto", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || got != minimal {
		t.Fatalf("--path auto: got %q, %v; want %q", got, err, minimal)
	}

	// 4. Explicit --path overrides existing PATH; newlines are rejected.
	got, err = resolveServicePath("/a:/b", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || got != "/a:/b" {
		t.Fatalf("explicit --path: got %q, %v", got, err)
	}
	if _, err := resolveServicePath("/a\n/b", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat); err == nil {
		t.Fatal("newline in --path must fail")
	}

	// 5. Linux systemd unit round-trips quoted and unquoted Environment=PATH=...
	unit := filepath.Join(dir, "packmule-agent.service")
	unitBody, err := renderServiceTemplate(systemdUnit, map[string]string{
		"Exe": "/usr/local/bin/packmule", "Config": "/etc/packmule.yaml",
		"Path": systemdQuote("PATH=/home/theo/.local/bin:/usr/local/bin:/usr/bin:/bin"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte(unitBody), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = resolveServicePath("", unit, "linux", "amd64", nil, "/home/theo/.local/bin/packmule", look, stat)
	if err != nil || got != "/home/theo/.local/bin:/usr/local/bin:/usr/bin:/bin" {
		t.Fatalf("preserve systemd PATH: got %q, %v", got, err)
	}
	// Also parses legacy unquoted Environment=PATH=... written by v0.7.0 and earlier.
	if p := parseSystemdPath("[Service]\nEnvironment=PATH=/usr/local/bin:/usr/bin\n"); p != "/usr/local/bin:/usr/bin" {
		t.Fatalf("legacy unquoted systemd PATH = %q", p)
	}
}

func TestCheckServicePathDoctorWarnings(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "localbin")
	brewDir := filepath.Join(dir, "homebrew")
	shimDir := filepath.Join(dir, "rm-guard")
	for _, d := range []string{binDir, brewDir, shimDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	plist := filepath.Join(dir, "run.packmule.agent.plist")
	look := func(tool string) (string, error) {
		if tool == "limactl" || tool == "gh" {
			return filepath.Join(brewDir, tool), nil
		}
		return "", errors.New("not found")
	}
	stat := func(p string) (os.FileInfo, error) {
		if p == "/usr/bin" || p == "/bin" || p == "/usr/sbin" || p == "/sbin" {
			return fakeFileInfo{dir: true}, nil
		}
		if strings.HasPrefix(p, "/usr/bin/") {
			return fakeFileInfo{dir: false}, nil
		}
		return os.Stat(p)
	}

	writePlist := func(p string) {
		body, err := renderServiceTemplate(launchdPlist, map[string]string{
			"Exe": filepath.Join(binDir, "packmule"), "Config": "/etc/packmule.yaml",
			"Path": xmlEscape(p), "Log": "/tmp/agent.log",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(plist, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var oks, warns []string
	add := func(ok bool, f string, a ...any) {
		if ok {
			oks = append(oks, fmt.Sprintf(f, a...))
		}
	}
	warn := func(f string, a ...any) { warns = append(warns, fmt.Sprintf(f, a...)) }

	// Clean minimal PATH passes with ok and no warnings.
	writePlist(strings.Join([]string{binDir, brewDir, "/usr/bin", "/bin", "/usr/sbin", "/sbin"}, ":"))
	checkServicePath(plist, "darwin", "arm64", nil, filepath.Join(binDir, "packmule"), look, stat, add, warn)
	if len(warns) != 0 || len(oks) != 1 {
		t.Fatalf("clean plist PATH: oks=%v warns=%v", oks, warns)
	}

	// Bloated session PATH warns about missing, unneeded, and unclean/duplicate entries.
	oks, warns = nil, nil
	writePlist(strings.Join([]string{
		"/" + binDir, // doubled leading slash
		shimDir,
		filepath.Join(dir, "missing-dir"),
		brewDir,
		"/usr/bin",
		"/usr/bin",
	}, ":"))
	checkServicePath(plist, "darwin", "arm64", nil, filepath.Join(binDir, "packmule"), look, stat, add, warn)
	if len(warns) != 1 {
		t.Fatalf("bloated plist PATH must warn once, got %v", warns)
	}
	for _, want := range []string{"missing:", "unneeded:", "unclean/duplicate:", "--path auto"} {
		if !strings.Contains(warns[0], want) {
			t.Errorf("doctor warning lacks %q: %s", want, warns[0])
		}
	}
}

func TestReloadLaunchdWaitsForBootoutAndRetriesBootstrap(t *testing.T) {
	origPoll, origTimeout, origNotice, origRetry := launchdPollInterval, launchdBootoutTimeout, launchdNoticeAfter, launchdRetryDelay
	launchdPollInterval = time.Millisecond
	launchdBootoutTimeout = 200 * time.Millisecond
	launchdNoticeAfter = 5 * time.Millisecond
	launchdRetryDelay = time.Millisecond
	defer func() {
		launchdPollInterval, launchdBootoutTimeout, launchdNoticeAfter, launchdRetryDelay = origPoll, origTimeout, origNotice, origRetry
	}()

	// Case 1: service takes 3 print polls to unload after bootout, then
	// bootstrap fails once with exit 5 (I/O error) and succeeds on retry.
	printsLeft := 3
	bootoutCalled := false
	bootstrapCalls := 0
	var calls []string
	runner := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		switch args[0] {
		case "print":
			if !bootoutCalled || printsLeft > 0 {
				if bootoutCalled {
					printsLeft--
				}
				return []byte("state = running"), nil
			}
			return []byte("Could not find service"), errors.New("exit status 113")
		case "bootout":
			bootoutCalled = true
			return nil, nil
		case "bootstrap":
			bootstrapCalls++
			if bootstrapCalls == 1 {
				return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
			}
			return nil, nil
		}
		return nil, nil
	}
	var stderr bytes.Buffer
	if err := reloadLaunchd(context.Background(), &stderr, "501", "/tmp/test.plist", runner); err != nil {
		t.Fatalf("reloadLaunchd failed: %v (calls=%v)", err, calls)
	}
	if !bootoutCalled || bootstrapCalls != 2 {
		t.Fatalf("expected bootout + 2 bootstrap tries, got bootout=%v bootstrapCalls=%d calls=%v", bootoutCalled, bootstrapCalls, calls)
	}

	// Case 2: stuck service exceeds bootout timeout and fails clearly before bootstrap.
	stuckRunner := func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "bootstrap" {
			t.Fatal("bootstrap must not be called if bootout timed out")
		}
		return nil, nil
	}
	launchdBootoutTimeout = 15 * time.Millisecond
	err := reloadLaunchd(context.Background(), io.Discard, "501", "/tmp/test.plist", stuckRunner)
	if err == nil || !strings.Contains(err.Error(), "previous agent is still stopping") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

type fakeFileInfo struct {
	dir bool
}

func (f fakeFileInfo) Name() string       { return "fake" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return 0o755 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }
