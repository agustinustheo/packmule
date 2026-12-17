package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/remoterun"
)

func TestFleetIdentity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	path := filepath.Join(dir, "a.yaml")
	load := func(path string) *config.Config {
		t.Helper()
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	initConfig := func(flags ...string) *config.Config {
		t.Helper()
		if code, err := run(append([]string{"--config", path, "init"}, flags...), io.Discard, io.Discard); err != nil || code != 0 {
			t.Fatalf("init: %d %v", code, err)
		}
		return load(path)
	}
	first := initConfig()
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, []byte("\n# edit\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	if again := load(alias); again.Lima.Home != first.Lima.Home || again.Host.StateDir != first.Host.StateDir {
		t.Fatal("ordinary edit or symlink changed fleet")
	}
	copyPath := filepath.Join(dir, "b.yaml")
	if err := os.WriteFile(copyPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, other := range []*config.Config{load(copyPath), initConfig("--force")} {
		if first.Lima.Owner == other.Lima.Owner || first.Lima.Home == other.Lima.Home || first.Host.StateDir == other.Host.StateDir {
			t.Fatal("independent configs shared fleet or state")
		}
	}
}

func TestLimaIsolation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("LIMA_HOME", filepath.Join(dir, "foreign"))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	logPath := filepath.Join(dir, "calls")
	t.Setenv("CALLS", logPath)
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "limactl"), `#!/bin/sh
echo "$LIMA_HOME $1" >> "$CALLS"
if [ "$1" = list ] && [ -f "$LIMA_HOME/list" ]; then cat "$LIMA_HOME/list"; fi
`)
	cfgPath := filepath.Join(dir, "manual.yaml")
	write(cfgPath, "host: {state_dir: state}\npools: [{name: build, kind: buildbox}]\n")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(wantErr bool, args ...string) {
		t.Helper()
		code, err := run(append([]string{"--config", cfgPath}, args...), io.Discard, io.Discard)
		if wantErr {
			if code == 0 || err == nil || !strings.Contains(err.Error(), "does not belong") {
				t.Fatalf("%v: %d %v", args, code, err)
			}
		} else if code != 0 || err != nil {
			t.Fatalf("%v: %d %v", args, code, err)
		}
	}
	for _, home := range []string{cfg.Lima.Home, os.Getenv("LIMA_HOME")} {
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(os.Getenv("LIMA_HOME"), "list"), `{"name":"packmule-build-base"}`)
	invoke(false, "destroy", "--yes")
	list := filepath.Join(cfg.Lima.Home, "list")
	for _, vm := range []string{`{"name":"packmule-build-base"}`, `{"name":"packmule-build-1","param":{"PackmuleOwner":"foreign"}}`} {
		write(list, vm)
		invoke(true, "up")
		invoke(true, "destroy", "--yes")
		invoke(true, "shell", "packmule-build-1")
		invoke(true, "logs", "packmule-build-1")
	}
	checkCalls := func(want ...string) {
		t.Helper()
		calls, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		var actions []string
		for _, line := range strings.Split(strings.TrimSuffix(string(calls), "\n"), "\n") {
			action, ok := strings.CutPrefix(line, cfg.Lima.Home+" ")
			if !ok {
				t.Fatalf("wrong Lima home: %s", line)
			}
			if action != "list" {
				actions = append(actions, action)
			}
		}
		if strings.Join(actions, ",") != strings.Join(want, ",") {
			t.Fatalf("unexpected Lima calls:\n%s", calls)
		}
	}
	checkCalls()
	write(list, fmt.Sprintf(`{"name":"packmule-build-1","param":{"PackmuleOwner":%q}}`, cfg.Lima.Owner))
	invoke(false, "shell", "packmule-build-1")
	invoke(false, "destroy", "--yes")
	checkCalls("shell", "delete")
}

