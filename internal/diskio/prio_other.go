//go:build !linux

package diskio

import "errors"

// ErrUnsupported is returned where the host has no per-process disk
// priority.
var ErrUnsupported = errors.New("disk priority works only on Linux")

func SetPriority(pid int, priority string) (bool, error) {
	if priority == "" || priority == "normal" {
		return false, nil
	}
	return false, ErrUnsupported
}

func Priority(pid int) (string, error) { return "normal", nil }
