// Package lima drives Lima through the limactl command.
package lima

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

// Status values reported by limactl.
const (
	StatusRunning = vm.StatusRunning
	StatusStopped = vm.StatusStopped
	StatusBroken  = vm.StatusBroken
)

// Instance is one Lima VM as limactl lists it.
type Instance struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	CPUs      int    `json:"cpus"`
	Memory    int64  `json:"memory"`
	DriverPID int    `json:"driverPID"`
	// VMType is qemu, vz or krunkit. With qemu, DriverPID is the QEMU
	// process, which holds the VM's memory.
	VMType string            `json:"vmType"`
	Param  map[string]string `json:"param"`
	Config struct {
		Param map[string]string `json:"param"`
	} `json:"config"`
}

// Params returns the template parameters of the instance.
func (i Instance) Params() map[string]string {
	if len(i.Config.Param) > 0 {
		return i.Config.Param
	}
	if i.Param == nil {
		return map[string]string{}
	}
	return i.Param
}

// toVM converts a Lima JSON instance entry into a backend-neutral vm.Instance.
func (i Instance) toVM() vm.Instance {
	params := i.Params()
	meta := make(map[string]string, len(params))
	for k, v := range params {
		meta[k] = v
	}
	return vm.Instance{
		Name:      i.Name,
		Status:    i.Status,
		CPUs:      i.CPUs,
		Memory:    i.Memory,
		DriverPID: i.DriverPID,
		VMType:    i.VMType,
		TracksRSS: i.VMType == "qemu",
		Metadata:  meta,
	}
}

// Limactl runs the real limactl binary.
type Limactl struct {
	StateDir     string
	Home         string
	Owner        string
	Path         string
	StartTimeout string
	// Log receives the progress output of create, start and stop.
	Log io.Writer
}

var (
	_ vm.Driver           = (*Limactl)(nil)
	_ vm.BalloonProber    = (*Limactl)(nil)
	_ vm.HostKeyTruster   = (*Limactl)(nil)
	_ vm.DiskUnlocker     = (*Limactl)(nil)
	_ vm.LiveDiskIOPoller = (*Limactl)(nil)
)

// Name returns the backend identifier.
func (l *Limactl) Name() string { return "lima" }

// PollsDiskIODuringStart reports that Lima applies QMP disk caps and QEMU
// priority dynamically while Start is booting the VM.
func (l *Limactl) PollsDiskIODuringStart() bool { return true }

// SpecHash returns the deterministic Lima base-image spec hash for pool.
func (l *Limactl) SpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	_, hash, err := vmspec.Base(cfg, pool)
	return hash, err
}

func (l *Limactl) cmd(ctx context.Context, args ...string) *exec.Cmd {
	return l.cmdWithEnv(ctx, nil, args...)
}

func (l *Limactl) cmdWithEnv(ctx context.Context, extraEnv []string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, l.Path, args...)
	env := append(os.Environ(), "LIMA_HOME="+l.Home, "LIMA_SHELLENV_BLOCK=*")
	env = append(env, extraEnv...)
	c.Env = env
	c.Dir = os.TempDir()
	return c
}

func (l *Limactl) logw() io.Writer {
	if l.Log == nil {
		return io.Discard
	}
	return l.Log
}

// waitDelay is how long run waits for limactl's output after limactl ends.
// Tests lower it.
var waitDelay = 5 * time.Second

func (l *Limactl) run(ctx context.Context, what string, args ...string) error {
	return l.runWithEnv(ctx, nil, what, args...)
}

func (l *Limactl) runWithEnv(ctx context.Context, extraEnv []string, what string, args ...string) error {
	c := l.cmdWithEnv(ctx, extraEnv, args...)
	var tail tailBuffer
	w := io.MultiWriter(l.logw(), &tail)
	c.Stdout, c.Stderr = w, w
	// A child of limactl that keeps its output open must not hold up the
	// end of a command that was stopped, as a start that a boot marker ends.
	c.WaitDelay = waitDelay
	// ErrWaitDelay alone means limactl itself ended well.
	if err := c.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("%s failed: %v%s", what, err, tail.Summary())
	}
	return nil
}

