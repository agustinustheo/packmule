package fleet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/github"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	vmdrv "github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
	"gopkg.in/yaml.v3"
)

type fakeSlot struct {
	listener, worker, used, ran, clean, locked bool
	runnerID                                   int64
	// warm is the warm key of the slot's caches, "" when cold.
	warm string
}

type fakeVM struct {
	inst     vmdrv.Instance
	settings string
	paused   bool
	// pauseReason is the pause_reason setting of the last configure.
	pauseReason string
	slots       map[int]*fakeSlot
	kind        string
	nslots      int
	scripts     bool
	jobs        int
	// mute makes the guest not answer, as during a boot.
	mute bool
	// unready makes guest status report ready=0, as during provisioning.
	unready      bool
	disk         vmdrv.DiskState
	balloon      bool
	guestBalloon bool
}

type fakeLima struct {
	mu         sync.Mutex
	vms        map[string]*fakeVM
	disks      map[string]*vmdrv.Disk
	calls      []string
	failStart  map[string]bool
	failDelete map[string]bool
	failSlot   bool
	// failWarm makes slot-warm fail; warmIn is the input of the last one.
	failWarm bool
	warmIn   []byte
	// warmHold makes slot-warm act as on Lima: it ignores its context and
	// ends only when slot-warm-stop ends the script in the VM.
	warmHold    bool
	warmStarted chan struct{}
	warmStop    chan struct{}
	diskErr     error
	diskCalls   int
	// closedPorts holds the forwarded ports that refuse connections.
	closedPorts map[string]bool
	// bootFail makes the start of a VM fail as a guest that stops in the
	// initramfs does.
	bootFail map[string]bool
}

var (
	_ vmdrv.Driver         = (*fakeLima)(nil)
	_ vmdrv.BalloonProber  = (*fakeLima)(nil)
	_ vmdrv.HostKeyTruster = (*fakeLima)(nil)
	_ vmdrv.DiskUnlocker   = (*fakeLima)(nil)
)

func newFakeLima() *fakeLima {
	return &fakeLima{
		vms:         map[string]*fakeVM{},
		disks:       map[string]*vmdrv.Disk{},
		failStart:   map[string]bool{},
		failDelete:  map[string]bool{},
		closedPorts: map[string]bool{},
		bootFail:    map[string]bool{},
	}
}

func (f *fakeLima) Name() string { return "lima" }

func (f *fakeLima) SpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	_, hash, err := vmspec.Base(cfg, pool)
	return hash, err
}

func (f *fakeLima) InteractiveShell(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return 0, nil
}

func (f *fakeLima) dialPort(ctx context.Context, addr string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closedPorts[addr] {
		return fmt.Errorf("dial tcp %s: connect: %w", addr, syscall.ECONNREFUSED)
	}
	return nil
}

func (f *fakeLima) record(s string) { f.calls = append(f.calls, s) }

func (f *fakeLima) List(ctx context.Context) ([]vmdrv.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []vmdrv.Instance
	for _, vm := range f.vms {
		inst := vm.inst
		if inst.VMType == "qemu" {
			inst.TracksRSS = true
		}
		out = append(out, inst)
	}
	return out, nil
}

func (f *fakeLima) CreateBase(ctx context.Context, name string, spec vmdrv.BaseSpec) error {
	tmpl, _, err := vmspec.Base(spec.Config, spec.Pool)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create " + name)
	var doc struct {
		Param  map[string]string `yaml:"param"`
		Memory string            `yaml:"memory"`
	}
	if err := yaml.Unmarshal(tmpl, &doc); err != nil {
		return err
	}
	mem, _ := config.ParseSize(doc.Memory)
	f.vms[name] = &fakeVM{inst: vmdrv.Instance{Name: name, Status: vmdrv.StatusStopped, Memory: int64(mem), Metadata: doc.Param}, slots: map[int]*fakeSlot{}}
	return nil
}

func (f *fakeLima) Clone(ctx context.Context, from, to string, spec vmdrv.CloneSpec) error {
	sets, err := vmspec.CloneSets(spec.Pool, spec.N)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("clone " + from + " " + to)
	src, ok := f.vms[from]
	if !ok || src.inst.Status != vmdrv.StatusStopped {
		return fmt.Errorf("cannot clone %s", from)
	}
	inst := src.inst
	inst.Name = to
	params := map[string]string{}
	for k, v := range src.inst.Metadata {
		params[k] = v
	}
	prefix := ".param." + vmspec.ParamCacheDisk + " = "
	for _, s := range sets {
		if raw, ok := strings.CutPrefix(s, prefix); ok {
			if unq, err := strconv.Unquote(raw); err == nil {
				params[vmspec.ParamCacheDisk] = unq
			}
		}
	}
	inst.Metadata = params
	f.vms[to] = &fakeVM{inst: inst, slots: map[int]*fakeSlot{}}
	return nil
}

func (f *fakeLima) Start(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start " + name)
	if f.failStart[name] {
		return fmt.Errorf("boom")
	}
	vm := f.vms[name]
	if diskName := vm.inst.Meta(vmspec.ParamCacheDisk); diskName != "" {
		d, ok := f.disks[diskName]
		if !ok {
			return fmt.Errorf("disk %s does not exist", diskName)
		}
		if d.Instance != "" && d.Instance != name {
			return fmt.Errorf("disk %s is in use by %s", diskName, d.Instance)
		}
		d.Instance = name
	}
	vm.inst.Status = vmdrv.StatusRunning
	if f.bootFail[name] {
		// Lima still shows the VM as Running: QEMU runs the initramfs shell.
		return &vmdrv.BootError{VM: name, Line: "(initramfs) "}
	}
	return nil
}

func (f *fakeLima) Stop(ctx context.Context, name string) error { return f.stop("stop", name) }

func (f *fakeLima) ForceStop(ctx context.Context, name string) error {
	return f.stop("forcestop", name)
}

func (f *fakeLima) stop(verb, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(verb + " " + name)
	vm := f.vms[name]
	vm.inst.Status = vmdrv.StatusStopped
	if diskName := vm.inst.Meta(vmspec.ParamCacheDisk); diskName != "" {
		if d, ok := f.disks[diskName]; ok && d.Instance == name {
			d.Instance = ""
		}
	}
	for _, s := range vm.slots {
		s.listener, s.worker = false, false
	}
	return nil
}

func (f *fakeLima) Delete(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("delete " + name)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if f.failDelete[name] {
		return fmt.Errorf("cannot delete %s", name)
	}
	if vm, ok := f.vms[name]; ok {
		if diskName := vm.inst.Meta(vmspec.ParamCacheDisk); diskName != "" {
			if d, ok := f.disks[diskName]; ok && d.Instance == name {
				d.Instance = ""
			}
		}
	}
	delete(f.vms, name)
	return nil
}

func (f *fakeLima) PollsDiskIODuringStart() bool { return true }

func (f *fakeLima) SaveLogs(ctx context.Context, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("savelogs " + name)
	return "", nil
}

func (f *fakeLima) SetDiskIO(ctx context.Context, name string, lim diskio.Limits, priority string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diskCalls++
	vm, ok := f.vms[name]
	if !ok || vm.inst.Status != vmdrv.StatusRunning {
		return nil, fmt.Errorf("%s is not running", name)
	}
	if f.diskErr != nil {
		return nil, f.diskErr
	}
	var changed []string
	if vm.disk.Limits != lim {
		vm.disk.Limits = lim
		changed = append(changed, "caps")
	}
	if vm.disk.Priority != priority && (vm.disk.Priority != "" || priority != "normal") {
		vm.disk.Priority = priority
		changed = append(changed, "priority "+priority)
	}
	if len(changed) > 0 {
		f.record(fmt.Sprintf("diskio %s %v %s", name, lim, priority))
	}
	return changed, nil
}

func (f *fakeLima) DiskIO(ctx context.Context, name string) (vmdrv.DiskState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vm, ok := f.vms[name]; ok {
		return vm.disk, nil
	}
	return vmdrv.DiskState{}, nil
}

func (f *fakeLima) HasBalloon(name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vm, ok := f.vms[name]; ok {
		return vm.balloon, nil
	}
	return false, nil
}

func (f *fakeLima) Version(ctx context.Context) (string, error) { return "2.3.1", nil }

func (f *fakeLima) TrustHostKey(name, pub string, pin bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(fmt.Sprintf("trust %s %v", name, pin))
	return nil
}

func (f *fakeLima) ListDisks(ctx context.Context) ([]vmdrv.Disk, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []vmdrv.Disk
	for _, d := range f.disks {
		out = append(out, *d)
	}
	return out, nil
}

func (f *fakeLima) CreateDisk(ctx context.Context, name string, size config.Size) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(fmt.Sprintf("disk-create %s %s", name, size))
	f.disks[name] = &vmdrv.Disk{Name: name, Size: int64(size)}
	return nil
}

func (f *fakeLima) ResizeDisk(ctx context.Context, name string, size config.Size) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(fmt.Sprintf("disk-resize %s %s", name, size))
	d, ok := f.disks[name]
	if !ok {
		return fmt.Errorf("disk %s does not exist", name)
	}
	d.Size = int64(size)
	return nil
}

func (f *fakeLima) UnlockDisk(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("disk-unlock " + name)
	if d, ok := f.disks[name]; ok {
		d.Instance = ""
	}
	return nil
}

func (f *fakeLima) DeleteDisk(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("disk-delete " + name)
	delete(f.disks, name)
	return nil
}

