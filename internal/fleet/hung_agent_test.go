package fleet

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
)

type hungShellDriver struct {
	insts []vm.Instance
}

func (h *hungShellDriver) Name() string                                               { return config.BackendIncus }
func (h *hungShellDriver) Version(context.Context) (string, error)                    { return "6.0.7", nil }
func (h *hungShellDriver) SpecHash(*config.Config, *config.Pool) (string, error)      { return "spec1", nil }
func (h *hungShellDriver) List(context.Context) ([]vm.Instance, error)                { return h.insts, nil }
func (h *hungShellDriver) CreateBase(context.Context, string, vm.BaseSpec) error      { return nil }
func (h *hungShellDriver) Clone(context.Context, string, string, vm.CloneSpec) error  { return nil }
func (h *hungShellDriver) Start(context.Context, string) error                        { return nil }
func (h *hungShellDriver) Stop(context.Context, string) error                         { return nil }
func (h *hungShellDriver) ForceStop(context.Context, string) error                    { return nil }
func (h *hungShellDriver) Delete(context.Context, string) error                       { return nil }
func (h *hungShellDriver) SaveLogs(context.Context, string) (string, error)           { return "", nil }
func (h *hungShellDriver) ListDisks(context.Context) ([]vm.Disk, error)               { return nil, nil }
func (h *hungShellDriver) CreateDisk(context.Context, string, config.Size) error      { return nil }
func (h *hungShellDriver) ResizeDisk(context.Context, string, config.Size) error      { return nil }
func (h *hungShellDriver) DeleteDisk(context.Context, string) error                   { return nil }
func (h *hungShellDriver) DiskIO(context.Context, string) (vm.DiskState, error)       { return vm.DiskState{}, nil }
func (h *hungShellDriver) SetDiskIO(context.Context, string, diskio.Limits, string) ([]string, error) {
	return nil, nil
}
func (h *hungShellDriver) InteractiveShell(context.Context, string, []string, io.Reader, io.Writer, io.Writer) (int, error) {
	return 0, nil
}

// Shell simulates a wedged guest agent that never responds until ctx cancels.
func (h *hungShellDriver) Shell(ctx context.Context, name string, _ io.Reader, _ ...string) ([]byte, error) {
	<-ctx.Done()
	return nil, &vm.ShellError{VM: name, Err: ctx.Err(), Code: -1}
}

type staticSampler struct{ load hostload.Load }

func (s staticSampler) Sample(context.Context, []int) (hostload.Load, error) { return s.load, nil }

func TestUpFailsWithinDeadlineOnHungAgent(t *testing.T) {
	origProbe, origOp := shellProbeTimeout, shellOpTimeout
	shellProbeTimeout, shellOpTimeout = 80*time.Millisecond, 80*time.Millisecond
	t.Cleanup(func() { shellProbeTimeout, shellOpTimeout = origProbe, origOp })

	dir := t.TempDir()
	cfg, err := config.Parse([]byte(`
host:
  name: t480
  state_dir: ` + dir + `
pools:
  - name: bench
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
	var logs strings.Builder
	m := &Manager{
		Cfg: cfg,
		VM: &hungShellDriver{insts: []vm.Instance{
			{Name: "packmule-bench-base", Status: vm.StatusStopped, Metadata: map[string]string{vm.MetaSpec: "spec1"}},
		}},
		Store:      st,
		Sampler:    staticSampler{load: hostload.Load{MemAvailable: int64(8 * config.GiB), MemTotal: int64(16 * config.GiB), MemPSI: -1}},
		Log:        log.New(&logs, "", 0),
		Wait:       true,
		Foreground: true,
	}
	// Mark base valid so create() clones, starts, and immediately hits syncGuest -> hung Shell.
	marker := m.baseMarker("bench", "spec1")
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	if _, err := m.Pass(context.Background()); err != nil {
		t.Fatalf("Pass returned unexpected error: %v", err)
	}
	elapsed := time.Since(t0)
	if elapsed > 2*time.Second {
		t.Fatalf("foreground Pass (up) took %s against a hung guest agent, want prompt deadline failure", elapsed)
	}
	if !strings.Contains(logs.String(), "context deadline exceeded") {
		t.Fatalf("expected deadline failure in logs, got:\n%s", logs.String())
	}
}
