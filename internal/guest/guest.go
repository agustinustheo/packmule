// Package guest holds the scripts packmule installs in each VM and the code
// that talks to them.
package guest

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

//go:embed packmule-guest.sh
var guestScript string

//go:embed packmule-worker.sh
var workerScript string

// Paths of the scripts in the VM.
const (
	GuestPath  = "/usr/local/sbin/packmule-guest"
	WorkerPath = "/usr/local/bin/packmule-worker"
)

// Version identifies the scripts of this packmule build.
var Version = func() string {
	sum := sha256.Sum256([]byte(guestScript + "\x00" + workerScript))
	return hex.EncodeToString(sum[:])[:12]
}()

// GuestScript returns packmule-guest with its version filled in.
func GuestScript() string { return strings.ReplaceAll(guestScript, "@VERSION@", Version) }

// WorkerScript returns packmule-worker.
func WorkerScript() string { return workerScript }

// InstallScript returns a root shell script that installs both scripts.
func InstallScript() string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	for _, f := range []struct{ path, body string }{
		{GuestPath, GuestScript()},
		{WorkerPath, WorkerScript()},
	} {
		fmt.Fprintf(&b, "install -d -m 755 %s\n", dir(f.path))
		fmt.Fprintf(&b, "printf '%%s' '%s' | base64 -d > %s.new\n", base64.StdEncoding.EncodeToString([]byte(f.body)), f.path)
		fmt.Fprintf(&b, "chmod 755 %s.new\nmv %s.new %s\n", f.path, f.path, f.path)
	}
	b.WriteString("echo installed\n")
	return b.String()
}

func dir(p string) string { return p[:strings.LastIndex(p, "/")] }

// Settings are written into the VM by `packmule-guest configure`.
type Settings struct {
	Kind      string
	Slots     int
	Sudo      bool
	KeepCache bool
	Paused    bool
	// PauseReason is why a paused build box takes no new jobs, such as
	// "memory pressure". packmule-worker tells it to the client.
	PauseReason    string
	AuthorizedKeys string
	HostKey        string
	// JobMemory is the optional default per-job memory limit in bytes for
	// build-box jobs. 0 leaves jobs without a per-job limit.
	JobMemory int64
}

// ConfigureInput encodes settings for `packmule-guest configure` and returns the
// hash to pass as its argument.
func ConfigureInput(s Settings) ([]byte, string) {
	var b bytes.Buffer
	put := func(k, v string) {
		fmt.Fprintf(&b, "%s %s\n", k, base64.StdEncoding.EncodeToString([]byte(v)))
	}
	put("kind", s.Kind)
	put("slots", strconv.Itoa(s.Slots))
	put("sudo", boolStr(s.Sudo))
	put("paused", boolStr(s.Paused))
	// Sent only with paused: a guest older than this key refuses it, and the
	// host installs the new guest scripts before it sends the key.
	if s.Paused && s.PauseReason != "" {
		put("pause_reason", s.PauseReason)
	}
	// Sent only when set, so the settings hash of other pools does not change.
	if s.KeepCache {
		put("keep_cache", "1")
	}
	if s.AuthorizedKeys != "" {
		put("authorized_keys", s.AuthorizedKeys)
	}
	if s.HostKey != "" {
		put("host_key", s.HostKey)
	}
	// Sent only when set so older guests and pools without a limit keep their
	// existing settings keys and hashes.
	if s.JobMemory > 0 {
		put("job_memory", strconv.FormatInt(s.JobMemory, 10))
	}
	sum := sha256.Sum256(append(b.Bytes(), []byte(Version)...))
	return b.Bytes(), hex.EncodeToString(sum[:])[:16]
}

func boolStr(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// Slot is the state of one runner slot.
type Slot struct {
	Number   int
	Listener bool
	Worker   bool
	Used     bool
	// Ran is set once the runner of the slot has taken a job.
	Ran bool
	// Clean is set once slot-clean has prepared the slot for the next
	// runner. A guest older than slot-clean never sets it.
	Clean bool
	// Locked is set while a command such as slot-clean holds the slot.
	Locked   bool
	RunnerID int64
	Started  int64
	// Warm is the warm key the slot's caches were last warmed for, or ""
	// when they never were. WarmKnown is false for a guest older than
	// slot-warm, which does not report it.
	Warm      string
	WarmKnown bool
}

// Status is what `packmule-guest status` reports.
type Status struct {
	Kind          string
	Slots         int
	Paused        bool
	Ready         bool
	Balloon       bool
	RunnerVersion string
	Version       string
	Settings      string
	Jobs          int
	SlotStates    []Slot
}

// Busy is the number of jobs running in the VM.
func (s Status) Busy() int {
	if s.Kind == "buildbox" {
		return s.Jobs
	}
	n := 0
	for _, sl := range s.SlotStates {
		if sl.Worker {
			n++
		}
	}
	return n
}

// Slot returns the state of runner slot n, if present.
func (s *Status) Slot(n int) (Slot, bool) {
	if s == nil {
		return Slot{}, false
	}
	for _, sl := range s.SlotStates {
		if sl.Number == n {
			return sl, true
		}
	}
	return Slot{}, false
}

// ParseStatus reads the output of `packmule-guest status`.
func ParseStatus(out []byte) (Status, error) {
	var st Status
	seenHeader := false
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		kv := map[string]string{}
		for _, f := range strings.Fields(line) {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				return st, fmt.Errorf("guest status line %q is not key=value", line)
			}
			kv[k] = v
		}
		switch {
		case kv["kind"] != "":
			seenHeader = true
			st.Kind = kv["kind"]
			st.Slots, _ = strconv.Atoi(kv["slots"])
			st.Paused = kv["paused"] == "1"
			st.Ready = kv["ready"] == "1"
			st.Balloon = kv["balloon"] == "1"
			st.RunnerVersion = kv["runner_version"]
			st.Version = kv["version"]
			st.Settings = kv["settings"]
		case kv["jobs"] != "":
			st.Jobs, _ = strconv.Atoi(kv["jobs"])
		case kv["slot"] != "":
			n, err := strconv.Atoi(kv["slot"])
			if err != nil {
				return st, fmt.Errorf("guest status slot %q is not a number", kv["slot"])
			}
			id, _ := strconv.ParseInt(kv["runner_id"], 10, 64)
			started, _ := strconv.ParseInt(kv["started"], 10, 64)
			warm, warmKnown := kv["warm"]
			if warm == "none" {
				warm = ""
			}
			st.SlotStates = append(st.SlotStates, Slot{
				Warm:      warm,
				WarmKnown: warmKnown,
				Number:    n,
				Listener:  kv["listener"] == "1",
				Worker:    kv["worker"] == "1",
				Used:      kv["used"] == "1",
				Ran:       kv["ran"] == "1",
				Clean:     kv["clean"] == "1",
				Locked:    kv["locked"] == "1",
				RunnerID:  id,
				Started:   started,
			})
		default:
			return st, fmt.Errorf("guest status line %q is not known", line)
		}
	}
	if !seenHeader {
		return st, fmt.Errorf("guest status has no header line")
	}
	return st, nil
}