// Version returns the limactl version, such as "2.3.1".
func (l *Limactl) Version(ctx context.Context) (string, error) {
	out, err := l.cmd(ctx, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("cannot run %s: %w. Install Lima 2.0 or newer from https://lima-vm.io", l.Path, err)
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return "", fmt.Errorf("limactl --version printed nothing")
	}
	return f[len(f)-1], nil
}

// List returns all Lima instances.
func (l *Limactl) List(ctx context.Context) ([]vm.Instance, error) {
	return l.list(ctx, true)
}

func (l *Limactl) list(ctx context.Context, retry bool) ([]vm.Instance, error) {
	c := l.cmd(ctx, "list", "--json")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("limactl list failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	insts, err := ParseList(out)
	if err != nil {
		return nil, err
	}
	visible := make([]vm.Instance, 0, len(insts))
	for _, in := range insts {
		owner := in.Params()[vmspec.ParamOwner]
		// Lima exposes the destination directory before copying lima.yaml.
		// Hide only the incomplete destination of a live clone in this fleet.
		if _, _, ok := vmspec.ParseVMName(in.Name); ok && in.Status == StatusBroken && owner == "" && l.StateDir != "" {
			store := state.Store{Dir: l.StateDir}
			cloning, err := store.Locked("clone-" + in.Name)
			if err != nil {
				return nil, err
			}
			if cloning {
				continue
			}
			// Clone may have finished while list was collecting its snapshot.
			if retry {
				return l.list(ctx, false)
			}
		}
		if l.Owner == "" || owner != l.Owner {
			return nil, fmt.Errorf("refusing to manage %s in %s: VM does not belong to this config", in.Name, l.Home)
		}
		visible = append(visible, in.toVM())
	}
	return visible, nil
}

// ParseList reads the output of `limactl list --json`: one object per line.
func ParseList(out []byte) ([]Instance, error) {
	var list []Instance
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var inst Instance
		if err := json.Unmarshal(line, &inst); err != nil {
			return nil, fmt.Errorf("cannot read limactl list output: %w", err)
		}
		list = append(list, inst)
	}
	return list, sc.Err()
}

// CreateBase renders the pool's Lima template and creates the base instance.
func (l *Limactl) CreateBase(ctx context.Context, name string, spec vm.BaseSpec) error {
	tmpl, _, err := vmspec.Base(spec.Config, spec.Pool)
	if err != nil {
		return err
	}
	return l.Create(ctx, name, tmpl)
}

