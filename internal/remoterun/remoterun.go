// Package remoterun sends a command and a snapshot of the current Git checkout
// to a build box and streams the output back.
package remoterun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agustinustheo/packmule/internal/guest"
)

const (
	codeBadRequest   = 2
	codeWorktreeBusy = 75
	codeSlotsBusy    = 76
	codePaused       = 77
	codeCheckout     = 78
	codeDepsFailed   = 79
	codeSSHFailed    = 255
)

type Target struct {
	Name, Host, User, Key, HostKey string
	Port                           int
}

type Options struct {
	Targets        []Target
	Fallback       string
	Timeout        time.Duration
	ClientID       string
	Command        []string
	Dir            string
	Stdout, Stderr io.Writer
	SSH            string
	RetryEvery     time.Duration
	Staged         bool
	KeepLocal      []string
	NoSetup        bool
	MemoryLimit    int64
	MemoryLimitSet bool
}

var (
	ErrNothingRan  = errors.New("nothing ran")
	errOlderWorker = errors.New("older worker")
)

func (o *Options) say(format string, args ...any) {
	fmt.Fprintf(o.Stderr, "packmule: "+format+"\n", args...)
}

// Run runs the command on the first build box that takes it and returns its exit code.
func Run(ctx context.Context, o Options) (int, error) {
	if o.SSH == "" {
		o.SSH = "ssh"
	}
	if o.RetryEvery == 0 {
		o.RetryEvery = 10 * time.Second
	}
	if len(o.Command) == 0 {
		return codeBadRequest, fmt.Errorf("no command given: %w", ErrNothingRan)
	}
	rp, err := gitOut(ctx, o.Dir, nil, "rev-parse", "--show-toplevel", "--show-prefix", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		if o.Fallback == "local" {
			o.say("this directory is not in a Git checkout. Running here.")
			return runLocal(ctx, o)
		}
		return codeBadRequest, fmt.Errorf("packmule run sends the current Git checkout, and %s is not in one: %w", o.Dir, ErrNothingRan)
	}
	lines := strings.Split(rp, "\n")
	if len(lines) < 3 {
		return codeBadRequest, fmt.Errorf("cannot inspect the Git checkout at %s: %w", o.Dir, ErrNothingRan)
	}
	root := strings.TrimRight(lines[0], "\r")
	prefix := strings.TrimSuffix(strings.TrimRight(lines[1], "\r"), "/")
	rootIndex := strings.TrimRight(lines[2], "\r")
	if len(o.Targets) == 0 {
		if o.Fallback == "local" {
			o.say("no build box is set up. Running here.")
			return runLocal(ctx, o)
		}
		return codeBadRequest, fmt.Errorf("no build box is set up. Add a buildbox pool or remote.targets to the config: %w", ErrNothingRan)
	}

	job, err := prepare(ctx, root, rootIndex, o)
	if err != nil {
		return codeBadRequest, fmt.Errorf("cannot snapshot the checkout: %v: %w", err, ErrNothingRan)
	}
	job.prefix, job.command = prefix, shellJoin(o.Command)
	job.memoryLimit, job.memoryLimitSet = o.MemoryLimit, o.MemoryLimitSet
	if !o.NoSetup {
		spec, err := loadSetup(root)
		if err != nil {
			return codeBadRequest, fmt.Errorf("%v: %w", err, ErrNothingRan)
		}
		job.setup = spec.encode()
	}

	known, err := os.CreateTemp("", "packmule-known-hosts-")
	if err != nil {
		return codeBadRequest, err
	}
	defer os.Remove(known.Name())
	for _, t := range o.Targets {
		if _, err := fmt.Fprintf(known, "packmule-%s %s\n", sha(t.HostKey), t.HostKey); err != nil {
			known.Close()
			return codeBadRequest, err
		}
	}
	if err := known.Close(); err != nil {
		return codeBadRequest, err
	}

	deadline := time.Now().Add(o.Timeout)
	for round := 0; ; round++ {
		wait := 0
		if round > 0 {
			wait = 20
		}
		// When multiple targets exist and wait == 0, probe them concurrently first
		// so an offline or busy first target never stalls selection.
		targets := o.Targets
		var preResults []probeResult
		if len(targets) > 1 && wait == 0 {
			preResults = probeTargets(ctx, o, targets, job, known.Name())
		}
		var causes []string
		allOlder := true
		for i, t := range targets {
			var pre *probeResult
			if len(preResults) == len(targets) {
				pre = &preResults[i]
			}
			code, started, err := tryTarget(ctx, o, t, job, known.Name(), wait, pre)
			if started {
				return code, nil
			}
			if errors.Is(err, context.Canceled) {
				return 130, err
			}
			older := code == codeBadRequest && errors.Is(err, errOlderWorker)
			if !older {
				allOlder = false
			}
			if code == codeCheckout || code == codeDepsFailed || (code == codeBadRequest && !older) {
				return code, fmt.Errorf("%s: %v: %w", t.Name, err, ErrNothingRan)
			}
			o.say("%s did not take the job: %v", t.Name, err)
			causes = append(causes, t.Name+": "+err.Error())
		}
		o.say("build boxes: %s.", strings.Join(causes, "; "))
		if allOlder {
			if o.Fallback == "local" {
				o.say("no build box took the job. Running here.")
				return runLocal(ctx, o)
			}
			return codeBadRequest, fmt.Errorf("no build box supports this request: %s: %w", strings.Join(causes, "; "), ErrNothingRan)
		}
		if o.Fallback == "local" {
			o.say("no build box took the job. Running here.")
			return runLocal(ctx, o)
		}
		if time.Now().Add(o.RetryEvery).After(deadline) {
			return codeWorktreeBusy, fmt.Errorf("no build box took the job within %s: %w", o.Timeout, ErrNothingRan)
		}
		o.say("no build box is free. Trying again in %s.", o.RetryEvery)
		select {
		case <-ctx.Done():
			return 130, ctx.Err()
		case <-time.After(o.RetryEvery):
		}
	}
}

