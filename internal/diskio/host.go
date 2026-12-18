package diskio

// Finding is a host setting that makes a slow disk worse, and the commands
// that fix it.
type Finding struct {
	Message string
	Fix     string
}

// Host describes what the checks need to know about this host.
type Host struct {
	// LimaHome holds Lima's VM disks (empty for non-Lima backends).
	LimaHome string
	// StoragePath holds the VM disks when different from LimaHome (for example
	// an Incus storage pool path).
	StoragePath string
	// OwnedPIDs lists the hypervisor PIDs of VMs owned by this packmule config.
	OwnedPIDs map[int]bool
	// Priority is the lowest disk priority a pool asks for: normal, low or
	// idle.
	Priority string
	// ProcRoot and SysRoot default to /proc and /sys; tests set them.
	ProcRoot, SysRoot string
}

func (h Host) storagePath() string {
	if h.StoragePath != "" {
		return h.StoragePath
	}
	return h.LimaHome
}

func (h Host) proc() string {
	if h.ProcRoot != "" {
		return h.ProcRoot
	}
	return "/proc"
}

func (h Host) sys() string {
	if h.SysRoot != "" {
		return h.SysRoot
	}
	return "/sys"
}

// Pressure is the share of the last 10 seconds in which some or all
// processes waited for the disk.
type Pressure struct {
	Some float64 `json:"some"`
	Full float64 `json:"full"`
}
