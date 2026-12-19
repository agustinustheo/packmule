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

// QEMUArch maps Go's GOARCH to QEMU's architecture name.
func QEMUArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return ""
	}
}

func QEMUBalloonSupported() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	balloonProbeOnce.Do(func() {
		if arch := QEMUArch(runtime.GOARCH); arch != "" {
			out, err := exec.Command("qemu-system-"+arch, "-device", "virtio-balloon-pci,help").CombinedOutput()
			balloonSupported = err == nil && strings.Contains(string(out), "free-page-reporting")
		}
	})
	return balloonSupported
}

func qemuBalloonEnv(goos, goarch string, getenv func(string) string, supported func() bool) string {
	arch := QEMUArch(goarch)
	if goos != "linux" || arch == "" {
		return ""
	}
	envKey := "QEMU_SYSTEM_" + strings.ToUpper(arch)
	if getenv(envKey) != "" || !supported() {
		return ""
	}
	return envKey + "=qemu-system-" + arch + " -device virtio-balloon-pci,id=packmule-balloon,free-page-reporting=on"
}

func isBalloonStartError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"virtio-balloon", "packmule-balloon", "free-page-reporting", "only one balloon", "qemu_system_"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