type repoSnap struct{ path, dir, snapshot, base, mirror, ref string }

type job struct {
	root, checkout, token, ref, prefix, command, setup string
	repos                                              []repoSnap
	tracking                                           map[string]string
	memoryLimit                                        int64
	memoryLimitSet                                     bool
}

func (j *job) checkSpec64() string {
	var b strings.Builder
	for i, r := range j.repos {
		fmt.Fprintf(&b, "%s\t%s\t%s\n", r.mirror, r.ref, r.snapshot)
		if r.base != "-" {
			keep := "refs/keep/" + j.checkout
			if i > 0 {
				keep += "-" + sha(r.path)[:16]
			}
			fmt.Fprintf(&b, "%s\t%s\t%s\n", r.mirror, keep, r.base)
		}
		if i == 0 {
			for name, s := range j.tracking {
				fmt.Fprintf(&b, "%s\trefs/tracking/%s/%s\t%s\n", r.mirror, j.checkout, name, s)
			}
		}
	}
	return base64.StdEncoding.EncodeToString([]byte(b.String()))
}

func prepare(ctx context.Context, root, rootIndex string, o Options) (*job, error) {
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	j := &job{root: root, checkout: sha(o.ClientID + "\x00" + root), token: hex.EncodeToString(tok)}
	j.ref = "refs/heads/job-" + j.token
	paths := []string{""}
	if _, err := os.Stat(filepath.Join(root, ".gitmodules")); err == nil {
		if subs, err := gitOut(ctx, root, nil, "submodule", "foreach", "--quiet", "--recursive", `printf '%s\n' "$displaypath"`); err == nil {
			for _, p := range strings.Split(subs, "\n") {
				if p = strings.TrimSpace(p); p != "" {
					paths = append(paths, p)
				}
			}
		}
	}
	keep := append(append([]string{}, defaultKeepLocal...), o.KeepLocal...)
	var kept []string
	for _, p := range paths {
		dir := filepath.Join(root, p)
		var snap, base string
		var err error
		if o.Staged {
			if p == "" {
				snap, base, err = stagedSnapshot(ctx, dir)
			} else {
				var ok bool
				if snap, ok, err = stagedGitlink(ctx, j.repos, p); err == nil && !ok {
					continue
				}
				base = snap
			}
		} else {
			idx := ""
			if p == "" {
				idx = rootIndex
			}
			var k []string
			snap, base, k, err = snapshot(ctx, dir, keep, idx)
			for _, f := range k {
				kept = append(kept, filepath.ToSlash(filepath.Join(p, f)))
			}
		}
		if err != nil {
			if p == "" {
				return nil, err
			}
			return nil, fmt.Errorf("submodule %s: %w", p, err)
		}
		r := repoSnap{path: p, dir: dir, snapshot: snap, base: base, mirror: mirrorID(ctx, dir, o.ClientID), ref: j.ref}
		if len(j.repos) > 0 {
			r.ref = j.ref + "-" + strconv.Itoa(len(j.repos))
		}
		j.repos = append(j.repos, r)
	}
	if len(kept) > 0 {
		o.say("not sending these untracked files, which may hold secrets (see remote.keep_local): %s", strings.Join(kept, ", "))
	}
	j.tracking = trackingRefs(ctx, root)
	return j, nil
}

