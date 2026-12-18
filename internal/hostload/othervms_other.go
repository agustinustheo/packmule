//go:build !linux && !darwin

package hostload

// OtherVMs finds other VMs only on Linux.
func OtherVMs(procRoot, limaHome string, ownedPIDs map[int]bool) []OtherVM { return nil }

// ProcessRSS is not known on this system.
func ProcessRSS(pid int) int64 { return 0 }
