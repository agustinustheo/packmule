package guest

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseRunnerStatus(t *testing.T) {
	out := []byte(`kind=runner slots=2 paused=0 ready=1 runner_version=2.330.0 version=abc settings=def
slot=1 listener=1 worker=1 used=1 ran=1 runner_id=42 started=1700000000
slot=2 listener=0 worker=0 used=0 ran=0 clean=1 locked=1 runner_id=0 started=0
`)
	st, err := ParseStatus(out)
	if err != nil {
		t.Fatal(err)
	}
	if st.Kind != "runner" || st.Slots != 2 || !st.Ready || st.Paused || st.RunnerVersion != "2.330.0" || st.Version != "abc" || st.Settings != "def" {
		t.Fatalf("header: %+v", st)
	}
	if len(st.SlotStates) != 2 || st.SlotStates[0].RunnerID != 42 || !st.SlotStates[0].Worker || !st.SlotStates[0].Ran || st.SlotStates[0].Clean || st.SlotStates[1].Listener || !st.SlotStates[1].Clean || !st.SlotStates[1].Locked {
		t.Fatalf("slots: %+v", st.SlotStates)
	}
	if st.Busy() != 1 {
		t.Fatalf("Busy = %d", st.Busy())
	}
}

func TestParseBuildboxStatus(t *testing.T) {
	st, err := ParseStatus([]byte("kind=buildbox slots=3 paused=1 ready=1 runner_version=none version=x settings=y balloon=1\njobs=2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Busy() != 2 || !st.Paused || st.Slots != 3 || !st.Balloon {
		t.Fatalf("%+v", st)
	}
	old, err := ParseStatus([]byte("kind=buildbox slots=3 paused=0 ready=1 runner_version=none version=x settings=y\njobs=0\n"))
	if err != nil || old.Balloon {
		t.Fatalf("old header without balloon key: %+v %v", old, err)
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
	os.WriteFile(guestSh, []byte(strings.ReplaceAll(strings.ReplaceAll(GuestScript(), "etc=/etc/packmule", "etc="+etc), "systemd_dir=/run/systemd/system", "systemd_dir="+filepath.Join(dir, "no-systemd"))), 0o700)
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
	// job_memory is sent only when > 0, written to $etc/job_memory, and cleared when 0.
	if in, _ := ConfigureInput(Settings{Kind: "buildbox", Slots: 2}); strings.Contains(string(in), "job_memory") {
		t.Fatalf("ConfigureInput must omit job_memory when 0: %s", in)
	}
	configure(Settings{Kind: "buildbox", Slots: 2, JobMemory: 4 << 30})
	if b, err := os.ReadFile(filepath.Join(etc, "job_memory")); err != nil || strings.TrimSpace(string(b)) != "4294967296" {
		t.Fatalf("job_memory file = %q, %v", b, err)
	}
	configure(Settings{Kind: "buildbox", Slots: 2})
	if _, err := os.Stat(filepath.Join(etc, "job_memory")); err == nil {
		t.Fatal("clearing job_memory must remove $etc/job_memory")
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
	want := "RUNNER_TOOL_CACHE=/home/runner1/toolcache\n" +
		"npm_config_store_dir=/home/runner1/pnpm-store\npnpm_config_store_dir=/home/runner1/pnpm-store\n" +
		"npm_config_side_effects_cache=false\npnpm_config_side_effects_cache=false\n"
	if got := env(); got != want {
		t.Fatalf("with keep_cache: %q, want %q", got, want)
	}
}

func TestSlotCleanStamp(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "dist", "home"} {
		os.Mkdir(filepath.Join(dir, d), 0o700)
	}
	os.WriteFile(filepath.Join(dir, "etc", "kind"), []byte("runner\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "etc", "slots"), []byte("2\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "dist", "version"), []byte("2.330.0\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "dist", "runner.tar.gz"), nil, 0o600)
	s := GuestScript()
	for old, dst := range map[string]string{"etc=/etc/packmule": "etc", "lib=/var/lib/packmule": "lib", "dist=/opt/actions-runner-dist": "dist", "homes=/home": "home"} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)
	// The stubs stand in for the parts that need root and a Linux guest.
	run := func(cmd string) string {
		t.Helper()
		out, err := exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")"
lock_slot() { :; }
has_proc() { return 1; }
pkill() { :; }
id() { return 1; }
prepare_slot() { rm -rf "${homes:?}/$1"; mkdir -p "$homes/$1/actions-runner"; printf 'prepared %s\n' "$1"; }
`+cmd, "_", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", cmd, err, out)
		}
		return string(out)
	}
	if got := run("cmd_slot_clean 1"); got != "prepared runner1\ncleaned\n" {
		t.Fatalf("slot-clean: %q", got)
	}
	// status and slot-start make the same test; status itself needs bash 4.
	clean := func() string {
		t.Helper()
		return run(`for n in 1 2; do c=0; slot_clean "$n" "$(clean_stamp)" && c=1; printf 'slot=%s clean=%s, ' "$n" "$c"; done`)
	}
	if got := clean(); got != "slot=1 clean=1, slot=2 clean=0, " {
		t.Fatalf("after slot-clean 1: %s", got)
	}
	// A clean slot is not wiped again.
	if got := run("cmd_slot_clean 1"); got != "cleaned\n" {
		t.Fatalf("slot-clean of a clean slot: %q", got)
	}
	// A wipe by an older guest, whose slot-start and slot-stop keep the
	// stamp, deletes the runner folder with the token.
	if fi, err := os.Stat(filepath.Join(dir, "lib", "slot-1.clean")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the stamp must be readable by root only: %v %v", fi, err)
	}
	run(`rm -rf "$homes/runner1"; mkdir -p "$homes/runner1/actions-runner"`)
	if got := clean(); got != "slot=1 clean=0, slot=2 clean=0, " {
		t.Fatalf("after a wipe by an older guest: %s", got)
	}
	// A FIFO a job leaves where the token goes must not block the check.
	run("cmd_slot_clean 1")
	run(`rm -f "$homes/runner1/actions-runner/.packmule-clean"; mkfifo "$homes/runner1/actions-runner/.packmule-clean"`)
	done := make(chan string, 1)
	go func() { done <- clean() }()
	select {
	case got := <-done:
		if got != "slot=1 clean=0, slot=2 clean=0, " {
			t.Fatalf("with a FIFO for the token: %s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the clean check blocks on a FIFO")
	}
	run(`rm -f "$homes/runner1/actions-runner/.packmule-clean"`)
	run("cmd_slot_clean 1")
	// A runner started since, also by an older guest, marks the slot used.
	used := filepath.Join(dir, "lib", "slot-1.used")
	os.WriteFile(used, nil, 0o600)
	if got := clean(); got != "slot=1 clean=0, slot=2 clean=0, " {
		t.Fatalf("after a runner started: %s", got)
	}
	run("cmd_slot_stop 1")
	if got := clean(); got != "slot=1 clean=0, slot=2 clean=0, " {
		t.Fatalf("after slot-stop: %s", got)
	}
	// A runner update during the wipe leaves the slot unclean.
	if got := run(`prepare_slot() { mkdir -p "$homes/$1/actions-runner"; echo 2.331.0 > "$dist/version"; }; cmd_slot_clean 1`); got != "cleaned\n" {
		t.Fatalf("slot-clean during a runner update: %q", got)
	}
	if got := clean(); got != "slot=1 clean=0, slot=2 clean=0, " {
		t.Fatalf("after a runner update during the wipe: %s", got)
	}
	if got := run("cmd_slot_clean 1"); got != "prepared runner1\ncleaned\n" {
		t.Fatalf("slot-clean after the update: %q", got)
	}
	// A slot cleaned for other settings or another runner is not clean.
	os.WriteFile(filepath.Join(dir, "etc", "keep_cache"), nil, 0o600)
	if got := clean(); got != "slot=1 clean=0, slot=2 clean=0, " {
		t.Fatalf("after keep_cache changed: %s", got)
	}
	os.Remove(filepath.Join(dir, "etc", "keep_cache"))
	os.WriteFile(filepath.Join(dir, "dist", "version"), []byte("2.332.0\n"), 0o600)
	if got := clean(); got != "slot=1 clean=0, slot=2 clean=0, " {
		t.Fatalf("after a runner update: %s", got)
	}
}

// The runner and the jobs of a slot must not inherit the slot lock: a process
// a job leaves behind would hold it and block every later clean and start.
func TestSlotUserCommandsCloseTheSlotLock(t *testing.T) {
	n := 0
	for _, line := range strings.Split(GuestScript(), "\n") {
		if strings.Contains(line, "runuser ") {
			n++
			if !strings.HasSuffix(strings.TrimSpace(line), "9>&-") {
				t.Errorf("runuser without 9>&-: %s", line)
			}
		}
	}
	if n == 0 {
		t.Fatal("no runuser in the guest script")
	}
}

func TestSlotCleanKeepsTheLastLogForRootOnly(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "dist", "home/runner1"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "dist", "runner.tar.gz"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "home", "runner1", "runner.log"), []byte("Running job: build\n"), 0o644)
	s := GuestScript()
	for old, dst := range map[string]string{"etc=/etc/packmule": "etc", "lib=/var/lib/packmule": "lib", "dist=/opt/actions-runner-dist": "dist", "homes=/home": "home"} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)
	out, err := exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")"
lock_slot() { :; }
has_proc() { return 1; }
pkill() { :; }
prepare_slot() { rm -rf "${homes:?}/$1"; mkdir -p "$homes/$1/actions-runner"; }
cmd_slot_clean 1 && cmd_slot_log 1`, "_", script).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Running job: build") {
		t.Fatalf("slot-log after slot-clean: %v\n%s", err, out)
	}
	fi, err := os.Stat(filepath.Join(dir, "lib", "slot-1.last.log"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the kept log must be readable by its owner only: %v %v", fi, err)
	}
}

func TestLockSlot(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("CI runs on Linux, which has flock: this test must run there")
		}
		t.Skip("no flock here (it is in every guest)")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(filepath.Join(dir, "kind"), []byte("runner\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "slots"), []byte("1\n"), 0o600)
	s := strings.ReplaceAll(GuestScript(), "lib=/var/lib/packmule", "lib="+dir)
	os.WriteFile(script, []byte(strings.ReplaceAll(s, "etc=/etc/packmule", "etc="+dir)), 0o700)
	status := func() string {
		t.Helper()
		out, err := exec.Command("bash", script, "status").CombinedOutput()
		if err != nil {
			t.Fatalf("status: %v\n%s", err, out)
		}
		return string(out)
	}
	lock := func(hold string) *exec.Cmd {
		return exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")"; lock_slot 1 1 && `+hold, "_", script)
	}
	// exec: the kill below must reach the process that holds the lock.
	holder := lock("echo held && exec sleep 5")
	out, _ := holder.StdoutPipe()
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer holder.Process.Kill()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(out, buf); err != nil || string(buf) != "held\n" {
		t.Fatalf("first lock: %q %v", buf, err)
	}
	if got, err := lock("echo second").CombinedOutput(); err == nil || !strings.Contains(string(got), "still locked") {
		t.Fatalf("a second lock of the slot must give up: %v\n%s", err, got)
	}
	// status tells the host, also one that restarted, that the slot is held.
	if got := status(); !strings.Contains(got, "slot=1 ") || !strings.Contains(got, " locked=1 ") {
		t.Fatalf("status while the slot is locked: %s", got)
	}
	holder.Process.Kill()
	holder.Wait()
	if got := status(); !strings.Contains(got, " locked=0 ") {
		t.Fatalf("status once the lock is free: %s", got)
	}
	fi, err := os.Stat(filepath.Join(dir, "locks"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the lock folder must be root's only: %v %v", fi, err)
	}
}

// With a persistent cache disk, wipe_user mounts the slot directory onto the
// slot home and wipes stale files from an earlier VM while keeping _work,
// toolcache and pnpm-store when keep_cache is set.
func TestWipeUserWithCacheDisk(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "home", "cache/slots/runner1/_work", "cache/slots/runner1/toolcache", "cache/slots/runner1/pnpm-store", "cache/slots/runner1/actions-runner"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "etc", "cache_disk"), []byte(filepath.Join(dir, "cache")+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "etc", "keep_cache"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "cache", "slots", "runner1", "_work", "repo"), []byte("warm\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cache", "slots", "runner1", "pnpm-store", "pkg"), []byte("warm\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cache", "slots", "runner1", "actions-runner", "old"), []byte("stale\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cache", "slots", "runner1", "stale.txt"), []byte("stale\n"), 0o644)

	// Locks that a killed git left in a checkout and its submodule go. Lock
	// files of the project stay.
	work := filepath.Join("cache", "slots", "runner1", "_work", "app", "app")
	gitLocks := []string{".git/refs/remotes/origin/main.lock", ".git/config.lock", ".git/modules/lib/index.lock"}
	kept := []string{".git/config", "Cargo.lock", "web/yarn.lock"}
	for _, f := range append(slices.Clone(gitLocks), kept...) {
		p := filepath.Join(dir, work, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, nil, 0o644)
	}

	mountsFile := filepath.Join(dir, "mounts")
	os.WriteFile(mountsFile, []byte("/dev/vdb "+filepath.Join(dir, "cache")+" ext4 rw,relatime 0 0\n"), 0o644)

	s := GuestScript()
	for old, dst := range map[string]string{
		"etc=/etc/packmule":        "etc",
		"lib=/var/lib/packmule":    "lib",
		"homes=/home":              "home",
		"mounts_file=/proc/mounts": "mounts",
	} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)

	// Stub Linux root/mount commands to verify bind-mount and wipe logic on macOS and Linux.
	stub := `eval "$(sed '/^case \${1:-} in/,$d' "$1")"
mounted=()
id() { return 1; }
getent() { return 1; }
useradd() { printf 'useradd:%s\n' "$*"; mkdir -p "$homes/${!#}"; }
install() {
  local args=()
  while [[ $# -gt 0 ]]; do
    case $1 in
      -d) shift ;;
      -m|-o|-g) shift 2 ;;
      *) args+=("$1"); shift ;;
    esac
  done
  mkdir -p "${args[@]}"
}
mountpoint() {
  local target=$2 m
  [[ $target == "$cache_dir" ]] && return 0
  for m in ${mounted[@]+"${mounted[@]}"}; do [[ $m == "$target" ]] && return 0; done
  return 1
}
mount() {
  # Simulate bind mount: make $3 the real directory and point $2 at it so find
  # traverses $3 just like a Linux bind mount.
  if [[ $1 == --bind ]]; then
    rmdir "$3" 2>/dev/null || true
    mv "$2" "$3"
    ln -s "$3" "$2"
    mounted+=("$3")
  elif [[ $1 == -o ]]; then
    printf 'mount:%s\n' "$*"
  fi
}
chown() { :; }
cp() { :; }
user_access() { :; }
ps() { :; }
fstrim() { printf '%s\n' "$*" >> "$fstrim_log"; }
timeout() {
  printf 'timeout:%s\n' "$*" >> "$timeout_log"
  while [[ $# -gt 0 ]]; do
    case $1 in
      -s|-k) shift 2 ;;
      [0-9]*) shift; break ;;
      *) shift ;;
    esac
  done
  "$@"
}
flock() { return 0; }
`
	fstrimLog := filepath.Join(dir, "fstrim.log")
	timeoutLog := filepath.Join(dir, "timeout.log")
	run := func(cmd string) string {
		t.Helper()
		c := exec.Command("bash", "-c", stub+cmd, "_", script)
		c.Env = append(os.Environ(), "cache_dir="+filepath.Join(dir, "cache"), "fstrim_log="+fstrimLog, "timeout_log="+timeoutLog)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", cmd, err, out)
		}
		return string(out)
	}

	out := run("wipe_user runner1")
	if !strings.Contains(out, "useradd:--create-home --shell /bin/bash -U -u 20001 runner1") {
		t.Fatalf("new slot user should get deterministic UID 20001, got:\n%s", out)
	}
	if !strings.Contains(out, "mount:-o remount,noatime,commit=30 "+filepath.Join(dir, "cache")) {
		t.Fatalf("cache disk should be remounted with noatime,commit=30, got:\n%s", out)
	}
	if !strings.Contains(out, "mount:-o remount,bind,noatime "+filepath.Join(dir, "home", "runner1")) {
		t.Fatalf("slot bind mount without noatime should be remounted with noatime, got:\n%s", out)
	}
	for _, f := range gitLocks {
		if _, err := os.Stat(filepath.Join(dir, work, f)); err == nil {
			t.Errorf("the stale lock %s is still there", f)
		}
	}
	for _, f := range kept {
		if _, err := os.Stat(filepath.Join(dir, work, f)); err != nil {
			t.Errorf("wipe_user must keep %s: %v", f, err)
		}
	}
	// Once both mounts already have adjacent noatime,commit=30 (and noatime on
	// the bind mount), tune_cache_mount must not remount either one.
	os.WriteFile(mountsFile, []byte(
		"/dev/vdb "+filepath.Join(dir, "cache")+" ext4 rw,noatime,commit=30 0 0\n"+
			"/dev/vdb "+filepath.Join(dir, "home", "runner1")+" ext4 rw,noatime,commit=30 0 0\n",
	), 0o644)
	if out := run(`mounted+=("$homes/runner1"); tune_cache_mount`); strings.Contains(out, "mount:") {
		t.Fatalf("already-tuned cache and slot mounts must not be remounted, got:\n%s", out)
	}
	// An upgraded or restarted VM whose slot bind mount still has relatime must
	// get remount,bind,noatime without remounting the already-tuned cache disk.
	os.WriteFile(mountsFile, []byte(
		"/dev/vdb "+filepath.Join(dir, "cache")+" ext4 rw,noatime,commit=30 0 0\n"+
			"/dev/vdb "+filepath.Join(dir, "home", "runner1")+" ext4 rw,relatime,commit=30 0 0\n",
	), 0o644)
	if out := run(`mounted+=("$homes/runner1"); tune_cache_mount`); strings.Contains(out, "remount,noatime,commit=30") || !strings.Contains(out, "mount:-o remount,bind,noatime "+filepath.Join(dir, "home", "runner1")) {
		t.Fatalf("expected only slot bind-mount remount, got:\n%s", out)
	}
	// cmd_configure invokes tune_cache_mount for runner pools, not buildbox pools.
	inRunner, hRunner := ConfigureInput(Settings{Kind: "runner", Slots: 2})
	if out := run(`mounted+=("$homes/runner1"); cmd_configure ` + hRunner + ` <<'EOF'` + "\n" + string(inRunner) + "EOF"); !strings.Contains(out, "mount:-o remount,bind,noatime "+filepath.Join(dir, "home", "runner1")) {
		t.Fatalf("cmd_configure runner should tune cache mounts, got:\n%s", out)
	}
	inBox, hBox := ConfigureInput(Settings{Kind: "buildbox", Slots: 2})
	if out := run(`systemd_dir=/nonexistent; mounted+=("$homes/runner1"); cmd_configure ` + hBox + ` <<'EOF'` + "\n" + string(inBox) + "EOF"); strings.Contains(out, "mount:") {
		t.Fatalf("cmd_configure buildbox must not tune runner cache mounts, got:\n%s", out)
	}
	// A Lima VM takes its time only from the host. An Incus VM has no Lima guest
	// agent and must keep NTP, or nothing sets its clock.
	for agent, off := range map[string]bool{script: true, "/nonexistent": false} {
		out := run(`lima_agent=` + agent + `; timedatectl() { printf 'timedatectl:%s\n' "$*"; }; systemd_dir=/nonexistent; cmd_configure ` + hBox + ` <<'EOF'` + "\n" + string(inBox) + "EOF")
		if strings.Contains(out, "timedatectl:set-ntp false") != off {
			t.Fatalf("lima_agent=%s: want NTP turned off: %v, got:\n%s", agent, off, out)
		}
	}
	// trim_cache_disk skips while any slot has a Worker or Listener (including
	// a draining slot above slot_count), runs with timeout -s KILL 30 when idle,
	// and rate-limits repeat runs within an hour.
	os.WriteFile(filepath.Join(dir, "etc", "slots"), []byte("1\n"), 0o644)
	for _, busyLine := range []string{
		"runner2 /home/runner2/actions-runner/bin/Runner.Worker",
		"runner2 /home/runner2/actions-runner/bin/Runner.Listener",
	} {
		run(`ps() { printf '%s\n' '` + busyLine + `'; }; trim_cache_disk`)
		if b, _ := os.ReadFile(fstrimLog); len(b) != 0 {
			t.Fatalf("trim_cache_disk must skip while %q is running, got:\n%s", busyLine, b)
		}
	}
	run("trim_cache_disk")
	if b, _ := os.ReadFile(fstrimLog); strings.TrimSpace(string(b)) != filepath.Join(dir, "cache") {
		t.Fatalf("trim_cache_disk should run fstrim when idle, got:\n%s", b)
	}
	if b, _ := os.ReadFile(timeoutLog); !strings.Contains(string(b), "timeout:-s KILL 30 fstrim "+filepath.Join(dir, "cache")) {
		t.Fatalf("trim_cache_disk must bound fstrim with SIGKILL, got:\n%s", b)
	}
	run("trim_cache_disk")
	if b, _ := os.ReadFile(fstrimLog); len(strings.Split(strings.TrimSpace(string(b)), "\n")) != 1 {
		t.Fatalf("trim_cache_disk must rate-limit within an hour, got:\n%s", b)
	}
	// Backward clock jump (last-fstrim in the future) must not suppress trimming.
	os.WriteFile(filepath.Join(dir, "lib", "last-fstrim"), []byte("9999999999\n"), 0o600)
	run("trim_cache_disk")
	if b, _ := os.ReadFile(fstrimLog); len(strings.Split(strings.TrimSpace(string(b)), "\n")) != 2 {
		t.Fatalf("trim_cache_disk should recover after backward clock jump, got:\n%s", b)
	}
	for _, kept := range []string{"_work/repo", "pnpm-store/pkg"} {
		if _, err := os.Stat(filepath.Join(dir, "cache", "slots", "runner1", kept)); err != nil {
			t.Errorf("cache %s was lost: %v", kept, err)
		}
	}
	for _, wiped := range []string{"actions-runner", "stale.txt"} {
		if _, err := os.Stat(filepath.Join(dir, "cache", "slots", "runner1", wiped)); !os.IsNotExist(err) {
			t.Errorf("stale file %s from previous VM was not wiped", wiped)
		}
	}
	// A failing trim inside cmd_slot_clean must not fail the clean or skip writing the stamp.
	os.MkdirAll(filepath.Join(dir, "dist"), 0o755)
	os.WriteFile(filepath.Join(dir, "dist", "version"), []byte("2.330.0\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "dist", "runner.tar.gz"), nil, 0o600)
	cleanOut := run(`dist=` + filepath.Join(dir, "dist") + `
lock_slot() { :; }
has_proc() { return 1; }
pkill() { :; }
prepare_slot() { mkdir -p "$homes/$1/actions-runner"; }
trim_cache_disk() { printf 'trimmed\n'; return 1; }
cmd_slot_clean 1`)
	if cleanOut != "trimmed\ncleaned\n" {
		t.Fatalf("cmd_slot_clean with failing trim_cache_disk = %q, want trimmed+cleaned", cleanOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "lib", "slot-1.clean")); err != nil {
		t.Fatalf("cmd_slot_clean must still write slot-1.clean when trim fails: %v", err)
	}

	// Without keep_cache, wiping a bind-mounted home removes its contents without removing the mountpoint.
	os.Remove(filepath.Join(dir, "etc", "keep_cache"))
	os.Remove(filepath.Join(dir, "cache", "slots", "runner1"))
	os.Rename(filepath.Join(dir, "home", "runner1"), filepath.Join(dir, "cache", "slots", "runner1"))
	run("wipe_user runner1")
	for _, wiped := range []string{"_work", "pnpm-store", "toolcache"} {
		if _, err := os.Stat(filepath.Join(dir, "cache", "slots", "runner1", wiped)); !os.IsNotExist(err) {
			t.Errorf("without keep_cache, %s should be wiped", wiped)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "cache", "slots", "runner1")); err != nil {
		t.Fatalf("cache slot directory itself must stay intact: %v", err)
	}
}

// slot-warm runs the script as the slot user in a folder with the warm files,
// stamps the slot only when the script succeeds, and seeds a cold slot from a
// warm one.
func TestSlotWarm(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "dist", "home/runner1/pnpm-store", "home/runner2/pnpm-store/v10", "home/runner2/toolcache"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "etc", "kind"), []byte("runner\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "etc", "slots"), []byte("2\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "etc", "keep_cache"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "dist", "runner.tar.gz"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "home", "runner2", "pnpm-store", "v10", "pkg"), []byte("warm\n"), 0o644)
	s := GuestScript()
	for old, dst := range map[string]string{"etc=/etc/packmule": "etc", "lib=/var/lib/packmule": "lib", "dist=/opt/actions-runner-dist": "dist", "homes=/home": "home"} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)
	tarOf := func(warm string, files map[string]string) []byte {
		t.Helper()
		src := t.TempDir()
		os.WriteFile(filepath.Join(src, "warm.sh"), []byte(warm), 0o755)
		args := []string{"-cf", "-", "-C", src, "warm.sh"}
		for name, body := range files {
			os.MkdirAll(filepath.Dir(filepath.Join(src, name)), 0o755)
			os.WriteFile(filepath.Join(src, name), []byte(body), 0o644)
			args = append(args, name)
		}
		out, err := exec.Command("tar", args...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run := func(stdin []byte, cmd string) (string, error) {
		t.Helper()
		c := exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")"
lock_slot() { :; }
has_proc() { return 1; }
pkill() { :; }
chown() { :; }
flock() { :; }
runuser() { shift 2; [[ $1 == -- ]] && shift; "$@"; }
wipe_user() { mkdir -p "$homes/$1"; }
install() {
  local args=()
  while [[ $# -gt 0 ]]; do
    case $1 in
      -d) shift ;;
      -m|-o|-g) shift 2 ;;
      *) args+=("$1"); shift ;;
    esac
  done
  mkdir -p "${args[@]}"
}
prepare_slot() { mkdir -p "$homes/$1/actions-runner"; }
`+cmd, "_", script)
		c.Stdin = bytes.NewReader(stdin)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	stamp := func(slot string) string {
		b, _ := os.ReadFile(filepath.Join(dir, "lib", "warm", "slot-"+slot))
		return strings.TrimSpace(string(b))
	}
	key := "0123456789abcdef0123456789abcdef"
	os.MkdirAll(filepath.Join(dir, "lib", "warm"), 0o700)
	os.WriteFile(filepath.Join(dir, "lib", "warm", "slot-2"), []byte(key+"\n"), 0o600)

	warm := `test -f pnpm-lock.yaml
test -f sub/dir/.nvmrc
test "$PACKMULE_WARM" = 1
test "$npm_config_store_dir" = "$HOME/pnpm-store"
test "$RUNNER_TOOL_CACHE" = "$HOME/toolcache"
test -f "$HOME/pnpm-store/v10/pkg"
echo warmed-by-script
`
	// The last job of slot 1 was not cleaned yet: the warm-up keeps its log.
	os.WriteFile(filepath.Join(dir, "home", "runner1", "runner.log"), []byte("Running job: test\n"), 0o644)
	// slot-seed copies the caches of warm slot 2 into cold slot 1.
	out, err := run(nil, "cmd_slot_seed 1 2 "+key)
	if err != nil || !strings.Contains(out, "seeded") || !strings.Contains(out, "copying pnpm-store from slot 2") {
		t.Fatalf("slot-seed: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "home", "runner1", "pnpm-store", "v10", "pkg")); string(b) != "warm\n" {
		t.Fatalf("slot-seed did not copy the store: %q", b)
	}
	if out, err := run(nil, "cmd_slot_seed 1 1 "+key); err != nil || strings.Contains(out, "copying") {
		t.Fatalf("a slot is not its own seed: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "lib", "slot-1.last.log")); string(b) != "Running job: test\n" {
		t.Fatalf("slot-seed lost the log of the last job: %q", b)
	}
	os.WriteFile(filepath.Join(dir, "home", "runner1", "runner.log"), []byte("Running job: test\n"), 0o644)
	out, err = run(tarOf(warm, map[string]string{"pnpm-lock.yaml": "lock\n", "sub/dir/.nvmrc": "22\n"}), "cmd_slot_warm 1 "+key+" 0")
	if err != nil || !strings.Contains(out, "warmed") {
		t.Fatalf("slot-warm: %v\n%s", err, out)
	}
	if last, _ := os.ReadFile(filepath.Join(dir, "lib", "slot-1.last.log")); string(last) != "Running job: test\n" {
		t.Fatalf("the log of the last job is lost: %q", last)
	}
	if got := stamp("1"); got != key {
		t.Fatalf("stamp of slot 1 = %q", got)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "lib", "slot-1.warm.log"))
	if !strings.Contains(string(log), "warmed-by-script") {
		t.Fatalf("log: %s\nout: %s", log, out)
	}

	// A failing script keeps the old stamp and says why.
	other := "fedcba9876543210fedcba9876543210"
	out, err = run(tarOf("echo broken >&2\nexit 3\n", nil), "cmd_slot_warm 1 "+other+" 0")
	if err == nil || !strings.Contains(out, "exit code 3") || !strings.Contains(out, "broken") {
		t.Fatalf("failing slot-warm: %v\n%s", err, out)
	}
	if got := stamp("1"); got != key {
		t.Fatalf("a failed warm-up changed the stamp to %q", got)
	}
	// No warm.sh, or a bad key, is refused.
	if out, err = run(tarOf("true\n", nil)[:0], "cmd_slot_warm 1 "+other+" 0"); err == nil {
		t.Fatalf("slot-warm without input: %s", out)
	}
	if out, err = run(nil, "cmd_slot_warm 1 NOTHEX 0"); err == nil || !strings.Contains(out, "not valid") {
		t.Fatalf("slot-warm with a bad key: %v %s", err, out)
	}
}

// slot-warm-stop ends the processes of the slot user, but never a runner.
func TestSlotWarmStop(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "dist", "home"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "etc", "kind"), []byte("runner\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "etc", "slots"), []byte("2\n"), 0o600)
	s := GuestScript()
	for old, dst := range map[string]string{"etc=/etc/packmule": "etc", "lib=/var/lib/packmule": "lib", "dist=/opt/actions-runner-dist": "dist", "homes=/home": "home"} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)
	killed := filepath.Join(dir, "killed")
	run := func(runner bool, cmd string) (string, error) {
		t.Helper()
		proc := "return 1"
		if runner {
			proc = "[[ $2 == Runner.Listener ]]"
		}
		c := exec.Command("bash", "-c", `killed_file=$2
eval "$(sed '/^case \${1:-} in/,$d' "$1")"
id() { [[ $1 == runner1 || $1 == runner2 ]]; }
has_proc() { `+proc+`; }
pkill() { printf '%s\n' "$*" >> "$killed_file"; }
`+cmd, "_", script, killed)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run(false, "cmd_slot_warm_stop 2"); err != nil || !strings.Contains(out, "stopped") {
		t.Fatalf("slot-warm-stop: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(killed); string(b) != "-KILL -u runner2\n" {
		t.Fatalf("want the processes of runner2 ended, got %q", b)
	}
	os.Remove(killed)
	if out, err := run(true, "cmd_slot_warm_stop 1"); err == nil || !strings.Contains(out, "runner of slot 1 runs") {
		t.Fatalf("slot-warm-stop must refuse a slot with a runner: %v\n%s", err, out)
	}
	if _, err := os.Stat(killed); err == nil {
		t.Fatal("slot-warm-stop ended the processes of a runner")
	}
	if out, err := run(false, "cmd_slot_warm_stop 9"); err != nil {
		t.Fatalf("a slot without a user has nothing to stop: %v\n%s", err, out)
	}
	if _, err := os.Stat(killed); err == nil {
		t.Fatal("slot-warm-stop ended processes for a slot without a user")
	}
	if out, err := run(false, "cmd_slot_warm_stop x"); err == nil || !strings.Contains(out, "not a number") {
		t.Fatalf("slot-warm-stop with a bad slot: %v\n%s", err, out)
	}
}

func TestConfigureCacheDiskWithoutSlotHomes(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "dist", "home", "mnt/cache"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "etc", "cache_disk"), []byte(filepath.Join(dir, "mnt", "cache")+"\n"), 0o600)
	s := GuestScript()
	for old, dst := range map[string]string{
		"etc=/etc/packmule":             "etc",
		"lib=/var/lib/packmule":         "lib",
		"dist=/opt/actions-runner-dist": "dist",
		"homes=/home":                   "home",
		"systemd_dir=/run/systemd/system": "no-systemd",
	} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)
	in, hash := ConfigureInput(Settings{Kind: "runner", Slots: 2})
	c := exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")"
mountpoint() { return 0; }
mount_opts() { printf 'rw,noatime,commit=30\n'; }
cmd_configure "$2"
`, "_", script, hash)
	c.Stdin = bytes.NewReader(in)
	if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), "configured") {
		t.Fatalf("configure with cache_disk and no runner homes failed: %v\n%s", err, out)
	}
}

func TestCopyUnpackedRunnerConcurrent(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is not installed")
	}
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "dist", "src"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	for i := 0; i < 40; i++ {
		name := filepath.Join(dir, "src", "file-"+strings.Repeat("x", 4)+string(rune('a'+i%26))+string(rune('0'+i/26)))
		os.WriteFile(name, []byte("payload\n"), 0o644)
	}
	if out, err := exec.Command("tar", "-czf", filepath.Join(dir, "dist", "runner.tar.gz"), "-C", filepath.Join(dir, "src"), ".").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	os.WriteFile(filepath.Join(dir, "dist", "version"), []byte("2.330.0\n"), 0o644)
	s := GuestScript()
	for old, dst := range map[string]string{
		"etc=/etc/packmule":             "etc",
		"lib=/var/lib/packmule":         "lib",
		"dist=/opt/actions-runner-dist": "dist",
		"homes=/home":                   "home",
	} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)

	const workers = 4
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		dst := filepath.Join(dir, "dst-"+string(rune('1'+i)))
		os.MkdirAll(dst, 0o755)
		go func(dst string) {
			c := exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")"
chown() { :; }
copy_unpacked_runner runner1 "$2"
`, "_", script, dst)
			if out, err := c.CombinedOutput(); err != nil {
				errs <- os.ErrInvalid
				t.Errorf("worker %s failed: %v\n%s", dst, err, out)
				return
			}
			entries, err := os.ReadDir(dst)
			if err != nil || len(entries) != 40 {
				errs <- os.ErrInvalid
				t.Errorf("worker %s got %d files, want 40 (err=%v)", dst, len(entries), err)
				return
			}
			errs <- nil
		}(dst)
	}
	for i := 0; i < workers; i++ {
		if err := <-errs; err != nil {
			t.FailNow()
		}
	}
}

