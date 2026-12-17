package main

import (
	"testing"

	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/lima"
)

func TestStatusDiskColumn(t *testing.T) {
	for _, c := range []struct {
		in   *lima.DiskState
		want string
	}{
		{nil, "-"},
		{&lima.DiskState{Priority: "normal"}, "no caps (not QEMU)"},
		{&lima.DiskState{QEMU: true, Priority: "normal"}, "-/- -/- normal"},
		{&lima.DiskState{QEMU: true, Priority: "low", Limits: diskio.Limits{ReadBps: 60 << 20, WriteBps: 30 << 20, ReadIOPS: 1500, WriteIOPS: 600}}, "60MiB/30MiB 1500/600 low"},
		{&lima.DiskState{QEMU: true, Priority: "normal", Limits: diskio.Limits{ReadBps: 512 << 10, WriteBps: 1000}}, "512KiB/1000 -/- normal"},
	} {
		if got := vmDisk(c.in); got != c.want {
			t.Errorf("vmDisk(%+v) = %q, want %q", c.in, got, c.want)
		}
	}
}