func (f *fakeLima) Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error) {
	if len(args) > 3 && args[1] == guest.GuestPath && args[2] == "slot-warm" {
		f.mu.Lock()
		hold, started, stop := f.warmHold, f.warmStarted, f.warmStop
		if hold {
			f.record(fmt.Sprintf("slot-warm %s %s held", name, args[3]))
		}
		f.mu.Unlock()
		if hold {
			close(started)
			<-stop
			return nil, fmt.Errorf("the warm script of slot %s failed with exit code 137", args[3])
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	vm, ok := f.vms[name]
	if !ok || vm.inst.Status != vmdrv.StatusRunning || vm.mute {
		return nil, fmt.Errorf("%s is not running", name)
	}
	cmd := strings.Join(args, " ")
	switch {
	case cmd == "sudo bash -s":
		vm.scripts = true
		return []byte("installed\n"), nil
	case !vm.scripts:
		return nil, &vmdrv.ShellError{VM: name, Code: 1, Stderr: "sudo: packmule-guest: command not found"}
	case cmd == "sudo "+guest.GuestPath+" drop-caches":
		f.record("drop-caches " + name)
		return []byte("dropped\n"), nil
	case cmd == "sudo "+guest.GuestPath+" drop-caches --busy":
		f.record("drop-caches-busy " + name)
		return []byte("reclaimed\n"), nil
	case cmd == "sudo "+guest.GuestPath+" version":
		f.record("version " + name)
		return []byte(guest.Version + "\n"), nil
	case strings.HasPrefix(cmd, "sudo "+guest.GuestPath+" configure "):
		in, _ := io.ReadAll(stdin)
		vm.settings = args[len(args)-1]
		vm.pauseReason = ""
		for _, line := range strings.Split(string(in), "\n") {
			k, v, _ := strings.Cut(line, " ")
			dec := decode(v)
			switch k {
			case "kind":
				vm.kind = dec
			case "slots":
				vm.nslots, _ = strconv.Atoi(dec)
			case "paused":
				vm.paused = dec == "1"
			case "pause_reason":
				vm.pauseReason = dec
			}
		}
		f.record("configure " + name)
		return []byte("configured\n"), nil
	case cmd == "sudo "+guest.GuestPath+" status":
		var b strings.Builder
		fmt.Fprintf(&b, "kind=%s slots=%d paused=%s ready=%s runner_version=2.330.0 version=%s settings=%s balloon=%s\n", vm.kind, vm.nslots, b01(vm.paused), b01(!vm.unready), guest.Version, vm.settings, b01(vm.guestBalloon))
		if vm.kind == "buildbox" {
			fmt.Fprintf(&b, "jobs=%d\n", vm.jobs)
		} else {
			for i := 1; i <= vm.nslots; i++ {
				s := vm.slots[i]
				if s == nil {
					s = &fakeSlot{}
				}
				warm := s.warm
				if warm == "" {
					warm = "none"
				}
				fmt.Fprintf(&b, "slot=%d listener=%s worker=%s used=%s ran=%s clean=%s locked=%s runner_id=%d started=0 warm=%s\n", i, b01(s.listener), b01(s.worker), b01(s.used), b01(s.ran), b01(s.clean), b01(s.locked), s.runnerID, warm)
			}
		}
		return []byte(b.String()), nil
	case strings.HasPrefix(cmd, "sudo "+guest.GuestPath+" slot-start "):
		in, _ := io.ReadAll(stdin)
		if f.failSlot {
			return nil, fmt.Errorf("the runner did not start")
		}
		if !strings.HasPrefix(string(in), "JIT-") {
			return nil, fmt.Errorf("bad jit %q", in)
		}
		n, _ := strconv.Atoi(args[3])
		id, _ := strconv.ParseInt(args[4], 10, 64)
		warm := ""
		if s := vm.slots[n]; s != nil {
			warm = s.warm
		}
		vm.slots[n] = &fakeSlot{listener: true, used: true, runnerID: id, warm: warm}
		f.record(fmt.Sprintf("slot-start %s %d", name, n))
		return []byte("started\n"), nil
	case strings.HasPrefix(cmd, "sudo "+guest.GuestPath+" slot-clean "):
		n, _ := strconv.Atoi(args[3])
		if s := vm.slots[n]; s != nil && (s.listener || s.worker) {
			return nil, fmt.Errorf("the runner of slot %d still runs", n)
		}
		warm := ""
		if s := vm.slots[n]; s != nil {
			warm = s.warm
		}
		vm.slots[n] = &fakeSlot{clean: true, warm: warm}
		f.record(fmt.Sprintf("slot-clean %s %d", name, n))
		return []byte("cleaned\n"), nil
	case strings.HasPrefix(cmd, "sudo "+guest.GuestPath+" slot-warm-stop "):
		f.record(fmt.Sprintf("slot-warm-stop %s %s", name, args[3]))
		if f.warmHold {
			f.warmHold = false
			close(f.warmStop)
		}
		return []byte("stopped\n"), nil
	case strings.HasPrefix(cmd, "sudo "+guest.GuestPath+" slot-seed "):
		n, _ := strconv.Atoi(args[3])
		f.record(fmt.Sprintf("slot-seed %s %d from=%s", name, n, args[4]))
		return []byte("seeded\n"), nil
	case strings.HasPrefix(cmd, "sudo "+guest.GuestPath+" slot-warm "):
		n, _ := strconv.Atoi(args[3])
		f.warmIn, _ = io.ReadAll(stdin)
		f.record(fmt.Sprintf("slot-warm %s %d seed=%s", name, n, args[5]))
		if s := vm.slots[n]; s != nil && (s.listener || s.worker) {
			return nil, fmt.Errorf("the runner of slot %d still runs", n)
		}
		warm := ""
		if s := vm.slots[n]; s != nil {
			warm = s.warm
		}
		if f.failWarm {
			vm.slots[n] = &fakeSlot{clean: true, warm: warm}
			return nil, fmt.Errorf("the warm script of slot %d failed with exit code 1", n)
		}
		vm.slots[n] = &fakeSlot{clean: true, warm: args[4]}
		return []byte("warmed\n"), nil
	case strings.HasPrefix(cmd, "sudo "+guest.GuestPath+" slot-stop "):
		n, _ := strconv.Atoi(args[3])
		delete(vm.slots, n)
		f.record(fmt.Sprintf("slot-stop %s %d", name, n))
		return []byte("stopped\n"), nil
	}
	return nil, fmt.Errorf("fake lima: unknown command %q", cmd)
}

func decode(v string) string {
	b, _ := base64Decode(v)
	return string(b)
}

func b01(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

type fakeGitHub struct {
	mu          sync.Mutex
	nextID      int64
	jits        []string
	jitLabels   [][]string
	deleted     []int64
	deleteErr   map[int64]error
	queued      []github.Job
	queuedCalls int
	public      bool
	runners     []github.Runner
	// files are the files of the default branch, for runner.warm.
	files     map[string]string
	shaCalls  int
	blobCalls int
}

func (g *fakeGitHub) FileSHAs(ctx context.Context, repo string, paths []string) (map[string]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.shaCalls++
	out := map[string]string{}
	for _, p := range paths {
		if body, ok := g.files[p]; ok {
			out[p] = fmt.Sprintf("%x", sha256.Sum256([]byte(body)))[:40]
		}
	}
	return out, nil
}

func (g *fakeGitHub) Blob(ctx context.Context, repo, sha string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blobCalls++
	for _, body := range g.files {
		if fmt.Sprintf("%x", sha256.Sum256([]byte(body)))[:40] == sha {
			return []byte(body), nil
		}
	}
	return nil, fmt.Errorf("no blob %s", sha)
}

func (g *fakeGitHub) GenerateJITConfig(ctx context.Context, scope, name string, labels []string, group int, wf string) (*github.JITConfig, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nextID++
	g.jits = append(g.jits, name)
	g.jitLabels = append(g.jitLabels, append([]string(nil), labels...))
	return &github.JITConfig{Runner: github.Runner{ID: g.nextID, Name: name}, EncodedJITConfig: "JIT-" + name}, nil
}
func (g *fakeGitHub) GetRunner(ctx context.Context, scope string, id int64) (github.Runner, error) {
	rs, _ := g.ListRunners(ctx, scope)
	for _, r := range rs {
		if r.ID == id {
			return r, nil
		}
	}
	return github.Runner{}, &github.APIError{Status: 404}
}
func (g *fakeGitHub) ListRunners(ctx context.Context, scope string) ([]github.Runner, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]github.Runner(nil), g.runners...), nil
}
func (g *fakeGitHub) DeleteRunner(ctx context.Context, scope string, id int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.deleteErr[id]; err != nil {
		return err
	}
	g.deleted = append(g.deleted, id)
	return nil
}
func (g *fakeGitHub) QueuedJobs(ctx context.Context, repo string, maxRuns int) ([]github.Job, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.queuedCalls++
	return g.queued, nil
}
func (g *fakeGitHub) Repo(ctx context.Context, repo string) (*github.Repository, error) {
	return &github.Repository{Private: !g.public}, nil
}
func (g *fakeGitHub) LatestRunnerVersion(ctx context.Context) (string, error) { return "2.330.0", nil }

type fixedLoad struct{ load hostload.Load }

func (f fixedLoad) Sample(context.Context, []int) (hostload.Load, error) { return f.load, nil }

func (f fixedLoad) SampleMemory(context.Context) (hostload.Load, error) { return f.load, nil }

var plenty = hostload.Load{CPUPercent: 5, MemAvailable: int64(32 * config.GiB)}

func newManager(t *testing.T, yml string) (*Manager, *fakeLima, *fakeGitHub, *bytes.Buffer) {
	t.Helper()
	cfg, err := config.Parse([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fl, gh := newFakeLima(), &fakeGitHub{}
	var logs bytes.Buffer
	m := &Manager{Cfg: cfg, VM: fl, GH: gh, Store: st, Sampler: fixedLoad{plenty}, Log: log.New(&logs, "", 0), Wait: true, DialPort: fl.dialPort}
	return m, fl, gh, &logs
}

const runnerYAML = `
host: {name: host1}
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 2}
    slots: 2
    runner: {repo: acme/app, labels: [packmule]}
`

func pass(t *testing.T, m *Manager) *PassResult {
	t.Helper()
	res, err := m.Pass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestManagerBuildsBaseClonesAndFillsSlots(t *testing.T) {
	m, fl, gh, logs := newManager(t, runnerYAML)
	pass(t, m)
	want := []string{"create packmule-ci-base", "start packmule-ci-base", "stop packmule-ci-base", "clone packmule-ci-base packmule-ci-1", "start packmule-ci-1", "configure packmule-ci-1"}
	if strings.Join(fl.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls:\n%s\nwant:\n%s\nlog:\n%s", strings.Join(fl.calls, "\n"), strings.Join(want, "\n"), logs)
	}
	fl.calls = nil
	pass(t, m)
	if len(gh.jits) != 2 || !strings.HasPrefix(gh.jits[0], "host1-ci-1-1-") || !strings.HasPrefix(gh.jits[1], "host1-ci-1-2-") {
		t.Fatalf("registrations = %v\nlog:\n%s", gh.jits, logs)
	}
	fl.calls = nil
	pass(t, m)
	if len(fl.calls) != 0 || len(gh.jits) != 2 {
		t.Fatalf("a settled pool must do nothing, got %v and %v", fl.calls, gh.jits)
	}
}

func TestManagerReusesBaseForSecondVM(t *testing.T) {
	m, fl, gh, _ := newManager(t, runnerYAML)
	pass(t, m)
	pass(t, m)
	gh.queued = []github.Job{
		{Status: "queued", Labels: []string{"self-hosted", "packmule"}},
		{Status: "queued", Labels: []string{"self-hosted", "packmule"}},
		{Status: "queued", Labels: []string{"ubuntu-latest"}},
	}
	for _, s := range fl.vms["packmule-ci-1"].slots {
		s.worker = true
	}
	fl.calls = nil
	pass(t, m)
	joined := strings.Join(fl.calls, "|")
	if strings.Contains(joined, "create packmule-ci-base") || !strings.Contains(joined, "clone packmule-ci-base packmule-ci-2") {
		t.Fatalf("the second VM must come from the existing base: %v", fl.calls)
	}
}

func TestManagerRemovesRunnersBeforeStopping(t *testing.T) {
	m, fl, gh, logs := newManager(t, runnerYAML)
	pass(t, m)
	pass(t, m)
	zero := 0
	m.Store.SetOverrides(map[string]state.Override{"ci": {Min: &zero, Max: &zero}})
	fl.calls = nil
	pass(t, m)
	if len(gh.deleted) != 2 {
		t.Fatalf("both waiting runners must leave GitHub before the stop, deleted %v\nlog:\n%s", gh.deleted, logs)
	}
	if strings.Join(fl.calls, "|") != "stop packmule-ci-1" {
		t.Fatalf("calls = %v", fl.calls)
	}
}

func TestManagerRefusesPublicRepo(t *testing.T) {
	m, fl, gh, logs := newManager(t, runnerYAML)
	gh.public = true
	pass(t, m)
	pass(t, m)
	if len(gh.jits) != 0 {
		t.Fatalf("no runner may register for a public repo: %v", gh.jits)
	}
	if !strings.Contains(logs.String(), "acme/app is public") {
		t.Fatalf("the log must say why:\n%s", logs)
	}
	_ = fl
}

func TestManagerCleansUpFailedRunnerStart(t *testing.T) {
	m, fl, gh, logs := newManager(t, runnerYAML)
	pass(t, m)
	fl.failSlot = true
	pass(t, m)
	if len(gh.jits) != 2 || len(gh.deleted) != 2 {
		t.Fatalf("each registration whose runner failed must be deleted: jits %v deleted %v", gh.jits, gh.deleted)
	}
	if !strings.Contains(logs.String(), "cannot start the runner") {
		t.Fatalf("log:\n%s", logs)
	}
	gh.jits = nil
	pass(t, m)
	if len(gh.jits) != 0 {
		t.Fatalf("a failed slot waits before the next try, got %v", gh.jits)
	}
}

func TestManagerBaseFailureWaits(t *testing.T) {
	m, fl, _, logs := newManager(t, runnerYAML)
	fl.failStart["packmule-ci-base"] = true
	pass(t, m)
	if _, ok := fl.vms["packmule-ci-base"]; ok {
		t.Fatal("a base that failed to provision must be deleted")
	}
	fl.calls = nil
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "create") {
		t.Fatalf("the base build must wait 10 minutes after a failure: %v", fl.calls)
	}
	if !strings.Contains(logs.String(), "provisioning the base image failed") {
		t.Fatalf("log:\n%s", logs)
	}
}

func TestManagerReplacesOutdatedVM(t *testing.T) {
	m, fl, _, logs := newManager(t, runnerYAML)
	pass(t, m)
	m.Cfg.Pools[0].Packages = []string{"jq"}
	// The agent builds the new base in the background; the old VM keeps its
	// runners meanwhile.
	m.Wait = false
	fl.calls = nil
	pass(t, m)
	m.WaitIdle()
	joined := strings.Join(fl.calls, "|")
	var baseCalls []string
	for _, c := range fl.calls {
		if strings.Contains(c, "packmule-ci-base") {
			baseCalls = append(baseCalls, c)
		}
	}
	if strings.Join(baseCalls, "|") != "delete packmule-ci-base|create packmule-ci-base|start packmule-ci-base|stop packmule-ci-base" || strings.Contains(joined, "delete packmule-ci-1") {
		t.Fatalf("want the base rebuilt while packmule-ci-1 stays: %v\nlog:\n%s", fl.calls, logs)
	}
	fl.calls = nil
	pass(t, m)
	m.WaitIdle()
	joined = strings.Join(fl.calls, "|")
	for _, want := range []string{"delete packmule-ci-1", "clone packmule-ci-base packmule-ci-"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("calls lack %q: %v", want, fl.calls)
		}
	}
	if strings.Contains(joined, "create packmule-ci-base") {
		t.Fatalf("the base must be built once: %v", fl.calls)
	}
}

func TestUpReplacesOutdatedVMInOnePass(t *testing.T) {
	// packmule up (Wait) builds the base, then replaces the old VM at once,
	// so it does not end with the old VM in place.
	m, fl, _, _ := newManager(t, runnerYAML)
	pass(t, m)
	m.Cfg.Pools[0].Packages = []string{"jq"}
	fl.calls = nil
	pass(t, m)
	joined := strings.Join(fl.calls, "|")
	if !strings.Contains(joined, "create packmule-ci-base|start packmule-ci-base|stop packmule-ci-base|delete packmule-ci-1") {
		t.Fatalf("want the base built, then the old VM replaced: %v", fl.calls)
	}
}

func TestNoBackgroundBaseBuildWhileHostTakesNoWork(t *testing.T) {
	m, fl, _, logs := newManager(t, runnerYAML)
	pass(t, m)
	m.Cfg.Pools[0].Packages = []string{"jq"}
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 99, MemAvailable: int64(32 * config.GiB)}}
	fl.calls = nil
	pass(t, m)
	joined := strings.Join(fl.calls, "|")
	if strings.Contains(joined, "create packmule-ci-base") || strings.Contains(joined, "delete packmule-ci-1") {
		t.Fatalf("a busy host builds no base and keeps the old VM: %v\nlog:\n%s", fl.calls, logs)
	}
}