func TestSlotWarmScopeFallback(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"etc", "lib", "dist", "home/runner1/pnpm-store", "systemd", "bin", "src"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "etc", "kind"), []byte("runner\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "etc", "slots"), []byte("1\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "etc", "keep_cache"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "dist", "runner.tar.gz"), nil, 0o600)
	// Fake systemd-run that fails before starting the warm command (like non-root polkit).
	os.WriteFile(filepath.Join(dir, "bin", "systemd-run"), []byte("#!/bin/sh\necho 'Failed to start transient scope unit: Interactive authentication required' >&2\nexit 1\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "bin", "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	s := GuestScript()
	for old, dst := range map[string]string{
		"etc=/etc/packmule":             "etc",
		"lib=/var/lib/packmule":         "lib",
		"dist=/opt/actions-runner-dist": "dist",
		"homes=/home":                   "home",
		"systemd_dir=/run/systemd/system": "systemd",
	} {
		s = strings.ReplaceAll(s, old, strings.SplitN(old, "=", 2)[0]+"="+filepath.Join(dir, dst))
	}
	script := filepath.Join(dir, "packmule-guest")
	os.WriteFile(script, []byte(s), 0o700)

	runs := filepath.Join(dir, "runs")
	os.WriteFile(filepath.Join(dir, "src", "warm.sh"), []byte("#!/bin/bash\necho ran >> "+runs+"\n"), 0o755)
	tarBytes, err := exec.Command("tar", "-cf", "-", "-C", filepath.Join(dir, "src"), "warm.sh").Output()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command("bash", "-c", `eval "$(sed '/^case \${1:-} in/,$d' "$1")"
lock_slot() { :; }
has_proc() { return 1; }
pkill() { :; }
chown() { :; }
flock() { :; }
runuser() { shift 2; [[ $1 == -- ]] && shift; "$@"; }
wipe_user() { mkdir -p "$homes/$1"; }
install() { local args=(); while [[ $# -gt 0 ]]; do case $1 in -d) shift ;; -m|-o|-g) shift 2 ;; *) args+=("$1"); shift ;; esac; done; mkdir -p "${args[@]}"; }
prepare_slot() { mkdir -p "$homes/$1/actions-runner"; }
cmd_slot_warm 1 0123456789abcdef 0
`, "_", script)
	c.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
	c.Stdin = bytes.NewReader(tarBytes)
	if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), "warmed") {
		t.Fatalf("slot-warm should fall back when systemd-run fails: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(runs); string(b) != "ran\n" {
		t.Fatalf("warm script ran %q, want once", string(b))
	}
}
