// Package vm defines the backend-neutral VM driver interface used by packmule.
package vm

import (
	"context"
	"fmt"
	"io"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
)

// Lifecycle status values reported by VM backends.
const (
	StatusRunning = "Running"
	StatusStopped = "Stopped"
	StatusBroken  = "Broken"
)

// StartLock returns the state lock name held while a VM is starting.
func StartLock(name string) string { return "start-" + name }

// Instance is one VM reported by a backend.
type Instance struct {
	Name      string
	Status    string
	CPUs      int
	Memory    int64
	DriverPID int
	// VMType identifies the hypervisor/runtime (for example "qemu", "vz",
	// "krunkit", or "incus").
	VMType string
	// TracksRSS reports whether DriverPID holds the VM's memory directly and
	// can be queried via ProcessRSS for memory budgeting and reclaim.
	TracksRSS bool
	// Metadata holds packmule-managed labels (owner, pool, kind, spec,
	// cache disk).
	Metadata map[string]string
}

// Meta returns the value of metadata key, or "" if absent.
func (i Instance) Meta(key string) string {
	if i.Metadata == nil {
		return ""
	}
	return i.Metadata[key]
}

// Disk is one persistent cache disk or storage volume managed by a backend.
type Disk struct {
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Format     string `json:"format"`
	Dir        string `json:"dir"`
	Instance   string `json:"instance"`
	MountPoint string `json:"mountPoint"`
}

// DiskState is the disk limits and priority a running VM currently has.
type DiskState struct {
	// QEMU is true when the VM supports disk caps (kept as "qemu" in JSON for
	// compatibility with `packmule status --json`).
	QEMU     bool          `json:"qemu"`
	Limits   diskio.Limits `json:"limits"`
	Priority string        `json:"priority"`
}

// BaseSpec describes a pool's base image VM to create.
type BaseSpec struct {
	Config *config.Config
	Pool   *config.Pool
}

// CloneSpec describes a pool VM cloned from its base image.
type CloneSpec struct {
	Pool *config.Pool
	N    int
}

// BootError reports a VM start that ended because the guest stopped booting.
type BootError struct {
	VM   string
	Line string
}

func (e *BootError) Error() string {
	return fmt.Sprintf("starting VM %s failed: the guest stopped booting; its serial log shows %q", e.VM, e.Line)
}

// ShellError reports a failed non-interactive command run inside a VM.
type ShellError struct {
	VM     string
	Err    error
	Stderr string
	Code   int
}

func (e *ShellError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("command in VM %s failed (%v): %s", e.VM, e.Err, e.Stderr)
	}
	return fmt.Sprintf("command in VM %s failed: %v", e.VM, e.Err)
}

// Driver is the backend-neutral interface packmule uses to manage VMs and
// persistent cache volumes.
type Driver interface {
	// Name returns the backend identifier (for example "lima" or "incus").
	Name() string
	// Version returns the backend version string.
	Version(ctx context.Context) (string, error)
	// List returns all packmule-managed VMs belonging to this config.
	List(ctx context.Context) ([]Instance, error)
	// SpecHash returns the deterministic base-image spec hash for pool.
	SpecHash(cfg *config.Config, pool *config.Pool) (string, error)
	// CreateBase creates the stopped base image VM for a pool.
	CreateBase(ctx context.Context, name string, spec BaseSpec) error
	// Clone copies the stopped base image VM into a pool VM.
	Clone(ctx context.Context, from, to string, spec CloneSpec) error
	// Start boots a VM and waits until it is ready.
	Start(ctx context.Context, name string) error
	// Stop shuts a VM down cleanly.
	Stop(ctx context.Context, name string) error
	// ForceStop stops a VM's processes without waiting for a clean shutdown.
	ForceStop(ctx context.Context, name string) error
	// Delete removes a VM and its root disk, stopping it first if needed.
	Delete(ctx context.Context, name string) error
	// SaveLogs copies backend VM logs into the state directory and returns the
	// folder, or "" when there is nothing to save.
	SaveLogs(name string) (string, error)
	// Shell runs a command inside the VM and returns its stdout.
	Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error)
	// InteractiveShell attaches stdin/stdout/stderr to an interactive shell or
	// command inside the VM and returns its exit code.
	InteractiveShell(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// SetDiskIO applies disk caps and I/O priority to a running VM and returns
	// descriptions of what changed.
	SetDiskIO(name string, lim diskio.Limits, priority string) ([]string, error)
	// DiskIO reads the disk limits and priority a running VM currently has.
	DiskIO(name string) (DiskState, error)
	// ListDisks returns the persistent cache disks/volumes for this fleet.
	ListDisks(ctx context.Context) ([]Disk, error)
	// CreateDisk creates a persistent cache disk/volume of the given size.
	CreateDisk(ctx context.Context, name string, size config.Size) error
	// ResizeDisk grows an existing persistent cache disk/volume to size.
	ResizeDisk(ctx context.Context, name string, size config.Size) error
	// DeleteDisk removes a persistent cache disk/volume.
	DeleteDisk(ctx context.Context, name string) error
}

// BalloonProber is an optional interface implemented by backends (such as Lima)
// that must probe a hypervisor monitor socket to determine whether a running
// VM has virtio-balloon free-page reporting enabled.
type BalloonProber interface {
	HasBalloon(name string) (bool, error)
}

// HostKeyTruster is an optional interface implemented by backends (such as
// Lima 2.3+) whose control channel uses SSH and pins the guest SSH host key.
type HostKeyTruster interface {
	TrustHostKey(name, pub string, pin bool) error
}

// DiskUnlocker is an optional interface implemented by backends (such as Lima)
// whose persistent disks can keep stale attachment locks after a crash.
type DiskUnlocker interface {
	UnlockDisk(ctx context.Context, name string) error
}