func TestBaseBuildDropsTheMarkerOfAnEarlierBuild(t *testing.T) {
	// A -> B -> A: the marker of the first A base must not make the new A
	// base look ready while it builds.
	m, fl, _, _ := newManager(t, runnerYAML)
	m.init()
	pool := &m.Cfg.Pools[0]
	_, spec, err := vmspec.Base(m.Cfg, pool)
	if err != nil {
		t.Fatal(err)
	}
	marker := m.baseMarker(pool.Name, spec)
	os.MkdirAll(filepath.Dir(marker), 0o700)
	os.WriteFile(marker, []byte("old\n"), 0o600)
	fl.failStart[vmspec.BaseName(pool.Name)] = true
	if err := m.ensureBase(context.Background(), pool); err == nil {
		t.Fatal("want the build to fail")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the old marker must be gone once a build starts: %v", err)
	}
}

func TestManagerReplacesOutdatedVMFirstWithoutMemory(t *testing.T) {
	// The only VM uses all of host.max_vm_memory: the new base needs its memory.
	m, fl, _, _ := newManager(t, strings.Replace(runnerYAML, "host: {name: host1}", "host: {name: host1, max_vm_memory: 4GiB}", 1))
	pass(t, m)
	m.Cfg.Pools[0].Packages = []string{"jq"}
	fl.calls = nil
	pass(t, m)
	joined := strings.Join(fl.calls, "|")
	if !strings.HasPrefix(joined, "delete packmule-ci-1") {
		t.Fatalf("with no memory for the build, the old VM goes first: %v", fl.calls)
	}
}

func TestManagerKeepsOutdatedVMWhileBaseFails(t *testing.T) {
	m, fl, _, logs := newManager(t, runnerYAML)
	pass(t, m)
	m.Cfg.Pools[0].Packages = []string{"jq"}
	fl.failStart["packmule-ci-base"] = true
	fl.calls = nil
	pass(t, m)
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "delete packmule-ci-1") {
		t.Fatalf("a VM of the old config must keep taking jobs while the new base fails: %v\nlog:\n%s", fl.calls, logs)
	}
}

func TestManagerPausesBuildboxWhenHostBusy(t *testing.T) {
	m, fl, _, _ := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	pass(t, m)
	if fl.vms["packmule-build-1"].paused {
		t.Fatal("a build box on a free host must not be paused")
	}
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 99, MemAvailable: int64(32 * config.GiB)}}
	pass(t, m)
	if !fl.vms["packmule-build-1"].paused {
		t.Fatal("a busy host must pause its build boxes")
	}
	if got := fl.vms["packmule-build-1"].pauseReason; got != "high CPU use" {
		t.Fatalf("the build box must learn why its host takes no new work, got %q", got)
	}
	m.Sampler = fixedLoad{plenty}
	pass(t, m)
	if fl.vms["packmule-build-1"].paused {
		t.Fatal("the pause must end when the host is free again")
	}
}

func TestManagerPrunesOfflineRunners(t *testing.T) {
	m, _, gh, _ := newManager(t, runnerYAML)
	old := time.Now().Add(-time.Hour).Unix()
	gh.runners = []github.Runner{
		{ID: 1, Name: fmt.Sprintf("host1-ci-1-1-%d", old), Status: "offline"},
		{ID: 2, Name: fmt.Sprintf("host1-ci-1-2-%d", time.Now().Unix()), Status: "offline"},
		{ID: 3, Name: fmt.Sprintf("host1-ci-1-1-%d", old), Status: "online"},
		{ID: 4, Name: fmt.Sprintf("other-ci-1-1-%d", old), Status: "offline"},
	}
	pass(t, m)
	if len(gh.deleted) != 1 || gh.deleted[0] != 1 {
		t.Fatalf("only the old offline runner of this host goes, deleted %v", gh.deleted)
	}
	_ = vmspec.Prefix
}

