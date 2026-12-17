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
