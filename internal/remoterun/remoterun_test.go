package remoterun

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/guest"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL=file:ssh")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, body string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "a.txt"), "one\n")
	write(t, filepath.Join(dir, ".gitignore"), "ignored.txt\n")
	write(t, filepath.Join(dir, "sub/dir/b.txt"), "b\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "first")
	return dir
}

func TestSnapshotKeepsCheckoutUntouched(t *testing.T) {
	dir := newRepo(t)
	write(t, filepath.Join(dir, "a.txt"), "two\n")
	write(t, filepath.Join(dir, "new.txt"), "new\n")
	write(t, filepath.Join(dir, "ignored.txt"), "secret\n")
	git(t, dir, "add", "new.txt")
	before := git(t, dir, "status", "--porcelain")
	head := git(t, dir, "rev-parse", "HEAD")

	snap, base, err := Snapshot(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if base != head {
		t.Fatalf("base = %s, want HEAD %s", base, head)
	}
	if after := git(t, dir, "status", "--porcelain"); after != before {
		t.Fatalf("the snapshot changed the checkout:\nbefore %q\nafter  %q", before, after)
	}
	if got := git(t, dir, "show", snap+":a.txt"); got != "two" {
		t.Errorf("snapshot a.txt = %q, want the uncommitted change", got)
	}
	if got := git(t, dir, "show", snap+":new.txt"); got != "new" {
		t.Errorf("snapshot new.txt = %q", got)
	}
	if out := git(t, dir, "ls-tree", "-r", "--name-only", snap); strings.Contains(out, "ignored.txt") {
		t.Error("the snapshot must leave ignored files out")
	}
	if parent := git(t, dir, "rev-parse", snap+"^"); parent != head {
		t.Errorf("snapshot parent = %s, want HEAD", parent)
	}
}

func TestSnapshotOfEmptyRepo(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	write(t, filepath.Join(dir, "x"), "x\n")
	snap, base, err := Snapshot(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if base != "-" || len(snap) != 40 {
		t.Fatalf("snap %q base %q", snap, base)
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{"make": "make", "": "''", "a b": "'a b'", "it's": `'it'\''s'`, "$HOME": "'$HOME'", "--filter=@x/y": "--filter=@x/y"}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeURL(t *testing.T) {
	a := normalizeURL("git@github.com:Acme/App.git")
	b := normalizeURL("https://github.com/acme/app")
	c := normalizeURL("ssh://git@github.com/acme/app.git/")
	if a != b || b != c {
		t.Fatalf("%q %q %q should be the same mirror", a, b, c)
	}
}

// fakeSSH is an ssh stand-in: it drops the options and runs the remote command
// here, with HOME set to the fake build box home and the worker path replaced.
const fakeSSH = `#!/bin/bash
while [ $# -gt 0 ]; do
  case $1 in
    -F|-p|-i|-o) shift 2 ;;
    -*) shift ;;
    *) break ;;
  esac
done
shift
cmd="$*"
cmd=${cmd//@WORKERPATH@/$FAKE_WORKER}
export HOME=$FAKE_HOME
# A real ssh session does not carry the client's Git variables.
unset GIT_DIR GIT_INDEX_FILE GIT_WORK_TREE GIT_PREFIX GIT_COMMON_DIR
cd "$HOME"
exec bash -c "$cmd"
`

func setupFakeBox(t *testing.T) (sshPath string) {
	t.Helper()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is not installed")
	}
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not installed")
	}
	dir := t.TempDir()
	worker := filepath.Join(dir, "packmule-worker")
	write(t, worker, guest.WorkerScript())
	os.Chmod(worker, 0o755)
	home := filepath.Join(dir, "home")
	os.MkdirAll(home, 0o755)
	sshPath = filepath.Join(dir, "ssh")
	write(t, sshPath, strings.ReplaceAll(fakeSSH, "@WORKERPATH@", strings.ReplaceAll(guest.WorkerPath, "/", `\/`)))
	os.Chmod(sshPath, 0o755)
	t.Setenv("FAKE_WORKER", worker)
	t.Setenv("FAKE_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	// Isolate XDG_RUNTIME_DIR so Linux dev hosts with a live user D-Bus do not
	// make unrelated fake-box tests launch real systemd scopes.
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(dir, "rt"))
	return sshPath
}

func runOn(t *testing.T, sshPath, dir string, command ...string) (int, string, string, error) {
	t.Helper()
	return runWith(t, sshPath, dir, nil, command...)
}

func runWith(t *testing.T, sshPath, dir string, mod func(*Options), command ...string) (int, string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	o := Options{
		Targets:    []Target{{Name: "fake", Host: "box", Port: 22, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA"}},
		Fallback:   "fail",
		Timeout:    5 * time.Second,
		ClientID:   "0123456789abcdef0123456789abcdef",
		Command:    command,
		Dir:        dir,
		Stdout:     &stdout,
		Stderr:     &stderr,
		SSH:        sshPath,
		RetryEvery: time.Second,
	}
	if mod != nil {
		mod(&o)
	}
	code, err := Run(context.Background(), o)
	return code, stdout.String(), stderr.String(), err
}

func TestRunSendsSnapshotAndCommand(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	write(t, filepath.Join(repo, "a.txt"), "uncommitted\n")
	write(t, filepath.Join(repo, "sub/dir/untracked.txt"), "u\n")

	code, out, errOut, err := runOn(t, sshPath, filepath.Join(repo, "sub/dir"), "sh", "-c", `pwd; cat ../../a.txt untracked.txt; git status --porcelain; echo "it's $((6*7))"; exit 3`)
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, errOut)
	}
	if code != 3 {
		t.Fatalf("exit code = %d, want the command's 3\nstderr: %s", code, errOut)
	}
	for _, want := range []string{"/packmule/worktrees/", "/sub/dir\n", "uncommitted\nu\n", "M  a.txt", "A  sub/dir/untracked.txt", "it's 42"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(errOut, "__PACKMULE_STARTED_") {
		t.Errorf("the start marker leaked to stderr:\n%s", errOut)
	}
}

func TestRunReusesWorktreeAndCleansIt(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	if code, _, e, err := runOn(t, sshPath, repo, "sh", "-c", "touch stray.txt"); err != nil || code != 0 {
		t.Fatalf("first run: %d %v %s", code, err, e)
	}
	code, out, e, err := runOn(t, sshPath, repo, "sh", "-c", "ls")
	if err != nil || code != 0 {
		t.Fatalf("second run: %d %v %s", code, err, e)
	}
	if strings.Contains(out, "stray.txt") {
		t.Error("files from the last job must not leak into the next job")
	}
}

func TestRunConsecutiveJobsReleaseLocksImmediately(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	noRetry := func(o *Options) {
		o.Timeout = time.Millisecond
		o.RetryEvery = time.Second
	}
	code1, out1, errOut1, err := runWith(t, sshPath, repo, noRetry, "pwd")
	if err != nil || code1 != 0 {
		t.Fatalf("first run: %d %v\n%s", code1, err, errOut1)
	}
	code2, out2, errOut2, err := runWith(t, sshPath, repo, noRetry, "pwd")
	if err != nil || code2 != 0 {
		t.Fatalf("second run failed (lock still held?): %d %v\n%s", code2, err, errOut2)
	}
	if strings.Contains(errOut2, "did not take the job") || strings.Contains(errOut2, "Trying again") {
		t.Errorf("second run retried unexpectedly:\n%s", errOut2)
	}
	lane1 := strings.TrimSpace(out1)
	lane2 := strings.TrimSpace(out2)
	if lane1 == "" || lane1 != lane2 {
		t.Errorf("consecutive jobs used different lanes: %q vs %q", lane1, lane2)
	}
}

func TestRunWithSubmodule(t *testing.T) {
	sshPath := setupFakeBox(t)
	lib := newRepo(t)
	repo := newRepo(t)
	git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "lib")
	git(t, repo, "commit", "-q", "-m", "add lib")
	write(t, filepath.Join(repo, "lib", "a.txt"), "changed in submodule\n")
	code, out, e, err := runOn(t, sshPath, repo, "cat", "lib/a.txt")
	if err != nil || code != 0 {
		t.Fatalf("run: %d %v\n%s", code, err, e)
	}
	if !strings.Contains(out, "changed in submodule") {
		t.Fatalf("the submodule change did not reach the build box:\n%s", out)
	}
}

func TestRunRefusesOutsideCheckout(t *testing.T) {
	code, _, _, err := runOn(t, "ssh", t.TempDir(), "true")
	if err == nil || code == 0 || !strings.Contains(err.Error(), "not in one") {
		t.Fatalf("code %d err %v", code, err)
	}
}

func TestRunFallsBackToLocal(t *testing.T) {
	repo := newRepo(t)
	var stdout, stderr bytes.Buffer
	code, err := Run(context.Background(), Options{
		Targets:  []Target{{Name: "down", Host: "127.0.0.1", Port: 1, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA"}},
		Fallback: "local", Timeout: time.Second, ClientID: "c", Command: []string{"sh", "-c", "echo local; exit 4"},
		Dir: repo, Stdout: &stdout, Stderr: &stderr, SSH: "false",
	})
	if err != nil || code != 4 || !strings.Contains(stdout.String(), "local") {
		t.Fatalf("code %d err %v out %q err %q", code, err, stdout.String(), stderr.String())
	}
}

func TestTargetPins(t *testing.T) {
	a := Target{Host: "127.0.0.1", Port: 2222, HostKey: "ssh-ed25519 AAAA"}
	b := a
	b.HostKey = "ssh-ed25519 BBBB"
	if strings.Join(sshArgs(a, "known"), " ") == strings.Join(sshArgs(b, "known"), " ") {
		t.Fatal("distinct pins at the same endpoint use identical SSH options")
	}
	if !strings.Contains(firstLine([]byte("@@@@@\nHost key verification failed.\n"), nil), "host key verification failed") {
		t.Fatal("missing host key diagnostic")
	}
}

func TestSnapshotKeepsSecretsLocal(t *testing.T) {
	dir := newRepo(t)
	write(t, filepath.Join(dir, "tracked.env"), "x\n")
	write(t, filepath.Join(dir, "conf/.env"), "x\n")
	git(t, dir, "add", "-f", "conf/.env", "tracked.env")
	git(t, dir, "commit", "-q", "-m", "tracked env")
	for _, f := range []string{".env", "app/.env.local", "app/.env.example", "certs/server.pem", ".npmrc", "secrets/token.json", "secrets/public.json", "ok.txt"} {
		write(t, filepath.Join(dir, f), "x\n")
	}
	write(t, filepath.Join(dir, "conf/.env"), "changed\n")
	snap, _, kept, err := snapshot(context.Background(), dir, append(append([]string{}, defaultKeepLocal...), "secrets/*.json", "!secrets/public.json"), "")
	if err != nil {
		t.Fatal(err)
	}
	files := git(t, dir, "ls-tree", "-r", "--name-only", snap)
	for _, f := range []string{".env", "app/.env.local", "certs/server.pem", ".npmrc", "secrets/token.json"} {
		if strings.Contains("\n"+files+"\n", "\n"+f+"\n") {
			t.Errorf("the snapshot holds the untracked secret %s", f)
		}
	}
	for _, f := range []string{"app/.env.example", "secrets/public.json", "ok.txt", "conf/.env", "tracked.env"} {
		if !strings.Contains("\n"+files+"\n", "\n"+f+"\n") {
			t.Errorf("the snapshot lacks %s", f)
		}
	}
	if got := git(t, dir, "show", snap+":conf/.env"); got != "changed" {
		t.Errorf("a tracked .env must be sent with its change, got %q", got)
	}
	if len(kept) != 5 {
		t.Errorf("kept = %v, want the 5 untracked secrets", kept)
	}
}

func TestTrackingRefsFallBackToOriginMain(t *testing.T) {
	dir := newRepo(t)
	head := git(t, dir, "rev-parse", "HEAD")
	if refs := trackingRefs(context.Background(), dir); len(refs) != 0 {
		t.Fatalf("refs = %v without any remote ref", refs)
	}
	git(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	refs := trackingRefs(context.Background(), dir)
	if len(refs) != 1 || refs["origin/main"] != head {
		t.Fatalf("refs = %v, want origin/main when origin/HEAD is unset", refs)
	}
	git(t, dir, "update-ref", "refs/remotes/origin/dev", "HEAD")
	git(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/dev")
	refs = trackingRefs(context.Background(), dir)
	if len(refs) != 1 || refs["origin/dev"] != head {
		t.Fatalf("refs = %v, want origin/HEAD first", refs)
	}
}

func TestRunSendsOriginMain(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	git(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	code, out, e, err := runOn(t, sshPath, repo, "git", "rev-parse", "--verify", "origin/main")
	if err != nil || code != 0 {
		t.Fatalf("run: %d %v\n%s", code, err, e)
	}
	if strings.TrimSpace(out) != git(t, repo, "rev-parse", "HEAD") {
		t.Fatalf("origin/main in the build box = %q", out)
	}
}

func TestRunJobHasNoHooksOverride(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	code, out, e, err := runOn(t, sshPath, repo, "sh", "-c", `echo "count=${GIT_CONFIG_COUNT-unset} hooks=$(git config core.hooksPath || echo none)"`)
	if err != nil || code != 0 {
		t.Fatalf("run: %d %v\n%s", code, err, e)
	}
	if !strings.Contains(out, "count=unset hooks=none") {
		t.Fatalf("the worker's hook override leaked into the job: %q", out)
	}
}

func TestRunStaged(t *testing.T) {
	sshPath := setupFakeBox(t)
	lib := newRepo(t)
	repo := newRepo(t)
	git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "lib")
	git(t, repo, "commit", "-q", "-m", "add lib")
	write(t, filepath.Join(repo, "a.txt"), "staged\n")
	git(t, repo, "add", "a.txt")
	write(t, filepath.Join(repo, "a.txt"), "unstaged\n")
	write(t, filepath.Join(repo, "untracked.txt"), "u\n")
	write(t, filepath.Join(repo, "lib", "a.txt"), "unstaged in submodule\n")
	code, out, e, err := runWith(t, sshPath, repo, func(o *Options) { o.Staged = true },
		"sh", "-c", `cat a.txt lib/a.txt; ls; git status --porcelain`)
	if err != nil || code != 0 {
		t.Fatalf("run: %d %v\n%s", code, err, e)
	}
	if !strings.Contains(out, "staged\none\n") {
		t.Errorf("want the staged a.txt and the committed lib/a.txt:\n%s", out)
	}
	if strings.Contains(out, "untracked.txt") || strings.Contains(out, "unstaged") {
		t.Errorf("--staged sent unstaged or untracked changes:\n%s", out)
	}
	if !strings.Contains(out, "M  a.txt") {
		t.Errorf("the staged change must show as staged in the build box:\n%s", out)
	}
}

func TestRunDependencySetup(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	write(t, filepath.Join(repo, RepoFile), `setup:
  command: echo ran >> "$HOME/setup-count" && mkdir -p out && test "$PACKMULE_SETUP" = 1 && test -z "${GIT_CONFIG_COUNT-}"
  inputs: [deps.txt, "pkgs/**/deps.txt"]
  outputs: [out]
`)
	write(t, filepath.Join(repo, "deps.txt"), "v1\n")
	write(t, filepath.Join(repo, ".gitignore"), "out/\n")
	git(t, repo, "commit", "-q", "-am", "ignore out")
	count := func() int {
		data, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_HOME"), "setup-count"))
		return strings.Count(string(data), "ran")
	}
	run := func(cmd string) {
		t.Helper()
		if code, _, e, err := runOn(t, sshPath, repo, "sh", "-c", cmd); err != nil || code != 0 {
			t.Fatalf("run: %d %v\n%s", code, err, e)
		}
	}
	run("test -d out")
	run("true")
	if n := count(); n != 1 {
		t.Fatalf("setup ran %d times for unchanged inputs, want 1", n)
	}
	write(t, filepath.Join(repo, "pkgs/a/deps.txt"), "v2\n")
	run("rm -rf out")
	if n := count(); n != 2 {
		t.Fatalf("setup ran %d times after an input changed, want 2", n)
	}
	run("test -d out")
	if n := count(); n != 3 {
		t.Fatalf("setup ran %d times after its output went missing, want 3", n)
	}
	code, _, _, err := runWith(t, sshPath, repo, func(o *Options) { o.NoSetup = true }, "true")
	if err != nil || code != 0 || count() != 3 {
		t.Fatalf("--no-setup: %d %v count %d", code, err, count())
	}

	write(t, filepath.Join(repo, RepoFile), "setup:\n  command: exit 3\n")
	code, _, e, err := runOn(t, sshPath, repo, "echo", "must not run")
	if code != codeDepsFailed || err == nil || !strings.Contains(e, "dependency setup failed") {
		t.Fatalf("failed setup: code %d err %v\n%s", code, err, e)
	}
}

func TestLoadSetup(t *testing.T) {
	dir := t.TempDir()
	if s, err := loadSetup(dir); err != nil || s != nil {
		t.Fatalf("empty checkout: %v %v", s, err)
	}
	write(t, filepath.Join(dir, "pnpm-lock.yaml"), "")
	s, err := loadSetup(dir)
	if err != nil || s == nil || s.Command != "pnpm install --frozen-lockfile" || s.Outputs[0] != "node_modules" {
		t.Fatalf("pnpm checkout: %+v %v", s, err)
	}
	write(t, filepath.Join(dir, RepoFile), "setup: {}\n")
	if s, err := loadSetup(dir); err != nil || s != nil {
		t.Fatalf("setup: {} must turn it off: %+v %v", s, err)
	}
	write(t, filepath.Join(dir, RepoFile), "setup:\n  command: make deps\n  outputs: [../x]\n")
	if _, err := loadSetup(dir); err == nil {
		t.Fatal("an output outside the checkout must be an error")
	}
	write(t, filepath.Join(dir, RepoFile), "setup:\n  comand: make deps\n")
	if _, err := loadSetup(dir); err == nil {
		t.Fatal("a typo must be an error")
	}
}

func TestRunPrunesOldWorktrees(t *testing.T) {
	sshPath := setupFakeBox(t)
	worktrees := filepath.Join(os.Getenv("FAKE_HOME"), "packmule", "worktrees")
	old := time.Now().Add(-time.Hour)
	for i := 0; i < 8; i++ {
		d := filepath.Join(worktrees, strings.Repeat("ab", 32)+"-"+string(rune('1'+i)))
		os.MkdirAll(d, 0o755)
		os.Chtimes(d, old.Add(time.Duration(i)*time.Minute), old.Add(time.Duration(i)*time.Minute))
	}
	repo := newRepo(t)
	if code, _, e, err := runOn(t, sshPath, repo, "true"); err != nil || code != 0 {
		t.Fatalf("run: %d %v\n%s", code, err, e)
	}
	entries, _ := os.ReadDir(worktrees)
	if len(entries) != 6 {
		t.Fatalf("%d worktrees left, want 6", len(entries))
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "-1") || strings.HasSuffix(e.Name(), "-2") || strings.HasSuffix(e.Name(), "-3") {
			if strings.HasPrefix(e.Name(), "abab") {
				t.Errorf("the oldest worktree %s was kept", e.Name())
			}
		}
	}
}

func TestRunJobHasGitIdentity(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	code, out, e, err := runOn(t, sshPath, repo, "sh", "-c", `env -u GIT_AUTHOR_NAME -u GIT_COMMITTER_NAME -u GIT_AUTHOR_EMAIL -u GIT_COMMITTER_EMAIL git commit-tree -m x HEAD^{tree}`)
	if err != nil || code != 0 || strings.TrimSpace(out) == "" {
		t.Fatalf("commit-tree in the job: %d %v %q\n%s", code, err, out, e)
	}
}

func TestRunUsesNvmrc(t *testing.T) {
	sshPath := setupFakeBox(t)
	home := os.Getenv("FAKE_HOME")
	write(t, filepath.Join(home, ".nvm", "nvm.sh"), `nvm() { echo "nvm $* $(cat .nvmrc 2>/dev/null || cat ../../.nvmrc)" >> "$HOME/nvm.log"; }`+"\n")
	repo := newRepo(t)
	write(t, filepath.Join(repo, ".nvmrc"), "22.23.3\n")
	write(t, filepath.Join(repo, RepoFile), "setup:\n  command: echo prompt=$COREPACK_ENABLE_DOWNLOAD_PROMPT side_effects=$npm_config_side_effects_cache,$pnpm_config_side_effects_cache > \"$HOME/corepack\"\n")
	code, _, e, err := runOn(t, sshPath, filepath.Join(repo, "sub/dir"), "true")
	if err != nil || code != 0 {
		t.Fatalf("run: %d %v\n%s", code, err, e)
	}
	log, _ := os.ReadFile(filepath.Join(home, "nvm.log"))
	if !strings.Contains(string(log), "nvm install 22.23.3") || !strings.Contains(string(log), "nvm use --silent 22.23.3") {
		t.Fatalf("nvm calls:\n%s", log)
	}
	if p, _ := os.ReadFile(filepath.Join(home, "corepack")); strings.TrimSpace(string(p)) != "prompt=0 side_effects=false,false" {
		t.Fatalf("COREPACK_ENABLE_DOWNLOAD_PROMPT and the side-effects variables in the setup: %q", p)
	}
}

// A pre-commit hook runs with GIT_INDEX_FILE=.git/index, relative to the root
// of the checkout. It must not break the submodules, whose .git is a file.
func TestRunStagedFromHookWithSubmodule(t *testing.T) {
	sshPath := setupFakeBox(t)
	lib := newRepo(t)
	repo := newRepo(t)
	git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "lib")
	git(t, repo, "commit", "-q", "-m", "add lib")
	write(t, filepath.Join(repo, "a.txt"), "staged\n")
	git(t, repo, "add", "a.txt")
	t.Chdir(repo)
	t.Setenv("GIT_INDEX_FILE", ".git/index")
	t.Setenv("GIT_PREFIX", "")
	for _, staged := range []bool{true, false} {
		code, out, e, err := runWith(t, sshPath, repo, func(o *Options) { o.Staged = staged }, "cat", "a.txt", "lib/a.txt")
		if err != nil || code != 0 {
			t.Fatalf("staged=%v: %d %v\n%s", staged, code, err, e)
		}
		if !strings.Contains(out, "staged\none\n") {
			t.Fatalf("staged=%v: %q", staged, out)
		}
	}
}

// git commit -a stages into a temporary index and names it in GIT_INDEX_FILE.
func TestRunStagedUsesHookIndex(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	write(t, filepath.Join(repo, "a.txt"), "commit -a\n")
	tmpIndex := filepath.Join(repo, ".git", "next-index")
	data, _ := os.ReadFile(filepath.Join(repo, ".git", "index"))
	os.WriteFile(tmpIndex, data, 0o644)
	c := exec.Command("git", "add", "a.txt")
	c.Dir = repo
	c.Env = append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex, "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	t.Chdir(repo)
	t.Setenv("GIT_INDEX_FILE", ".git/next-index")
	code, out, e, err := runWith(t, sshPath, repo, func(o *Options) { o.Staged = true }, "cat", "a.txt")
	if err != nil || code != 0 || strings.TrimSpace(out) != "commit -a" {
		t.Fatalf("%d %v %q\n%s", code, err, out, e)
	}
}

// A hook in a linked worktree may run with GIT_DIR set to the worktree's git
// directory. The submodule there has its own objects, which must be found.
func TestRunStagedFromHookInWorktree(t *testing.T) {
	sshPath := setupFakeBox(t)
	lib := newRepo(t)
	repo := newRepo(t)
	git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "lib")
	git(t, repo, "commit", "-q", "-m", "add lib")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, repo, "worktree", "add", "-q", wt)
	git(t, wt, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
	// A new commit in the worktree's submodule, staged in the worktree.
	write(t, filepath.Join(wt, "lib", "a.txt"), "new in submodule\n")
	git(t, filepath.Join(wt, "lib"), "commit", "-q", "-am", "change")
	git(t, wt, "add", "lib")
	gitDir := git(t, wt, "rev-parse", "--absolute-git-dir")
	t.Chdir(wt)
	t.Setenv("GIT_DIR", gitDir)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(gitDir, "index"))
	code, out, e, err := runWith(t, sshPath, wt, func(o *Options) { o.Staged = true }, "cat", "lib/a.txt")
	if err != nil || code != 0 || strings.TrimSpace(out) != "new in submodule" {
		t.Fatalf("%d %v %q\n%s", code, err, out, e)
	}
}

// A failed checkout must not run the command on the files of the last job.
func TestRunCheckoutFailureRunsNothing(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)
	code, out, e, err := runOn(t, sshPath, repo, "pwd")
	if err != nil || code != 0 {
		t.Fatalf("first run: %d %v %s", code, err, e)
	}
	lane := strings.TrimSpace(out)
	write(t, filepath.Join(lane, ".git", "index.lock"), "")
	code, out, _, err = runOn(t, sshPath, repo, "echo", "RAN")
	if code != codeCheckout || !errors.Is(err, ErrNothingRan) || strings.Contains(out, "RAN") {
		t.Fatalf("checkout failed: want exit %d and nothing run, got %d %v %q", codeCheckout, code, err, out)
	}
}

// When the client goes away, sshd only closes the worker's input. The worker
// must stop every process of the job, also one that outlives the first
// process and ignores TERM.
func TestRunCancelStopsTheWholeJob(t *testing.T) {
	sshPath := setupFakeBox(t)
	b, err := os.ReadFile(sshPath)
	if err != nil {
		t.Fatal(err)
	}
	// Like sshd: when the ssh client dies, the worker's input closes, and the
	// worker goes on.
	write(t, sshPath, strings.Replace(string(b), `exec bash -c "$cmd"`, `case $cmd in
*"$FAKE_WORKER"*)
  fifo=$(mktemp -u)
  mkfifo "$fifo"
  bash -c "$cmd" < "$fifo" &
  exec 5> "$fifo"
  rm -f "$fifo"
  while IFS= read -r line; do printf '%s\n' "$line" >&5; done
  exec 5>&-
  wait $!
  ;;
*) exec bash -c "$cmd" ;;
esac`, 1))
	repo := newRepo(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if b, _ := os.ReadFile(pidFile); len(b) > 0 && b[len(b)-1] == '\n' {
				cancel()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	// The process does not hold the job's output, so the client does not wait for it.
	job := `sh -c 'trap "" TERM HUP; echo $$ > ` + pidFile + `; exec sleep 60 < /dev/null > /dev/null 2>&1' & wait`
	var stdout, stderr bytes.Buffer
	Run(ctx, Options{
		Targets:    []Target{{Name: "fake", Host: "box", Port: 22, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA"}},
		Fallback:   "fail",
		Timeout:    5 * time.Second,
		ClientID:   "0123456789abcdef0123456789abcdef",
		Command:    []string{"bash", "-c", job},
		Dir:        repo,
		Stdout:     &stdout,
		Stderr:     &stderr,
		SSH:        sshPath,
		RetryEvery: time.Second,
	})
	b, _ = os.ReadFile(pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("the job did not start: %v\n%s", err, stderr.String())
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		// A zombie waits for init to reap it; it runs no more.
		stat, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if syscall.Kill(pid, 0) != nil || strings.Contains(string(stat), ") Z ") {
			return
		}
	}
	t.Fatalf("a process of the cancelled job still runs 15s later")
}

// causeSSH answers like four build boxes, one per port: 1 refuses the
// connection, 2 has all slots busy, 3 is paused for memory pressure, and 4 is
// paused by a packmule from before v0.5, which names no reason.
const causeSSH = `#!/bin/bash
port=
while [ $# -gt 0 ]; do
  case $1 in
    -p) port=$2; shift 2 ;;
    -O) exit 0 ;;
    -F|-i|-o) shift 2 ;;
    -*) shift ;;
    *) break ;;
  esac
done
shift
cmd="$*"
if [ "$port" = 1 ]; then
  echo "ssh: connect to host box port 1: Connection refused" >&2
  exit 255
fi
export HOME=$FAKE_HOME/$port
mkdir -p "$HOME"
cd "$HOME" || exit 1
case $cmd in
  *" init "*) exit 0 ;;
  git-receive-pack*)
    eval "set -- $cmd"
    repo=${2/#\~/$HOME}
    git init --quiet --bare "$repo"
    exec git receive-pack "$repo" ;;
  *" run "*)
    case $port in
      2) echo "packmule: all 2 job slots are busy." >&2; exit 76 ;;
      3) echo "packmule: this build box takes no new jobs now (its host is busy: memory pressure)." >&2; exit 77 ;;
      4) echo "packmule: this build box takes no new jobs now (its host is busy)." >&2; exit 77 ;;
    esac ;;
esac
exit 99
`

// When no build box takes the job, packmule run says why for each one, and
// keeps its exit code and its last line.
func TestRunNamesTheCauseOfEachTarget(t *testing.T) {
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh")
	write(t, sshPath, causeSSH)
	os.Chmod(sshPath, 0o755)
	t.Setenv("FAKE_HOME", filepath.Join(dir, "homes"))
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	repo := newRepo(t)
	var targets []Target
	for i, name := range []string{"host2-packmule-build-1", "host1-packmule-build-1", "host3-packmule-build-1", "host4-packmule-build-1"} {
		targets = append(targets, Target{Name: name, Host: "box", Port: i + 1, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA" + strconv.Itoa(i)})
	}
	code, _, errOut, err := runWith(t, sshPath, repo, func(o *Options) {
		o.Targets = targets
		o.Timeout = 5 * time.Second
		o.RetryEvery = time.Second
	}, "true")
	if code != codeWorktreeBusy || !errors.Is(err, ErrNothingRan) || err.Error() != "no build box took the job within 5s: nothing ran" {
		t.Fatalf("want exit %d and nothing ran, got %d %v\n%s", codeWorktreeBusy, code, err, errOut)
	}
	causes := "host2-packmule-build-1: cannot connect (connection refused); host1-packmule-build-1: all 2 slots busy; " +
		"host3-packmule-build-1: host takes no new work: memory pressure; host4-packmule-build-1: host takes no new work"
	for _, want := range []string{
		"packmule: build boxes: " + causes + ".\npackmule: no build box is free. Trying again in 1s.\n",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
}

func TestConnectError(t *testing.T) {
	for _, c := range []struct{ out, want string }{
		{"ssh: connect to host 127.0.0.1 port 2322: Connection refused\r\n", "cannot connect (connection refused)"},
		{"ssh: connect to host 10.0.0.2 port 2222: Operation timed out\n", "cannot connect (operation timed out)"},
		{"kex_exchange_identification: read: Connection reset by peer\nConnection reset by 127.0.0.1 port 2322\n", "cannot connect (the SSH server closed the connection)"},
		{"builder@127.0.0.1: Permission denied (publickey).\n", "cannot log in (builder@127.0.0.1: Permission denied (publickey).)"},
		{"Host key verification failed.\n", "cannot reach it: SSH host key verification failed. Check the host_key against packmule targets on the server"},
	} {
		if got := connectError([]byte(c.out), errors.New("exit status 255")); got != c.want {
			t.Errorf("connectError(%q) = %q, want %q", c.out, got, c.want)
		}
	}
}

func TestRunMemoryArgForwardingAndLocalFallback(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "ssh.log")
	sshPath := filepath.Join(dir, "ssh")
	script := `#!/bin/bash
while [ $# -gt 0 ]; do
  case $1 in
    -O) exit 0 ;;
    -F|-p|-i|-o) shift 2 ;;
    -*) shift ;;
    *) break ;;
  esac
done
shift
cmd="$*"
case $cmd in
  *" init "*) exit 0 ;;
  git-receive-pack*)
    eval "set -- $cmd"
    repo=${2/#\~/$FAKE_HOME}
    mkdir -p "$(dirname "$repo")"
    git init --quiet --bare "$repo"
    exec git receive-pack "$repo" ;;
  *" run "*)
    printf '%s\n' "$cmd" > "$SSH_LOG"
    tok=$(printf '%s\n' "$cmd" | sed -n 's/.*--token \([0-9a-f]*\).*/\1/p')
    printf '__PACKMULE_STARTED_%s__\n' "$tok" >&2
    printf 'ok\n'
    exit 0 ;;
esac
exit 0
`
	write(t, sshPath, script)
	os.Chmod(sshPath, 0o755)
	t.Setenv("FAKE_HOME", filepath.Join(dir, "home"))
	t.Setenv("SSH_LOG", logPath)
	repo := newRepo(t)

	// Without MemoryLimitSet, --memory must not be sent (backward compatibility).
	code, out, _, err := runOn(t, sshPath, repo, "true")
	if err != nil || code != 0 || out != "ok\n" {
		t.Fatalf("no memory flag: code=%d out=%q err=%v", code, out, err)
	}
	logged, _ := os.ReadFile(logPath)
	if strings.Contains(string(logged), "--memory") {
		t.Fatalf("unexpected --memory in worker args: %s", logged)
	}

	// With MemoryLimitSet=true, --memory <bytes> is forwarded, including 0.
	for _, lim := range []int64{128 << 20, 0} {
		code, _, _, err = runWith(t, sshPath, repo, func(o *Options) {
			o.MemoryLimit = lim
			o.MemoryLimitSet = true
		}, "true")
		if err != nil || code != 0 {
			t.Fatalf("memory=%d: code=%d err=%v", lim, code, err)
		}
		logged, _ = os.ReadFile(logPath)
		want := "--memory " + strconv.FormatInt(lim, 10)
		if !strings.Contains(string(logged), want) {
			t.Fatalf("worker args lack %q: %s", want, logged)
		}
	}

	// Local fallback notes that --memory applies only in a build box.
	var stdout, stderr bytes.Buffer
	code, err = Run(context.Background(), Options{
		Fallback:       "local",
		Command:        []string{"echo", "local"},
		Dir:            repo,
		Stdout:         &stdout,
		Stderr:         &stderr,
		SSH:            "false",
		MemoryLimit:    128 << 20,
		MemoryLimitSet: true,
	})
	if err != nil || code != 0 || stdout.String() != "local\n" || !strings.Contains(stderr.String(), "--memory applies only in a build box") {
		t.Fatalf("local fallback with --memory: code=%d err=%v out=%q errOut=%q", code, err, stdout.String(), stderr.String())
	}
}

func TestRunReportsScopeStatsAndWarnsWithoutCgroup(t *testing.T) {
	sshPath := setupFakeBox(t)
	repo := newRepo(t)

	// Fake systemd-run + systemctl + Unix bus socket so the real _scope
	// subcommand runs deterministically on both macOS and Linux.
	fakeBin := t.TempDir()
	rtDir, err := os.MkdirTemp("/tmp", "pm-rt-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(rtDir)
	ln, err := net.Listen("unix", filepath.Join(rtDir, "bus"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srLog := filepath.Join(fakeBin, "sr.args")
	write(t, filepath.Join(fakeBin, "systemctl"), "#!/bin/bash\nexit 0\n")
	os.Chmod(filepath.Join(fakeBin, "systemctl"), 0o755)
	// Fake systemd-run logs its flags, executes the real `_scope` command after
	// `--`, and optionally injects fake cgroup stats into the stats file.
	write(t, filepath.Join(fakeBin, "systemd-run"), `#!/bin/bash
printf '%s\n' "$*" > "$SR_LOG"
if [[ -n ${FAKE_SR_FAIL:-} ]]; then
  echo "Failed to start transient scope unit: simulated D-Bus timeout" >&2
  exit 1
fi
while [[ $# -gt 0 ]]; do
  if [[ $1 == -- ]]; then
    shift
    break
  fi
  shift
done
stats=$4
"$@"
rc=$?
if [[ -n ${FAKE_PEAK:-} ]]; then
  printf 'peak=%s\ncgroup_oom=%s\noom_kill=%s\n' "$FAKE_PEAK" "${FAKE_CGROUP_OOM:-0}" "${FAKE_OOM_KILL:-0}" > "$stats"
fi
if [[ -n ${FAKE_EXIT:-} ]]; then
  exit "$FAKE_EXIT"
fi
exit "$rc"
`)
	os.Chmod(filepath.Join(fakeBin, "systemd-run"), 0o755)
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(rtDir, "bus"))
	t.Setenv("SR_LOG", srLog)
	t.Setenv("FAKE_PEAK", "3328599654") // ~3.1GiB
	t.Setenv("FAKE_CGROUP_OOM", "0")
	t.Setenv("FAKE_OOM_KILL", "0")

	code, out, errOut, err := runOn(t, sshPath, repo, "printf", "pure-stdout\\n")
	if err != nil || code != 0 {
		t.Fatalf("scoped run failed: code=%d err=%v\nstderr: %s", code, err, errOut)
	}
	if out != "pure-stdout\n" {
		t.Fatalf("stdout must stay pure, got %q", out)
	}
	if !strings.Contains(errOut, "packmule: finished in ") || !strings.Contains(errOut, "peak memory 3.1GiB.") {
		t.Fatalf("stderr must report elapsed time and peak memory:\n%s", errOut)
	}
	srArgs, _ := os.ReadFile(srLog)
	for _, want := range []string{"--user --scope --quiet --collect", "--unit=packmule-job-", "-p MemoryAccounting=yes", "-p TimeoutStopSec=10s", " _scope "} {
		if !strings.Contains(string(srArgs), want) {
			t.Errorf("systemd-run args lack %q: %s", want, srArgs)
		}
	}

	// Simulate OOM kill reported via memory.events.
	t.Setenv("FAKE_PEAK", "134217728") // 128MiB
	t.Setenv("FAKE_CGROUP_OOM", "0")
	t.Setenv("FAKE_OOM_KILL", "1")
	t.Setenv("FAKE_EXIT", "137")
	code, _, errOut, err = runOn(t, sshPath, repo, "true")
	if err != nil || code != 137 {
		t.Fatalf("OOM run: code=%d err=%v\nstderr: %s", code, err, errOut)
	}
	if !strings.Contains(errOut, "peak memory 128MiB (OOM killed).") {
		t.Fatalf("stderr must report OOM kill:\n%s", errOut)
	}

	// When --memory is set without a systemd user bus, warn clearly and still run.
	t.Setenv("FAKE_EXIT", "")
	t.Setenv("FAKE_PEAK", "")
	t.Setenv("FAKE_OOM_KILL", "0")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(fakeBin, "no-bus"))
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	code, out, errOut, err = runWith(t, sshPath, repo, func(o *Options) {
		o.MemoryLimit = 128 << 20
		o.MemoryLimitSet = true
	}, "printf", "warn-ok\\n")
	if err != nil || code != 0 || out != "warn-ok\n" {
		t.Fatalf("un-delegated --memory run failed: code=%d out=%q err=%v\n%s", code, out, err, errOut)
	}
	if !strings.Contains(errOut, "cannot enforce 128MiB memory limit") {
		t.Fatalf("stderr must warn when memory cgroup is unavailable:\n%s", errOut)
	}

	// If systemd-run fails before _scope touches started_file, packmule-worker
	// must fall back cleanly to unscoped setsid instead of reporting job exit 1.
	t.Setenv("XDG_RUNTIME_DIR", rtDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(rtDir, "bus"))
	t.Setenv("FAKE_SR_FAIL", "1")
	code, out, errOut, err = runOn(t, sshPath, repo, "printf", "fallback-ok\\n")
	if err != nil || code != 0 || out != "fallback-ok\n" {
		t.Fatalf("scope failure fallback failed: code=%d out=%q err=%v\nstderr: %s", code, out, err, errOut)
	}
	if !strings.Contains(errOut, "running without scope isolation") {
		t.Fatalf("stderr must note scope fallback:\n%s", errOut)
	}
}

func TestRunSkipsOlderWorkerWhenLaterTargetSupportsMemory(t *testing.T) {
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh")
	script := `#!/bin/bash
port=
while [ $# -gt 0 ]; do
  case $1 in
    -p) port=$2; shift 2 ;;
    -O) exit 0 ;;
    -F|-i|-o) shift 2 ;;
    -*) shift ;;
    *) break ;;
  esac
done
shift
cmd="$*"
case $cmd in
  *" init "*) exit 0 ;;
  git-receive-pack*)
    eval "set -- $cmd"
    repo=${2/#\~/$FAKE_HOME/$port}
    mkdir -p "$(dirname "$repo")"
    git init --quiet --bare "$repo"
    exec git receive-pack "$repo" ;;
  *" run "*)
    if [ "$port" = 1 ]; then
      echo "packmule: unknown worker argument '--memory'" >&2
      exit 2
    fi
    tok=$(printf '%s\n' "$cmd" | sed -n 's/.*--token \([0-9a-f]*\).*/\1/p')
    printf '__PACKMULE_STARTED_%s__\n' "$tok" >&2
    printf 'new-box-ok\n'
    exit 0 ;;
esac
exit 0
`
	write(t, sshPath, script)
	os.Chmod(sshPath, 0o755)
	t.Setenv("FAKE_HOME", filepath.Join(dir, "home"))
	repo := newRepo(t)

	var stdout, stderr bytes.Buffer
	code, err := Run(context.Background(), Options{
		Targets: []Target{
			{Name: "old-box", Host: "box", Port: 1, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA1"},
			{Name: "new-box", Host: "box", Port: 2, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA2"},
		},
		Fallback:       "fail",
		Timeout:        5 * time.Second,
		ClientID:       "0123456789abcdef0123456789abcdef",
		Command:        []string{"true"},
		Dir:            repo,
		Stdout:         &stdout,
		Stderr:         &stderr,
		SSH:            sshPath,
		RetryEvery:     time.Second,
		MemoryLimit:    128 << 20,
		MemoryLimitSet: true,
	})
	if err != nil || code != 0 || stdout.String() != "new-box-ok\n" {
		t.Fatalf("mixed fleet --memory: code=%d out=%q err=%v\n%s", code, stdout.String(), err, stderr.String())
	}

	// If every target is older, fail immediately instead of retrying until timeout.
	stdout.Reset()
	stderr.Reset()
	code, err = Run(context.Background(), Options{
		Targets:        []Target{{Name: "old-box", Host: "box", Port: 1, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA1"}},
		Fallback:       "fail",
		Timeout:        30 * time.Second,
		ClientID:       "0123456789abcdef0123456789abcdef",
		Command:        []string{"true"},
		Dir:            repo,
		Stdout:         &stdout,
		Stderr:         &stderr,
		SSH:            sshPath,
		RetryEvery:     10 * time.Second,
		MemoryLimit:    128 << 20,
		MemoryLimitSet: true,
	})
	if code != codeBadRequest || !errors.Is(err, ErrNothingRan) {
		t.Fatalf("all-older fleet must fail immediately with exit 2: code=%d err=%v", code, err)
	}
}

func TestRunSkipsGitPushWhenWorkerReportsHave(t *testing.T) {
	dir := t.TempDir()
	sshLog := filepath.Join(dir, "ssh.log")
	sshPath := filepath.Join(dir, "ssh")
	script := `#!/bin/bash
while [ $# -gt 0 ]; do
  case $1 in
    -O) exit 0 ;;
    -F|-i|-o|-p) shift 2 ;;
    -*) shift ;;
    *) break ;;
  esac
done
shift
cmd="$*"
printf '%s\n' "$cmd" >> "$SSH_LOG"
case $cmd in
  *" check "*)
    printf 'HAVE\n'
    exit 0 ;;
  git-receive-pack*)
    echo "unexpected git push after HAVE" >&2
    exit 1 ;;
  *" run "*)
    tok=$(printf '%s\n' "$cmd" | sed -n 's/.*--token \([0-9a-f]*\).*/\1/p')
    printf '__PACKMULE_STARTED_%s__\n' "$tok" >&2
    printf 'have-ok\n'
    exit 0 ;;
esac
exit 0
`
	write(t, sshPath, script)
	os.Chmod(sshPath, 0o755)
	t.Setenv("SSH_LOG", sshLog)
	repo := newRepo(t)
	head, err := gitOut(context.Background(), repo, nil, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Clean tree snapshot must return HEAD directly without writing a tree/commit.
	snap, base, kept, err := snapshot(context.Background(), repo, defaultKeepLocal, "")
	if err != nil || snap != head || base != head || len(kept) != 0 {
		t.Fatalf("clean snapshot = (%q, %q, %v, %v), want (%q, %q, nil, nil)", snap, base, kept, err, head, head)
	}
	code, out, errOut, err := runOn(t, sshPath, repo, "true")
	if err != nil || code != 0 || out != "have-ok\n" {
		t.Fatalf("HAVE run failed: code=%d out=%q err=%v\n%s", code, out, err, errOut)
	}
	logged, _ := os.ReadFile(sshLog)
	if strings.Contains(string(logged), "git-receive-pack") {
		t.Fatalf("git push should have been skipped after HAVE:\n%s", logged)
	}
	if !strings.Contains(string(logged), "--refs64") {
		t.Fatalf("run after HAVE should pass --refs64:\n%s", logged)
	}
}

func TestRunCheckDoesNotLeakRefsOnOtherTargets(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is not installed")
	}
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not installed")
	}
	dir := t.TempDir()
	workerPath := filepath.Join(dir, "packmule-worker")
	etcDir := filepath.Join(dir, "etc")
	os.MkdirAll(etcDir, 0o755)
	write(t, filepath.Join(etcDir, "slots"), "1\n")
	write(t, workerPath, strings.ReplaceAll(guest.WorkerScript(), "/etc/packmule", etcDir))
	os.Chmod(workerPath, 0o755)

	sshPath := filepath.Join(dir, "ssh")
	write(t, sshPath, `#!/bin/bash
port=
while [ $# -gt 0 ]; do
  case $1 in
    -p) port=$2; shift 2 ;;
    -O) exit 0 ;;
    -F|-i|-o) shift 2 ;;
    -*) shift ;;
    *) break ;;
  esac
done
shift
export HOME="$FAKE_ROOT/$port"
mkdir -p "$HOME"
cmd="$*"
cmd=${cmd//\/usr\/local\/bin\/packmule-worker/$FAKE_WORKER}
case $cmd in
  git-receive-pack*)
    eval "set -- $cmd"
    repo=${2/#\~/$HOME}
    exec git receive-pack "$repo" ;;
esac
exec bash -c "$cmd"
`)
	os.Chmod(sshPath, 0o755)
	t.Setenv("FAKE_ROOT", filepath.Join(dir, "boxes"))
	t.Setenv("FAKE_WORKER", workerPath)
	repo := newRepo(t)

	t1 := Target{Name: "box-1", Host: "box", Port: 1, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA1"}
	t2 := Target{Name: "box-2", Host: "box", Port: 2, User: "builder", Key: "/dev/null", HostKey: "ssh-ed25519 AAAA2"}
	// Seed both boxes so both report HAVE on check.
	for _, tgt := range []Target{t1, t2} {
		code, _, errOut, err := runWith(t, sshPath, repo, func(o *Options) { o.Targets = []Target{tgt} }, "true")
		if err != nil || code != 0 {
			t.Fatalf("seed %s failed: %d %v\n%s", tgt.Name, code, err, errOut)
		}
	}
	// Run with both targets; probeTargets checks both, box-1 executes the job.
	code, _, errOut, err := runWith(t, sshPath, repo, func(o *Options) { o.Targets = []Target{t1, t2} }, "true")
	if err != nil || code != 0 {
		t.Fatalf("multi-target HAVE run failed: %d %v\n%s", code, err, errOut)
	}
	for _, port := range []string{"1", "2"} {
		matches, _ := filepath.Glob(filepath.Join(dir, "boxes", port, "packmule", "mirrors", "*.git"))
		if len(matches) != 1 {
			t.Fatalf("box %s mirrors = %v, want 1", port, matches)
		}
		refs, err := gitOut(context.Background(), matches[0], nil, "for-each-ref", "--format=%(refname)", "refs/heads/")
		if err != nil {
			t.Fatal(err)
		}
		if refs != "" {
			t.Fatalf("box %s leaked job refs: %q", port, refs)
		}
	}
}

func TestRunNvmrcSemverSubdirAndCorepack(t *testing.T) {
	sshPath := setupFakeBox(t)
	boxHome := os.Getenv("FAKE_HOME")
	nvmLog := filepath.Join(t.TempDir(), "nvm.log")
	cpLog := filepath.Join(t.TempDir(), "corepack.log")

	// Install fake nvm with v20.9.0 and v20.18.1 (C sort puts v20.9.0 > v20.18.1!).
	nvmDir := filepath.Join(boxHome, ".nvm")
	os.MkdirAll(nvmDir, 0o755)
	write(t, filepath.Join(nvmDir, "nvm.sh"), "nvm() { printf '%s\\n' \"$*\" >> "+nvmLog+"; }\n")
	for _, v := range []string{"v20.9.0", "v20.18.1"} {
		binDir := filepath.Join(nvmDir, "versions", "node", v, "bin")
		os.MkdirAll(binDir, 0o755)
		write(t, filepath.Join(binDir, "node"), "#!/bin/sh\necho "+v+"\n")
		os.Chmod(filepath.Join(binDir, "node"), 0o755)
		write(t, filepath.Join(binDir, "corepack"), "#!/bin/sh\necho "+v+" \"$*\" >> "+cpLog+"\n")
		os.Chmod(filepath.Join(binDir, "corepack"), 0o755)
	}

	repo := newRepo(t)
	write(t, filepath.Join(repo, ".nvmrc"), "20\n")
	write(t, filepath.Join(repo, "sub", ".nvmrc"), "20.9.0\n")
	write(t, filepath.Join(repo, "package.json"), `{"name":"x"}`+"\n")
	write(t, filepath.Join(repo, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "nvmrc")

	// 1. Root `.nvmrc` = "20" must pick v20.18.1 (highest semver) and run corepack enable on setup without sourcing nvm.sh.
	code, out, errOut, err := runWith(t, sshPath, repo, func(o *Options) { o.NoSetup = false }, "node")
	if err != nil || code != 0 || strings.TrimSpace(out) != "v20.18.1" {
		t.Fatalf("root nvmrc=20: code=%d out=%q err=%v\n%s", code, out, err, errOut)
	}
	if b, _ := os.ReadFile(nvmLog); len(b) != 0 {
		t.Fatalf("fast path should not invoke nvm.sh, got %q", string(b))
	}
	if b, _ := os.ReadFile(cpLog); !strings.Contains(string(b), "v20.18.1 enable") {
		t.Fatalf("setup must still run corepack enable, got %q", string(b))
	}

	// 2. Running in `sub/` must pick sub/.nvmrc (20.9.0) via upward search.
	code, out, errOut, err = runWith(t, sshPath, filepath.Join(repo, "sub"), func(o *Options) { o.NoSetup = true }, "node")
	if err != nil || code != 0 || strings.TrimSpace(out) != "v20.9.0" {
		t.Fatalf("subdir nvmrc=20.9.0: code=%d out=%q err=%v\n%s", code, out, err, errOut)
	}

	// 3. Alias like "lts/*" must fall back to nvm.sh.
	write(t, filepath.Join(repo, ".nvmrc"), "lts/*\n")
	code, _, errOut, err = runWith(t, sshPath, repo, func(o *Options) { o.NoSetup = true }, "true")
	if err != nil || code != 0 {
		t.Fatalf("alias nvmrc fallback failed: code=%d err=%v\n%s", code, err, errOut)
	}
	if b, _ := os.ReadFile(nvmLog); !strings.Contains(string(b), "use --silent") {
		t.Fatalf("alias nvmrc should fall back to nvm.sh, got %q", string(b))
	}
}

func TestRunSyncRepoCheckoutSkipEdgeCases(t *testing.T) {
	sshPath := setupFakeBox(t)
	// Create a repo with a submodule so all 6 edge cases are exercised.
	subSrc := t.TempDir()
	git(t, subSrc, "init", "-q", "-b", "main")
	write(t, filepath.Join(subSrc, "sub.txt"), "sub-orig\n")
	git(t, subSrc, "add", ".")
	git(t, subSrc, "commit", "-q", "-m", "sub")

	repo := newRepo(t)
	git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSrc, "deps/sub")
	git(t, repo, "commit", "-q", "-m", "add-sub")

	mustRun := func(cmd ...string) string {
		t.Helper()
		code, out, errOut, err := runOn(t, sshPath, repo, cmd...)
		if err != nil || code != 0 {
			t.Fatalf("run %v: code=%d err=%v\n%s", cmd, code, err, errOut)
		}
		return out
	}

	// Seed worktree.
	lane := strings.TrimSpace(mustRun("pwd"))

	// Wrap git in PATH so we can record every checkout invocation (packmule-worker
	// disables git hooks via core.hooksPath=/dev/null).
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapDir := t.TempDir()
	checkoutLog := filepath.Join(wrapDir, "checkouts.log")
	gitWrap := filepath.Join(wrapDir, "git")
	write(t, gitWrap, "#!/bin/sh\ncase \" $* \" in\n  *\" checkout \"*) printf '%s\\n' \"$*\" >> "+checkoutLog+" ;;\nesac\nexec "+realGit+" \"$@\"\n")
	if err := os.Chmod(gitWrap, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	checkoutRuns := func() []string {
		b, err := os.ReadFile(checkoutLog)
		if err != nil {
			return nil
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			return nil
		}
		return strings.Split(s, "\n")
	}

	// Clean repeat run should skip git checkout --force on both superproject and submodule.
	mustRun("true")
	if got := checkoutRuns(); len(got) != 0 {
		t.Fatalf("clean repeat run unexpectedly ran checkout: %v", got)
	}

	// 1. Job edits a tracked file -> next run must see the original.
	mustRun("sh", "-c", "echo dirty > a.txt")
	if got := mustRun("cat", "a.txt"); got != "one\n" {
		t.Fatalf("edited tracked file survived: got %q, want %q", got, "one\n")
	}

	// 2. Job deletes a tracked file -> next run must restore it.
	mustRun("rm", "a.txt")
	if got := mustRun("cat", "a.txt"); got != "one\n" {
		t.Fatalf("deleted tracked file was not restored: got %q", got)
	}

	// 3. Job changes file mode (chmod +x) -> next run must restore 0644.
	mustRun("chmod", "+x", "a.txt")
	if got := strings.TrimSpace(mustRun("sh", "-c", "test -x a.txt && echo exec || echo noexec")); got != "noexec" {
		t.Fatalf("chmod +x survived: got %q, want noexec", got)
	}

	// 4. Job creates an untracked file and empty untracked dir -> both gone on next run.
	mustRun("sh", "-c", "echo stray > stray.txt && mkdir -p empty-untracked")
	if got := strings.TrimSpace(mustRun("sh", "-c", "test -e stray.txt -o -d empty-untracked && echo dirty || echo clean")); got != "clean" {
		t.Fatalf("untracked file/dir survived: got %q, want clean", got)
	}

	// 6. Dirty submodule (edited tracked file + untracked file) must not be skipped
	// on either the superproject or the submodule.
	beforeSub := len(checkoutRuns())
	mustRun("sh", "-c", "echo sub-dirty > deps/sub/sub.txt && echo sub-stray > deps/sub/stray.txt")
	if got := mustRun("sh", "-c", "cat deps/sub/sub.txt && test ! -e deps/sub/stray.txt"); got != "sub-orig\n" {
		t.Fatalf("dirty submodule survived: got %q, want %q", got, "sub-orig\n")
	}
	afterSub := checkoutRuns()[beforeSub:]
	var sawSuper, sawSub bool
	for _, line := range afterSub {
		if strings.Contains(line, lane+"/deps/sub") {
			sawSub = true
		} else if strings.Contains(line, lane) {
			sawSuper = true
		}
	}
	if !sawSuper || !sawSub {
		t.Fatalf("dirty submodule skipped checkout (sawSuper=%v sawSub=%v): %v", sawSuper, sawSub, afterSub)
	}

	// 5. index.lock present must still fail with exit 78 and run nothing.
	write(t, filepath.Join(lane, ".git", "index.lock"), "")
	code, out, _, err := runOn(t, sshPath, repo, "echo", "RAN")
	if code != codeCheckout || !errors.Is(err, ErrNothingRan) || strings.Contains(out, "RAN") {
		t.Fatalf("index.lock: want exit %d and nothing run, got %d %v %q", codeCheckout, code, err, out)
	}
}