func base64Decode(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

func TestManagerBuildboxSlotsWhenActive(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1, stop_vms_when_busy: true}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 2
    slots_when_active: 1
  - name: other
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 2
    buildbox: {port: 2400}
`)
	// idle_seconds is macOS only in the config check; the logic is the same.
	m.Cfg.Host.IdleSeconds = 600
	idle := hostload.Load{CPUPercent: 5, MemAvailable: int64(32 * config.GiB), UserIdle: time.Hour, IdleKnown: true}
	active := idle
	active.UserIdle = time.Second
	m.Sampler = fixedLoad{idle}
	pass(t, m)
	b, o := fl.vms["packmule-build-1"], fl.vms["packmule-other-1"]
	if b.paused || b.nslots != 2 {
		t.Fatalf("idle host: paused %v slots %d", b.paused, b.nslots)
	}
	m.Sampler = fixedLoad{active}
	pass(t, m)
	if b.paused || b.nslots != 1 || b.inst.Status != vmdrv.StatusRunning {
		t.Fatalf("owner active: build must keep 1 slot running, paused %v slots %d status %s\n%s", b.paused, b.nslots, b.inst.Status, logs)
	}
	if o.inst.Status == vmdrv.StatusRunning && !o.paused {
		t.Fatalf("owner active: a pool without slots_when_active takes no new jobs")
	}
	rep, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p := rep.Pools[0]; p.Name != "build" || p.Running != 1 || p.Capacity != 1 {
		t.Fatalf("owner active: status must count the 1 slot the VM takes: %+v", p)
	}
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 99, MemAvailable: int64(32 * config.GiB), UserIdle: time.Second, IdleKnown: true}}
	pass(t, m)
	if b.inst.Status == vmdrv.StatusRunning && !b.paused {
		t.Fatal("a CPU limit must still stop new jobs, even with slots_when_active")
	}
	m.Sampler = fixedLoad{idle}
	pass(t, m)
	pass(t, m)
	b = fl.vms["packmule-build-1"]
	if b.paused || b.nslots != 2 {
		t.Fatalf("idle again: paused %v slots %d\n%s", b.paused, b.nslots, logs)
	}
}

func TestManagerAWDLOffWhileBusy(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	// awdl_off_while_busy is macOS only in the config check.
	m.Cfg.Host.AWDLOffWhileBusy = true
	var calls []bool
	fail := false
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	m.AWDL = func(ctx context.Context, up bool) error {
		if fail {
			return fmt.Errorf("sudo: a password is required")
		}
		calls = append(calls, up)
		return nil
	}
	pass(t, m)
	if len(calls) != 0 {
		t.Fatalf("no job runs, so awdl0 stays as it is: %v", calls)
	}
	fl.vms["packmule-build-1"].jobs = 1
	pass(t, m)
	pass(t, m)
	if fmt.Sprint(calls) != "[false]" {
		t.Fatalf("a job runs: want awdl0 down once, got %v\n%s", calls, logs)
	}
	fl.vms["packmule-build-1"].jobs = 0
	now = now.Add(time.Minute)
	pass(t, m)
	if fmt.Sprint(calls) != "[false]" {
		t.Fatalf("1 minute after the last job: awdl0 stays down, got %v", calls)
	}
	now = now.Add(2 * time.Minute)
	pass(t, m)
	if fmt.Sprint(calls) != "[false true]" {
		t.Fatalf("no job runs for 2 minutes: want awdl0 up again, got %v", calls)
	}
	m.RestoreAWDL(context.Background())
	if len(calls) != 2 {
		t.Fatal("RestoreAWDL must do nothing when awdl0 is already on")
	}
	fl.vms["packmule-build-1"].jobs = 1
	pass(t, m)
	m.RestoreAWDL(context.Background())
	if fmt.Sprint(calls) != "[false true false true]" {
		t.Fatalf("RestoreAWDL must turn awdl0 on again when the agent stops: %v", calls)
	}
	pass(t, m)
	m.Cfg.Host.AWDLOffWhileBusy = false
	pass(t, m)
	if fmt.Sprint(calls) != "[false true false true false true]" {
		t.Fatalf("awdl_off_while_busy turned off during a job: awdl0 must go on again, got %v", calls)
	}
	m.Cfg.Host.AWDLOffWhileBusy = true
	fail = true
	pass(t, m)
	pass(t, m)
	if n := strings.Count(logs.String(), "cannot turn AirDrop"); n != 1 {
		t.Fatalf("a missing sudoers rule must be logged once, got %d\n%s", n, logs)
	}
}

func TestManagerBrokenVM(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	pass(t, m)
	name := "packmule-build-1"
	acts := func() string {
		var out []string
		for _, c := range fl.calls {
			if f := strings.Fields(c); f[0] == "forcestop" || f[0] == "start" || f[0] == "savelogs" || f[0] == "delete" || f[0] == "clone" {
				out = append(out, c)
			}
		}
		return strings.Join(out, ",")
	}
	fl.vms[name].inst.Status = vmdrv.StatusBroken
	fl.calls = nil
	pass(t, m)
	now = now.Add(30 * time.Second)
	pass(t, m)
	if got := acts(); got != "" {
		t.Fatalf("Broken for 30s: nothing may happen yet, got %v\n%s", got, logs)
	}
	// It recovers after a stop and a start from its own disk.
	now = now.Add(30 * time.Second)
	pass(t, m)
	pass(t, m)
	if got := acts(); got != "forcestop "+name+",start "+name {
		t.Fatalf("Broken for a minute: stop and start it, got %v\n%s", got, logs)
	}
	// Broken again after it ran: it gets one more stop.
	pass(t, m)
	fl.calls = nil
	fl.vms[name].inst.Status = vmdrv.StatusBroken
	pass(t, m)
	now = now.Add(time.Minute)
	fl.failStart[name] = true
	pass(t, m)
	pass(t, m)
	// The start failed; Lima reports it as Broken again.
	fl.vms[name].inst.Status = vmdrv.StatusBroken
	pass(t, m)
	now = now.Add(time.Minute)
	pass(t, m)
	if got := acts(); !strings.HasPrefix(got, "forcestop "+name+",start "+name+",savelogs "+name+",delete "+name) {
		t.Fatalf("still Broken after a stop: save the logs and delete it, got %v\n%s", got, logs)
	}
}

// Lima can report Running before a restarted VM works. Only a guest that
// answers clears the one stop a Broken VM gets, so a VM that breaks on every
// boot is deleted.
func TestManagerBrokenVMThatNeverRecovers(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	pass(t, m)
	name := "packmule-build-1"
	vm := fl.vms[name]
	vm.inst.Status = vmdrv.StatusBroken
	pass(t, m)
	now = now.Add(time.Minute)
	vm.mute = true
	pass(t, m) // stop
	pass(t, m) // start
	pass(t, m) // Lima says Running, the guest does not answer
	vm.inst.Status = vmdrv.StatusBroken
	fl.calls = nil
	pass(t, m)
	now = now.Add(time.Minute)
	pass(t, m)
	if got := strings.Join(fl.calls, ","); !strings.Contains(got, "savelogs "+name+",delete "+name) {
		t.Fatalf("Broken again without having worked: delete it, got %v\n%s", got, logs)
	}
}

// packmule up has no agent to remember a Broken VM: it acts at once.
func TestForegroundActsOnBrokenVMAtOnce(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	pass(t, m)
	m.Foreground = true
	fl.vms["packmule-build-1"].inst.Status = vmdrv.StatusBroken
	fl.calls = nil
	pass(t, m)
	if got := strings.Join(fl.calls, ","); !strings.HasPrefix(got, "forcestop packmule-build-1") {
		t.Fatalf("foreground: stop the Broken VM at once, got %v\n%s", got, logs)
	}
}

// A delete that ends between the VM list and the plan still counts as a VM
// that is leaving, so the planner does not count it as healthy.
func TestActionEndedAfterTheListStillCounts(t *testing.T) {
	m, fl, _, _ := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	pass(t, m)
	insts, _ := fl.List(context.Background())
	pool, _ := m.Cfg.Pool("build")
	m.mu.Lock()
	m.listedInflight = map[string]string{"packmule-build-1": "delete"}
	m.mu.Unlock()
	views := m.observe(context.Background(), pool, insts, "", allow, false)
	if len(views) != 1 || !views[0].InFlight || !views[0].Leaving {
		t.Fatalf("want the VM in flight and leaving, got %+v", views)
	}
}

func TestStatusShowsStartingVM(t *testing.T) {
	m, fl, _, _ := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	pass(t, m)
	vm := fl.vms["packmule-build-1"]
	vm.inst.Status = vmdrv.StatusBroken
	status := func() string {
		rep, err := m.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return rep.Pools[0].VMs[0].Status
	}
	if got := status(); got != vmdrv.StatusBroken {
		t.Fatalf("a broken VM that nobody starts: %s", got)
	}
	lock, ok, err := m.Store.TryLock(vmdrv.StartLock("packmule-build-1"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer lock.Release()
	if got := status(); got != StatusStarting {
		t.Fatalf("a VM that limactl start boots: %s", got)
	}
}

func TestStatusShowsBaseImageBuild(t *testing.T) {
	m, _, _, _ := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	pass(t, m)
	base := func() string {
		rep, err := m.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return rep.Pools[0].Base
	}
	if got := base(); got != "ready" {
		t.Fatalf("a built base image: %s", got)
	}
	// The start of a base VM downloads the OS image while Lima still shows
	// it Stopped, then boots and provisions it.
	lock, ok, err := m.Store.TryLock(vmdrv.StartLock("packmule-build-base"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	if got := base(); got != "building" {
		t.Fatalf("a base image VM whose start runs: %s", got)
	}
	lock.Release()
	if got := base(); got != "ready" {
		t.Fatalf("after the start: %s", got)
	}
}

// A video or a call keeps the owner active, and the idle time starts again
// when it stops.
func TestManagerDisplayAwakeRestartsIdle(t *testing.T) {
	m, _, _, _ := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	m.Cfg.Host.IdleSeconds = 600 // macOS only in the config check
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	load := hostload.Load{CPUPercent: 5, MemAvailable: int64(32 * config.GiB), UserIdle: time.Hour, IdleKnown: true, DisplayAwake: true}
	m.Sampler = fixedLoad{load}
	if v, _ := m.verdict(context.Background(), nil); v.Allow || !v.UserActive {
		t.Fatalf("display awake: %+v", v)
	}
	load.DisplayAwake = false
	m.Sampler = fixedLoad{load}
	now = now.Add(5 * time.Minute)
	if v, _ := m.verdict(context.Background(), nil); v.Allow || !v.UserActive {
		t.Fatalf("5 minutes after the call ended, the 600s idle time has not passed: %+v", v)
	}
	now = now.Add(6 * time.Minute)
	if v, _ := m.verdict(context.Background(), nil); !v.Allow {
		t.Fatalf("11 minutes after the call ended: %+v", v)
	}
}

// stop_vms_when_busy waits 5 minutes of owner activity, but stops idle VMs
// at once when memory is low.
func TestManagerStopWhenBusyGrace(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1, stop_vms_when_busy: true}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	m.Cfg.Host.IdleSeconds = 600 // macOS only in the config check
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	idle := hostload.Load{CPUPercent: 5, MemAvailable: int64(32 * config.GiB), UserIdle: time.Hour, IdleKnown: true}
	m.Sampler = fixedLoad{idle}
	pass(t, m)
	vm := fl.vms["packmule-build-1"]
	active := idle
	active.UserIdle = time.Second
	m.Sampler = fixedLoad{active}
	pass(t, m)
	now = now.Add(4 * time.Minute)
	pass(t, m)
	if vm.inst.Status != vmdrv.StatusRunning {
		t.Fatalf("4 minutes of owner activity: the VM must keep running\n%s", logs)
	}
	now = now.Add(2 * time.Minute)
	pass(t, m)
	if vm.inst.Status == vmdrv.StatusRunning {
		t.Fatalf("6 minutes of owner activity: the idle VM must stop\n%s", logs)
	}
	m.Sampler = fixedLoad{idle}
	pass(t, m)
	pass(t, m)
	if vm = fl.vms["packmule-build-1"]; vm.inst.Status != vmdrv.StatusRunning {
		t.Fatalf("idle again: the VM must start\n%s", logs)
	}
	low := idle
	low.MemAvailable = int64(config.GiB)
	m.Sampler = fixedLoad{low}
	pass(t, m)
	if vm.inst.Status == vmdrv.StatusRunning {
		t.Fatalf("low memory: the idle VM must stop at once\n%s", logs)
	}
}

// One key press keeps the host busy for idle_seconds, but it is not 5 minutes
// of use: stop_vms_when_busy keeps the idle VMs running.
func TestManagerStopWhenBusyShortVisit(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1, stop_vms_when_busy: true}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	m.Cfg.Host.IdleSeconds = 600
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	load := hostload.Load{CPUPercent: 5, MemAvailable: int64(32 * config.GiB), UserIdle: time.Hour, IdleKnown: true}
	m.Sampler = fixedLoad{load}
	pass(t, m)
	vm := fl.vms["packmule-build-1"]
	touch := now
	for i := 0; i < 9; i++ {
		load.UserIdle = now.Sub(touch) + time.Second
		m.Sampler = fixedLoad{load}
		if v, _ := m.verdict(context.Background(), nil); v.Allow || !v.UserActive {
			t.Fatalf("%v after the key press the host must refuse work: %+v", now.Sub(touch), v)
		}
		pass(t, m)
		if vm.inst.Status != vmdrv.StatusRunning {
			t.Fatalf("%v after one key press: the idle VM must keep running\n%s", now.Sub(touch), logs)
		}
		now = now.Add(time.Minute)
	}
	// The owner comes back: the activity now spans more than 5 minutes.
	load.UserIdle = time.Second
	m.Sampler = fixedLoad{load}
	pass(t, m)
	if vm.inst.Status == vmdrv.StatusRunning {
		t.Fatalf("activity 9 minutes apart: the idle VM must stop\n%s", logs)
	}
}

func TestManagerObserveCachesPinnedKeysAndSkipsVersionCheck(t *testing.T) {
	m, fl, _, _ := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 3, max: 3}
`)
	pass(t, m)
	fl.calls = nil
	// Settled pass must not call TrustHostKey again for already-pinned VMs.
	pass(t, m)
	for _, c := range fl.calls {
		if strings.HasPrefix(c, "trust ") {
			t.Fatalf("already-pinned VM called TrustHostKey again: %v", fl.calls)
		}
	}
	// Changing settings (paused) when scripts are already current must skip `version`.
	fl.calls = nil
	m.Sampler = fixedLoad{hostload.Load{CPUPercent: 99, MemAvailable: int64(32 * config.GiB)}}
	pass(t, m)
	for _, c := range fl.calls {
		if strings.HasPrefix(c, "version ") {
			t.Fatalf("syncGuest ran redundant version check when observed version matched: %v", fl.calls)
		}
	}
}

