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
// disk, an empty drive and a disk known only by its qdev path.
type fakeQEMU struct {
	mu     sync.Mutex
	limits map[string]Limits
	calls  []map[string]any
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
				map[string]any{"device": "", "qdev": "/machine/peripheral-anon/device[1]/virtio-backend", "inserted": disk(false, f.limits["/machine/peripheral-anon/device[1]/virtio-backend"])},
			}})
		case "block_set_io_throttle":
			f.calls = append(f.calls, req.Arguments)
			name, _ := req.Arguments["device"].(string)
			if id, ok := req.Arguments["id"].(string); ok {
				name = id
			}
			n := func(k string) int64 { v, _ := req.Arguments[k].(float64); return int64(v) }
			f.limits[name] = Limits{n("bps_rd"), n("bps_wr"), n("iops_rd"), n("iops_wr")}
			enc.Encode(map[string]any{"return": map[string]any{}})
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
	if !reflect.DeepEqual(changed, []string{"virtio0", "/machine/peripheral-anon/device[1]/virtio-backend"}) {
		t.Fatalf("changed %v, want the two writable disks", changed)
	}
	if _, ok := f.calls[1]["id"]; !ok {
		t.Errorf("a disk known by its qdev path is named by id: %v", f.calls[1])
	}

	q, err = DialQMP(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	drives, err := q.Drives()
	if err != nil || len(drives) != 2 || drives[0].Limits != want {
		t.Fatalf("Drives = %+v, %v", drives, err)
	}
	if changed, err := q.SetLimits(want); err != nil || len(changed) != 0 {
		t.Fatalf("the same caps again change nothing, got %v, %v", changed, err)
	}
	if changed, err := q.SetLimits(Limits{}); err != nil || len(changed) != 2 || f.limits["virtio0"] != (Limits{}) {
		t.Fatalf("no caps remove them, got %v, %v, %+v", changed, err, f.limits)
	}
	if err := q.run("nope", nil, nil); err == nil {
		t.Error("a QMP error is returned")
	}
}