func trackingRefs(ctx context.Context, root string) map[string]string {
	refs := map[string]string{}
	add := func(name string) bool {
		if s, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", name+"^{commit}"); err == nil && s != "" {
			refs[strings.TrimPrefix(name, "refs/remotes/")] = s
			return true
		}
		return false
	}
	if up, err := gitOut(ctx, root, nil, "rev-parse", "--symbolic-full-name", "@{upstream}"); err == nil && strings.HasPrefix(up, "refs/remotes/") {
		add(up)
	}
	if head, err := gitOut(ctx, root, nil, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil && head != "" {
		add(head)
		return refs
	}
	for _, name := range []string{"refs/remotes/origin/main", "refs/remotes/origin/master"} {
		if add(name) {
			return refs
		}
	}
	return refs
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func mirrorID(ctx context.Context, dir, clientID string) string {
	if u, err := gitOut(ctx, dir, nil, "config", "--get", "remote.origin.url"); err == nil && u != "" {
		return sha("origin\x00" + normalizeURL(u))
	}
	abs, _ := filepath.Abs(dir)
	return sha("local\x00" + clientID + "\x00" + abs)
}

func normalizeURL(u string) string {
	u = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(u), "/"), ".git")
	if strings.HasPrefix(u, "git@") && strings.Contains(u, ":") {
		host, path, _ := strings.Cut(strings.TrimPrefix(u, "git@"), ":")
		u = host + "/" + path
	}
	for _, p := range []string{"https://", "http://", "ssh://git@", "ssh://", "git://"} {
		u = strings.TrimPrefix(u, p)
	}
	return strings.ToLower(u)
}

var defaultKeepLocal = []string{
	"**/.env", "**/.env.*", "!**/.env.example",
	"**/*.pem", "**/*.key", "**/*.p12", "**/*.pfx",
	"**/id_rsa", "**/id_ed25519", "**/.npmrc", "**/.netrc",
}

func keepPathspecs(globs []string) []string {
	specs := make([]string, 0, len(globs))
	for _, g := range globs {
		if rest, ok := strings.CutPrefix(g, "!"); ok {
			specs = append(specs, ":(exclude,glob)"+rest)
		} else {
			specs = append(specs, ":(glob)"+g)
		}
	}
	return specs
}

// Snapshot records the working tree of a checkout as a commit on top of HEAD.
func Snapshot(ctx context.Context, dir string) (string, string, error) {
	snap, base, _, err := snapshot(ctx, dir, defaultKeepLocal, "")
	return snap, base, err
}

