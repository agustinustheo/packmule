package lima

import "testing"

func TestQEMUBalloonEnv(t *testing.T) {
	empty := func(string) string { return "" }
	yes := func() bool { return true }
	no := func() bool { return false }

	wantX86 := "QEMU_SYSTEM_X86_64=qemu-system-x86_64 -device virtio-balloon-pci,id=packmule-balloon,free-page-reporting=on"
	if got := qemuBalloonEnv("linux", "amd64", empty, yes); got != wantX86 {
		t.Fatalf("linux/amd64 = %q, want %q", got, wantX86)
	}
	wantARM := "QEMU_SYSTEM_AARCH64=qemu-system-aarch64 -device virtio-balloon-pci,id=packmule-balloon,free-page-reporting=on"
	if got := qemuBalloonEnv("linux", "arm64", empty, yes); got != wantARM {
		t.Fatalf("linux/arm64 = %q, want %q", got, wantARM)
	}
	if got := qemuBalloonEnv("darwin", "arm64", empty, yes); got != "" {
		t.Fatalf("darwin must not set QEMU_SYSTEM_*, got %q", got)
	}
	if got := qemuBalloonEnv("linux", "amd64", empty, no); got != "" {
		t.Fatalf("unsupported QEMU must not set env, got %q", got)
	}
	preset := func(k string) string {
		if k == "QEMU_SYSTEM_X86_64" {
			return "custom-qemu"
		}
		return ""
	}
	if got := qemuBalloonEnv("linux", "amd64", preset, yes); got != "" {
		t.Fatalf("caller override must be preserved, got %q", got)
	}
}
