//go:build !unix

package incus

import "os"

func notifyWinch(ch chan<- os.Signal) {}

func stopNotify(ch chan<- os.Signal) {}

func sigkillNum() int { return 9 }