// Create writes the template to a file and creates the instance from it.
func (l *Limactl) Create(ctx context.Context, name string, template []byte) error {
	dir, err := os.MkdirTemp("", "packmule-lima-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, name+".yaml")
	if err := os.WriteFile(path, template, 0o600); err != nil {
		return err
	}
	return l.run(ctx, "creating VM "+name, "create", "--tty=false", "--name", name, path)
}

func (l *Limactl) tryLock(lockName, busyMsg string) (*state.Lock, error) {
	store, err := state.Open(l.StateDir)
	if err != nil {
		return nil, err
	}
	// Store.Locked, as in packmule status or the agent's memory reason,
	// holds a shared lock for a moment: try again before saying another
	// command holds it.
	for try := 0; ; try++ {
		lock, ok, err := store.TryLock(lockName)
		if err != nil {
			return nil, err
		}
		if ok {
			return lock, nil
		}
		if try == lockTries-1 {
			return nil, errors.New(busyMsg)
		}
		time.Sleep(lockRetry)
	}
}

// lockTries and lockRetry bound how long tryLock waits for a probe to end.
const (
	lockTries = 5
	lockRetry = 20 * time.Millisecond
)

// Clone copies a stopped base instance and applies pool VM settings.
func (l *Limactl) Clone(ctx context.Context, from, to string, spec vm.CloneSpec) error {
	sets, err := vmspec.CloneSets(spec.Pool, spec.N)
	if err != nil {
		return err
	}
	lock, err := l.tryLock("clone-"+to, "already cloning "+to)
	if err != nil {
		return err
	}
	defer lock.Release()
	args := []string{"clone", "--tty=false"}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	args = append(args, from, to)
	return l.run(ctx, "cloning VM "+from+" to "+to, args...)
}

// Start boots the instance and waits until its readiness probes pass.
func (l *Limactl) Start(ctx context.Context, name string) error {
	if l.StateDir != "" {
		// `packmule status` reads this lock to show the VM as starting:
		// Lima reports a VM that is still booting as Broken.
		lock, err := l.tryLock(StartLock(name), "already starting "+name)
		if err != nil {
			return err
		}
		defer lock.Release()
	}
	args := []string{"start", "--tty=false"}
	if l.StartTimeout != "" {
		args = append(args, "--timeout", l.StartTimeout)
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go l.watchProbes(wctx, name)
	// The guest writes this boot's console output after the current end of
	// each serial log.
	dir := filepath.Join(l.Home, name)
	offs := logOffsets(dir)
	sctx, stop := context.WithCancel(ctx)
	defer stop()
	boot := make(chan string, 1)
	go func() {
		line := watchBoot(wctx, dir, offs)
		if line != "" {
			stop()
		}
		boot <- line
	}()
	var extraEnv []string
	if !balloonDisabled.Load() {
		if kv := qemuBalloonEnv(runtime.GOOS, runtime.GOARCH, os.Getenv, QEMUBalloonSupported); kv != "" {
			extraEnv = []string{kv}
		}
	}
	startArgs := append(args, name)
	err := l.runWithEnv(sctx, extraEnv, "starting VM "+name, startArgs...)
	if err != nil && len(extraEnv) > 0 && ctx.Err() == nil && isBalloonStartError(err) {
		balloonDisabled.Store(true)
		fmt.Fprintf(l.logw(), "packmule: starting %s with virtio-balloon failed (%v); retrying without virtio-balloon injection\n", name, err)
		err = l.runWithEnv(sctx, nil, "starting VM "+name, startArgs...)
	}
	cancel()
	// A start that ended well wins over a marker seen at the same time.
	if line := <-boot; line != "" && err != nil {
		return &BootError{VM: name, Line: line}
	}
	return err
}

// StartLock is the name of the state lock that Start holds.
func StartLock(name string) string { return vm.StartLock(name) }

// Stop shuts the instance down.
func (l *Limactl) Stop(ctx context.Context, name string) error {
	return l.run(ctx, "stopping VM "+name, "stop", "--tty=false", name)
}

// ForceStop stops the instance's processes without a clean shutdown.
func (l *Limactl) ForceStop(ctx context.Context, name string) error {
	return l.run(ctx, "stopping VM "+name+" with --force", "stop", "--tty=false", "--force", name)
}

// keepLogs is how many folders of saved logs SaveLogs keeps.
const keepLogs = 5

// SaveLogs copies lima.yaml and the host agent and serial logs of the VM to
// <state_dir>/broken/<vm>-<time>, and keeps the newest keepLogs folders.
func (l *Limactl) SaveLogs(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if l.StateDir == "" || l.Home == "" {
		return "", nil
	}
	src := filepath.Join(l.Home, name)
	files, _ := filepath.Glob(filepath.Join(src, "serial*.log"))
	files = append(files, filepath.Join(src, "lima.yaml"), filepath.Join(src, "ha.stderr.log"), filepath.Join(src, "ha.stdout.log"))
	root := filepath.Join(l.StateDir, "broken")
	dst := filepath.Join(root, name+"-"+time.Now().UTC().Format("20060102T150405Z"))
	saved := 0
	for _, f := range files {
		in, err := os.Open(f)
		if err != nil {
			continue
		}
		err = os.MkdirAll(dst, 0o700)
		var out *os.File
		if err == nil {
			out, err = os.OpenFile(filepath.Join(dst, filepath.Base(f)), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		}
		if err == nil {
			_, err = io.Copy(out, in)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
		}
		in.Close()
		if err != nil {
			return "", err
		}
		saved++
	}
	if saved == 0 {
		return "", nil
	}
	// The names sort by time within a VM; sort all by modification time.
	entries, err := os.ReadDir(root)
	if err == nil && len(entries) > keepLogs {
		sort.Slice(entries, func(i, j int) bool {
			a, _ := entries[i].Info()
			b, _ := entries[j].Info()
			return a != nil && b != nil && a.ModTime().After(b.ModTime())
		})
		for _, e := range entries[keepLogs:] {
			os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
	return dst, nil
}

// Delete removes the instance and its disk, stopping it first.
func (l *Limactl) Delete(ctx context.Context, name string) error {
	return l.run(ctx, "deleting VM "+name, "delete", "--tty=false", "--force", name)
}

// InteractiveShell runs an interactive shell or command in the Lima VM.
func (l *Limactl) InteractiveShell(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmdArgs := []string{"shell", "--workdir", "/", name}
	if len(args) > 0 {
		cmdArgs = append(cmdArgs, "--")
		cmdArgs = append(cmdArgs, args...)
	}
	c := l.cmd(ctx, cmdArgs...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// Shell runs a command in the instance.
func (l *Limactl) Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error) {
	full := append([]string{"shell", "--workdir", "/", name, "--"}, args...)
	c := l.cmd(ctx, full...)
	c.Stdin = stdin
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 2000 {
			msg = msg[len(msg)-2000:]
		}
		return stdout.Bytes(), &ShellError{VM: name, Err: err, Stderr: msg, Code: exitCode(err)}
	}
	return stdout.Bytes(), nil
}

// TrustHostKey adds pub to the known_hosts file in which Lima 2.3 and later
// pin the host key that the VM showed on its first boot. A build box replaces
// that key with its own, so clients can pin a stable key; without this, Lima
// refuses every later connection.
//
// Lima pins the first key of the file: when it starts the VM, it rewrites the
// file with that key only and refuses a VM that shows another one. So once the
// VM holds pub, pin moves pub to the first line. Without pin, pub is added at
// the end, which ssh accepts but Lima ignores. Older Lima has no such file and
// needs nothing.
func (l *Limactl) TrustHostKey(name, pub string, pin bool) error {
	fields := strings.Fields(pub)
	if len(fields) < 2 {
		return fmt.Errorf("host key %q is not valid", pub)
	}
	path := filepath.Join(l.Home, name, "ssh.known_hosts")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	ours := fmt.Sprintf("lima-%s %s %s", name, fields[0], fields[1])
	var others []string
	first, present := -1, false
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) >= 3 && f[1] == fields[0] && f[2] == fields[1] {
			present = true
			if first < 0 {
				first = len(others)
			}
			continue
		}
		others = append(others, line)
	}
	var lines []string
	switch {
	case pin && present && first == 0:
		return nil
	case pin:
		lines = append([]string{ours}, others...)
	case present:
		return nil
	default:
		lines = append(others, ours)
	}
	tmp := path + ".packmule"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ShellError is a command in a VM that failed.
type ShellError = vm.ShellError

func exitCode(err error) int {
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

// tailBuffer keeps the last lines written to it, for error messages.
type tailBuffer struct{ buf []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 8192 {
		t.buf = t.buf[len(t.buf)-8192:]
	}
	return len(p), nil
}

// Summary returns the last few lines that look like errors.
func (t *tailBuffer) Summary() string {
	lines := strings.Split(strings.TrimSpace(string(t.buf)), "\n")
	var keep []string
	for _, ln := range lines {
		if strings.Contains(ln, "level=error") || strings.Contains(ln, "level=fatal") || strings.Contains(ln, "error") {
			keep = append(keep, strings.TrimSpace(ln))
		}
	}
	if len(keep) == 0 && len(lines) > 0 {
		keep = lines[max(0, len(lines)-3):]
	}
	if len(keep) > 5 {
		keep = keep[len(keep)-5:]
	}
	if len(keep) == 0 {
		return ""
	}
	return "\n    " + strings.Join(keep, "\n    ")
}

// MajorVersion returns the major number of a version such as "2.3.1".
func MajorVersion(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(strings.TrimPrefix(v, "v"), ".", 2)[0])
	return n
}
