package lima

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/vm"
)

// ErrNoQMP means the VM has no QEMU monitor: it runs on vz or krunkit, which
// cannot cap disk use.
var ErrNoQMP = errors.New("disk caps need QEMU VMs (lima.vm_type: qemu); this VM has no QEMU monitor")

// ErrNoQEMUProcess means the VM has no QEMU process (qemu.pid) yet.
var ErrNoQEMUProcess = errors.New("the VM has no QEMU process yet")

// DiskState is the disk limits a running VM has now.
type DiskState = vm.DiskState

// SetDiskIO gives a running VM's disks the limits and its QEMU process the
// disk priority. It changes only what differs and returns what it changed.
// Both last until the VM stops, so the agent applies them on every pass.
func (l *Limactl) SetDiskIO(ctx context.Context, name string, lim diskio.Limits, priority string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := filepath.Join(l.Home, name)
	var changed []string
	var errs []error
	q, err := diskio.DialQMP(filepath.Join(dir, "qmp.sock"))
	switch {
	case err == nil:
		drives, err := q.SetLimits(lim)
		q.Close()
		if err != nil {
			errs = append(errs, err)
		}
		if len(drives) > 0 {
			changed = append(changed, "caps on "+strings.Join(drives, ", "))
		}
	default:
		// Without a monitor socket (vz, krunkit) there are no caps to
		// remove. A socket that does not answer may still hold caps.
		if _, statErr := os.Stat(filepath.Join(dir, "qmp.sock")); os.IsNotExist(statErr) {
			if lim != (diskio.Limits{}) {
				errs = append(errs, ErrNoQMP)
			}
		} else {
			errs = append(errs, err)
		}
	}
	// The priority does not depend on the monitor: set it also when that
	// failed.
	if pid := qemuPID(dir); pid > 0 {
		ok, err := diskio.SetPriority(pid, priority)
		if err != nil {
			errs = append(errs, err)
		}
		if ok {
			changed = append(changed, "priority "+priority)
		}
	} else if priority != "" && priority != "normal" {
		// The priority goes on the QEMU process: a VM that starts has none
		// yet, and the caller tries again.
		errs = append(errs, ErrNoQEMUProcess)
	}
	return changed, errors.Join(errs...)
}

// DiskIO reads the limits a running VM has now.
func (l *Limactl) DiskIO(ctx context.Context, name string) (DiskState, error) {
	st := DiskState{Priority: "normal"}
	if err := ctx.Err(); err != nil {
		return st, err
	}
	dir := filepath.Join(l.Home, name)
	q, err := diskio.DialQMP(filepath.Join(dir, "qmp.sock"))
	if err != nil {
		if _, statErr := os.Stat(filepath.Join(dir, "qmp.sock")); os.IsNotExist(statErr) {
			return st, nil
		}
		return st, err
	}
	defer q.Close()
	st.QEMU = true
	drives, err := q.Drives()
	if err != nil {
		return st, err
	}
	if len(drives) > 0 {
		st.Limits = drives[0].Limits
	}
	if pid := qemuPID(dir); pid > 0 {
		if p, err := diskio.Priority(pid); err == nil {
			st.Priority = p
		}
	}
	return st, nil
}

// HasBalloon reports whether a running QEMU VM has an active virtio-balloon
// device. VMs without a QEMU monitor socket (vz, krunkit) return false, nil.
func (l *Limactl) HasBalloon(name string) (bool, error) {
	sock := filepath.Join(l.Home, name, "qmp.sock")
	q, err := diskio.DialQMP(sock)
	if err != nil {
		if _, statErr := os.Stat(sock); os.IsNotExist(statErr) {
			return false, nil
		}
		return false, err
	}
	defer q.Close()
	return q.HasBalloon()
}

func qemuPID(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, "qemu.pid"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}
