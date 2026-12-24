package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/fleet"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
)

func TestWarmLine(t *testing.T) {
	for want, p := range map[string]fleet.PoolReport{
		"": {Name: "ci", Warm: true},
		"Pool ci: 1 slots have warm caches, 2 have caches for older warm files, 1 are cold.": {Name: "ci", Warm: true, Warmed: 1, Outdated: 2, Cold: 1},
		"Pool ci: 0 slots have warm caches, 4 have caches for older warm files, 0 are cold.": {Name: "ci", Warm: true, Outdated: 4},
		"Pool ci: 4 slots have warm caches, maybe for older warm files, and 0 are cold.":     {Name: "ci", Warm: true, Warmed: 4, WarmUnchecked: true},
	} {
		if got := warmLine(p); !strings.HasPrefix(got, want) || (want == "" && got != "") {
			t.Errorf("warmLine(%+v) = %q, want %q", p, got, want)
		}
	}
}

// A build box whose forwarded port refuses connections shows so in status and
// in status --json.
func TestStatusShowsClosedPort(t *testing.T) {
	v := fleet.VMView{Name: "packmule-build-2", Status: vm.StatusRunning, Guest: &guest.Status{Kind: "buildbox"}, PortClosed: true}
	if got := vmState(v); got != "running, port closed" {
		t.Fatalf("vmState = %q", got)
	}
	b, err := json.Marshal(fleet.VMReport{VMView: v})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"PortClosed":true`) {
		t.Fatalf("status --json lacks the closed port: %s", b)
	}
	// A box that does not answer says so first: the agent leaves it alone.
	quiet := v
	quiet.Guest = nil
	if got := vmState(quiet); got != "running, not answering" {
		t.Fatalf("no status and a closed port: vmState = %q", got)
	}
	v.PortClosed = false
	if got := vmState(v); got != "running" {
		t.Fatalf("an open port: vmState = %q", got)
	}
}

func TestCachedStatusRespectsFreshnessAndOverrides(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status.json")
	overridePath := filepath.Join(dir, "overrides.json")
	now := time.Now()
	raw, err := json.Marshal(struct {
		GeneratedAt time.Time    `json:"generated_at"`
		Data        fleet.Report `json:"data"`
	}{GeneratedAt: now, Data: fleet.Report{Host: "mbp-max"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statusPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rep, ok := fleet.ReadCachedStatus(dir, 30*time.Second, overridePath)
	if !ok || rep.Host != "mbp-max" {
		t.Fatalf("expected fresh cached report, got %+v, %v", rep, ok)
	}
	// Newer overrides file invalidates cached status immediately.
	future := now.Add(2 * time.Second)
	if err := os.WriteFile(overridePath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(overridePath, future, future)
	if _, ok := fleet.ReadCachedStatus(dir, 30*time.Second, overridePath); ok {
		t.Fatal("cached status must invalidate when overrides.json is newer")
	}
	// Expired generated_at invalidates cached status.
	old, _ := json.Marshal(struct {
		GeneratedAt time.Time    `json:"generated_at"`
		Data        fleet.Report `json:"data"`
	}{GeneratedAt: now.Add(-time.Minute), Data: fleet.Report{Host: "mbp-max"}})
	_ = os.WriteFile(statusPath, old, 0o600)
	if _, ok := fleet.ReadCachedStatus(dir, 30*time.Second); ok {
		t.Fatal("expired cached status must not be returned")
	}
}

type fakeMemSampler struct {
	avail atomic.Int64
}

func (f *fakeMemSampler) Sample(context.Context, []int) (hostload.Load, error) {
	return hostload.Load{MemAvailable: f.avail.Load(), MemTotal: int64(16 * config.GiB), MemPSI: -1}, nil
}

func (f *fakeMemSampler) SampleMemory(context.Context) (hostload.Load, error) {
	return f.Sample(context.Background(), nil)
}

type stubVMDriver struct {
	insts []vm.Instance
	disk  vm.DiskState
}

func (s *stubVMDriver) Name() string                                               { return "lima" }
func (s *stubVMDriver) Version(context.Context) (string, error)                    { return "2.3.0", nil }
func (s *stubVMDriver) SpecHash(*config.Config, *config.Pool) (string, error)      { return "spec1", nil }
func (s *stubVMDriver) List(context.Context) ([]vm.Instance, error)                { return s.insts, nil }
func (s *stubVMDriver) CreateBase(context.Context, string, vm.BaseSpec) error      { return nil }
func (s *stubVMDriver) Clone(context.Context, string, string, vm.CloneSpec) error  { return nil }
func (s *stubVMDriver) Start(context.Context, string) error                        { return nil }
func (s *stubVMDriver) Stop(context.Context, string) error                         { return nil }
func (s *stubVMDriver) ForceStop(context.Context, string) error                    { return nil }
func (s *stubVMDriver) Delete(context.Context, string) error                       { return nil }
func (s *stubVMDriver) Shell(context.Context, string, io.Reader, ...string) ([]byte, error) {
	return []byte("kind=buildbox slots=1 paused=0 ready=1 runner_version=none version=" + guest.Version + " settings=x\njobs=0\n"), nil
}
func (s *stubVMDriver) InteractiveShell(context.Context, string, []string, io.Reader, io.Writer, io.Writer) (int, error) {
	return 0, nil
}
func (s *stubVMDriver) SaveLogs(context.Context, string) (string, error) { return "", nil }
func (s *stubVMDriver) ListDisks(context.Context) ([]vm.Disk, error)     { return nil, nil }
func (s *stubVMDriver) CreateDisk(context.Context, string, config.Size) error {
	return nil
}
func (s *stubVMDriver) ResizeDisk(context.Context, string, config.Size) error { return nil }
func (s *stubVMDriver) DeleteDisk(context.Context, string) error              { return nil }
func (s *stubVMDriver) SetDiskIO(context.Context, string, diskio.Limits, string) ([]string, error) {
	return nil, nil
}
func (s *stubVMDriver) DiskIO(context.Context, string) (vm.DiskState, error) { return s.disk, nil }

func TestCachedStatusPreservesDiskColumnAndJSON(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Parse([]byte(`
host:
  name: box
  state_dir: ` + dir + `
  disk_io:
    read_bandwidth: 100MiB
    write_bandwidth: 50MiB
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(cfg.Host.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	smp := &fakeMemSampler{}
	smp.avail.Store(int64(12 * config.GiB))
	drv := &stubVMDriver{
		insts: []vm.Instance{{Name: "packmule-build-1", Status: vm.StatusRunning, CPUs: 2, Memory: int64(4 * config.GiB)}},
		disk:  vm.DiskState{QEMU: true, Priority: "normal", Limits: diskio.Limits{ReadBps: 100 << 20, WriteBps: 50 << 20}},
	}
	m := &fleet.Manager{Cfg: cfg, VM: drv, Store: st, Sampler: smp, Log: log.New(io.Discard, "", 0), Wait: true}
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	rep, ok := fleet.ReadCachedStatus(cfg.Host.StateDir, 30*time.Second)
	if !ok {
		t.Fatal("expected Pass to publish status.json")
	}
	if len(rep.Pools) != 1 || len(rep.Pools[0].VMs) != 1 || rep.Pools[0].VMs[0].Disk == nil {
		t.Fatalf("cached status.json missing Disk state: %+v", rep)
	}
	var out bytes.Buffer
	a := &app{stdout: &out, stderr: io.Discard}
	if _, err := a.printStatus(cfg, st, rep, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "DISK") || !strings.Contains(out.String(), "100MiB") {
		t.Fatalf("cached status output missing DISK column:\n%s", out.String())
	}
	out.Reset()
	if _, err := a.printStatus(cfg, st, rep, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"disk"`) || !strings.Contains(out.String(), `"read_bps"`) {
		t.Fatalf("cached status --json missing Disk field:\n%s", out.String())
	}
}

func TestWaitNextPassLongPollWakesOnMemoryGateFlip(t *testing.T) {
	origCheck := memCheckEvery
	memCheckEvery = 20 * time.Millisecond
	t.Cleanup(func() { memCheckEvery = origCheck })

	// Coordinator server that advertises long_poll and holds ?wait= requests until ctx cancels.
	stopSrv := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wait") != "" {
			select {
			case <-r.Context().Done():
			case <-stopSrv:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(coordinator.HeartbeatResponse{
			ServerTime: time.Now().UTC(),
			HostTTLSec: 60,
			Features:   []string{coordinator.FeatureWarmCacheSlots, coordinator.FeatureLongPoll, coordinator.FeatureHostPreference},
		})
	}))
	t.Cleanup(func() { close(stopSrv); srv.Close() })

	dir := t.TempDir()
	cfg, err := config.Parse([]byte(`
host:
  name: box
  state_dir: ` + dir + `
  reserve_memory: 2GiB
coordinator:
  url: ` + srv.URL + `
pools:
  - name: ci
    kind: runner
    vms: {min: 0, max: 1}
    runner: {repo: acme/app, coordinated: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(cfg.Host.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	smp := &fakeMemSampler{}
	smp.avail.Store(int64(8 * config.GiB))
	m := &fleet.Manager{
		Cfg:         cfg,
		VM:          &stubVMDriver{},
		Store:       st,
		Sampler:     smp,
		Coordinator: &coordinator.Client{
			BaseURL: srv.URL,
			Token:   func(context.Context) (string, error) { return "test-token", nil },
		},
		Log:         log.New(io.Discard, "", 0),
		Wait:        true,
	}
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.SupportsLongPoll() {
		t.Fatal("expected manager to learn FeatureLongPoll from initial heartbeat")
	}

	// Drop host available memory below reserve_memory 50ms into a 10s waitNextPass.
	go func() {
		time.Sleep(50 * time.Millisecond)
		smp.avail.Store(int64(512 * config.MiB))
	}()
	t0 := time.Now()
	stopped := waitNextPass(context.Background(), m, 10*time.Second)
	elapsed := time.Since(t0)
	if stopped {
		t.Fatal("waitNextPass reported ctx cancel instead of wakeup")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("waitNextPass took %s, expected fast wakeup on memory gate flip", elapsed)
	}
}
