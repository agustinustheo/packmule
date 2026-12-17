package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/fleet"
	"github.com/agustinustheo/packmule/internal/hostload"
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

func TestDoctorMemoryCheck(t *testing.T) {
	cfg, err := config.Parse([]byte(`
host: {reserve_memory: 2GiB}
pools:
  - name: build
    kind: buildbox
    vms: {max: 3}
    memory: 4GiB
    buildbox: {port: 2222}
`))
	if err != nil {
		t.Fatal(err)
	}
	var notes, oks []string
	add := func(ok bool, f string, v ...any) { oks = append(oks, fmt.Sprintf(f, v...)) }
	warn := func(f string, v ...any) { notes = append(notes, fmt.Sprintf(f, v...)) }
	load := hostload.Load{MemTotal: 15*int64(config.GiB) + 512*int64(config.MiB)}
	incus := []hostload.OtherVM{{PID: 7, Name: "runner", Manager: "incus", RSS: 5 * int64(config.GiB)}}
	memoryChecks(cfg, load, incus, add, warn)
	got := strings.Join(notes, "\n")
	for _, want := range []string{
		"other VM runner (pid 7) uses 5GiB", "incus config set runner limits.memory=5GiB",
		"packmule VMs may take up to 12GiB, other VMs use 5GiB and the reserve is 2GiB: more than the 15.5GiB of this host. Set host.max_vm_memory to at most 8GiB",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("doctor notes lack %q:\n%s", want, got)
		}
	}
	notes, oks = nil, nil
	small := hostload.Load{MemTotal: 10 * int64(config.GiB)}
	memoryChecks(cfg, small, incus, add, warn)
	if got := strings.Join(notes, "\n"); !strings.Contains(got, "Not even the largest VM (4GiB) fits") || strings.Contains(got, "max_vm_memory to at most") {
		t.Errorf("10 GiB minus 5 GiB of other VMs and the reserve holds no 4 GiB VM:\n%s", got)
	}
	notes, oks = nil, nil
	cfg.Host.MaxVMMemory = 4 * config.GiB
	memoryChecks(cfg, load, incus, add, warn)
	if len(oks) != 1 || !strings.Contains(oks[0], "up to 4GiB of packmule VMs") {
		t.Errorf("with max_vm_memory 4GiB it fits: %q %q", oks, notes)
	}
}

func TestStatusMemoryLine(t *testing.T) {
	got := memoryLine(&fleet.MemoryReport{Total: 16 * int64(config.GiB), Available: 4617089843, Reserve: 2 * int64(config.GiB), VMs: 4 * int64(config.GiB), Budget: 4 * int64(config.GiB), PSI: 9})
	if want := "Memory: 4.3GiB available of 16GiB (reserve 2GiB), packmule VMs 4GiB of 4GiB max, pressure 9%."; got != want {
		t.Errorf("memoryLine = %q, want %q", got, want)
	}
	got2 := memoryLine(&fleet.MemoryReport{
		Total: 16 * int64(config.GiB), Available: 4 * int64(config.GiB),
		Reserve: 2 * int64(config.GiB), MinAvailable: 3 * int64(config.GiB),
		VMs: 4 * int64(config.GiB), PSI: 2, MaxPSI: 2.5,
	})
	if want := "Memory: 4GiB available of 16GiB (reserve 2GiB, job floor 3GiB), packmule VMs 4GiB, pressure 2% (limit 2.5%)."; got2 != want {
		t.Errorf("memoryLine(floor+psi) = %q, want %q", got2, want)
	}
}
