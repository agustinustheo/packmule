// Package lima drives Lima through the limactl command (and direct SSH over
// Lima's persistent mux for fast guest commands).
package lima

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

const (
	StatusRunning = vm.StatusRunning
	StatusStopped = vm.StatusStopped
	StatusBroken  = vm.StatusBroken
	keepLogs      = 5
)

// Instance is one Lima VM as limactl lists it.
type Instance struct {
	Name      string            `json:"name"`
	Status    string            `json:"status"`
	CPUs      int               `json:"cpus"`
	Memory    int64             `json:"memory"`
	DriverPID int               `json:"driverPID"`
	VMType    string            `json:"vmType"`
	Param     map[string]string `json:"param"`
	Config    struct {
		Param map[string]string `json:"param"`
	} `json:"config"`
}

func (i Instance) Params() map[string]string {
	if len(i.Config.Param) > 0 {
		return i.Config.Param
	}
	if i.Param == nil {
		return map[string]string{}
	}
	return i.Param
}

func (i Instance) toVM() vm.Instance {
	return vm.Instance{
		Name: i.Name, Status: i.Status, CPUs: i.CPUs, Memory: i.Memory,
		DriverPID: i.DriverPID, VMType: i.VMType, TracksRSS: i.VMType == "qemu",
		Metadata: maps.Clone(i.Params()),
	}
}

// Limactl runs the real limactl binary.
type Limactl struct {
	StateDir, Home, Owner, Path, StartTimeout string
	Log                                       io.Writer
}

var (
	_ vm.Driver           = (*Limactl)(nil)
	_ vm.BalloonProber    = (*Limactl)(nil)
	_ vm.HostKeyTruster   = (*Limactl)(nil)
	_ vm.DiskUnlocker     = (*Limactl)(nil)
	_ vm.LiveDiskIOPoller = (*Limactl)(nil)
)

func (l *Limactl) Name() string               { return "lima" }
func (l *Limactl) PollsDiskIODuringStart() bool { return true }
func (l *Limactl) SpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	_, hash, err := vmspec.Base(cfg, pool)
	return hash, err
}

func (l *Limactl) cmd(ctx context.Context, args ...string) *exec.Cmd {
	return l.cmdWithEnv(ctx, nil, args...)
}

func (l *Limactl) cmdWithEnv(ctx context.Context, extraEnv []string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, l.Path, args...)
	c.Env = append(append(os.Environ(), "LIMA_HOME="+l.Home, "LIMA_SHELLENV_BLOCK=*"), extraEnv...)
	c.Dir = os.TempDir()
	return c
}

func (l *Limactl) logw() io.Writer {
	if l.Log == nil {
		return io.Discard
	}
	return l.Log
}

var waitDelay = 5 * time.Second

func (l *Limactl) run(ctx context.Context, what string, args ...string) error {
	return l.runWithEnv(ctx, nil, what, args...)
}

func (l *Limactl) runWithEnv(ctx context.Context, extraEnv []string, what string, args ...string) error {
	c := l.cmdWithEnv(ctx, extraEnv, args...)
	var tail tailBuffer
	w := io.MultiWriter(l.logw(), &tail)
	c.Stdout, c.Stderr = w, w
	c.WaitDelay = waitDelay
	if err := c.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("%s failed: %v%s", what, err, tail.Summary())
	}
	return nil
}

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

func (l *Limactl) List(ctx context.Context) ([]vm.Instance, error) { return l.list(ctx, true) }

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
		if _, _, ok := vmspec.ParseVMName(in.Name); ok && in.Status == StatusBroken && owner == "" && l.StateDir != "" {
			cloning, err := (&state.Store{Dir: l.StateDir}).Locked("clone-" + in.Name)
			if err != nil {
				return nil, err
			}
			if cloning {
				continue
			}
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

func parseJSONLines[T any](out []byte, what string) ([]T, error) {
	var list []T
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var item T
		if err := json.Unmarshal(line, &item); err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", what, err)
		}
		list = append(list, item)
	}
	return list, sc.Err()
}

