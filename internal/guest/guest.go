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

const (
	GuestPath  = "/usr/local/sbin/packmule-guest"
	WorkerPath = "/usr/local/bin/packmule-worker"
)

// Version identifies the scripts of this packmule build.
var Version = func() string {
	sum := sha256.Sum256([]byte(guestScript + "\x00" + workerScript))
	return hex.EncodeToString(sum[:])[:12]
}()

func GuestScript() string  { return strings.ReplaceAll(guestScript, "@VERSION@", Version) }
func WorkerScript() string { return workerScript }

// InstallScript returns a root shell script that installs both scripts.
func InstallScript() string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	for _, f := range []struct{ path, body string }{{GuestPath, GuestScript()}, {WorkerPath, WorkerScript()}} {
		dir := f.path[:strings.LastIndex(f.path, "/")]
		fmt.Fprintf(&b, "install -d -m 755 %s\nprintf '%%s' '%s' | base64 -d > %s.new\nchmod 755 %s.new\nmv %s.new %s\n",
			dir, base64.StdEncoding.EncodeToString([]byte(f.body)), f.path, f.path, f.path, f.path)
	}
	b.WriteString("echo installed\n")
	return b.String()
}

type Settings struct {
	Kind, PauseReason, AuthorizedKeys, HostKey string
	Slots                                      int
	Sudo, KeepCache, Paused                    bool
	JobMemory                                  int64
}

func ConfigureInput(s Settings) ([]byte, string) {
	var b bytes.Buffer
	put := func(k, v string) { fmt.Fprintf(&b, "%s %s\n", k, base64.StdEncoding.EncodeToString([]byte(v))) }
	bstr := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	put("kind", s.Kind)
	put("slots", strconv.Itoa(s.Slots))
	put("sudo", bstr(s.Sudo))
	put("paused", bstr(s.Paused))
	if s.Paused && s.PauseReason != "" {
		put("pause_reason", s.PauseReason)
	}
	if s.KeepCache {
		put("keep_cache", "1")
	}
	if s.AuthorizedKeys != "" {
		put("authorized_keys", s.AuthorizedKeys)
	}
	if s.HostKey != "" {
		put("host_key", s.HostKey)
	}
	if s.JobMemory > 0 {
		put("job_memory", strconv.FormatInt(s.JobMemory, 10))
	}
	sum := sha256.Sum256(append(b.Bytes(), []byte(Version)...))
	return b.Bytes(), hex.EncodeToString(sum[:])[:16]
}

type Slot struct {
	Number                                    int
	Listener, Worker, Used, Ran, Clean, Locked bool
	RunnerID, Started                         int64
	Warm                                      string
	WarmKnown                                 bool
}

type Status struct {
	Kind, RunnerVersion, Version, Settings string
	Slots, Jobs                            int
	Paused, Ready, Balloon                 bool
	SlotStates                             []Slot
}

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

func ParseStatus(out []byte) (Status, error) {
	var st Status
	seenHeader := false
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line == "" {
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
			st.Kind, st.RunnerVersion, st.Version, st.Settings = kv["kind"], kv["runner_version"], kv["version"], kv["settings"]
			st.Slots, _ = strconv.Atoi(kv["slots"])
			st.Paused, st.Ready, st.Balloon = kv["paused"] == "1", kv["ready"] == "1", kv["balloon"] == "1"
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
				Number: n, Warm: warm, WarmKnown: warmKnown, RunnerID: id, Started: started,
				Listener: kv["listener"] == "1", Worker: kv["worker"] == "1", Used: kv["used"] == "1",
				Ran: kv["ran"] == "1", Clean: kv["clean"] == "1", Locked: kv["locked"] == "1",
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