// Lima writes known_hosts when it starts a VM, so the agent pins the build box
// key again after every start, even if it pinned it before.
func TestBuildboxKeyPinnedAfterStart(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	pass(t, m)
	pass(t, m)
	vm := fl.vms["packmule-build-1"]
	vm.inst.Status = vmdrv.StatusStopped
	fl.calls = nil
	pass(t, m)
	start, pinAfter := -1, false
	for i, c := range fl.calls {
		if c == "start packmule-build-1" {
			start = i
		}
		if start >= 0 && i > start && c == "trust packmule-build-1 true" {
			pinAfter = true
		}
	}
	if start < 0 || !pinAfter {
		t.Fatalf("want the key pinned after start, calls:\n%s\nlog:\n%s", strings.Join(fl.calls, "\n"), logs)
	}
}

func TestManagerCapsTheDisksOfRunningVMs(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host:
  name: host1
  disk_io: {read_bandwidth: 60M, write_bandwidth: 30M, read_iops: 1500}
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    disk_io: {write_iops: 600}
    runner: {repo: acme/app, labels: [packmule]}
`)
	pass(t, m)
	pass(t, m)
	pass(t, m)
	lim := diskio.Limits{ReadBps: 60 << 20, WriteBps: 30 << 20, ReadIOPS: 1500, WriteIOPS: 600}
	want := []string{
		fmt.Sprintf("diskio packmule-ci-base %v normal", lim),
		fmt.Sprintf("diskio packmule-ci-1 %v normal", lim),
	}
	var disk []string
	for _, c := range fl.calls {
		if strings.HasPrefix(c, "diskio") {
			disk = append(disk, c)
		}
	}
	// The base image VM and the VM get the caps when they start, once.
	if strings.Join(disk, "|") != strings.Join(want, "|") {
		t.Fatalf("disk calls %q, want %q\nlog:\n%s", disk, want, logs)
	}
	if !strings.Contains(logs.String(), "pool ci: packmule-ci-1: set caps") {
		t.Errorf("the change is logged:\n%s", logs)
	}

	diskErr := fmt.Errorf("disk caps unavailable on this VM")
	fl.diskErr = diskErr
	pass(t, m)
	pass(t, m)
	if n := strings.Count(logs.String(), "disk limits: "+diskErr.Error()); n != 1 {
		t.Errorf("the error is logged once, not %d times:\n%s", n, logs)
	}
}

func TestManagerLeavesDisksAloneWithoutDiskIO(t *testing.T) {
	m, fl, _, _ := newManager(t, runnerYAML)
	pass(t, m)
	pass(t, m)
	if fl.diskCalls != 0 {
		t.Fatalf("without disk_io the agent must not touch the VMs' disk limits, got %d calls", fl.diskCalls)
	}
}

// Lima can show a build box as Running while its forwarded port refuses
// connections. The agent waits portClosedAfter, then restarts the VM, and
// holds its place meanwhile, so no other VM replaces it.
func TestManagerRestartsBuildboxWithClosedPort(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 2}
    slots: 1
`)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	pass(t, m)
	name, addr := "packmule-build-1", "127.0.0.1:2222"
	fl.closedPorts[addr] = true
	fl.calls = nil
	acts := func() string {
		var out []string
		for _, c := range fl.calls {
			if f := strings.Fields(c); f[0] == "stop" || f[0] == "start" || f[0] == "clone" || f[0] == "delete" {
				out = append(out, c)
			}
		}
		return strings.Join(out, ",")
	}
	pass(t, m)
	rep, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := rep.Pools[0].VMs[0]; !v.PortClosed {
		t.Fatalf("status must show the closed port: %+v\n%s", v.VMView, logs)
	}
	now = now.Add(2 * time.Minute)
	pass(t, m)
	if got := acts(); got != "" {
		t.Fatalf("closed for 2 minutes: nothing may happen yet, got %v\n%s", got, logs)
	}
	// A job runs in it: it stays.
	fl.vms[name].jobs = 1
	now = now.Add(2 * time.Minute)
	pass(t, m)
	if got := acts(); got != "" {
		t.Fatalf("a job runs: leave it alone, got %v\n%s", got, logs)
	}
	fl.vms[name].jobs = 0
	pass(t, m)
	if got := acts(); got != "stop "+name+",start "+name {
		t.Fatalf("closed for 4 minutes: restart it in place, got %v\n%s", got, logs)
	}
	// The count starts again after the restart.
	fl.calls = nil
	pass(t, m)
	if got := acts(); got != "" {
		t.Fatalf("right after the restart: wait again, got %v\n%s", got, logs)
	}
	delete(fl.closedPorts, addr)
	pass(t, m)
	rep, err = m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := rep.Pools[0].VMs[0]; v.PortClosed {
		t.Fatalf("the port is open again: %+v", v.VMView)
	}
}

// A guest that stops in the initramfs is handled as a Broken VM: its logs are
// saved and it is stopped; when it stops booting again before it has worked,
// it is deleted and replaced.
func TestManagerBootFailureIsBroken(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`)
	name := "packmule-build-1"
	pass(t, m)
	fl.calls = nil
	fl.vms[name].inst.Status = vmdrv.StatusStopped
	fl.bootFail[name] = true
	pass(t, m)
	if got := strings.Join(fl.calls, ","); !strings.Contains(got, "start "+name+",savelogs "+name+",forcestop "+name) || strings.Contains(got, "delete") {
		t.Fatalf("first boot failure: save the logs and stop it, got %v\n%s", got, logs)
	}
	if st := fl.vms[name].inst.Status; st != vmdrv.StatusStopped {
		t.Fatalf("after a boot failure the VM must be stopped, is %s", st)
	}
	fl.calls = nil
	pass(t, m)
	if got := strings.Join(fl.calls, ","); !strings.Contains(got, "start "+name+",savelogs "+name+",forcestop "+name+",delete "+name) {
		t.Fatalf("second boot failure before it worked: delete it, got %v\n%s", got, logs)
	}
	delete(fl.bootFail, name)
	fl.calls = nil
	pass(t, m)
	if got := strings.Join(fl.calls, ","); !strings.Contains(got, "clone packmule-build-base "+name) {
		t.Fatalf("the deleted VM is replaced, got %v\n%s", got, logs)
	}
}

// Only a refused connection means a closed forward. A timeout, as when the
// listen address is down, says nothing about it.
func TestCheckPortCountsOnlyARefusedConnection(t *testing.T) {
	m, _, _, _ := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 1
`)
	m.init()
	pool := &m.Cfg.Pools[0]
	now := time.Now()
	m.DialPort = func(context.Context, string) error { return context.DeadlineExceeded }
	v := VMView{Name: "packmule-build-1"}
	m.checkPort(t.Context(), pool, &v, now, true)
	if v.PortClosed || len(m.portClosedAt) != 0 {
		t.Fatalf("a timeout counted as a closed port: %+v", v)
	}
	refuse := func(_ context.Context, addr string) error {
		return fmt.Errorf("dial tcp %s: connect: %w", addr, syscall.ECONNREFUSED)
	}
	m.DialPort = refuse
	m.checkPort(t.Context(), pool, &v, now, true)
	if !v.PortClosed {
		t.Fatalf("a refused connection must count as a closed port: %+v", v)
	}
	// No route to the host means a lost guest address only where Incus forwards
	// the port to the guest. On Lima it can mean that listen is down.
	m.DialPort = func(context.Context, string) error { return syscall.EHOSTUNREACH }
	for _, c := range []struct {
		backend, address string
		closed           bool
	}{{config.BackendLima, "", false}, {config.BackendIncus, "10.0.0.2", true}, {config.BackendIncus, "", true}} {
		m.Cfg.Host.Backend = c.backend
		v = VMView{Name: "packmule-build-1", Address: c.address}
		m.checkPort(t.Context(), pool, &v, now, true)
		if v.PortClosed != c.closed {
			t.Fatalf("no route to host, %+v: PortClosed = %v", c, v.PortClosed)
		}
	}
	m.Cfg.Host.Backend = config.BackendLima
	// A timeout between two refusals starts the count again.
	m.DialPort = func(context.Context, string) error { return context.DeadlineExceeded }
	m.checkPort(t.Context(), pool, &VMView{Name: v.Name}, now.Add(time.Minute), true)
	m.DialPort = refuse
	v = VMView{Name: "packmule-build-1"}
	m.checkPort(t.Context(), pool, &v, now.Add(5*time.Minute), true)
	if !v.PortClosed || v.PortClosedFor != 0 {
		t.Fatalf("refusals must be in a row: %+v", v)
	}
}

