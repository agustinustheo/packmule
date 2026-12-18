//go:build unix

package incus

import (
	"os"
	"os/signal"
	"syscall"
)

func notifyWinch(ch chan<- os.Signal) {
	signal.Notify(ch, syscall.SIGWINCH)
}

func stopNotify(ch chan<- os.Signal) {
	signal.Stop(ch)
}

func sigkillNum() int {
	return int(syscall.SIGKILL)
}