func headOf(ctx context.Context, dir string) string {
	if h, err := gitOut(ctx, dir, nil, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil && h != "" {
		return h
	}
	return "-"
}

var snapEnv = []string{
	"GIT_AUTHOR_NAME=packmule", "GIT_AUTHOR_EMAIL=packmule@localhost",
	"GIT_COMMITTER_NAME=packmule", "GIT_COMMITTER_EMAIL=packmule@localhost",
}

func commitTree(ctx context.Context, dir string, env []string, tree, base string) (string, error) {
	args := []string{"commit-tree", tree, "-m", "packmule snapshot"}
	if base != "-" {
		args = append(args, "-p", base)
	}
	return gitOut(ctx, dir, append(env, snapEnv...), args...)
}

func stagedSnapshot(ctx context.Context, dir string) (string, string, error) {
	base := headOf(ctx, dir)
	tree, err := gitOut(ctx, dir, hookIndex(), "write-tree")
	if err != nil {
		return "", "", err
	}
	snap, err := commitTree(ctx, dir, nil, tree, base)
	return snap, base, err
}

func stagedGitlink(ctx context.Context, parents []repoSnap, path string) (string, bool, error) {
	var parent *repoSnap
	for i := range parents {
		p := &parents[i]
		if (p.path == "" || strings.HasPrefix(path, p.path+"/")) && (parent == nil || len(p.path) > len(parent.path)) {
			parent = p
		}
	}
	if parent == nil {
		return "", false, nil
	}
	rel := strings.TrimPrefix(path, parent.path+"/")
	if parent.path == "" {
		rel = path
	}
	out, err := gitOut(ctx, parent.dir, nil, "ls-tree", "-z", parent.snapshot, "--", rel)
	if err != nil {
		return "", false, err
	}
	fields := strings.Fields(strings.TrimSuffix(out, "\x00"))
	if len(fields) < 3 || fields[1] != "commit" {
		return "", false, nil
	}
	if _, err := gitOut(ctx, filepath.Join(parent.dir, rel), nil, "cat-file", "-e", fields[2]+"^{commit}"); err != nil {
		return "", false, fmt.Errorf("the staged commit %s is not in the checkout", fields[2])
	}
	return fields[2], true, nil
}

func snapshot(ctx context.Context, dir string, keep []string, indexPath string) (snap, base string, kept []string, err error) {
	base = headOf(ctx, dir)
	// Clean-tree fast path: when working tree and index match HEAD with no
	// untracked files, HEAD already is the exact snapshot commit.
	if base != "-" {
		var statusEnv []string
		if indexPath != "" {
			statusEnv = []string{"GIT_INDEX_FILE=" + indexPath}
		}
		if st, serr := gitOut(ctx, dir, statusEnv, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=normal"); serr == nil && st == "" {
			return base, base, nil, nil
		}
	}
	if indexPath == "" {
		if indexPath, err = gitOut(ctx, dir, nil, "rev-parse", "--path-format=absolute", "--git-path", "index"); err != nil {
			return "", "", nil, err
		}
	}
	tmp, err := os.CreateTemp("", "packmule-index-")
	if err != nil {
		return "", "", nil, err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)
	if data, err := os.ReadFile(indexPath); err == nil {
		if err := os.WriteFile(tmpName, data, 0o600); err != nil {
			return "", "", nil, err
		}
	} else {
		os.Remove(tmpName)
	}
	env := []string{"GIT_INDEX_FILE=" + tmpName}
	if _, err := gitOut(ctx, dir, env, "add", "--all", "--", "."); err != nil {
		return "", "", nil, err
	}
	if len(keep) > 0 {
		out, err := gitOut(ctx, dir, nil, append([]string{"ls-files", "-z", "--others", "--exclude-standard", "--"}, keepPathspecs(keep)...)...)
		if err != nil {
			return "", "", nil, err
		}
		for _, f := range strings.Split(out, "\x00") {
			if f != "" {
				kept = append(kept, f)
			}
		}
		if len(kept) > 0 {
			if _, err := gitOut(ctx, dir, env, append([]string{"rm", "--cached", "--quiet", "--ignore-unmatch", "--"}, kept...)...); err != nil {
				return "", "", nil, err
			}
		}
	}
	tree, err := gitOut(ctx, dir, env, "write-tree")
	if err != nil {
		return "", "", nil, err
	}
	snap, err = commitTree(ctx, dir, env, tree, base)
	return snap, base, kept, err
}

func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_INDEX_FILE", "GIT_DIR", "GIT_WORK_TREE", "GIT_PREFIX", "GIT_COMMON_DIR":
		default:
			out = append(out, kv)
		}
	}
	return out
}