// A runner pool with cache_disk creates one persistent Lima disk per VM number,
// stops the running VM cleanly before deleting it on base-image replacement,
// and reattaches the same disk to the new VM without recreating it.
func TestManagerCacheDiskPersistsAcrossBaseUpdate(t *testing.T) {
	cfg1 := `
host: {name: host1}
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    slots: 2
    docker: true
    runner:
      repo: acme/app
      labels: [packmule]
      keep_cache: true
      cache_disk: 40GiB
`
	m, fl, _, logs := newManager(t, cfg1)
	pass(t, m)

	d, ok := fl.disks["ci-1"]
	if !ok || d.Size != int64(40*config.GiB) || d.Instance != "packmule-ci-1" {
		t.Fatalf("cache disk after initial start = %+v (ok=%v)\n%s", d, ok, logs)
	}
	if got := fl.vms["packmule-ci-1"].inst.Meta(vmspec.ParamCacheDisk); got != "ci-1" {
		t.Fatalf("VM cache disk param = %q, want ci-1", got)
	}
	if got := fl.vms["packmule-ci-base"].inst.Meta(vmspec.ParamCacheDisk); got != "" {
		t.Fatalf("base VM must not attach a cache disk, got %q", got)
	}

	// Base image change: rebuild base, stop old VM cleanly before delete, clone
	// new VM reusing the same cache disk (no second disk-create).
	fl.calls = nil
	m.Cfg.Pools[0].Packages = []string{"jq"}
	pass(t, m) // rebuilds base and deletes outdated idle VM
	pass(t, m) // creates replacement VM attaching the existing disk

	joined := strings.Join(fl.calls, "|")
	if strings.Contains(joined, "disk-create") {
		t.Fatalf("base update must reuse existing cache disk, not recreate it:\n%s\n%s", joined, logs)
	}
	stopIdx := strings.Index(joined, "stop packmule-ci-1")
	delIdx := strings.Index(joined, "delete packmule-ci-1")
	if stopIdx < 0 || delIdx < 0 || stopIdx > delIdx {
		t.Fatalf("running VM with cache disk must stop cleanly before delete:\n%s\n%s", joined, logs)
	}
	if d := fl.disks["ci-1"]; d == nil || d.Instance != "packmule-ci-1" {
		t.Fatalf("cache disk must be reattached to replacement VM: %+v", d)
	}

	// Growing cache_disk resizes the disk when the VM starts again.
	fl.calls = nil
	fl.vms["packmule-ci-1"].inst.Status = vmdrv.StatusStopped
	fl.disks["ci-1"].Instance = "packmule-ci-1" // simulate stale lock after crash
	m.Cfg.Pools[0].Runner.CacheDisk = 60 * config.GiB
	pass(t, m)
	joined = strings.Join(fl.calls, "|")
	if !strings.Contains(joined, "disk-unlock ci-1") || !strings.Contains(joined, "disk-resize ci-1 60GiB") {
		t.Fatalf("stale lock must unlock and larger size must resize before start:\n%s\n%s", joined, logs)
	}
	if fl.disks["ci-1"].Size != int64(60*config.GiB) {
		t.Fatalf("disk size = %d, want 60GiB", fl.disks["ci-1"].Size)
	}

	// Non-MiB-aligned sizes compare on MiB boundaries so resize does not repeat.
	fl.calls = nil
	frac, _ := config.ParseSize("60.3GiB")
	m.Cfg.Pools[0].Runner.CacheDisk = frac
	fl.disks["ci-1"].Size = frac.MiB() * int64(config.MiB)
	fl.vms["packmule-ci-1"].inst.Status = vmdrv.StatusStopped
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "disk-resize") {
		t.Fatalf("MiB-aligned disk must not trigger redundant resize: %v", fl.calls)
	}
}