func ParseList(out []byte) ([]Instance, error) {
	return parseJSONLines[Instance](out, "limactl list output")
}

func (l *Limactl) CreateBase(ctx context.Context, name string, spec vm.BaseSpec) error {
	tmpl, _, err := vmspec.Base(spec.Config, spec.Pool)
	if err != nil {
		return err
	}
	return l.Create(ctx, name, tmpl)
}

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
	st, err := state.Open(l.StateDir)
	if err != nil {
		return nil, err
	}
	return st.TryLockRetry(lockName, busyMsg)
}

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

func (l *Limactl) Start(ctx context.Context, name string) error {
	if l.StateDir != "" {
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
	if line := <-boot; line != "" && err != nil {
		return &BootError{VM: name, Line: line}
	}
	return err
}

func StartLock(name string) string { return vm.StartLock(name) }

func (l *Limactl) Stop(ctx context.Context, name string) error {
	return l.run(ctx, "stopping VM "+name, "stop", "--tty=false", name)
}

func (l *Limactl) ForceStop(ctx context.Context, name string) error {
	return l.run(ctx, "stopping VM "+name+" with --force", "stop", "--tty=false", "--force", name)
}

func (l *Limactl) SaveLogs(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil || l.StateDir == "" || l.Home == "" {
		return "", err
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
	vm.PruneBrokenLogs(root, keepLogs)
	return dst, nil
}

func (l *Limactl) Delete(ctx context.Context, name string) error {
	return l.run(ctx, "deleting VM "+name, "delete", "--tty=false", "--force", name)
}

func (l *Limactl) InteractiveShell(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmdArgs := []string{"shell", "--workdir", "/", name}
	if len(args) > 0 {
		cmdArgs = append(append(cmdArgs, "--"), args...)
	}
	c := l.cmd(ctx, cmdArgs...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	err := c.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// Shell runs a command inside the VM. When Lima's ssh.config is present, it
// invokes ssh directly over Lima's persistent ControlMaster mux to skip the
// `limactl` binary startup and YAML parsing overhead on every 15s probe.
func (l *Limactl) Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error) {
	if l.Home != "" && filepath.Base(l.Path) == "limactl" {
		cfg := filepath.Join(l.Home, name, "ssh.config")
		if _, err := os.Stat(cfg); err == nil {
			var b strings.Builder
			b.WriteString("cd / && exec")
			for _, a := range args {
				b.WriteString(" '")
				b.WriteString(strings.ReplaceAll(a, "'", `'\''`))
				b.WriteByte('\'')
			}
			c := exec.CommandContext(ctx, "ssh", "-F", cfg, "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "LogLevel=ERROR", "lima-"+name, "--", b.String())
			c.Stdin = stdin
			var stdout, stderr bytes.Buffer
			c.Stdout, c.Stderr = &stdout, &stderr
			err := c.Run()
			if err == nil {
				return stdout.Bytes(), nil
			}
			if exitCode(err) != 255 {
				return stdout.Bytes(), shellErr(name, err, stderr.String())
			}
			// On SSH transport error (255), fall back to limactl shell if stdin is replayable/nil.
			if stdin != nil {
				return stdout.Bytes(), shellErr(name, err, stderr.String())
			}
		}
	}
	full := append([]string{"shell", "--workdir", "/", name, "--"}, args...)
	c := l.cmd(ctx, full...)
	c.Stdin = stdin
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return stdout.Bytes(), shellErr(name, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

func shellErr(name string, err error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if len(msg) > 2000 {
		msg = msg[len(msg)-2000:]
	}
	return &ShellError{VM: name, Err: err, Stderr: msg, Code: exitCode(err)}
}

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
	return state.WriteAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

type ShellError = vm.ShellError

func exitCode(err error) int {
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

type tailBuffer struct{ buf []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 8192 {
		t.buf = t.buf[len(t.buf)-8192:]
	}
	return len(p), nil
}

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

func MajorVersion(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(strings.TrimPrefix(v, "v"), ".", 2)[0])
	return n
}