func hookIndex() []string {
	idx := os.Getenv("GIT_INDEX_FILE")
	if idx == "" {
		return nil
	}
	if !filepath.IsAbs(idx) {
		wd, err := os.Getwd()
		if err != nil {
			return nil
		}
		idx = filepath.Join(wd, idx)
	}
	if _, err := os.Stat(idx); err != nil {
		return nil
	}
	return []string{"GIT_INDEX_FILE=" + idx}
}

func gitOut(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	c.Env = append(cleanEnv(), env...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func sshArgs(t Target, known string) []string {
	return []string{
		"-F", "/dev/null", "-p", strconv.Itoa(t.Port), "-i", t.Key,
		"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlias=packmule-" + sha(t.HostKey),
		"-o", "GlobalKnownHostsFile=/dev/null", "-o", "UserKnownHostsFile=" + known,
		"-o", "HostKeyAlgorithms=ssh-ed25519", "-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=2", "-o", "LogLevel=ERROR",
	}
}

func muxDirCandidates() []string {
	var candidates []string
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		candidates = append(candidates, filepath.Join(rt, "pm-ssh"))
	}
	if tmp := os.TempDir(); tmp != "" && tmp != "/tmp" {
		candidates = append(candidates, filepath.Join(tmp, "pm-ssh"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".packmule", "ssh"))
	}
	return candidates
}

func privateMuxDir() string {
	uid := uint32(os.Getuid())
	for _, dir := range muxDirCandidates() {
		if len(dir) > 72 {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			continue
		}
		_ = os.Chmod(dir, 0o700)
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == uid {
			return dir
		}
	}
	return ""
}

func muxKeyPrefix(hostKey string) string {
	return sha(strings.TrimSpace(hostKey))[:8]
}

// ClosePoolMux asks any persistent local SSH ControlMaster for a pool's host
// key to exit and removes leftover socket files so restarting a VM never leaves
// the next `packmule run` waiting on a stale mux socket.
func ClosePoolMux(hostKey string) {
	if strings.TrimSpace(hostKey) == "" {
		return
	}
	uid := uint32(os.Getuid())
	for _, dir := range muxDirCandidates() {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
			continue
		}
		closePoolMuxIn("ssh", dir, hostKey)
	}
}

func closePoolMuxIn(sshBin, dir, hostKey string) {
	matches, err := filepath.Glob(filepath.Join(dir, muxKeyPrefix(hostKey)+"-*.s"))
	if err != nil {
		return
	}
	for _, sock := range matches {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = exec.CommandContext(ctx, sshBin, "-F", "/dev/null", "-o", "ControlPath="+sock, "-O", "exit", "_").Run()
		cancel()
		_ = os.Remove(sock)
	}
}

