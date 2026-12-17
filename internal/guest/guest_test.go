package guest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRunnerStatus(t *testing.T) {
	out := []byte(`kind=runner slots=2 paused=0 ready=1 runner_version=2.330.0 version=abc settings=def
slot=1 listener=1 worker=1 used=1 ran=1 runner_id=42 started=1700000000
slot=2 listener=0 worker=0 used=0 ran=0 runner_id=0 started=0
`)
	st, err := ParseStatus(out)
	if err != nil {
		t.Fatal(err)
	}
	if st.Kind != "runner" || st.Slots != 2 || !st.Ready || st.Paused || st.RunnerVersion != "2.330.0" || st.Version != "abc" || st.Settings != "def" {
		t.Fatalf("header: %+v", st)
	}
	if len(st.SlotStates) != 2 || st.SlotStates[0].RunnerID != 42 || !st.SlotStates[0].Worker || !st.SlotStates[0].Ran || st.SlotStates[1].Listener {
		t.Fatalf("slots: %+v", st.SlotStates)
	}
	if st.Busy() != 1 {
		t.Fatalf("Busy = %d", st.Busy())
	}
}

func TestParseBuildboxStatus(t *testing.T) {
	st, err := ParseStatus([]byte("kind=buildbox slots=3 paused=1 ready=1 runner_version=none version=x settings=y\njobs=2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Busy() != 2 || !st.Paused || st.Slots != 3 {
		t.Fatalf("%+v", st)
	}
}

func TestParseStatusRejectsGarbage(t *testing.T) {
	for _, bad := range []string{"", "sudo: packmule-guest: command not found", "slot=1 listener=1"} {
		if _, err := ParseStatus([]byte(bad)); err == nil {
			t.Errorf("ParseStatus(%q) accepted bad output", bad)
		}
	}
}

func TestConfigureInputHash(t *testing.T) {
	a, ha := ConfigureInput(Settings{Kind: "buildbox", Slots: 2, AuthorizedKeys: "ssh-ed25519 AAA"})
	b, hb := ConfigureInput(Settings{Kind: "buildbox", Slots: 2, AuthorizedKeys: "ssh-ed25519 AAA"})
	_, hc := ConfigureInput(Settings{Kind: "buildbox", Slots: 2, Paused: true, AuthorizedKeys: "ssh-ed25519 AAA"})
	if !bytes.Equal(a, b) || ha != hb {
		t.Error("the same settings must give the same input and hash")
	}
	if ha == hc {
		t.Error("a change in settings must change the hash")
	}
	if strings.Contains(string(a), "keep_cache") {
		t.Error("keep_cache is sent only when set, so other pools keep their hash")
	}
	if k, _ := ConfigureInput(Settings{Kind: "runner", Slots: 1, KeepCache: true}); !strings.Contains(string(k), "keep_cache MQ==\n") {
		t.Errorf("keep_cache is missing: %q", k)
	}
	if !strings.Contains(string(a), "kind YnVpbGRib3g=\n") {
		t.Errorf("input is not base64 lines: %q", a)
	}
}

func TestScriptsParse(t *testing.T) {
	for name, body := range map[string]string{"packmule-guest": GuestScript(), "packmule-worker": WorkerScript(), "install": InstallScript()} {
		f := filepath.Join(t.TempDir(), name)
		os.WriteFile(f, []byte(body), 0o700)
		if out, err := exec.Command("bash", "-n", f).CombinedOutput(); err != nil {
			t.Errorf("%s has a syntax error: %s", name, out)
		}
	}
	if !strings.Contains(GuestScript(), "'"+Version+"'") {
		t.Error("packmule-guest does not report its version")
	}
}

func TestShellcheck(t *testing.T) {
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck is not installed")
	}
	for name, body := range map[string]string{"packmule-guest": GuestScript(), "packmule-worker": WorkerScript()} {
		f := filepath.Join(t.TempDir(), name)
		os.WriteFile(f, []byte(body), 0o700)
		if out, err := exec.Command(sc, "-S", "warning", f).CombinedOutput(); err != nil {
			t.Errorf("shellcheck %s:\n%s", name, out)
		}
	}
}

