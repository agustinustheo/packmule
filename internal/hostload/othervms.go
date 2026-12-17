package hostload

// OtherVM is a VM on this host that packmule does not run, such as an Incus
// VM. packmule cannot limit it, but its memory counts: the host has less to
// give to packmule's VMs.
type OtherVM struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	// Manager is incus or lxd when one of them runs the VM, else empty.
	Manager string `json:"manager,omitempty"`
	// RSS is the memory the VM uses now, in bytes.
	RSS int64 `json:"rss"`
}