// Toggling cache_disk replaces the pool cleanly once idle, active disk locks
// are never unlocked, provisioning failures delete the wedged VM and back off,
// and status reports stray cache disks.
func TestManagerCacheDiskSafetyRecoveryAndStrays(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    docker: true
    runner: {repo: acme/app, labels: [packmule], keep_cache: true}
`)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	pass(t, m)
	fl.calls = nil
	m.Cfg.Pools[0].Runner.CacheDisk = 20 * config.GiB
	pass(t, m) // builds cache-enabled base and deletes outdated VM
	pass(t, m) // creates new VM with cache disk
	joined := strings.Join(fl.calls, "|")
	if !strings.Contains(joined, "disk-create ci-1 20GiB") || fl.vms["packmule-ci-1"].inst.Meta(vmspec.ParamCacheDisk) != "ci-1" {
		t.Fatalf("replacement VM must create and attach cache disk:\n%s\n%s", joined, logs)
	}

	// Safety: never unlock a disk whose owning VM is still running.
	fl.vms["other-running"] = &fakeVM{inst: vmdrv.Instance{Name: "other-running", Status: vmdrv.StatusRunning, DriverPID: 1234}}
	fl.disks["ci-1"].Instance = "other-running"
	if err := m.ensureCacheDisk(context.Background(), &m.Cfg.Pools[0], 1); err == nil || !strings.Contains(err.Error(), "still attached") {
		t.Fatalf("must refuse to unlock disk held by running VM, got %v", err)
	}
	delete(fl.vms, "other-running")
	fl.disks["ci-1"].Instance = "packmule-ci-1"

	// Status reports orphaned cache disks, not disks belonging to active pools.
	fl.disks["oldpool-1"] = &vmdrv.Disk{Name: "oldpool-1", Size: int64(10 * config.GiB)}
	rep, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.StrayDisks, ",") != "oldpool-1" {
		t.Fatalf("StrayDisks = %v, want [oldpool-1]", rep.StrayDisks)
	}
	delete(fl.disks, "oldpool-1")

	// A failed start during create (such as cache disk mount or Docker start
	// failure) must delete the wedged VM and back off instead of looping.
	delete(fl.vms, "packmule-ci-1")
	fl.disks["ci-1"].Instance = ""
	fl.failStart["packmule-ci-1"] = true
	fl.calls = nil
	pass(t, m)
	if _, exists := fl.vms["packmule-ci-1"]; exists {
		t.Fatalf("failed create must delete wedged VM, calls: %v", fl.calls)
	}
	fl.calls = nil
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "clone packmule-ci-base packmule-ci-1") {
		t.Fatalf("create backoff must stop immediate retry loop, calls: %v", fl.calls)
	}
	// After backoff elapses and the issue clears, creation succeeds.
	delete(fl.failStart, "packmule-ci-1")
	now = now.Add(3 * time.Minute)
	pass(t, m)
	if vm := fl.vms["packmule-ci-1"]; vm == nil || vm.inst.Status != vmdrv.StatusRunning {
		t.Fatalf("VM should recover after backoff: %+v", vm)
	}
}

// Linux QEMU VMs with both a host virtio-balloon device and guest
// VIRTIO_BALLOON_F_REPORTING drop page cache after 5m idle when host memory is
// ample (or 1m when tight), re-drop only when RSS grows by >= 128MiB (never
// looping on flat RSS even under tight host memory), and run gentle --busy
// reclaim only when host memory is below the job floor (backing off from 2m to
// 5m when RSS does not fall). VMs without both host and guest balloon are left
// alone, and Busy() reports true while a background reclaim is running.
func TestManagerReclaimsGuestPageCache(t *testing.T) {
	m, fl, _, _ := newManager(t, `
host:
  name: t480
  reserve_memory: 2GiB
  min_available_memory: 3GiB
  max_memory_psi: 5
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 2
    memory: 4GiB
`)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	var currentRSS int64 = int64(2 * config.GiB)
	m.RSS = func(int) int64 { return currentRSS }
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(8 * config.GiB), MemPSI: 0}}

	pass(t, m)
	vm := fl.vms["packmule-build-1"]
	vm.inst.VMType = "qemu"
	vm.inst.DriverPID = 4242

	// Without balloon, idle VM never drops caches.
	fl.calls = nil
	now = now.Add(6 * time.Minute)
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "drop-caches") {
		t.Fatalf("VM without balloon must not drop caches: %v", fl.calls)
	}

	// Host QEMU balloon present, but guest driver has not negotiated reporting:
	// still must not drop caches.
	vm.inst.DriverPID = 4243
	vm.balloon = true
	vm.guestBalloon = false
	fl.calls = nil
	now = now.Add(6 * time.Minute)
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "drop-caches") {
		t.Fatalf("VM without guest virtio_balloon reporting must not drop caches: %v", fl.calls)
	}

	// Enable guest virtio_balloon reporting: reset idle clock via a short job.
	vm.guestBalloon = true
	vm.jobs = 1
	pass(t, m)
	vm.jobs = 0
	pass(t, m)

	// With ample host memory (8GiB), 2m idle must NOT drop warm caches (waits 5m).
	fl.calls = nil
	now = now.Add(2 * time.Minute)
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "drop-caches") {
		t.Fatalf("idle VM on ample host must keep warm caches at 2m: %v", fl.calls)
	}

	// At 6m idle with ample memory, idle VM drops caches once.
	fl.calls = nil
	now = now.Add(4 * time.Minute)
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "drop-caches packmule-build-1") {
		t.Fatalf("idle balloon VM should drop caches after 5m, got: %v", fl.calls)
	}

	// Post-reclaim RSS settles to 700MiB; even if host memory becomes tight
	// (3.5GiB < 4GiB ReclaimThreshold), flat RSS must NOT loop drop-caches.
	currentRSS = int64(700 * config.MiB)
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(3500 * config.MiB), MemPSI: 0}}
	fl.calls = nil
	now = now.Add(30 * time.Second)
	pass(t, m) // records settled RSS baseline
	now = now.Add(2 * time.Minute)
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "drop-caches") {
		t.Fatalf("idle VM with flat RSS must not loop drop-caches under lowHostMem: %v", fl.calls)
	}

	// If idle VM RSS grows by >= 128MiB, drop caches again.
	currentRSS = int64(900 * config.MiB)
	fl.calls = nil
	now = now.Add(2 * time.Minute)
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "drop-caches packmule-build-1") {
		t.Fatalf("idle VM whose RSS grew must drop caches again, got: %v", fl.calls)
	}

	// Busy VM above JobMemoryFloor (3.5GiB > 3GiB) does NOT drop caches.
	vm.jobs = 1
	currentRSS = int64(2 * config.GiB)
	fl.calls = nil
	now = now.Add(3 * time.Minute)
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "drop-caches") {
		t.Fatalf("busy VM above job memory floor must not drop caches: %v", fl.calls)
	}

	// Busy VM below JobMemoryFloor (2.5GiB < 3GiB) runs gentle --busy reclaim.
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(2500 * config.MiB), MemPSI: 0}}
	fl.calls = nil
	now = now.Add(3 * time.Minute)
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "drop-caches-busy packmule-build-1") {
		t.Fatalf("busy VM below job floor must run --busy reclaim, got: %v", fl.calls)
	}

	// If RSS did not shrink by >= 64MiB (anonymous memory pressure), busy reclaim
	// backs off from 2m to 5m instead of thrashing every 2m.
	fl.calls = nil
	now = now.Add(3 * time.Minute)
	pass(t, m)
	if strings.Contains(strings.Join(fl.calls, "|"), "drop-caches") {
		t.Fatalf("busy reclaim must back off to 5m when RSS did not drop, got: %v", fl.calls)
	}
	now = now.Add(3 * time.Minute) // 6m total since last busy reclaim
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "drop-caches-busy packmule-build-1") {
		t.Fatalf("busy reclaim should retry after 5m backoff, got: %v", fl.calls)
	}

	// Busy() must include active background reclaims so hot-reload waits.
	m.mu.Lock()
	m.reclaiming["packmule-build-1"] = true
	m.mu.Unlock()
	if !m.Busy() {
		t.Fatal("Manager.Busy() must report true while reclaiming is active")
	}
	m.mu.Lock()
	delete(m.reclaiming, "packmule-build-1")
	m.mu.Unlock()
}

const mbpMaxTwoPoolYAML = `
host:
  name: mbp-max
  max_vm_memory: 22GiB
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    memory: 12GiB
    buildbox: {port: 2222}
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    memory: 10GiB
    runner: {repo: acme/app}
`

// Reproduces Bug 1 on mbp-max: an agent restart during a base build leaves
// packmule-ci-base Running without its .ok marker. Status and doctor must flag
// it (never calling it ready), and the next Pass must delete it, rebuild it,
// and start packmule-ci-1 within max_vm_memory in the same pass.
func TestLeftoverRunningBaseVMRecoveredOnAgentRestart(t *testing.T) {
	m, fl, _, logs := newManager(t, mbpMaxTwoPoolYAML)
	pass(t, m)
	ciPool, _ := m.Cfg.Pool("ci")
	_, ciSpec, err := vmspec.Base(m.Cfg, ciPool)
	if err != nil {
		t.Fatal(err)
	}
	delete(fl.vms, "packmule-ci-1")
	fl.vms["packmule-ci-base"].inst.Status = vmdrv.StatusRunning
	fl.vms["packmule-ci-base"].inst.Memory = int64(10 * config.GiB)
	fl.vms["packmule-ci-base"].inst.VMType = "vz"
	_ = os.Remove(m.baseMarker("ci", ciSpec))

	rep, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pools[1].Base != "incomplete (running leftover)" {
		t.Fatalf("unfinished running base status = %q, want %q", rep.Pools[1].Base, "incomplete (running leftover)")
	}
	if len(rep.LeftoverBases) != 1 || rep.LeftoverBases[0].VM != "packmule-ci-base" {
		t.Fatalf("expected leftover base in report, got %+v", rep.LeftoverBases)
	}
	insts, _ := fl.List(context.Background())
	if got := CheckLeftoverBases(m.Cfg, m.Store, fl, insts); len(got) != 1 || got[0].VM != "packmule-ci-base" {
		t.Fatalf("CheckLeftoverBases = %+v, want packmule-ci-base", got)
	}
	// While still physically running before cleanup, status reports real RAM usage.
	if rep.Memory.VMs != int64(22*config.GiB) {
		t.Fatalf("status Memory.VMs while base still runs = %s, want 22GiB", config.Size(rep.Memory.VMs))
	}

	// Next Pass cleans up the leftover base before memory budgeting, rebuilds it,
	// and starts packmule-ci-1 within max_vm_memory (22GiB).
	fl.calls = nil
	pass(t, m)
	if fl.vms["packmule-ci-1"] == nil || fl.vms["packmule-ci-1"].inst.Status != vmdrv.StatusRunning {
		t.Fatalf("ci-1 must start after leftover base cleanup; calls=%v\n%s", fl.calls, logs)
	}
	if fl.vms["packmule-ci-base"].inst.Status != vmdrv.StatusStopped {
		t.Fatalf("rebuilt base must be stopped, got %s", fl.vms["packmule-ci-base"].inst.Status)
	}
}

// Host reboot mid-build: a Stopped base VM without its .ok marker must not be
// marked ready and must be deleted on the next Pass.
func TestLeftoverStoppedBaseVMDeletedAfterReboot(t *testing.T) {
	m, fl, _, _ := newManager(t, mbpMaxTwoPoolYAML)
	pass(t, m)
	ciPool, _ := m.Cfg.Pool("ci")
	_, ciSpec, err := vmspec.Base(m.Cfg, ciPool)
	if err != nil {
		t.Fatal(err)
	}
	fl.vms["packmule-ci-base"].inst.Status = vmdrv.StatusStopped
	_ = os.Remove(m.baseMarker("ci", ciSpec))

	rep, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pools[1].Base != "incomplete (leftover)" || len(rep.LeftoverBases) != 1 {
		t.Fatalf("stopped base without marker must be incomplete leftover: base=%q leftovers=%+v", rep.Pools[1].Base, rep.LeftoverBases)
	}
	fl.calls = nil
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "delete packmule-ci-base") {
		t.Fatalf("Pass must delete stopped incomplete base VM, calls=%v", fl.calls)
	}
}

// A valid ready base VM left Running (marker intact) is flagged by Status and
// stopped—not deleted—on the next Pass.
func TestLeftoverValidRunningBaseVMStoppedNotDeleted(t *testing.T) {
	m, fl, _, _ := newManager(t, mbpMaxTwoPoolYAML)
	pass(t, m)
	fl.vms["packmule-ci-base"].inst.Status = vmdrv.StatusRunning

	rep, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pools[1].Base != "leftover (running)" || len(rep.LeftoverBases) != 1 {
		t.Fatalf("running ready base status = %q, leftovers=%+v", rep.Pools[1].Base, rep.LeftoverBases)
	}
	fl.calls = nil
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "stop packmule-ci-base") || strings.Contains(strings.Join(fl.calls, "|"), "delete packmule-ci-base") {
		t.Fatalf("running valid base should be stopped (not deleted), calls=%v", fl.calls)
	}
}

// If leftover base cleanup fails and the base VM stays Running in RAM,
// max_vm_memory must still count it so the host is never overcommitted.
func TestLeftoverBaseCleanupFailureStillProtectsMaxVMMemory(t *testing.T) {
	m, fl, _, logs := newManager(t, mbpMaxTwoPoolYAML)
	pass(t, m)
	ciPool, _ := m.Cfg.Pool("ci")
	_, ciSpec, _ := vmspec.Base(m.Cfg, ciPool)
	delete(fl.vms, "packmule-ci-1")
	fl.vms["packmule-ci-base"].inst.Status = vmdrv.StatusRunning
	fl.vms["packmule-ci-base"].inst.Memory = int64(10 * config.GiB)
	fl.vms["packmule-ci-base"].inst.VMType = "vz"
	_ = os.Remove(m.baseMarker("ci", ciSpec))
	fl.failDelete["packmule-ci-base"] = true

	pass(t, m)
	if fl.vms["packmule-ci-1"] != nil {
		t.Fatalf("ci-1 must not start while 10GiB leftover base failed cleanup and still consumes max_vm_memory\n%s", logs)
	}
	if !strings.Contains(logs.String(), "cannot delete leftover base image VM") {
		t.Fatalf("expected cleanup failure log, got:\n%s", logs)
	}
}

// Clean SIGTERM / context cancellation during ensureBase or VM create deletes
// the aborted VM using a fresh context and does NOT set failure backoff.
func TestCancelledBaseBuildAndVMCreateCleanUpWithoutBackoff(t *testing.T) {
	m, fl, _, _ := newManager(t, mbpMaxTwoPoolYAML)
	ciPool, _ := m.Cfg.Pool("ci")
	_, ciSpec, _ := vmspec.Base(m.Cfg, ciPool)

	// Cancelled ensureBase deletes half-provisioned base with a fresh context.
	ctx, cancel := context.WithCancel(context.Background())
	fl.failStart["packmule-ci-base"] = true
	cancel()
	if err := m.ensureBase(ctx, ciPool); err == nil {
		t.Fatal("cancelled ensureBase should return error")
	}
	delete(fl.failStart, "packmule-ci-base")
	if fl.vms["packmule-ci-base"] != nil {
		t.Fatalf("cancelled ensureBase must delete aborted base VM, still present: %+v", fl.vms["packmule-ci-base"])
	}
	if m.baseInBackoff("ci") {
		t.Fatal("cancelled ensureBase must not trigger 10-minute failure backoff")
	}

	// Build a valid base first, then cancel VM create during startVM.
	if err := m.ensureBase(context.Background(), ciPool); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.baseMarker("ci", ciSpec)); err != nil {
		t.Fatalf("expected base marker after clean build: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	fl.failStart["packmule-ci-1"] = true
	cancel2()
	if err := m.create(ctx2, ciPool, 1, hostload.Verdict{Allow: true}); err == nil {
		t.Fatal("cancelled create should return error")
	}
	delete(fl.failStart, "packmule-ci-1")
	if fl.vms["packmule-ci-1"] != nil {
		t.Fatalf("cancelled create must delete aborted VM with fresh context, still present: %+v", fl.vms["packmule-ci-1"])
	}
	if m.vmCreateInBackoff("packmule-ci-1") {
		t.Fatal("cancelled create must not trigger VM create failure backoff")
	}
}

// Concurrent Store.Locked(BaseBuildLock) probes from Status or Pass must not
// cause ensureBase to fail spuriously with "already being built".
func TestEnsureBaseRetriesBaseBuildLockDuringStatusProbe(t *testing.T) {
	m, _, _, _ := newManager(t, mbpMaxTwoPoolYAML)
	ciPool, _ := m.Cfg.Pool("ci")

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = m.Store.Locked(BaseBuildLock("ci"))
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()

	for i := 0; i < 10; i++ {
		if err := m.ensureBase(context.Background(), ciPool); err != nil {
			t.Fatalf("ensureBase failed under concurrent Locked probe (iter %d): %v", i, err)
		}
	}
}

// A leftover -base VM from a removed pool is listed in Report.Strays.
func TestStrayBaseVMReportedInStatus(t *testing.T) {
	m, fl, _, _ := newManager(t, mbpMaxTwoPoolYAML)
	fl.vms["packmule-retired-base"] = &fakeVM{
		inst: vmdrv.Instance{Name: "packmule-retired-base", Status: vmdrv.StatusStopped},
	}
	rep, err := m.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rep.Strays, ","), "packmule-retired-base") {
		t.Fatalf("expected stray base VM in Report.Strays, got %+v", rep.Strays)
	}
}

// observe marks a VM holding another process's StartLock as InFlight only when
// mutating (not in read-only Status), and tracks UnreadyFor so a VM stuck
// unready past lima.start_timeout is stopped instead of wedging forever.
func TestObserveStartLockAndUnreadyGraceTimeout(t *testing.T) {
	m, fl, _, _ := newManager(t, `
host:
  name: test
lima:
  start_timeout: 5m
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    buildbox: {port: 2222}
`)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	pass(t, m)

	// Cross-process StartLock sets InFlight on mutate=true, not on mutate=false.
	slock, ok, err := m.Store.TryLock(vmdrv.StartLock("packmule-build-1"))
	if err != nil || !ok {
		t.Fatalf("acquire StartLock: ok=%v err=%v", ok, err)
	}
	pool := &m.Cfg.Pools[0]
	_, spec, _ := vmspec.Base(m.Cfg, pool)
	insts, _ := fl.List(context.Background())
	roViews := m.observe(context.Background(), pool, insts, spec, hostload.Verdict{Allow: true}, false)
	if len(roViews) != 1 || roViews[0].InFlight {
		t.Fatalf("read-only observe must not set InFlight from StartLock: %+v", roViews)
	}
	mutViews := m.observe(context.Background(), pool, insts, spec, hostload.Verdict{Allow: true}, true)
	if len(mutViews) != 1 || !mutViews[0].InFlight {
		t.Fatalf("mutating observe must set InFlight from StartLock: %+v", mutViews)
	}
	slock.Release()

	// Make packmule-build-1 report ready=0. Within start_timeout (5m), Pass must
	// not stop it; past 5m, Pass stops it so the pool can recover.
	fl.vms["packmule-build-1"].unready = true
	pass(t, m) // records unreadyAt = now
	now = now.Add(4 * time.Minute)
	fl.calls = nil
	pass(t, m)
	if fl.vms["packmule-build-1"].inst.Status != vmdrv.StatusRunning {
		t.Fatalf("unready VM within grace must stay running, calls=%v", fl.calls)
	}
	now = now.Add(2 * time.Minute) // total 6m > 5m start_timeout
	fl.calls = nil
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "stop packmule-build-1") {
		t.Fatalf("unready VM past start_timeout must be stopped, calls=%v", fl.calls)
	}
}

// minimalDriver wraps fakeLima exposing ONLY vm.Driver (no BalloonProber,
// HostKeyTruster, or DiskUnlocker) to verify fleet works cleanly with
// non-Lima backends like Incus.
type minimalDriver struct {
	inner *fakeLima
}

func (d minimalDriver) Name() string { return "minimal" }
func (d minimalDriver) Version(ctx context.Context) (string, error) {
	return d.inner.Version(ctx)
}
func (d minimalDriver) List(ctx context.Context) ([]vmdrv.Instance, error) {
	return d.inner.List(ctx)
}
func (d minimalDriver) SpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	return d.inner.SpecHash(cfg, pool)
}
func (d minimalDriver) CreateBase(ctx context.Context, name string, spec vmdrv.BaseSpec) error {
	return d.inner.CreateBase(ctx, name, spec)
}
func (d minimalDriver) Clone(ctx context.Context, from, to string, spec vmdrv.CloneSpec) error {
	return d.inner.Clone(ctx, from, to, spec)
}
func (d minimalDriver) Start(ctx context.Context, name string) error {
	return d.inner.Start(ctx, name)
}
func (d minimalDriver) Stop(ctx context.Context, name string) error {
	return d.inner.Stop(ctx, name)
}
func (d minimalDriver) ForceStop(ctx context.Context, name string) error {
	return d.inner.ForceStop(ctx, name)
}
func (d minimalDriver) Delete(ctx context.Context, name string) error {
	return d.inner.Delete(ctx, name)
}
func (d minimalDriver) SaveLogs(ctx context.Context, name string) (string, error) {
	return d.inner.SaveLogs(ctx, name)
}
func (d minimalDriver) Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error) {
	return d.inner.Shell(ctx, name, stdin, args...)
}
func (d minimalDriver) InteractiveShell(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return d.inner.InteractiveShell(ctx, name, args, stdin, stdout, stderr)
}
func (d minimalDriver) SetDiskIO(ctx context.Context, name string, lim diskio.Limits, priority string) ([]string, error) {
	return d.inner.SetDiskIO(ctx, name, lim, priority)
}
func (d minimalDriver) DiskIO(ctx context.Context, name string) (vmdrv.DiskState, error) {
	return d.inner.DiskIO(ctx, name)
}
func (d minimalDriver) ListDisks(ctx context.Context) ([]vmdrv.Disk, error) {
	return d.inner.ListDisks(ctx)
}
func (d minimalDriver) CreateDisk(ctx context.Context, name string, size config.Size) error {
	return d.inner.CreateDisk(ctx, name, size)
}
func (d minimalDriver) ResizeDisk(ctx context.Context, name string, size config.Size) error {
	return d.inner.ResizeDisk(ctx, name, size)
}
func (d minimalDriver) DeleteDisk(ctx context.Context, name string) error {
	return d.inner.DeleteDisk(ctx, name)
}

func TestMinimalDriverSkipsLimaOptionalCapabilities(t *testing.T) {
	m, fl, _, _ := newManager(t, `
host:
  name: test
  reserve_memory: 2GiB
  disk_io: {read_bandwidth: 60M}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    slots: 2
    memory: 4GiB
    buildbox: {port: 2222}
  - name: ci
    kind: runner
    vms: {min: 1, max: 1}
    slots: 1
    memory: 4GiB
    runner:
      repo: acme/app
      labels: [packmule]
      keep_cache: true
      cache_disk: 20GiB
`)
	// Seed a cache disk marked attached to a stopped/gone VM to verify
	// ensureCacheDisk succeeds without DiskUnlocker.
	fl.disks["ci-1"] = &vmdrv.Disk{Name: "ci-1", Size: int64(20 * config.GiB), Instance: "packmule-ci-1"}
	m.VM = minimalDriver{inner: fl}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	m.RSS = func(int) int64 { return int64(2 * config.GiB) }
	m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(16 * config.GiB), MemPSI: 0}}

	pass(t, m)
	joined := strings.Join(fl.calls, "|")
	// HostKeyTruster is not implemented: trust must never be called.
	if strings.Contains(joined, "trust ") {
		t.Fatalf("minimal driver must not call Lima TrustHostKey: %v", fl.calls)
	}
	// DiskUnlocker is not implemented: unlock must never be called even with a
	// cache disk referencing a non-running VM.
	if strings.Contains(joined, "disk-unlock ") {
		t.Fatalf("minimal driver must not call Lima UnlockDisk: %v", fl.calls)
	}
	if _, ok := fl.vms["packmule-ci-1"]; !ok {
		t.Fatalf("runner VM with cache_disk should be created without DiskUnlocker, calls=%v", fl.calls)
	}
	// LiveDiskIOPoller is not implemented, yet SetDiskIO still applies after Start.
	if !strings.Contains(joined, "diskio packmule-build-1") {
		t.Fatalf("minimal driver should apply disk_io after Start, calls=%v", fl.calls)
	}
	// BalloonProber is not implemented: guest virtio_balloon + TracksRSS alone enables reclaim.
	fv := fl.vms["packmule-build-1"]
	fv.inst.VMType = "incus"
	fv.inst.TracksRSS = true
	fv.inst.DriverPID = 777
	fv.balloon = false // ignored because BalloonProber is not implemented
	fv.guestBalloon = true
	pass(t, m) // observe running VM to establish idle baseline
	fl.calls = nil
	now = now.Add(6 * time.Minute)
	pass(t, m)
	if !strings.Contains(strings.Join(fl.calls, "|"), "drop-caches packmule-build-1") {
		t.Fatalf("minimal driver with TracksRSS + guestBalloon should reclaim idle caches, calls=%v", fl.calls)
	}
}

func TestBuildboxAddrIncusLoopbackWithoutAddress(t *testing.T) {
	pool := &config.Pool{Name: "build", Kind: config.KindBuildbox, Buildbox: &config.BuildboxSpec{Listen: "127.0.0.1", Port: 2222}}
	if got := buildboxAddr(true, pool, "packmule-build-1", ""); got != "" {
		t.Fatalf("Incus loopback with empty bridge IP = %q, want empty", got)
	}
	if got := buildboxAddr(true, pool, "packmule-build-1", "10.138.245.20"); got != "10.138.245.20:2222" {
		t.Fatalf("Incus loopback with bridge IP = %q, want 10.138.245.20:2222", got)
	}
	if got := buildboxAddr(false, pool, "packmule-build-1", ""); got != "127.0.0.1:2222" {
		t.Fatalf("Lima loopback with empty direct IP = %q, want 127.0.0.1:2222", got)
	}
}

// An idle build box above vms.min takes no new job for one pass and then
// stops. The settings check must not take its pause back in between.
func TestManagerStopsAnIdleBuildboxAfterAPausedPass(t *testing.T) {
	m, fl, _, logs := newManager(t, `
host: {name: host1}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 2}
    idle_timeout: 1m
