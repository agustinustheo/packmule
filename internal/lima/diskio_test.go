package lima

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/agustinustheo/packmule/internal/diskio"
)

// A VM without a monitor socket (vz) has no caps to remove. A socket that
// does not answer may still hold caps, so removing them must report it.
func TestSetDiskIOWithoutAMonitor(t *testing.T) {
	home := t.TempDir()
	l := &Limactl{Home: home}
	os.MkdirAll(filepath.Join(home, "vz"), 0o755)
	if _, err := l.SetDiskIO(t.Context(), "vz", diskio.Limits{}, "normal"); err != nil {
		t.Errorf("no caps on a vz VM: %v", err)
	}
	if _, err := l.SetDiskIO(t.Context(), "vz", diskio.Limits{ReadBps: 1 << 20}, "normal"); !errors.Is(err, ErrNoQMP) {
		t.Errorf("caps on a vz VM: want ErrNoQMP, got %v", err)
	}
	if _, err := l.SetDiskIO(t.Context(), "vz", diskio.Limits{}, "low"); !errors.Is(err, ErrNoQEMUProcess) {
		t.Errorf("a priority before QEMU runs: want ErrNoQEMUProcess so the start keeps trying, got %v", err)
	}
	os.MkdirAll(filepath.Join(home, "hung"), 0o755)
	os.WriteFile(filepath.Join(home, "hung", "qmp.sock"), nil, 0o600)
	if _, err := l.SetDiskIO(t.Context(), "hung", diskio.Limits{}, "normal"); err == nil {
		t.Error("removing caps through a monitor that does not answer must fail")
	}
}
