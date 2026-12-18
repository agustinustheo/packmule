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
	// Interactive shell with shims earlier in PATH: standard tool dirs win over
	// shims for limactl, gh, ssh, ssh-keygen, and git.
	darwinLook := func(tool string) (string, error) {
		switch tool {
		case "limactl":
			return "/Users/theo/.local/share/mise/shims/limactl", nil
		case "gh":
			return "/Users/theo/.claude/rm-guard/abc/gh", nil
		case "git":
			return "/Users/theo/.claude/rm-guard/abc/git", nil
		default:
			return "", errors.New("not found")
		}
	}
	darwinStat := func(p string) (os.FileInfo, error) {
		switch p {
		case "/opt/homebrew/bin/limactl", "/opt/homebrew/bin/gh",
			"/usr/bin/ssh", "/usr/bin/ssh-keygen", "/usr/bin/git":
			return fakeFileInfo{dir: false}, nil
		default:
			return nil, os.ErrNotExist
		}
	}
	got := minimalServicePath(nil, "/Users/theo/.local/bin/packmule", "darwin", "arm64", darwinLook, darwinStat)
	want := "/Users/theo/.local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if got != want {
		t.Fatalf("darwin minimalServicePath (with shims) = %q, want %q", got, want)
	}

	// Non-login SSH on macOS has PATH=/usr/bin:/bin:/usr/sbin:/sbin so lookPath
	// fails for limactl and gh; standardToolDirs fallback still finds Homebrew.
	sshLook := func(tool string) (string, error) {
		if tool == "ssh" || tool == "ssh-keygen" || tool == "git" {
			return "/usr/bin/" + tool, nil
		}
		return "", errors.New("not found")
	}
	got = minimalServicePath(nil, "/Users/theo/.local/bin/packmule", "darwin", "arm64", sshLook, darwinStat)
	if got != want {
		t.Fatalf("darwin non-login SSH minimalServicePath = %q, want %q", got, want)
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
		case "/usr/local/bin/limactl", "/usr/bin/gh",
			"/usr/bin/ssh", "/usr/bin/ssh-keygen", "/usr/bin/git", "/usr/bin/qemu-system-x86_64":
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

	// Incus on Linux connects to incusd directly over its Unix socket and does
	// not require limactl or qemu-system-* in the service PATH.
	incusCfg := &config.Config{
		Host: config.Host{Backend: config.BackendIncus},
	}
	incusLook := func(tool string) (string, error) {
		if tool == "limactl" || strings.HasPrefix(tool, "qemu-system-") {
			return "/opt/lima-only/bin/" + tool, nil
		}
		return "", errors.New("not found")
	}
	incusStat := func(p string) (os.FileInfo, error) {
		switch p {
		case "/usr/bin/gh", "/usr/bin/ssh", "/usr/bin/ssh-keygen", "/usr/bin/git":
			return fakeFileInfo{dir: false}, nil
		default:
			return nil, os.ErrNotExist
		}
	}
	got = minimalServicePath(incusCfg, "/home/theo/.local/bin/packmule", "linux", "amd64", incusLook, incusStat)
	if strings.Contains(got, "/opt/lima-only/bin") {
		t.Fatalf("incus minimalServicePath should not pull in limactl/qemu dirs: %q", got)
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
		switch p {
		case "/usr/bin/ssh", "/usr/bin/ssh-keygen", "/usr/bin/git",
			"/opt/homebrew/bin/limactl", "/opt/homebrew/bin/gh":
			return fakeFileInfo{dir: false}, nil
		default:
			return nil, os.ErrNotExist
		}
	}
	minimal := "/Users/theo/.local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"

	// 1. Fresh install on macOS builds the minimal PATH.
	plist := filepath.Join(dir, "run.packmule.agent.plist")
	got, kept, err := resolveServicePath("", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || kept || got != minimal {
		t.Fatalf("fresh darwin: got %q kept=%v err=%v; want %q", got, kept, err, minimal)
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
	got, kept, err = resolveServicePath("", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || !kept || got != custom {
		t.Fatalf("preserve existing plist PATH: got %q kept=%v err=%v; want %q", got, kept, err, custom)
	}

	// 3. --path auto regenerates the minimal PATH even when an existing plist exists.
	got, kept, err = resolveServicePath("auto", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || kept || got != minimal {
		t.Fatalf("--path auto: got %q kept=%v err=%v; want %q", got, kept, err, minimal)
	}

	// 4. Explicit --path overrides existing PATH; newlines are rejected.
	got, kept, err = resolveServicePath("/a:/b", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat)
	if err != nil || kept || got != "/a:/b" {
		t.Fatalf("explicit --path: got %q kept=%v err=%v", got, kept, err)
	}
	if _, _, err := resolveServicePath("/a\n/b", plist, "darwin", "arm64", nil, "/Users/theo/.local/bin/packmule", look, stat); err == nil {
		t.Fatal("newline in --path must fail")
	}

	// 5. Linux systemd unit round-trips quoted values, % escaping, spaces around
	// =, single quotes, and legacy unquoted paths with spaces.
	unit := filepath.Join(dir, "packmule-agent.service")
	pctPath := "/home/theo/100%bin:/usr/local/bin:/usr/bin:/bin"
	unitBody, err := renderServiceTemplate(systemdUnit, map[string]string{
		"Exe": systemdArg("/home/theo/100%bin/packmule"), "Config": systemdArg("/etc/packmule.yaml"),
		"Path": systemdQuote("PATH=" + pctPath),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unitBody, "100%%bin") {
		t.Fatalf("systemd unit must escape %% to %%%%, got:\n%s", unitBody)
	}
	if err := os.WriteFile(unit, []byte(unitBody), 0o644); err != nil {
		t.Fatal(err)
	}
	got, kept, err = resolveServicePath("", unit, "linux", "amd64", nil, "/home/theo/.local/bin/packmule", look, stat)
	if err != nil || !kept || got != pctPath {
		t.Fatalf("preserve systemd PATH with %%: got %q kept=%v err=%v; want %q", got, kept, err, pctPath)
	}
	if exe, err := readServiceExe(unit, "linux"); err != nil || exe != "/home/theo/100%bin/packmule" {
		t.Fatalf("readServiceExe linux = %q, %v", exe, err)
	}
	if p := parseSystemdPath("[Service]\nEnvironment=PATH=/usr/local/bin:/Applications/Visual Studio Code.app/bin:/usr/bin\n"); p != "/usr/local/bin:/Applications/Visual Studio Code.app/bin:/usr/bin" {
		t.Fatalf("legacy unquoted systemd PATH with spaces = %q", p)
	}
	if p := parseSystemdPath("[Service]\nEnvironment = 'PATH=/opt/bin:/usr/bin'\n"); p != "/opt/bin:/usr/bin" {
		t.Fatalf("spaced/single-quoted systemd PATH = %q", p)
	}
}

func TestCheckServicePathDoctorWarnings(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "localbin")
	otherBinDir := filepath.Join(dir, "devbin")
	brewDir := filepath.Join(dir, "homebrew")
	shimDir := filepath.Join(dir, "rm-guard")
	for _, d := range []string{binDir, otherBinDir, brewDir, shimDir} {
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
		switch p {
		case "/usr/bin", "/bin", "/usr/sbin", "/sbin":
			return fakeFileInfo{dir: true}, nil
		case "/usr/bin/ssh", "/usr/bin/ssh-keygen", "/usr/bin/git":
			return fakeFileInfo{dir: false}, nil
		}
		if strings.HasPrefix(p, dir) {
			return os.Stat(p)
		}
		return nil, os.ErrNotExist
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

	// Clean minimal PATH passes even when doctor itself runs from another binary path
	// (uses ProgramArguments[0] from the plist).
	writePlist(strings.Join([]string{binDir, brewDir, "/usr/bin", "/bin", "/usr/sbin", "/sbin"}, ":"))
	checkServicePath(plist, "darwin", "arm64", nil, filepath.Join(otherBinDir, "packmule"), look, stat, add, warn)
	if len(warns) != 0 || len(oks) != 1 {
		t.Fatalf("clean plist PATH (different doctor exe): oks=%v warns=%v", oks, warns)
	}

	// Missing required tool dir (e.g. brewDir omitted on macOS) must warn.
	oks, warns = nil, nil
	writePlist("/usr/bin:/bin:/usr/sbin:/sbin")
	checkServicePath(plist, "darwin", "arm64", nil, filepath.Join(binDir, "packmule"), look, stat, add, warn)
	if len(warns) != 1 || !strings.Contains(warns[0], "missing required:") || !strings.Contains(warns[0], brewDir) {
		t.Fatalf("missing required tool dir must warn: oks=%v warns=%v", oks, warns)
	}

	// Bloated session PATH warns about nonexistent, unneeded, and unclean/duplicate entries.
	oks, warns = nil, nil
	writePlist(strings.Join([]string{
		"/" + binDir, // doubled leading slash
		shimDir,
		filepath.Join(dir, "missing-dir"),
		brewDir,
		"/usr/bin",
		"/usr/bin",
		"/bin",
	}, ":"))
	checkServicePath(plist, "darwin", "arm64", nil, filepath.Join(binDir, "packmule"), look, stat, add, warn)
	if len(warns) != 1 {
		t.Fatalf("bloated plist PATH must warn once, got %v", warns)
	}
	for _, want := range []string{"does not exist:", "unneeded:", "unclean/duplicate:", "--path auto"} {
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

	// Case 2: context cancellation during bootout wait returns ctx.Err() instead
	// of treating the failed `launchctl print` as unloaded.
	cancelCtx, cancel := context.WithCancel(context.Background())
	printCount := 0
	cancelRunner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "bootstrap" {
			t.Fatal("bootstrap must not be called after context cancellation")
		}
		if args[0] == "print" {
			printCount++
			if printCount == 2 {
				cancel()
				return nil, ctx.Err()
			}
		}
		return []byte("state = running"), nil
	}
	if err := reloadLaunchd(cancelCtx, io.Discard, "501", "/tmp/test.plist", cancelRunner); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled bootout must return context.Canceled, got %v", err)
	}

	// Case 3: stuck service exceeds bootout timeout and fails clearly before bootstrap.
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