func sshWithMux(o Options, t Target, known string) (base []string, cleanup func()) {
	base = sshArgs(t, known)
	if o.SSH == "ssh" {
		// Reuse a persistent ControlMaster socket in a private 0700 directory
		// owned by this user (eliminates TCP+KEX+auth handshake without exposing
		// predictable paths in shared /tmp). Keep path under macOS's 104B limit.
		if dir := privateMuxDir(); dir != "" {
			ctlPath := filepath.Join(dir, muxKeyPrefix(t.HostKey)+"-"+sha(fmt.Sprintf("%s@%s:%d|%s", t.User, t.Host, t.Port, t.Key))[:12]+".s")
			if len(ctlPath) < 100 {
				base = append(base, "-o", "ControlMaster=auto", "-o", "ControlPath="+ctlPath, "-o", "ControlPersist=120")
				return base[:len(base):len(base)], func() {}
			}
		}
	}
	if ctlDir, err := os.MkdirTemp("", "pm-"); err == nil && len(ctlDir) <= 80 {
		ctlPath := filepath.Join(ctlDir, "s")
		dest := t.User + "@" + t.Host
		base = append(base, "-o", "ControlMaster=auto", "-o", "ControlPath="+ctlPath, "-o", "ControlPersist=60")
		return base[:len(base):len(base)], func() {
			if _, serr := os.Stat(ctlPath); serr == nil {
				closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = exec.CommandContext(closeCtx, o.SSH, append(append([]string{}, base...), "-O", "exit", dest)...).Run()
			}
			os.RemoveAll(ctlDir)
		}
	}
	return base[:len(base):len(base)], func() {}
}

type probeResult struct {
	code   int
	have   bool
	legacy bool
	err    error
}

func probeOne(ctx context.Context, o Options, t Target, j *job, base []string) probeResult {
	dest := t.User + "@" + t.Host
	ids := make([]string, 0, len(j.repos))
	for _, r := range j.repos {
		ids = append(ids, r.mirror)
	}
	args := append([]string{guest.WorkerPath, "check", "--spec64", j.checkSpec64()}, ids...)
	cmd := exec.CommandContext(ctx, o.SSH, append(append(append([]string{}, base...), dest), args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return probeResult{have: strings.TrimSpace(stdout.String()) == "HAVE"}
	}
	code := codeSSHFailed
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	}
	msg := strings.TrimSpace(stderr.String())
	if code == codeSlotsBusy || code == codePaused {
		return probeResult{code: code, err: workerRejectionError(code, msg)}
	}
	if code == codeSSHFailed {
		return probeResult{code: codeSSHFailed, err: errors.New(connectError(append(stdout.Bytes(), stderr.Bytes()...), err))}
	}
	return probeResult{legacy: true}
}

func probeTargets(ctx context.Context, o Options, targets []Target, j *job, known string) []probeResult {
	out := make([]probeResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt Target) {
			defer wg.Done()
			base, cleanup := sshWithMux(o, tgt, known)
			defer cleanup()
			out[idx] = probeOne(ctx, o, tgt, j, base)
		}(i, t)
	}
	wg.Wait()
	return out
}

func workerRejectionError(code int, reason string) error {
	if i := strings.LastIndex(reason, "\n"); i >= 0 {
		reason = reason[i+1:]
	}
	switch code {
	case codeSlotsBusy:
		if m := slotsBusyRe.FindStringSubmatch(reason); m != nil {
			return fmt.Errorf("all %s slots busy", m[1])
		}
		return fmt.Errorf("all slots busy")
	case codePaused:
		if m := pausedRe.FindStringSubmatch(reason); m != nil {
			return fmt.Errorf("host takes no new work: %s", m[1])
		}
		return fmt.Errorf("host takes no new work")
	}
	return errors.New(reason)
}

