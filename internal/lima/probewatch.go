package lima

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Lima's host agent runs each readiness requirement of `limactl start` as an
// ssh command without a timeout. Now and then the end of such a session is
// lost in Lima's port forwarding: sshd in the VM and ssh on the host each wait
// for the other, and the start hangs until its timeout (30 minutes), although
// the VM is fine. A new ssh connection works at once, and when the stuck ssh
// is stopped, Lima retries the requirement and the start goes on.
//
// watchProbes finds such sessions while a start runs. Every packmule VM writes
// /run/packmule/ready when it is set up. Once a fresh ssh connection sees that
// file, no requirement has a reason to run longer than a few seconds, so any
// ssh of the host agent that is older than stuckAfter is stopped.
const (
	stuckAfter      = 2 * time.Minute
	probeWatchEvery = 20 * time.Second
)

func (l *Limactl) watchProbes(ctx context.Context, name string) {
	wait := time.NewTimer(stuckAfter)
	select {
	case <-ctx.Done():
		wait.Stop()
		return
	case <-wait.C:
	}
	l.unstickProbes(ctx, name)
	t := time.NewTicker(probeWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		l.unstickProbes(ctx, name)
	}
}

func (l *Limactl) unstickProbes(ctx context.Context, name string) {
	dir := filepath.Join(l.Home, name)
	data, err := os.ReadFile(filepath.Join(dir, "ha.pid"))
	if err != nil {
		return
	}
	ha, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return
	}
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=", "-o", "ppid=", "-o", "etime=", "-o", "comm=").Output()
	if err != nil {
		return
	}
	stuck := stuckSSH(string(out), ha, stuckAfter)
	if len(stuck) == 0 || !l.vmReady(ctx, dir, name) {
		return
	}
	for _, pid := range stuck {
		if err := syscall.Kill(pid, syscall.SIGTERM); err == nil {
			fmt.Fprintf(l.logw(), "packmule: %s is set up, but a Lima readiness check (ssh pid %d) has hung for over %s; stopped it so Lima checks again\n", name, pid, stuckAfter)
		}
	}
}

// vmReady reports whether a new ssh connection to the VM, which bypasses
// Lima's shared connection, finds /run/packmule/ready.
func (l *Limactl) vmReady(ctx context.Context, dir, name string) bool {
	cfg := filepath.Join(dir, "ssh.config")
	if _, err := os.Stat(cfg); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "ssh", "-F", cfg,
		"-o", "ControlMaster=no", "-o", "ControlPath=none",
		"-o", "ConnectTimeout=10", "-o", "BatchMode=yes",
		"lima-"+name, "test", "-f", "/run/packmule/ready")
	c.Stdin = nil
	return c.Run() == nil
}

// stuckSSH returns the ssh processes in ps output (pid, ppid, elapsed time,
// command) that are children of parent and older than limit.
func stuckSSH(ps string, parent int, limit time.Duration) []int {
	var pids []int
	for _, line := range strings.Split(ps, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		age, err3 := parseEtime(f[2])
		if err1 != nil || err2 != nil || err3 != nil || ppid != parent {
			continue
		}
		if filepath.Base(strings.Join(f[3:], " ")) != "ssh" || age < limit {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// parseEtime parses the elapsed time of ps: [[dd-]hh:]mm:ss.
func parseEtime(s string) (time.Duration, error) {
	days := 0
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, err
		}
		days, s = n, rest
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("elapsed time %q is not valid", s)
	}
	total := 0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, err
		}
		total = total*60 + n
	}
	return time.Duration(days)*24*time.Hour + time.Duration(total)*time.Second, nil
}