`)
	now := time.Now()
	m.Now = func() time.Time { return now }
	pass(t, m) // starts box 1
	// A config reload lowers the minimum: the idle box is too many.
	m.Cfg.Pools[0].VMs.Min = 0
	stopped := func() bool { return strings.Contains(strings.Join(fl.calls, "|"), "stop packmule-build-1") }
	for i := 0; i < 4 && !strings.Contains(logs.String(), "stops at the next pass"); i++ {
		now = now.Add(2 * time.Minute)
		pass(t, m)
	}
	if !strings.Contains(logs.String(), "takes no new job now and stops at the next pass") || !fl.vms["packmule-build-1"].paused || stopped() {
		t.Fatalf("the box must be paused first, calls=%v\nlogs:\n%s", fl.calls, logs)
	}
	// A pass that runs early, as after a change of the verdict, keeps it
	// paused: the box gets a full pass interval.
	pass(t, m)
	if stopped() || !fl.vms["packmule-build-1"].paused {
		t.Fatalf("the box must stay paused until a pass interval has passed, calls=%v\nlogs:\n%s", fl.calls, logs)
	}
	now = now.Add(m.Cfg.Host.Interval.D())
	pass(t, m)
	if !stopped() {
		t.Fatalf("the idle build box must stop, calls=%v\nlogs:\n%s", fl.calls, logs)
	}
}
