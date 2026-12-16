// Package state keeps packmule's files on the host: keys, overrides and locks.
package state

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// Store is the state directory.
type Store struct{ Dir string }

// Open creates the state directory if needed.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o700); err != nil {
		return nil, fmt.Errorf("cannot create state directory %s: %w", dir, err)
	}
	return &Store{Dir: dir}, nil
}

func (s *Store) path(parts ...string) string {
	return filepath.Join(append([]string{s.Dir}, parts...)...)
}

// ClientKey returns the path of this host's SSH client key, creating it once.
func (s *Store) ClientKey() (string, error) {
	p := s.path("keys", "id_ed25519")
	return p, ensureKey(p, "packmule client")
}

// HostKey returns the private and public SSH host key of a pool, creating it once.
func (s *Store) HostKey(pool string) (private, public string, err error) {
	p := s.path("keys", "host-"+pool)
	if err := ensureKey(p, "packmule "+pool); err != nil {
		return "", "", err
	}
	priv, err := os.ReadFile(p)
	if err != nil {
		return "", "", err
	}
	pub, err := os.ReadFile(p + ".pub")
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(string(priv)), strings.TrimSpace(string(pub)), nil
}

func ensureKey(path, comment string) error {
	if _, err := os.Stat(path); err == nil {
		if _, err := os.Stat(path + ".pub"); err == nil {
			return nil
		}
	}
	_ = os.Remove(path)
	_ = os.Remove(path + ".pub")
	out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot create SSH key %s: %v: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PublicKey reads the .pub file next to a private key.
func PublicKey(private string) (string, error) {
	b, err := os.ReadFile(private + ".pub")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// ClientID is a random ID for this machine, so two machines with the same
// checkout path do not share a build box worktree.
func (s *Store) ClientID() (string, error) {
	p := s.path("client-id")
	if b, err := os.ReadFile(p); err == nil {
		id := strings.TrimSpace(string(b))
		if regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
			return id, nil
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := hex.EncodeToString(buf)
	return id, writeAtomic(p, []byte(id+"\n"), 0o600)
}

// Override replaces the VM range or slot count of a pool from the CLI.
type Override struct {
	Min   *int `json:"min,omitempty"`
	Max   *int `json:"max,omitempty"`
	Slots *int `json:"slots,omitempty"`
}

// Pinned reports whether the override fixes the VM count.
func (o Override) Pinned() bool { return o.Min != nil && o.Max != nil && *o.Min == *o.Max }

// Overrides returns the overrides set with `packmule scale`.
func (s *Store) Overrides() (map[string]Override, error) {
	out := map[string]Override{}
	b, err := os.ReadFile(s.path("overrides.json"))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", s.path("overrides.json"), err)
	}
	return out, nil
}

// SetOverrides saves the overrides.
func (s *Store) SetOverrides(o map[string]Override) error {
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.path("overrides.json"), append(b, '\n'), 0o600)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Lock is an exclusive lock on a file in the state directory.
type Lock struct{ f *os.File }

// TryLock takes the named lock without waiting. ok is false when another
// process holds it.
func (s *Store) TryLock(name string) (l *Lock, ok bool, err error) {
	f, err := os.OpenFile(s.path(name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	_ = f.Truncate(0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	return &Lock{f: f}, true, nil
}

// Release frees the lock.
func (l *Lock) Release() {
	if l != nil && l.f != nil {
		_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		l.f.Close()
	}
}

// AgentRunning reports whether an agent holds the agent lock.
func (s *Store) AgentRunning() bool {
	l, ok, err := s.TryLock("agent")
	if err != nil {
		return false
	}
	if ok {
		l.Release()
		return false
	}
	return true
}

// Locked probes an exclusive lock without creating its file or changing the PID.
func (s *Store) Locked(name string) (bool, error) {
	f, err := os.Open(s.path(name + ".lock"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}
