package incus

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// procCreds are the user, group and supplementary groups of a process, as
// /proc/PID/status lists them.
type procCreds struct {
	UID, GID uint32
	Groups   []uint32
}

// socketPerm is the owner, group and mode of the Incus socket file.
type socketPerm struct {
	UID, GID uint32
	Mode     os.FileMode
}

// canConnect reports whether a process with creds c may connect to the
// socket. Connecting to a Unix socket needs write permission on its file.
func (p socketPerm) canConnect(c procCreds) bool {
	switch {
	case c.UID == 0:
		return true
	case c.UID == p.UID:
		return p.Mode&0o200 != 0
	case c.GID == p.GID || slices.Contains(c.Groups, p.GID):
		return p.Mode&0o020 != 0
	default:
		return p.Mode&0o002 != 0
	}
}

// parseProcStatus reads the filesystem UID and GID, which the kernel
// checks file access with, and the supplementary groups from the contents
// of /proc/PID/status.
func parseProcStatus(data []byte) (procCreds, error) {
	var c procCreds
	var haveUID, haveGID bool
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(val)
		switch key {
		case "Uid", "Gid":
			// Real, effective, saved set and filesystem IDs.
			if len(fields) < 4 {
				return procCreds{}, fmt.Errorf("malformed %s line in process status", key)
			}
			n, err := strconv.ParseUint(fields[3], 10, 32)
			if err != nil {
				return procCreds{}, fmt.Errorf("malformed %s line in process status: %w", key, err)
			}
			if key == "Uid" {
				c.UID, haveUID = uint32(n), true
			} else {
				c.GID, haveGID = uint32(n), true
			}
		case "Groups":
			for _, f := range fields {
				n, err := strconv.ParseUint(f, 10, 32)
				if err != nil {
					return procCreds{}, fmt.Errorf("malformed Groups line in process status: %w", err)
				}
				c.Groups = append(c.Groups, uint32(n))
			}
		}
	}
	if err := sc.Err(); err != nil {
		return procCreds{}, err
	}
	if !haveUID || !haveGID {
		return procCreds{}, fmt.Errorf("process status has no Uid or Gid line")
	}
	return c, nil
}

// AccessProbe finds out why a process cannot open the Incus socket even
// though the user's account may. Each field can be replaced in tests.
type AccessProbe struct {
	// Socket is the Incus socket path.
	Socket string
	// StatSocket returns the owner, group and mode of the socket.
	StatSocket func(path string) (socketPerm, error)
	// ReadFile reads /proc/self/status, /proc/self/cgroup and
	// /proc/PID/status.
	ReadFile func(path string) ([]byte, error)
	// AccountGroups returns the groups of the user account with uid, as
	// /etc/group lists them now. A process keeps the groups it started
	// with, so this can list a group that a running process lacks.
	AccountGroups func(uid uint32) ([]uint32, error)
	// ManagerPID returns the PID of the running systemd user manager
	// (user@UID.service), or 0 if none runs.
	ManagerPID func(ctx context.Context, uid uint32) (int, error)
	// GroupName returns the name of a group, such as incus-admin, or ""
	// if it has none.
	GroupName func(gid uint32) string
}

// NewAccessProbe returns a probe of the real host for the socket path.
func NewAccessProbe(socket string) *AccessProbe {
	return &AccessProbe{
		Socket:        socket,
		StatSocket:    statSocket,
		ReadFile:      os.ReadFile,
		AccountGroups: accountGroups,
		ManagerPID:    managerPID,
		GroupName:     groupName,
	}
}

// SocketPath returns the Incus socket path the driver connects to.
func (d *Driver) SocketPath() string { return d.socketPath() }

