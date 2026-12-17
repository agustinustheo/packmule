package diskio

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

// fakeQEMU answers QMP like QEMU with a writable disk, a read-only cloud-init
// disk, an empty drive and a drive without a name.
type fakeQEMU struct {
	mu           sync.Mutex
	limits       map[string]Limits
	calls        []map[string]any
	balloon      bool
	qomReporting *bool // nil: packmule-balloon QOM path absent
}

func (f *fakeQEMU) serve(t *testing.T) string {
	dir, err := os.MkdirTemp("", "qmp") // short: a socket path has a length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "qmp.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f.conn(c)
		}
	}()
	return sock
}

func (f *fakeQEMU) conn(c net.Conn) {
	defer c.Close()
	enc := json.NewEncoder(c)
	enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}}})
	r := bufio.NewScanner(c)
	for r.Scan() {
		var req struct {
			Execute   string         `json:"execute"`
			Arguments map[string]any `json:"arguments"`
		}
		json.Unmarshal(r.Bytes(), &req)
		// QEMU may send an event before any answer.
		enc.Encode(map[string]any{"event": "RTC_CHANGE", "data": map[string]any{}})
		f.mu.Lock()
		switch req.Execute {
		case "qmp_capabilities":
			enc.Encode(map[string]any{"return": map[string]any{}})
		case "query-block":
			disk := func(ro bool, l Limits) map[string]any {
				return map[string]any{"ro": ro, "bps_rd": l.ReadBps, "bps_wr": l.WriteBps, "iops_rd": l.ReadIOPS, "iops_wr": l.WriteIOPS}
			}
			enc.Encode(map[string]any{"return": []any{
				map[string]any{"device": "virtio0", "inserted": disk(false, f.limits["virtio0"])},
				map[string]any{"device": "cidata", "inserted": disk(true, Limits{})},
				map[string]any{"device": "cd0"},
				map[string]any{"device": "", "qdev": "/machine/peripheral-anon/device[1]/virtio-backend", "inserted": disk(false, Limits{})},
			}})
		case "block_set_io_throttle":
			f.calls = append(f.calls, req.Arguments)
			name, _ := req.Arguments["device"].(string)
			n := func(k string) int64 { v, _ := req.Arguments[k].(float64); return int64(v) }
			f.limits[name] = Limits{n("bps_rd"), n("bps_wr"), n("iops_rd"), n("iops_wr")}
			enc.Encode(map[string]any{"return": map[string]any{}})
		case "query-balloon":
			if f.balloon {
				enc.Encode(map[string]any{"return": map[string]any{"actual": 4294967296}})
			} else {
				enc.Encode(map[string]any{"error": map[string]any{"class": "DeviceNotActive", "desc": "No balloon device has been activated"}})
			}
		case "qom-get":
			if f.qomReporting != nil {
				enc.Encode(map[string]any{"return": *f.qomReporting})
			} else {
				enc.Encode(map[string]any{"error": map[string]any{"class": "DeviceNotFound", "desc": "Device 'packmule-balloon' not found"}})
			}
		default:
			enc.Encode(map[string]any{"error": map[string]any{"class": "CommandNotFound", "desc": "unknown"}})
		}
		f.mu.Unlock()
	}
}

func TestQMPSetsCapsOnWritableDisksOnly(t *testing.T) {
	f := &fakeQEMU{limits: map[string]Limits{}}
	sock := f.serve(t)
	want := Limits{ReadBps: 60 << 20, WriteBps: 30 << 20, ReadIOPS: 1500, WriteIOPS: 600}

	q, err := DialQMP(sock)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := q.SetLimits(want)
	q.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changed, []string{"virtio0"}) {
		t.Fatalf("changed %v, want only the named writable disk", changed)
	}
	if f.calls[0]["group"] != "packmule" {
		t.Errorf("the disks of a VM share one throttle group: %v", f.calls[0])
	}

	q, err = DialQMP(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	drives, err := q.Drives()
	if err != nil || len(drives) != 1 || drives[0].Limits != want {
		t.Fatalf("Drives = %+v, %v", drives, err)
	}
	if changed, err := q.SetLimits(want); err != nil || len(changed) != 0 {
		t.Fatalf("the same caps again change nothing, got %v, %v", changed, err)
	}
	if changed, err := q.SetLimits(Limits{}); err != nil || len(changed) != 1 || f.limits["virtio0"] != (Limits{}) {
		t.Fatalf("no caps remove them, got %v, %v, %+v", changed, err, f.limits)
	}
	if err := q.run("nope", nil, nil); err == nil {
		t.Error("a QMP error is returned")
	}
}

func TestQMPHasBalloon(t *testing.T) {
	f := &fakeQEMU{limits: map[string]Limits{}}
	sock := f.serve(t)
	q, err := DialQMP(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if has, err := q.HasBalloon(); err != nil || has {
		t.Fatalf("without balloon: got %v, %v", has, err)
	}
	f.mu.Lock()
	f.balloon = true
	f.mu.Unlock()
	if has, err := q.HasBalloon(); err != nil || !has {
		t.Fatalf("with balloon (custom id): got %v, %v", has, err)
	}
	fprOff := false
	f.mu.Lock()
	f.qomReporting = &fprOff
	f.mu.Unlock()
	if has, err := q.HasBalloon(); err != nil || has {
		t.Fatalf("packmule-balloon with free-page-reporting=false must return false: got %v, %v", has, err)
	}
	fprOn := true
	f.mu.Lock()
	f.qomReporting = &fprOn
	f.mu.Unlock()
	if has, err := q.HasBalloon(); err != nil || !has {
		t.Fatalf("packmule-balloon with free-page-reporting=true must return true: got %v, %v", has, err)
	}
}
