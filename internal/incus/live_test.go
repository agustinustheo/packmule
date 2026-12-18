package incus

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/vm"
)

// TestLiveIncusRunnerDockerCacheDisk exercises a real local incusd daemon end
// to end when PACKMULE_LIVE_INCUS=1 is set: base build, runner + Docker +
// cache_disk custom block volume, noatime/commit=30 mount options, Docker
// container execution under egress: internet, fstrim, slot-clean bind mount,
// volume resize + automatic ext4 resize2fs on reboot, and clean teardown.
func TestLiveIncusRunnerDockerCacheDisk(t *testing.T) {
	if os.Getenv("PACKMULE_LIVE_INCUS") != "1" {
		t.Skip("set PACKMULE_LIVE_INCUS=1 on a Linux host with incusd to run live integration test")
	}
	ctx := t.Context()
	drv := &Driver{
		Owner:        "live-test-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		StateDir:     t.TempDir(),
		StartTimeout: 15 * time.Minute,
		Log:          os.Stderr,
	}
	cfg := &config.Config{
		Host: config.Host{
			Name:    "live-test",
			Backend: config.BackendIncus,
			DiskIO:  config.DiskIO{ReadBandwidth: 120 * config.MiB, WriteBandwidth: 60 * config.MiB, Priority: "low"},
		},
		Incus: config.Incus{
			Image:        "ubuntu-24.04",
			DNS:          []string{"1.1.1.1", "8.8.8.8"},
			StartTimeout: config.Duration(15 * time.Minute),
		},
	}
	pool := &config.Pool{
		Name:     "ltci",
		Kind:     config.KindRunner,
		CPUs:     2,
		Memory:   3 * config.GiB,
		Disk:     20 * config.GiB,
		Template: "ubuntu-24.04",
		Egress:   config.EgressInternet,
		Docker:   true,
		Runner: &config.RunnerSpec{
			Repo:      "acme/app",
			Version:   "2.333.1",
			Recycle:   config.RecycleSlot,
			KeepCache: true,
			CacheDisk: 10 * config.GiB,
		},
	}

	baseName := "packmule-ltci-base"
	vmName := "packmule-ltci-1"
	diskName := "ltci-1"
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = drv.Delete(cleanCtx, vmName)
		_ = drv.Delete(cleanCtx, baseName)
		_ = drv.DeleteDisk(cleanCtx, diskName)
	})

	t.Log("1. Creating 10GiB custom block cache volume")
	if err := drv.CreateDisk(ctx, diskName, 10*config.GiB); err != nil {
		t.Fatalf("CreateDisk: %v", err)
	}

	t.Log("2. Creating and provisioning runner+Docker base VM")
	if err := drv.CreateBase(ctx, baseName, vm.BaseSpec{Config: cfg, Pool: pool}); err != nil {
		t.Fatalf("CreateBase: %v", err)
	}
	if err := drv.Start(ctx, baseName); err != nil {
		t.Fatalf("Start base: %v", err)
	}
	if err := drv.Stop(ctx, baseName); err != nil {
		t.Fatalf("Stop base: %v", err)
	}

	t.Log("3. Cloning VM with cache volume and starting")
	cloneStart := time.Now()
	if err := drv.Clone(ctx, baseName, vmName, vm.CloneSpec{Config: cfg, Pool: pool, N: 1}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	t.Logf("Clone completed in %s", time.Since(cloneStart).Round(time.Millisecond))
	if err := drv.Start(ctx, vmName); err != nil {
		t.Fatalf("Start VM: %v", err)
	}

	t.Log("4. Verifying cache disk mount options, Docker data-root, container run, fstrim, and slot-clean")
	out, err := drv.Shell(ctx, vmName, nil, "sh", "-ec", `
		cat /etc/packmule/cache_disk
		awk '$2 == "/mnt/lima-ltci-1" {print "MOUNT=" $3 "," $4}' /proc/mounts
		docker info --format 'DOCKER_ROOT={{.DockerRootDir}} DOCKER_DRIVER={{.Driver}}'
		docker run --rm alpine:3.21 echo DOCKER_CONTAINER_OK
		fstrim -v /mnt/lima-ltci-1
		df -BG --output=size /mnt/lima-ltci-1 | tail -n 1
	`)
	if err != nil {
		t.Fatalf("guest verification failed: %v\nout:\n%s", err, out)
	}
	s := string(out)
	t.Logf("guest verification output:\n%s", s)
	for _, want := range []string{"/mnt/lima-ltci-1", "noatime", "commit=30", "DOCKER_ROOT=/mnt/lima-ltci-1/docker", "DOCKER_DRIVER=overlay2", "DOCKER_CONTAINER_OK"} {
		if !strings.Contains(s, want) {
			t.Errorf("guest output missing %q", want)
		}
	}

	// Install packmule-guest, configure runner, run slot-clean, and check bind mount has noatime + balloon=1.
	if _, err := drv.Shell(ctx, vmName, strings.NewReader(guest.InstallScript()), "sudo", "bash", "-s"); err != nil {
		t.Fatalf("install guest script: %v", err)
	}
	cfgIn, hash := guest.ConfigureInput(guest.Settings{Kind: config.KindRunner, Slots: 1, KeepCache: true})
	if _, err := drv.Shell(ctx, vmName, strings.NewReader(string(cfgIn)), "sudo", guest.GuestPath, "configure", hash); err != nil {
		t.Fatalf("guest configure: %v", err)
	}
	if _, err := drv.Shell(ctx, vmName, nil, "sudo", guest.GuestPath, "slot-clean", "1"); err != nil {
		t.Fatalf("slot-clean 1: %v", err)
	}
	stOut, err := drv.Shell(ctx, vmName, nil, "sh", "-ec", fmt.Sprintf(`
		sudo %s status
		awk '$2 == "/home/runner1" {print "SLOT_MOUNT=" $4}' /proc/mounts
	`, guest.GuestPath))
	if err != nil {
		t.Fatalf("guest status/slot mount check: %v\n%s", err, stOut)
	}
	t.Logf("guest status + slot mount:\n%s", stOut)
	if !strings.Contains(string(stOut), "balloon=1") || !strings.Contains(string(stOut), "clean=1") || !strings.Contains(string(stOut), "noatime") {
		t.Fatalf("unexpected guest status/slot mount:\n%s", stOut)
	}

	t.Log("5. Stopping VM, growing cache volume 10GiB -> 14GiB, restarting, and verifying automatic resize2fs")
	if err := drv.Stop(ctx, vmName); err != nil {
		t.Fatalf("Stop VM before resize: %v", err)
	}
	if err := drv.ResizeDisk(ctx, diskName, 14*config.GiB); err != nil {
		t.Fatalf("ResizeDisk: %v", err)
	}
	if err := drv.Start(ctx, vmName); err != nil {
		t.Fatalf("Start VM after resize: %v", err)
	}
	dfOut, err := drv.Shell(ctx, vmName, nil, "sh", "-ec", "df -B1 --output=size /mnt/lima-ltci-1 | tail -n 1")
	if err != nil {
		t.Fatalf("df after resize: %v", err)
	}
	bytesTotal, err := strconv.ParseInt(strings.TrimSpace(string(dfOut)), 10, 64)
	if err != nil || bytesTotal < int64(12*config.GiB) {
		t.Fatalf("cache disk size after resize = %d bytes (%q, err=%v), want > 12GiB", bytesTotal, strings.TrimSpace(string(dfOut)), err)
	}
	t.Logf("cache disk grew cleanly to %.2f GiB!", float64(bytesTotal)/float64(config.GiB))

	t.Log("6. Replacing the VM and checking that the Docker image stayed on the cache disk")
	if err := drv.Delete(ctx, vmName); err != nil {
		t.Fatalf("Delete VM: %v", err)
	}
	if err := drv.Clone(ctx, baseName, vmName, vm.CloneSpec{Config: cfg, Pool: pool, N: 1}); err != nil {
		t.Fatalf("Clone replacement: %v", err)
	}
	if err := drv.Start(ctx, vmName); err != nil {
		t.Fatalf("Start replacement: %v", err)
	}
	if out, err := drv.Shell(ctx, vmName, nil, "docker", "image", "inspect", "--format", "{{.Id}}", "alpine:3.21"); err != nil {
		t.Fatalf("alpine:3.21 is gone after VM replacement, so Docker images are not on the cache disk: %v\n%s", err, out)
	}
}