func TestTargetsIPv6RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(path, []byte("host: {name: server, state_dir: state}\npools: [{name: build, kind: buildbox, vms: {max: 1}}]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	code, err := run([]string{"--config", path, "targets", "--address", "2001:db8::1"}, &out, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("targets: %d %v", code, err)
	}
	cfg, err := config.Parse([]byte(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Remote.Targets) == 0 || cfg.Remote.Targets[0].Address != "[2001:db8::1]:2222" || cfg.Remote.Targets[0].Host != "server" {
		t.Fatal(out.String())
	}
}

func TestPickTargets(t *testing.T) {
	targets := []remoterun.Target{
		{Name: "packmule-build-1"},
		{Name: "packmule-mbp-packmule-build-1"},
		{Name: "packmule-mbp-max-packmule-build-1"},
		{Name: "packmule-mbp-max-packmule-build-2"},
		{Name: "other-1"},
	}
	hosts := []string{"packmule-t480", "mbp", "packmule-mbp-max", "packmule-mbp-max", ""}
	names := func(ts []remoterun.Target) string {
		var out []string
		for _, t := range ts {
			out = append(out, t.Name)
		}
		return strings.Join(out, ",")
	}
	for name, want := range map[string]string{
		"packmule-build-1":                  "packmule-build-1",
		"t480":                              "packmule-build-1",
		"packmule-t480":                     "packmule-build-1",
		"packmule-t480-packmule-build-1":    "packmule-build-1",
		"t480-packmule-build-1":             "packmule-build-1",
		"mbp":                               "packmule-mbp-packmule-build-1",
		"mbp-max":                           "packmule-mbp-max-packmule-build-1,packmule-mbp-max-packmule-build-2",
		"packmule-mbp-max":                  "packmule-mbp-max-packmule-build-1,packmule-mbp-max-packmule-build-2",
		"packmule-mbp-max-packmule-build-2": "packmule-mbp-max-packmule-build-2",
		"other-1":                           "other-1",
		"":                                  "",
		"nosuch":                            "",
	} {
		if got := names(pickTargets(targets, hosts, name)); got != want {
			t.Errorf("%q: got %q, want %q", name, got, want)
		}
	}
	if got := names(pickTargetsWithAliases(targets, hosts, [][]string{{"thinkpad"}}, "thinkpad")); got != "packmule-build-1" {
		t.Errorf("extra local alias: got %q, want packmule-build-1", got)
	}
	if got := osShortHostName("MBP-Max.local"); got != "mbp-max" {
		t.Errorf("osShortHostName = %q, want mbp-max", got)
	}
	if got := shortHostName("packmule-"); got != "packmule-" {
		t.Errorf("shortHostName(\"packmule-\") = %q", got)
	}
}

func TestRunMemoryFlagValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "packmule.yaml")
	if err := os.WriteFile(cfgPath, []byte("host: {name: box, state_dir: state}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flagVal := range []string{"32MiB", "not-a-size"} {
		code, err := run([]string{"--config", cfgPath, "run", "--memory", flagVal, "--", "true"}, io.Discard, io.Discard)
		if code != 2 || err == nil {
			t.Errorf("--memory %q: got code=%d err=%v, want exit 2", flagVal, code, err)
		}
	}
}

func TestDestroyDeletesCacheDisks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	logPath := filepath.Join(dir, "calls")
	t.Setenv("CALLS", logPath)
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "limactl"), `#!/bin/sh
echo "$*" >> "$CALLS"
if [ "$1" = list ] && [ -f "$LIMA_HOME/list" ]; then cat "$LIMA_HOME/list"; fi
if [ "$1" = disk ] && [ "$2" = list ] && [ -f "$LIMA_HOME/disks" ]; then cat "$LIMA_HOME/disks"; fi
`)
	cfgPath := filepath.Join(dir, "packmule.yaml")
	write(cfgPath, "host: {state_dir: state}\npools:\n  - name: ci\n    kind: runner\n    docker: true\n    runner: {repo: acme/app, keep_cache: true, cache_disk: 40GiB}\n")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(cfg.Lima.Home, "_disks"), 0o700)
	write(filepath.Join(cfg.Lima.Home, "disks"), `{"name":"ci-1","size":42949672960,"instance":""}`+"\n"+`{"name":"other-1","size":10737418240,"instance":""}`+"\n")
	var out strings.Builder
	code, err := run([]string{"--config", cfgPath, "destroy", "--yes", "ci"}, &out, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("destroy: %d %v\n%s", code, err, out.String())
	}
	calls, _ := os.ReadFile(logPath)
	if !strings.Contains(string(calls), "disk delete --tty=false ci-1") {
		t.Fatalf("destroy must delete pool cache disk ci-1:\n%s", calls)
	}
	if strings.Contains(string(calls), "other-1") {
		t.Fatalf("destroy must not touch another pool's cache disk:\n%s", calls)
	}

	// If deleting a stopped VM fails (d.Instance is ""), destroy must keep its cache disk.
	os.WriteFile(logPath, nil, 0o600)
	write(filepath.Join(dir, "limactl"), `#!/bin/sh
echo "$*" >> "$CALLS"
if [ "$1" = list ] && [ -f "$LIMA_HOME/list" ]; then cat "$LIMA_HOME/list"; fi
if [ "$1" = disk ] && [ "$2" = list ] && [ -f "$LIMA_HOME/disks" ]; then cat "$LIMA_HOME/disks"; fi
if [ "$1" = delete ]; then exit 1; fi
`)
	write(filepath.Join(cfg.Lima.Home, "list"), fmt.Sprintf(`{"name":"packmule-ci-1","status":"Stopped","param":{"PackmuleOwner":%q,"PackmuleCacheDisk":"ci-1"}}`+"\n", cfg.Lima.Owner))
	out.Reset()
	code, err = run([]string{"--config", cfgPath, "destroy", "--yes", "ci"}, &out, io.Discard)
	if err == nil || code == 0 {
		t.Fatalf("expected destroy failure when VM delete fails: %d %v", code, err)
	}
	calls, _ = os.ReadFile(logPath)
	if strings.Contains(string(calls), "disk delete") || strings.Contains(string(calls), "disk unlock") {
		t.Fatalf("destroy must keep cache disk when its stopped VM still exists:\n%s", calls)
	}
}
