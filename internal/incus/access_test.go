package incus

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const incusAdminGID = 990

func procStatus(uid, gid string, groups string) []byte {
	return []byte("Name:\tsystemd\nUmask:\t0002\nState:\tS (sleeping)\nUid:\t" + uid + "\t" + uid + "\t" + uid + "\t" + uid +
		"\nGid:\t" + gid + "\t" + gid + "\t" + gid + "\t" + gid + "\nFDSize:\t256\nGroups:\t" + groups + "\nNStgid:\t1234\n")
}

func TestParseProcStatus(t *testing.T) {
	c, err := parseProcStatus(procStatus("1000", "1000", "4 27 990 1000 "))
	if err != nil {
		t.Fatal(err)
	}
	if c.UID != 1000 || c.GID != 1000 || len(c.Groups) != 4 || c.Groups[2] != 990 {
		t.Fatalf("got %+v", c)
	}
	// The filesystem IDs (the fourth field) decide file access.
	c, err = parseProcStatus([]byte("Uid:\t1000\t0\t0\t1001\nGid:\t1000\t1000\t1000\t1002\nGroups:\t\n"))
	if err != nil || c.UID != 1001 || c.GID != 1002 || len(c.Groups) != 0 {
		t.Fatalf("want filesystem IDs and no groups, got %+v, %v", c, err)
	}
	for name, in := range map[string]string{
		"no uid":       "Gid:\t1\t1\t1\t1\nGroups:\t\n",
		"no gid":       "Uid:\t1\t1\t1\t1\nGroups:\t\n",
		"short uid":    "Uid:\t1\t1\nGid:\t1\t1\t1\t1\n",
		"bad uid":      "Uid:\tx\tx\tx\tx\nGid:\t1\t1\t1\t1\n",
		"bad group":    "Uid:\t1\t1\t1\t1\nGid:\t1\t1\t1\t1\nGroups:\t4 nope\n",
		"empty status": "",
	} {
		if _, err := parseProcStatus([]byte(in)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSocketPermCanConnect(t *testing.T) {
	sock := socketPerm{UID: 0, GID: incusAdminGID, Mode: 0o660}
	cases := []struct {
		name string
		c    procCreds
		want bool
	}{
		{"root", procCreds{UID: 0, GID: 0}, true},
		{"supplementary group", procCreds{UID: 1000, GID: 1000, Groups: []uint32{27, incusAdminGID}}, true},
		{"primary group", procCreds{UID: 1000, GID: incusAdminGID}, true},
		{"no group", procCreds{UID: 1000, GID: 1000, Groups: []uint32{27}}, false},
	}
	if (socketPerm{UID: 0, GID: incusAdminGID, Mode: 0o640}).canConnect(procCreds{UID: 1000, GID: 1000, Groups: []uint32{incusAdminGID}}) {
		t.Error("a group without the write bit may not connect")
	}
	for _, tc := range cases {
		if got := sock.canConnect(tc.c); got != tc.want {
			t.Errorf("%s: canConnect = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !(socketPerm{UID: 0, GID: incusAdminGID, Mode: 0o666}).canConnect(procCreds{UID: 1000, GID: 1000}) {
		t.Error("a world-writable socket lets anyone connect")
	}
	if !(socketPerm{UID: 1000, GID: incusAdminGID, Mode: 0o600}).canConnect(procCreds{UID: 1000, GID: 1000}) {
		t.Error("the socket owner may connect")
	}
	if (socketPerm{UID: 1000, GID: incusAdminGID, Mode: 0o060}).canConnect(procCreds{UID: 1000, GID: 1000, Groups: []uint32{incusAdminGID}}) {
		t.Error("the owner bits decide for the owner, as in the kernel")
	}
}

// fakeHost is a host where user 1000 is in incus-admin in /etc/group.
type fakeHost struct {
	perm          socketPerm
	statErr       error
	self, manager []byte
	cgroup        string
	groupName     string
	managerPID    int
	managerErr    error
	account       []uint32
}

func (h *fakeHost) probe() *AccessProbe {
	return &AccessProbe{
		Socket: "/var/lib/incus/unix.socket",
		StatSocket: func(string) (socketPerm, error) {
			return h.perm, h.statErr
		},
		ReadFile: func(path string) ([]byte, error) {
			switch path {
			case "/proc/self/status":
				return h.self, nil
			case "/proc/self/cgroup":
				return []byte(h.cgroup), nil
			case "/proc/4242/status":
				if h.manager != nil {
					return h.manager, nil
				}
			}
			return nil, os.ErrNotExist
		},
		AccountGroups: func(uid uint32) ([]uint32, error) {
			if uid != 1000 {
				return nil, errors.New("unknown user")
			}
			return h.account, nil
		},
		ManagerPID: func(_ context.Context, uid uint32) (int, error) {
			return h.managerPID, h.managerErr
		},
		GroupName: func(gid uint32) string {
			if gid == incusAdminGID {
				return h.groupName
			}
			return ""
		},
	}
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		perm:       socketPerm{UID: 0, GID: incusAdminGID, Mode: 0o660},
		self:       procStatus("1000", "1000", "4 27 990 1000"),
		manager:    procStatus("1000", "1000", "4 27 1000"),
		managerPID: 4242,
		cgroup:     "0::/user.slice/user-1000.slice/session-3.scope\n",
		groupName:  "incus-admin",
		account:    []uint32{4, 27, incusAdminGID, 1000},
	}
}

func TestManagerHintStaleManager(t *testing.T) {
	h := newFakeHost()
	got := h.probe().ManagerHint(t.Context())
	for _, want := range []string{"user@1000.service, PID 4242", "lacks group incus-admin", "/var/lib/incus/unix.socket", "sudo systemctl restart user@1000.service", "any desktop session"} {
		if !strings.Contains(got, want) {
			t.Errorf("hint lacks %q: %q", want, got)
		}
	}
	if strings.Contains(got, "log out") {
		t.Errorf("a fast new login can keep the stale manager, so only restart it: %q", got)
	}
	// A login session that started before the user joined the group, but
	// /etc/group lists the user now: the manager is stale too.
	h.self = procStatus("1000", "1000", "4 27 1000")
	if h.probe().ManagerHint(t.Context()) == "" {
		t.Error("want a hint when the account is in the group and the manager is not")
	}
}

func TestManagerHintNoHint(t *testing.T) {
	cases := map[string]func(h *fakeHost){
		"manager has the group":       func(h *fakeHost) { h.manager = procStatus("1000", "1000", "4 27 990 1000") },
		"no manager runs":             func(h *fakeHost) { h.managerPID = 0 },
		"systemctl fails":             func(h *fakeHost) { h.managerErr = errors.New("no systemd") },
		"manager status unreadable":   func(h *fakeHost) { h.manager = nil },
		"manager of another user":     func(h *fakeHost) { h.manager = procStatus("0", "0", "") },
		"no socket":                   func(h *fakeHost) { h.statErr = os.ErrNotExist },
		"world-writable socket":       func(h *fakeHost) { h.perm.Mode = 0o666 },
		"self status unreadable":      func(h *fakeHost) { h.self = []byte("garbage") },
		"user is not in the group":    func(h *fakeHost) { h.self = procStatus("1000", "1000", "4 27 1000"); h.account = []uint32{4, 27, 1000} },
		"user left the group":         func(h *fakeHost) { h.account = []uint32{4, 27, 1000} },
		"left the group after newgrp": func(h *fakeHost) { h.self = procStatus("1000", "990", "4 27 1000"); h.account = []uint32{4, 27, 1000} },
		"group may not write":         func(h *fakeHost) { h.perm.Mode = 0o606 },
		"account lookup fails":        func(h *fakeHost) { h.self = procStatus("1001", "1001", ""); h.manager = procStatus("1001", "1001", "") },
	}
	for name, mutate := range cases {
		h := newFakeHost()
		mutate(h)
		if got := h.probe().ManagerHint(t.Context()); got != "" {
			t.Errorf("%s: want no hint, got %q", name, got)
		}
	}
}

func TestSelfHint(t *testing.T) {
	stale := func() *fakeHost {
		h := newFakeHost()
		h.self = procStatus("1000", "1000", "4 27 1000")
		return h
	}
	h := stale()
	got := h.probe().SelfHint()
	for _, want := range []string{"this login session lacks group incus-admin", "/var/lib/incus/unix.socket", "Log out and back in, or run `newgrp incus-admin`, then try again"} {
		if !strings.Contains(got, want) {
			t.Errorf("session hint lacks %q: %q", want, got)
		}
	}
	// The agent service, or a desktop terminal, runs under the manager.
	h.cgroup = "0::/user.slice/user-1000.slice/user@1000.service/app.slice/packmule-agent.service\n"
	got = h.probe().SelfHint()
	for _, want := range []string{"this process lacks group incus-admin", "systemd user manager that started it", "sudo systemctl restart user@1000.service", "any desktop session"} {
		if !strings.Contains(got, want) {
			t.Errorf("service hint lacks %q: %q", want, got)
		}
	}
	// A group that os/user cannot name gets its GID and no newgrp command.
	h = stale()
	h.groupName = ""
	if got := h.probe().SelfHint(); !strings.Contains(got, "lacks group 990,") || strings.Contains(got, "newgrp") {
		t.Errorf("unnamed group: %q", got)
	}

	cases := map[string]func(h *fakeHost){
		"process has the group":    func(h *fakeHost) { h.self = procStatus("1000", "1000", "4 27 990 1000") },
		"user is not in the group": func(h *fakeHost) { h.account = []uint32{4, 27, 1000} },
		"account lookup fails":     func(h *fakeHost) { h.self = procStatus("1001", "1001", "") },
		"root":                     func(h *fakeHost) { h.self = procStatus("0", "0", "") },
		"no socket":                func(h *fakeHost) { h.statErr = os.ErrNotExist },
		"self status unreadable":   func(h *fakeHost) { h.self = nil },
	}
	for name, mutate := range cases {
		h := stale()
		mutate(h)
		if got := h.probe().SelfHint(); got != "" {
			t.Errorf("%s: want no hint, got %q", name, got)
		}
	}
}

// A refused socket connection carries the hint in its error, so the agent
// logs it with every failed pass.
func TestSocketPermissionErrorHint(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may connect to any socket")
	}
	dir, err := os.MkdirTemp("", "incus")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "unix.socket")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Chmod(sock, 0); err != nil {
		t.Fatal(err)
	}
	h := newFakeHost()
	h.self = procStatus("1000", "1000", "4 27 1000")
	d := &Driver{Socket: sock, access: h.probe()}
	_, err = d.Inspect(t.Context())
	if err == nil || !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "this login session lacks group incus-admin") {
		t.Fatalf("want the session hint in the error, got %v", err)
	}
	h.account = nil
	d = &Driver{Socket: sock, access: h.probe()}
	if _, err = d.Inspect(t.Context()); err == nil || !strings.Contains(err.Error(), "your user is in the incus-admin group") {
		t.Fatalf("without a hint, keep the general advice: %v", err)
	}
	// A missing socket is no permission problem: no probe, general advice.
	probed := false
	h = newFakeHost()
	p := h.probe()
	p.StatSocket = func(string) (socketPerm, error) { probed = true; return h.perm, nil }
	d = &Driver{Socket: filepath.Join(dir, "missing.socket"), access: p}
	if _, err = d.Inspect(t.Context()); err == nil || probed || !strings.Contains(err.Error(), "your user is in the incus-admin group") {
		t.Fatalf("a missing socket must keep the general advice without a probe (probed %v): %v", probed, err)
	}
}

// On a real Linux host, the default probe must parse this process's status.
func TestParseOwnProcStatus(t *testing.T) {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Skip("no /proc on this OS")
	}
	c, err := parseProcStatus(b)
	if err != nil {
		t.Fatal(err)
	}
	if c.UID != uint32(os.Getuid()) {
		t.Errorf("UID = %d, want %d", c.UID, os.Getuid())
	}
}
