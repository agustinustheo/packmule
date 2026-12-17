package diskio

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ReadPressure reads the disk pressure from /proc/pressure/io.
func (h Host) ReadPressure() (Pressure, bool) {
	b, err := os.ReadFile(filepath.Join(h.proc(), "pressure", "io"))
	if err != nil {
		return Pressure{}, false
	}
	var p Pressure
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, ok := strings.CutPrefix(f[1], "avg10=")
		if !ok {
			continue
		}
		x, _ := strconv.ParseFloat(v, 64)
		switch f[0] {
		case "some":
			p.Some = x
		case "full":
			p.Full = x
		}
	}
	return p, true
}

// Disk returns the whole disk, such as sda or nvme0n1, that holds path.
func (h Host) Disk(path string) (string, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return "", err
	}
	major, minor := (st.Dev>>8)&0xfff|(st.Dev>>32)&^0xfff, st.Dev&0xff|(st.Dev>>12)&^0xff
	return h.diskOfDev(fmt.Sprintf("%d:%d", major, minor))
}

func (h Host) diskOfDev(dev string) (string, error) {
	link, err := filepath.EvalSymlinks(filepath.Join(h.sys(), "dev", "block", dev))
	if err != nil {
		return "", err
	}
	return h.wholeDisk(link), nil
}

// wholeDisk follows a partition to its disk and a device-mapper or md device
// to the first disk under it.
func (h Host) wholeDisk(dir string) string {
	for range 8 {
		if _, err := os.Stat(filepath.Join(dir, "partition")); err == nil {
			dir = filepath.Dir(dir)
			continue
		}
		slaves, _ := os.ReadDir(filepath.Join(dir, "slaves"))
		if len(slaves) == 0 {
			break
		}
		next, err := filepath.EvalSymlinks(filepath.Join(dir, "slaves", slaves[0].Name()))
		if err != nil {
			break
		}
		dir = next
	}
	return filepath.Base(dir)
}

// Scheduler returns the active I/O scheduler of the disk and the ones it
// offers.
func (h Host) Scheduler(disk string) (string, []string) {
	b, err := os.ReadFile(filepath.Join(h.sys(), "block", disk, "queue", "scheduler"))
	if err != nil {
		return "", nil
	}
	var active string
	var all []string
	for _, s := range strings.Fields(string(b)) {
		if strings.HasPrefix(s, "[") {
			s = strings.Trim(s, "[]")
			active = s
		}
		all = append(all, s)
	}
	return active, all
}

// Check looks for host settings that let VMs make the disk unusable for the
// owner.
func (h Host) Check() []Finding {
	disk, err := h.Disk(h.LimaHome)
	if err != nil {
		return nil
	}
	var out []Finding
	out = append(out, h.checkScheduler(disk)...)
	out = append(out, h.checkSwap(disk)...)
	out = append(out, h.checkDirty()...)
	out = append(out, h.checkOtherVMs()...)
	return out
}

func (h Host) checkScheduler(disk string) []Finding {
	if h.Priority != "low" && h.Priority != "idle" {
		return nil
	}
	active, all := h.Scheduler(disk)
	if active == "bfq" || (h.Priority == "idle" && active == "mq-deadline") {
		return nil
	}
	fix := fmt.Sprintf("echo bfq | sudo tee /sys/block/%[1]s/queue/scheduler\n"+
		"echo 'ACTION==\"add|change\", KERNEL==\"%[1]s\", ATTR{queue/scheduler}=\"bfq\"' | sudo tee /etc/udev/rules.d/60-packmule-bfq.rules", disk)
	hasBFQ := false
	for _, s := range all {
		hasBFQ = hasBFQ || s == "bfq"
	}
	if !hasBFQ {
		fix = "sudo modprobe bfq && echo bfq | sudo tee /etc/modules-load.d/bfq.conf\n" + fix
	}
	return []Finding{{
		Message: fmt.Sprintf("disk %s uses the %s scheduler, which ignores the %s disk priority of the VMs", disk, active, h.Priority),
		Fix:     fix,
	}}
}

func (h Host) checkSwap(disk string) []Finding {
	f, err := os.Open(filepath.Join(h.proc(), "swaps"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Finding
	sc := bufio.NewScanner(f)
	sc.Scan() // the header
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || strings.Contains(fields[0], "zram") {
			continue
		}
		var on string
		if fields[1] == "partition" {
			link, err := filepath.EvalSymlinks(filepath.Join(h.sys(), "class", "block", filepath.Base(fields[0])))
			if err != nil {
				continue
			}
			on = h.wholeDisk(link)
		} else {
			on, err = h.Disk(fields[0])
			if err != nil {
				continue
			}
		}
		if on != disk {
			continue
		}
		out = append(out, Finding{
			Message: fmt.Sprintf("swap %s is on %s, the disk the VMs use: when memory runs low, swapping and the VMs fight for the disk", fields[0], disk),
			Fix: fmt.Sprintf("sudo apt install systemd-zram-generator   # or your distribution's zram package\n"+
				"sudo swapoff %s   # then remove it from /etc/fstab", fields[0]),
		})
	}
	return out
}

func (h Host) checkDirty() []Finding {
	read := func(name string) int64 {
		b, _ := os.ReadFile(filepath.Join(h.proc(), "sys", "vm", name))
		v, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		return v
	}
	limit := read("dirty_bytes")
	if limit == 0 {
		limit = read("dirty_ratio") * memTotal(h.proc()) / 100
	}
	const most = 512 << 20
	if limit <= most {
		return nil
	}
	return []Finding{{
		Message: fmt.Sprintf("up to %d MiB of unwritten data may pile up before writers wait: flushing it stalls every program that touches the disk", limit>>20),
		Fix: "printf 'vm.dirty_bytes = 268435456\\nvm.dirty_background_bytes = 67108864\\n' | sudo tee /etc/sysctl.d/60-packmule-writeback.conf\n" +
			"sudo sysctl --system",
	}}
}

func memTotal(proc string) int64 {
	b, _ := os.ReadFile(filepath.Join(proc, "meminfo"))
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			kb, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			return kb << 10
		}
	}
	return 0
}

// checkOtherVMs finds QEMU processes that are not packmule's VMs, such as an
// Incus VM. packmule cannot see or set their caps.
func (h Host) checkOtherVMs() []Finding {
	entries, _ := os.ReadDir(h.proc())
	var out []Finding
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(h.proc(), e.Name(), "cmdline"))
		if err != nil || len(b) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
		if !strings.HasPrefix(filepath.Base(args[0]), "qemu-system") || strings.Contains(string(b), h.LimaHome) {
			continue
		}
		name := "?"
		for i, a := range args[:len(args)-1] {
			if a == "-name" {
				name = args[i+1]
				if v, ok := strings.CutPrefix(name, "guest="); ok {
					name = v
				}
				name, _, _ = strings.Cut(name, ",")
			}
		}
		f := Finding{
			Message: fmt.Sprintf("QEMU process %s (VM %s) is not a packmule VM: packmule does not limit its disk use", e.Name(), name),
			Fix:     "cap it in the tool that runs it",
		}
		if strings.Contains(string(b), "incus") || strings.Contains(string(b), "lxd") {
			f.Fix = fmt.Sprintf("incus config device override %s root limits.read=60MB limits.write=30MB   # if it has no caps yet", name)
		}
		out = append(out, f)
	}
	return out
}
