package remoterun

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	return sshPath
}

func runOn(t *testing.T, sshPath, dir string, command ...string) (int, string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code, err := Run(context.Background(), Options{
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
	})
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
