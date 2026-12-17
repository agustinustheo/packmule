//go:build !linux

package hostload

// OtherVMs finds other VMs only on Linux.
func OtherVMs(procRoot, limaHome string) []OtherVM { return nil }
