package lima

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/vm"
)

// Disk is one persistent disk reported by the Lima backend.
type Disk = vm.Disk

// limaDisk matches the JSON wire format printed by `limactl disk list --json`.
type limaDisk struct {
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Format     string `json:"format"`
	Dir        string `json:"dir"`
	Instance   string `json:"instance"`
	MountPoint string `json:"mountPoint"`
}

func (d limaDisk) toVM() Disk {
	return Disk{
		Name:     d.Name,
		Size:     d.Size,
		Instance: d.Instance,
	}
}

// ListDisks lists all Lima disks in this fleet's Lima home.
func (l *Limactl) ListDisks(ctx context.Context) ([]Disk, error) {
	if l.Home != "" {
		if _, err := os.Stat(filepath.Join(l.Home, "_disks")); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	c := l.cmd(ctx, "disk", "list", "--json")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("limactl disk list failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return ParseDiskList(out)
}

// ParseDiskList reads the output of `limactl disk list --json`: one JSON object per line.
func ParseDiskList(out []byte) ([]Disk, error) {
	var list []Disk
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var d limaDisk
		if err := json.Unmarshal(line, &d); err != nil {
			return nil, fmt.Errorf("cannot read limactl disk list output: %w", err)
		}
		list = append(list, d.toVM())
	}
	return list, sc.Err()
}

// CreateDisk creates a sparse raw Lima persistent disk with the requested size.
// Raw avoids qcow2 write amplification on slow SSDs and avoids Lima's qcow2-to-raw
// conversion on macOS vz.
func (l *Limactl) CreateDisk(ctx context.Context, name string, size config.Size) error {
	return l.run(ctx, "creating cache disk "+name, "disk", "create", "--tty=false", "--format", "raw", "--size", fmt.Sprintf("%dMiB", size.MiB()), name)
}

// ResizeDisk grows an existing Lima persistent disk to the requested size.
func (l *Limactl) ResizeDisk(ctx context.Context, name string, size config.Size) error {
	return l.run(ctx, "resizing cache disk "+name, "disk", "resize", "--tty=false", "--size", fmt.Sprintf("%dMiB", size.MiB()), name)
}

// UnlockDisk clears a stale attachment lock on a Lima disk.
func (l *Limactl) UnlockDisk(ctx context.Context, name string) error {
	return l.run(ctx, "unlocking cache disk "+name, "disk", "unlock", "--tty=false", name)
}

// DeleteDisk removes a Lima persistent disk.
func (l *Limactl) DeleteDisk(ctx context.Context, name string) error {
	return l.run(ctx, "deleting cache disk "+name, "disk", "delete", "--tty=false", name)
}
