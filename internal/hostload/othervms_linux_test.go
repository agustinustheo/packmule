package hostload

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOtherVMs(t *testing.T) {
	proc := t.TempDir()
	home := "/home/u/.packmule/abc"
	write := func(pid, file, s string) {
		os.MkdirAll(filepath.Join(proc, pid), 0o755)
		os.WriteFile(filepath.Join(proc, pid, file), []byte(s), 0o644)
	}
	write("100", "cmdline", "/usr/bin/qemu-system-x86_64\x00-name\x00runner\x00-drive\x00file=/var/lib/incus/disk\x00")
	write("100", "status", "Name:\tqemu\nVmRSS:\t 5242880 kB\n")
	write("200", "cmdline", "/usr/bin/qemu-system-x86_64\x00-drive\x00file="+home+"/packmule-ci-1/diffdisk\x00")
	write("300", "cmdline", "/usr/bin/bash\x00")
	vms := OtherVMs(proc, home)
	if len(vms) != 1 || vms[0] != (OtherVM{PID: 100, Name: "runner", Manager: "incus", RSS: 5 << 30}) {
		t.Fatalf("OtherVMs = %+v", vms)
	}
}