func tryTarget(ctx context.Context, o Options, t Target, j *job, known string, wait int, pre *probeResult) (code int, started bool, err error) {
	base, cleanup := sshWithMux(o, t, known)
	defer cleanup()
	dest := t.User + "@" + t.Host

	// Pre-push check (skips pushing to paused/busy/unreachable boxes, and skips
	// pushing completely when the remote mirror already has the exact snapshot).
	var pr probeResult
	if pre != nil {
		pr = *pre
	} else if wait == 0 {
		pr = probeOne(ctx, o, t, j, base)
	} else {
		pr.legacy = true
	}
	if pr.err != nil {
		return pr.code, false, pr.err
	}
	if pr.legacy {
		ids := make([]string, 0, len(j.repos))
		for _, r := range j.repos {
			ids = append(ids, r.mirror)
		}
		init := exec.CommandContext(ctx, o.SSH, append(append(append([]string{}, base...), dest), append([]string{guest.WorkerPath, "init"}, ids...)...)...)
		if out, err := init.CombinedOutput(); err != nil {
			return codeSSHFailed, false, errors.New(connectError(out, err))
		}
	}

	if !pr.have {
		gitSSH := shellJoin(append([]string{o.SSH}, base...))
		for i, r := range j.repos {
			refs := []string{r.snapshot + ":" + r.ref}
			if r.base != "-" {
				keep := "refs/keep/" + j.checkout
				if i > 0 {
					keep += "-" + sha(r.path)[:16]
				}
				refs = append(refs, r.base+":"+keep)
			}
			if i == 0 {
				for name, s := range j.tracking {
					refs = append(refs, s+":refs/tracking/"+j.checkout+"/"+name)
				}
			}
			url := fmt.Sprintf("ssh://%s@%s:%d/~/packmule/mirrors/%s.git", t.User, bracket(t.Host), t.Port, r.mirror)
			if err := push(ctx, r.dir, gitSSH, url, refs); err != nil {
				what := "the snapshot"
				if r.path != "" {
					what = "submodule " + r.path
				}
				return codeSSHFailed, false, fmt.Errorf("cannot send %s: %v", what, err)
			}
		}
	}

	var subs strings.Builder
	for _, r := range j.repos[1:] {
		fmt.Fprintf(&subs, "%s\t%s\t%s\t%s\t%s\n", r.snapshot, r.mirror, r.ref, r.base, r.path)
	}
	args := []string{guest.WorkerPath, "run",
		"--checkout", j.checkout, "--repo", j.repos[0].mirror, "--ref", j.ref,
		"--snapshot", j.repos[0].snapshot, "--base", j.repos[0].base,
		"--token", j.token, "--wait", strconv.Itoa(wait),
	}
	if j.prefix != "" {
		args = append(args, "--prefix", j.prefix)
	}
	if subs.Len() > 0 {
		args = append(args, "--subs64", base64.StdEncoding.EncodeToString([]byte(subs.String())))
	}
	if j.setup != "" {
		args = append(args, "--setup64", j.setup)
	}
	if pr.have {
		args = append(args, "--refs64", j.checkSpec64())
	}
	if j.memoryLimitSet {
		args = append(args, "--memory", strconv.FormatInt(j.memoryLimit, 10))
	}
	args = append(args, "--", base64.StdEncoding.EncodeToString([]byte(j.command)))

	o.say("sending the job to %s", t.Name)
	c := exec.CommandContext(ctx, o.SSH, append(append(append([]string{}, base...), dest), shellJoin(args))...)
	c.Stdout = o.Stdout
	stdin, err := c.StdinPipe()
	if err != nil {
		return codeSSHFailed, false, err
	}
	defer stdin.Close()
	stderr, err := c.StderrPipe()
	if err != nil {
		return codeSSHFailed, false, err
	}
	if err := c.Start(); err != nil {
		return codeSSHFailed, false, err
	}
	marker := "__PACKMULE_STARTED_" + j.token + "__"
	var preBuf bytes.Buffer
	sc := bufio.NewReader(stderr)
	for {
		line, rerr := sc.ReadString('\n')
		if strings.TrimSpace(line) == marker {
			started = true
			_, _ = io.Copy(o.Stderr, sc)
			break
		}
		if line != "" {
			preBuf.WriteString(line)
			io.WriteString(o.Stderr, line)
		}
		if rerr != nil {
			break
		}
	}
	werr := c.Wait()
	code = 0
	if werr != nil {
		var ee *exec.ExitError
		if errors.As(werr, &ee) {
			code = ee.ExitCode()
		} else {
			return codeSSHFailed, started, werr
		}
	}
	if started {
		if ctx.Err() != nil {
			o.say("stopped. The job in %s was stopped too.", t.Name)
			return 130, true, nil
		}
		if code == codeSSHFailed {
			o.say("lost the connection to %s while the command ran. It may have partly run.", t.Name)
		}
		return code, true, nil
	}
	reason := strings.TrimSpace(preBuf.String())
	if i := strings.LastIndex(reason, "\n"); i >= 0 {
		reason = reason[i+1:]
	}
	switch code {
	case codeSlotsBusy, codePaused:
		return code, false, workerRejectionError(code, reason)
	case codeWorktreeBusy:
		return code, false, fmt.Errorf("all worktrees of this checkout busy")
	case codeCheckout:
		return code, false, fmt.Errorf("the checkout failed there: %s", reason)
	case codeDepsFailed:
		return code, false, fmt.Errorf("the dependency setup failed there: %s", reason)
	case codeBadRequest:
		if strings.Contains(reason, "unknown worker argument") {
			return code, false, fmt.Errorf("its packmule is older than this one (%s). Update packmule on that host (%w)", reason, errOlderWorker)
		}
		return code, false, fmt.Errorf("it refused the request: %s", reason)
	default:
		return code, false, fmt.Errorf("the job did not start (exit %d): %s", code, reason)
	}
}

