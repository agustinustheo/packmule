package lima

import (
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

var (
	balloonProbeOnce sync.Once
	balloonSupported bool
	balloonDisabled  atomic.Bool
)

// qemuArchName maps Go's GOARCH to QEMU's binary and Lima env-var suffix.
func qemuArchName(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return ""
	}
}

// QEMUBalloonSupported reports whether this Linux host's QEMU binary supports
// virtio-balloon-pci with free-page-reporting.
func QEMUBalloonSupported() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	balloonProbeOnce.Do(func() {
		arch := qemuArchName(runtime.GOARCH)
		if arch == "" {
			return
		}
		out, err := exec.Command("qemu-system-"+arch, "-device", "virtio-balloon-pci,help").CombinedOutput()
		if err == nil && strings.Contains(string(out), "free-page-reporting") {
			balloonSupported = true
		}
	})
	return balloonSupported
}

// qemuBalloonEnv returns a KEY=VALUE environment override so Lima's QEMU driver
// attaches a virtio-balloon-pci device with free-page-reporting=on, or "" when
// not applicable (non-Linux, unsupported QEMU, or caller already set the env var).
func qemuBalloonEnv(goos, goarch string, getenv func(string) string, supported func() bool) string {
	if goos != "linux" {
		return ""
	}
	arch := qemuArchName(goarch)
	if arch == "" {
		return ""
	}
	envKey := "QEMU_SYSTEM_" + strings.ToUpper(arch)
	if getenv(envKey) != "" {
		return ""
	}
	if !supported() {
		return ""
	}
	return envKey + "=qemu-system-" + arch + " -device virtio-balloon-pci,id=packmule-balloon,free-page-reporting=on"
}

// isBalloonStartError reports whether a limactl start error looks like QEMU or
// Lima rejecting the injected virtio-balloon-pci device or QEMU_SYSTEM_* value.
func isBalloonStartError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"virtio-balloon",
		"packmule-balloon",
		"free-page-reporting",
		"only one balloon",
		"qemu_system_",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