// The host tells a paused build box why its host takes no new work, and
// packmule-worker tells the client. Without a reason, as from an older host,
// the worker keeps its old message.
func TestPauseReasonReachesTheWorker(t *testing.T) {
	dir := t.TempDir()
	etc := filepath.Join(dir, "etc")
	guestSh := filepath.Join(dir, "packmule-guest")
	workerSh := filepath.Join(dir, "packmule-worker")
	os.WriteFile(guestSh, []byte(strings.ReplaceAll(GuestScript(), "etc=/etc/packmule", "etc="+etc)), 0o700)
	os.WriteFile(workerSh, []byte(strings.ReplaceAll(WorkerScript(), "/etc/packmule", etc)), 0o700)
	configure := func(s Settings) {
		t.Helper()
		in, hash := ConfigureInput(s)
		c := exec.Command("bash", guestSh, "configure", hash)
		c.Stdin = bytes.NewReader(in)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("configure: %v\n%s", err, out)
		}
	}
	work := func() (int, string) {
		t.Helper()
		hex := func(n int) string { return strings.Repeat("a", n) }
		c := exec.Command("bash", workerSh, "run", "--checkout", hex(64), "--repo", hex(64), "--ref", "refs/heads/job-"+hex(32),
			"--snapshot", hex(40), "--base", "-", "--token", hex(32), "--wait", "0", "--", "dHJ1ZQ==")
		c.Env = append(os.Environ(), "HOME="+dir)
		out, _ := c.CombinedOutput()
		return c.ProcessState.ExitCode(), strings.TrimSpace(string(out))
	}
	configure(Settings{Kind: "buildbox", Slots: 2, Paused: true, PauseReason: "memory pressure"})
	if code, out := work(); code != 77 || out != "packmule: this build box takes no new jobs now (its host is busy: memory pressure)." {
		t.Fatalf("paused with a reason: exit %d, %q", code, out)
	}
	configure(Settings{Kind: "buildbox", Slots: 2, Paused: true})
	if code, out := work(); code != 77 || out != "packmule: this build box takes no new jobs now (its host is busy)." {
		t.Fatalf("paused without a reason: exit %d, %q", code, out)
	}
	configure(Settings{Kind: "buildbox", Slots: 2, PauseReason: "memory pressure"})
	if _, err := os.Stat(filepath.Join(etc, "paused")); err == nil {
		t.Fatal("a reason without paused must not pause the build box")
	}
}

// With keep_cache, a runner slot reuses its pnpm store, so its .env names the
// store and turns off the side-effects cache, under the names of pnpm 10 and
// of pnpm 11 and later.
func TestRunnerEnv(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(strings.ReplaceAll(GuestScript(), "etc=/etc/packmule", "etc="+dir)), 0o700)
	env := func() string {
		t.Helper()
		// Define the functions without running a command, then call one.
		out, err := exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")" && runner_env /home/runner1`, "_", script).CombinedOutput()
		if err != nil {
			t.Fatalf("runner_env: %v\n%s", err, out)
		}
		return string(out)
	}
	if got := env(); got != "RUNNER_TOOL_CACHE=/home/runner1/toolcache\n" {
		t.Fatalf("without keep_cache: %q", got)
	}
	os.WriteFile(filepath.Join(dir, "keep_cache"), nil, 0o600)
	got := env()
	for _, want := range []string{"npm_config_store_dir=/home/runner1/pnpm-store\n", "pnpm_config_store_dir=/home/runner1/pnpm-store\n",
		"npm_config_side_effects_cache=false\n", "pnpm_config_side_effects_cache=false\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("with keep_cache, .env lacks %q:\n%s", want, got)
		}
	}
}
