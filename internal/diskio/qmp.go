// Package diskio limits the disk use of packmule's VMs and checks the host
// for settings that make a slow disk unusable for its owner.
package diskio

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"
)

// Limits are the caps of one VM's disks. 0 leaves a value without a cap.
type Limits struct {
	ReadBps   int64 `json:"read_bps"`
	WriteBps  int64 `json:"write_bps"`
	ReadIOPS  int64 `json:"read_iops"`
	WriteIOPS int64 `json:"write_iops"`
}

// Drive is a writable disk of a QEMU VM and the caps it has now.
type Drive struct {
	Name string
	Limits
}

// QMP talks to a QEMU monitor socket, such as the qmp.sock that Lima creates
// for each QEMU VM.
type QMP struct {
	conn net.Conn
	r    *bufio.Reader
}

// DialQMP connects to the socket and enters command mode.
func DialQMP(sock string) (*QMP, error) {
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	// A few local commands: a monitor that does not answer in 3 s is hung,
	// and must not hold up the pass.
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	q := &QMP{conn: conn, r: bufio.NewReader(conn)}
	if _, err := q.r.ReadBytes('\n'); err != nil { // the greeting
		conn.Close()
		return nil, err
	}
	if err := q.run("qmp_capabilities", nil, nil); err != nil {
		conn.Close()
		return nil, err
	}
	return q, nil
}

func (q *QMP) Close() error { return q.conn.Close() }

// qmpError is a command-level error returned by QEMU over QMP.
type qmpError struct {
	Cmd   string
	Class string
	Desc  string
}

func (e *qmpError) Error() string {
	return fmt.Sprintf("qmp %s: %s", e.Cmd, e.Desc)
}

// run sends one command and decodes its return value into out.
func (q *QMP) run(cmd string, args any, out any) error {
	req := map[string]any{"execute": cmd}
	if args != nil {
		req["arguments"] = args
	}
	b, _ := json.Marshal(req)
	if _, err := q.conn.Write(append(b, '\n')); err != nil {
		return err
	}
	for {
		line, err := q.r.ReadBytes('\n')
		if err != nil {
			return err
		}
		var resp struct {
			Return json.RawMessage `json:"return"`
			Error  *struct {
				Class string `json:"class"`
				Desc  string `json:"desc"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &resp); err != nil {
			return err
		}
		switch {
		case resp.Error != nil:
			return &qmpError{Cmd: cmd, Class: resp.Error.Class, Desc: resp.Error.Desc}
		case resp.Return == nil:
			continue // an event
		case out != nil:
			return json.Unmarshal(resp.Return, out)
		default:
			return nil
		}
	}
}

// HasBalloon reports whether the VM has an active virtio-balloon device with
// free-page-reporting enabled (checked via QOM when the packmule-balloon device
// is present).
func (q *QMP) HasBalloon() (bool, error) {
	var info struct {
		Actual int64 `json:"actual"`
	}
	err := q.run("query-balloon", nil, &info)
	if err != nil {
		if qe, ok := err.(*qmpError); ok && (qe.Class == "DeviceNotActive" || strings.Contains(qe.Desc, "No balloon")) {
			return false, nil
		}
		return false, err
	}
	var fpr bool
	if err := q.run("qom-get", map[string]any{
		"path":     "/machine/peripheral/packmule-balloon",
		"property": "free-page-reporting",
	}, &fpr); err == nil {
		return fpr, nil
	}
	return true, nil
}

// Drives lists the writable disks and their caps. Read-only media such as
// Lima's cloud-init disk are left out.
func (q *QMP) Drives() ([]Drive, error) {
	var blocks []struct {
		Device   string `json:"device"`
		Inserted *struct {
			RO     bool  `json:"ro"`
			BpsRd  int64 `json:"bps_rd"`
			BpsWr  int64 `json:"bps_wr"`
			IopsRd int64 `json:"iops_rd"`
			IopsWr int64 `json:"iops_wr"`
		} `json:"inserted"`
	}
	if err := q.run("query-block", nil, &blocks); err != nil {
		return nil, err
	}
	var out []Drive
	for _, b := range blocks {
		// Lima names every drive; a drive without a name is not Lima's.
		if b.Inserted == nil || b.Inserted.RO || b.Device == "" {
			continue
		}
		out = append(out, Drive{Name: b.Device, Limits: Limits{
			ReadBps: b.Inserted.BpsRd, WriteBps: b.Inserted.BpsWr,
			ReadIOPS: b.Inserted.IopsRd, WriteIOPS: b.Inserted.IopsWr,
		}})
	}
	return out, nil
}

// SetLimits gives the writable disks the limits and returns the names of the
// disks it changed. The disks share one throttle group, so the limits are
// for the whole VM, also when it has more than one disk.
func (q *QMP) SetLimits(l Limits) ([]string, error) {
	drives, err := q.Drives()
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, d := range drives {
		if d.Limits == l {
			continue
		}
		args := map[string]any{
			"device": d.Name, "group": "packmule",
			"bps": 0, "bps_rd": l.ReadBps, "bps_wr": l.WriteBps,
			"iops": 0, "iops_rd": l.ReadIOPS, "iops_wr": l.WriteIOPS,
		}
		if err := q.run("block_set_io_throttle", args, nil); err != nil {
			return changed, err
		}
		changed = append(changed, d.Name)
	}
	return changed, nil
}