// SelfHint returns a hint when this process cannot connect to the socket
// but the user's account is in the socket's group: the process started
// before the user joined the group.
func (p *AccessProbe) SelfHint() string {
	perm, self, ok := p.accountHasGroup()
	if !ok || perm.canConnect(self) {
		return ""
	}
	name := p.GroupName(perm.GID)
	group := groupLabel(name, perm.GID)
	// A process that the systemd user manager started, such as the agent
	// service or a terminal of a desktop session, has the groups of the
	// manager, and a new login does not restart a manager that still runs.
	cg, _ := p.ReadFile("/proc/self/cgroup")
	if strings.Contains(string(cg), fmt.Sprintf("/user@%d.service/", self.UID)) {
		return fmt.Sprintf("this process lacks %s, which may connect to %s: the systemd user manager that started it began before your user joined the group. %s", group, p.Socket, restartAdvice(self.UID))
	}
	newgrp := ""
	if name != "" {
		newgrp = fmt.Sprintf(", or run `newgrp %s`", name)
	}
	return fmt.Sprintf("this login session lacks %s, which may connect to %s: it started before your user joined the group. Log out and back in%s, then try again", group, p.Socket, newgrp)
}

// ManagerHint returns a hint when the running systemd user manager of
// this user cannot connect to the socket but the user's account is in the
// socket's group. The manager then starts the agent service without the
// group, and the agent cannot reach incusd.
func (p *AccessProbe) ManagerHint(ctx context.Context) string {
	perm, self, ok := p.accountHasGroup()
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	pid, err := p.ManagerPID(ctx, self.UID)
	cancel()
	if err != nil || pid <= 0 {
		return ""
	}
	mgr, err := p.creds("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil || mgr.UID != self.UID || perm.canConnect(mgr) {
		return ""
	}
	return fmt.Sprintf("the systemd user manager (user@%d.service, PID %d) lacks %s, which may connect to %s: it started before your user joined the group, so the agent service it starts cannot reach incusd. %s",
		self.UID, pid, groupLabel(p.GroupName(perm.GID), perm.GID), p.Socket, restartAdvice(self.UID))
}

// accountHasGroup reads the socket and this process's credentials, and
// reports whether a new login of this user gets the socket's group and
// that group may connect.
func (p *AccessProbe) accountHasGroup() (perm socketPerm, self procCreds, ok bool) {
	perm, err := p.StatSocket(p.Socket)
	if err != nil || perm.Mode&0o020 == 0 {
		return perm, self, false
	}
	if self, err = p.creds("/proc/self/status"); err != nil {
		return perm, self, false
	}
	groups, err := p.AccountGroups(self.UID)
	if err != nil {
		return perm, self, false
	}
	// Only the account's groups count: after `newgrp`, this process's own
	// GID can be a group that the account no longer has.
	return perm, self, self.UID != perm.UID && slices.Contains(groups, perm.GID)
}

// systemd stops a manager that no session uses only after
// UserStopDelaySec, so a fast new login can keep the old one: restart it.
func restartAdvice(uid uint32) string {
	return fmt.Sprintf("Run `sudo systemctl restart user@%d.service`, which ends your user services and any desktop session", uid)
}

func groupLabel(name string, gid uint32) string {
	if name == "" {
		return fmt.Sprintf("group %d", gid)
	}
	return "group " + name
}

func (p *AccessProbe) creds(path string) (procCreds, error) {
	b, err := p.ReadFile(path)
	if err != nil {
		return procCreds{}, err
	}
	return parseProcStatus(b)
}

func statSocket(path string) (socketPerm, error) {
	info, err := os.Stat(path)
	if err != nil {
		return socketPerm{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return socketPerm{}, fmt.Errorf("cannot read the owner of %s", path)
	}
	return socketPerm{UID: st.Uid, GID: st.Gid, Mode: info.Mode().Perm()}, nil
}

func accountGroups(uid uint32) ([]uint32, error) {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return nil, err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, id := range ids {
		if n, err := strconv.ParseUint(id, 10, 32); err == nil {
			out = append(out, uint32(n))
		}
	}
	return out, nil
}

func managerPID(ctx context.Context, uid uint32) (int, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=MainPID", "--value", fmt.Sprintf("user@%d.service", uid)).Output()
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

func groupName(gid uint32) string {
	if g, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10)); err == nil {
		return g.Name
	}
	return ""
}