func push(ctx context.Context, dir, gitSSH, url string, refs []string) error {
	var last error
	for attempt := 1; attempt <= 3; attempt++ {
		args := append([]string{"push", "--force", "--quiet", "--no-verify", url}, refs...)
		if _, err := gitOut(ctx, dir, []string{"GIT_SSH_COMMAND=" + gitSSH}, args...); err == nil {
			return nil
		} else {
			last = err
		}
		if attempt == 3 {
			break
		}
		timer := time.NewTimer(time.Duration(attempt) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return last
}

func bracket(host string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

var (
	slotsBusyRe = regexp.MustCompile(`all (\d+) job slots are busy`)
	pausedRe    = regexp.MustCompile(`its host is busy: ([^)]+)\)`)
)

func connectError(out []byte, err error) string {
	line := firstLine(out, err)
	switch {
	case strings.Contains(line, "kex_exchange_identification"), strings.HasPrefix(line, "Connection closed by"), strings.Contains(line, "Connection reset"):
		return "cannot connect (the SSH server closed the connection)"
	case strings.HasPrefix(line, "ssh: connect to host"), strings.HasPrefix(line, "ssh: Could not resolve hostname"):
		return "cannot connect (" + strings.ToLower(line[strings.LastIndex(line, ": ")+2:]) + ")"
	case strings.Contains(line, "Permission denied"):
		return "cannot log in (" + line + ")"
	}
	return "cannot reach it: " + line
}

func firstLine(out []byte, err error) string {
	if bytes.Contains(out, []byte("Host key verification failed")) {
		return "SSH host key verification failed. Check the host_key against packmule targets on the server"
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return err.Error()
	}
	if i := strings.Index(s, "\n"); i >= 0 {
		s = strings.TrimRight(s[:i], "\r")
	}
	return s
}

func runLocal(ctx context.Context, o Options) (int, error) {
	if o.MemoryLimitSet && o.MemoryLimit > 0 {
		o.say("running locally; --memory applies only in a build box.")
	}
	c := exec.CommandContext(ctx, o.Command[0], o.Command[1:]...)
	c.Dir, c.Stdin, c.Stdout, c.Stderr = o.Dir, os.Stdin, o.Stdout, o.Stderr
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 127, err
	}
	return 0, nil
}

func shellJoin(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,+@%", r)) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}
