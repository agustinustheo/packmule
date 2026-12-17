package diskio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHost builds a /proc and /sys with disk sda: partitions sda2 (under the
// device-mapper disk dm-0) and sda3 (swap), and a zram swap.
func fakeHost(t *testing.T, scheduler string) Host {
	root := t.TempDir()
	h := Host{LimaHome: "/home/u/.local/share/packmule/lima", ProcRoot: filepath.Join(root, "proc"), SysRoot: filepath.Join(root, "sys")}
	write := func(path, s string) {
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, path string) {
		p := filepath.Join(root, path)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.Symlink(filepath.Join(root, target), p); err != nil {
			t.Fatal(err)
		}
	}
	write("sys/devices/pci/block/sda/queue/scheduler", scheduler+"\n")
	write("sys/devices/pci/block/sda/sda2/partition", "2\n")
	write("sys/devices/pci/block/sda/sda3/partition", "3\n")
	write("sys/devices/virtual/block/dm-0/queue/scheduler", "[none]\n")
	link("sys/devices/pci/block/sda/sda2", "sys/devices/virtual/block/dm-0/slaves/sda2")
	link("sys/devices/virtual/block/dm-0", "sys/dev/block/253:0")
	link("sys/devices/pci/block/sda/sda3", "sys/class/block/sda3")
	link("sys/devices/pci/block/sda", "sys/block/sda")
	write("proc/swaps", "Filename Type Size Used Priority\n/dev/sda3 partition 8388604 0 -2\n/dev/zram0 partition 4194300 0 100\n")
	write("proc/sys/kernel/osrelease", "6.8.0-147-generic\n")
	write("proc/meminfo", "MemTotal:       16303216 kB\n")
	write("proc/sys/vm/dirty_bytes", "0\n")
	write("proc/sys/vm/dirty_ratio", "20\n")
	write("proc/pressure/io", "some avg10=12.50 avg60=3.00 avg300=1.00 total=1\nfull avg10=4.25 avg60=1.00 avg300=0.50 total=1\n")
	write("proc/100/cmdline", "/usr/bin/qemu-system-x86_64\x00-name\x00guest=incus-runner,debug-threads=on\x00-drive\x00file=/var/lib/incus/disk\x00")
	write("proc/200/cmdline", "/usr/bin/qemu-system-x86_64\x00-drive\x00file="+h.LimaHome+"/pm-ci-1/diffdisk\x00")
	write("proc/300/cmdline", "/usr/bin/bash\x00")
	return h
}

func TestDiskOfDevFollowsDeviceMapperToTheDisk(t *testing.T) {
	h := fakeHost(t, "[mq-deadline] none")
	if d, err := h.diskOfDev("253:0"); err != nil || d != "sda" {
		t.Fatalf("diskOfDev = %q, %v, want sda", d, err)
	}
}

func TestSchedulerCheck(t *testing.T) {
	h := fakeHost(t, "[mq-deadline] none")
	h.Priority = "normal"
	if f := h.checkScheduler("sda"); len(f) != 0 {
		t.Errorf("normal priority needs no scheduler: %v", f)
	}
	h.Priority = "idle"
	if f := h.checkScheduler("sda"); len(f) != 0 {
		t.Errorf("mq-deadline honors the idle class: %v", f)
	}
	os.WriteFile(filepath.Join(h.ProcRoot, "sys/kernel/osrelease"), []byte("5.10.0-28-amd64\n"), 0o644)
	if f := h.checkScheduler("sda"); len(f) != 1 {
		t.Errorf("mq-deadline ignores the idle class before Linux 5.14: %v", f)
	}
	h.Priority = "low"
	f := h.checkScheduler("sda")
	if len(f) != 1 || !strings.Contains(f[0].Message, "mq-deadline scheduler") || !strings.Contains(f[0].Fix, "sudo modprobe bfq") || !strings.Contains(f[0].Fix, "/sys/block/sda/queue/scheduler") {
		t.Fatalf("low priority on mq-deadline without bfq: %+v", f)
	}
	h = fakeHost(t, "mq-deadline [bfq] none")
	h.Priority = "low"
	if f := h.checkScheduler("sda"); len(f) != 0 {
		t.Errorf("bfq honors the low priority: %v", f)
	}
}

func TestSwapCheck(t *testing.T) {
	h := fakeHost(t, "[bfq]")
	if f := h.checkSwap("sda"); len(f) != 0 {
		t.Errorf("zram in front of the disk swap is the recommended setup: %v", f)
	}
	os.WriteFile(filepath.Join(h.ProcRoot, "swaps"), []byte("Filename Type Size Used Priority\n/dev/sda3 partition 8388604 0 -2\n"), 0o644)
	f := h.checkSwap("sda")
	if len(f) != 1 || !strings.Contains(f[0].Message, "swap /dev/sda3 is on sda") || !strings.Contains(f[0].Fix, "zram-generator.conf") {
		t.Fatalf("swap on the VM disk without zram: %+v", f)
	}
	if f := h.checkSwap("nvme0n1"); len(f) != 0 {
		t.Errorf("swap on another disk is fine: %v", f)
	}
}

func TestCheckWithoutABlockDevice(t *testing.T) {
	h := fakeHost(t, "[bfq]")
	h.LimaHome = filepath.Join(t.TempDir(), "missing")
	// The fake /sys has no entry for the real disk: the lookup gets that far.
	if _, err := h.Disk(h.LimaHome); err == nil || !strings.Contains(err.Error(), "dev/block") {
		t.Errorf("a missing Lima home is looked up through its parent, got %v", err)
	}
	f := h.Check()
	if len(f) < 3 || !strings.Contains(f[0].Message, "cannot find the disk that holds the VMs") {
		t.Fatalf("an unknown disk is reported, and the dirty and other-VM checks still run: %+v", f)
	}
}

func TestDirtyCheck(t *testing.T) {
	h := fakeHost(t, "[bfq]")
	f := h.checkDirty()
	if len(f) != 1 || !strings.Contains(f[0].Message, "3184 MiB") || !strings.Contains(f[0].Fix, "vm.dirty_bytes = 268435456") {
		t.Fatalf("20%% of 16 GB: %+v", f)
	}
	os.WriteFile(filepath.Join(h.ProcRoot, "sys/vm/dirty_bytes"), []byte("268435456\n"), 0o644)
	if f := h.checkDirty(); len(f) != 0 {
		t.Errorf("256 MiB is fine: %v", f)
	}
}

func TestOtherVMsCheck(t *testing.T) {
	h := fakeHost(t, "[bfq]")
	f := h.checkOtherVMs()
	if len(f) != 1 || !strings.Contains(f[0].Message, "QEMU process 100 (VM incus-runner)") || !strings.Contains(f[0].Fix, "incus config device override incus-runner root") {
		t.Fatalf("only the Incus VM is reported: %+v", f)
	}
}

func TestReadPressure(t *testing.T) {
	p, ok := fakeHost(t, "[bfq]").ReadPressure()
	if !ok || p.Some != 12.5 || p.Full != 4.25 {
		t.Fatalf("ReadPressure = %+v, %v", p, ok)
	}
}

func TestWeightCheck(t *testing.T) {
	const agent = "user.slice/user-1000.slice/user@1000.service"
	setup := func(scheduler, priority, self string, weights map[string]string) Host {
		h := fakeHost(t, scheduler)
		h.Priority = priority
		os.MkdirAll(filepath.Join(h.ProcRoot, "self"), 0o755)
		os.WriteFile(filepath.Join(h.ProcRoot, "self", "cgroup"), []byte("0::/"+self+"\n"), 0o644)
		for path, w := range weights {
			p := filepath.Join(h.SysRoot, "fs", "cgroup", path)
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte(w), 0o644)
		}
		return h
	}
	userUnit := agent + "/app.slice/packmule-agent.service"
	f := setup("mq-deadline [bfq]", "low", userUnit, map[string]string{agent + "/io.bfq.weight": "default 100\n"}).checkWeight("sda")
	if len(f) != 1 || !strings.Contains(f[0].Message, "by the weight of "+agent+" (100); disk_io.priority only orders the VMs inside it") ||
		!strings.Contains(f[0].Message, "every program of user 1000") || f[0].Fix != "sudo systemctl set-property user@1000.service IOWeight=10" {
		t.Fatalf("the default weight of the user manager: %+v", f)
	}
	if f := setup("mq-deadline [bfq]", "low", userUnit, map[string]string{agent + "/io.bfq.weight": "default 10\n"}).checkWeight("sda"); len(f) != 0 {
		t.Errorf("weight 10 keeps the VMs behind other services: %v", f)
	}
	if f := setup("mq-deadline [bfq]", "normal", userUnit, map[string]string{agent + "/io.bfq.weight": "default 100\n"}).checkWeight("sda"); len(f) != 0 {
		t.Errorf("normal priority asks for nothing: %v", f)
	}
	if f := setup("[mq-deadline] bfq", "idle", userUnit, map[string]string{agent + "/io.bfq.weight": "default 100\n"}).checkWeight("sda"); len(f) != 0 {
		t.Errorf("only BFQ shares the disk by weight: %v", f)
	}
	// doctor in an SSH session: the agent's user unit is still under
	// user@1000.service. Without the io controller there, the weight of the
	// nearest ancestor with it counts.
	f = setup("[bfq]", "idle", "user.slice/user-1000.slice/session-3.scope", map[string]string{"user.slice/user-1000.slice/io.weight": "default 100\n"}).checkWeight("sda")
	if len(f) != 1 || !strings.Contains(f[0].Message, "by the weight of user.slice/user-1000.slice (100)") || f[0].Fix != "sudo systemctl set-property user@1000.service IOWeight=10" {
		t.Fatalf("from a session scope: %+v", f)
	}
	f = setup("[bfq]", "low", "system.slice/packmule.service", map[string]string{"system.slice/packmule.service/io.weight": "default 100\n"}).checkWeight("sda")
	if len(f) != 1 || !strings.Contains(f[0].Message, "by the weight of system.slice/packmule.service (100)") || strings.Contains(f[0].Message, "every program") ||
		f[0].Fix != "sudo systemctl set-property packmule.service IOWeight=10" {
		t.Fatalf("a system service: %+v", f)
	}
}
