package lima

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/vm"
)

type Disk = vm.Disk

type limaDisk struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Instance string `json:"instance"`
}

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

func ParseDiskList(out []byte) ([]Disk, error) {
	raw, err := parseJSONLines[limaDisk](out, "limactl disk list output")
	if err != nil {
		return nil, err
	}
	list := make([]Disk, len(raw))
	for i, d := range raw {
		list[i] = Disk{Name: d.Name, Size: d.Size, Instance: d.Instance}
	}
	return list, nil
}

func (l *Limactl) CreateDisk(ctx context.Context, name string, size config.Size) error {
	return l.run(ctx, "creating cache disk "+name, "disk", "create", "--tty=false", "--format", "raw", "--size", fmt.Sprintf("%dMiB", size.MiB()), name)
}

func (l *Limactl) ResizeDisk(ctx context.Context, name string, size config.Size) error {
	return l.run(ctx, "resizing cache disk "+name, "disk", "resize", "--tty=false", "--size", fmt.Sprintf("%dMiB", size.MiB()), name)
}

func (l *Limactl) UnlockDisk(ctx context.Context, name string) error {
	return l.run(ctx, "unlocking cache disk "+name, "disk", "unlock", "--tty=false", name)
}

func (l *Limactl) DeleteDisk(ctx context.Context, name string) error {
	return l.run(ctx, "deleting cache disk "+name, "disk", "delete", "--tty=false", name)
}
