// Package state keeps packmule's files on the host: keys, overrides and locks.
package state

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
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

// Path joins parts under the state directory.
func (s *Store) Path(parts ...string) string {
	return filepath.Join(append([]string{s.Dir}, parts...)...)
}

// ClientKey returns the path of this host's SSH client key, creating it once.
func (s *Store) ClientKey() (string, error) {
	p := s.Path("keys", "id_ed25519")
	return p, ensureKey(p, "packmule client")
}

// HostKey returns the private and public SSH host key of a pool, creating it once.
func (s *Store) HostKey(pool string) (private, public string, err error) {
	p := s.Path("keys", "host-"+pool)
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
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("cannot create SSH key %s: %w", path, err)
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return fmt.Errorf("cannot marshal SSH key %s: %w", path, err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return fmt.Errorf("cannot marshal SSH public key %s: %w", path, err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " " + comment + "\n"
	if err := WriteAtomic(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return fmt.Errorf("cannot write SSH key %s: %w", path, err)
	}
	if err := WriteAtomic(path+".pub", []byte(pubLine), 0o644); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("cannot write SSH public key %s: %w", path+".pub", err)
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

var clientIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ClientID returns a persistent random ID for this machine.
func (s *Store) ClientID() (string, error) {
	p := s.Path("client-id")
	if b, err := os.ReadFile(p); err == nil {
		if id := strings.TrimSpace(string(b)); clientIDRe.MatchString(id) {
			return id, nil
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := hex.EncodeToString(buf)
	return id, WriteAtomic(p, []byte(id+"\n"), 0o600)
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
	b, err := os.ReadFile(s.Path("overrides.json"))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", s.Path("overrides.json"), err)
	}
	return out, nil
}

// SetOverrides saves the overrides.
func (s *Store) SetOverrides(o map[string]Override) error {
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(s.Path("overrides.json"), append(b, '\n'), 0o600)
}

// WriteAtomic writes data to path via a unique temporary file in the same dir.
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// Lock is an exclusive lock on a file in the state directory.
type Lock struct{ f *os.File }

// TryLock takes the named lock without waiting.
func (s *Store) TryLock(name string) (*Lock, bool, error) {
	f, err := os.OpenFile(s.Path(name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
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

// TryLockRetry tries to acquire name briefly so transient Locked probes do not
// look like contention.
func (s *Store) TryLockRetry(name, busyMsg string) (*Lock, error) {
	for try := range 5 {
		lock, ok, err := s.TryLock(name)
		if err != nil {
			return nil, err
		}
		if ok {
			return lock, nil
		}
		if try == 4 {
			return nil, errors.New(busyMsg)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil, errors.New(busyMsg)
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
	locked, err := s.Locked("agent")
	return err == nil && locked
}

// Locked probes an exclusive lock without creating its file or changing the PID.
func (s *Store) Locked(name string) (bool, error) {
	f, err := os.Open(s.Path(name + ".lock"))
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
