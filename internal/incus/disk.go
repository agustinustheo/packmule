package incus

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/lxc/incus/v6/shared/api"
)

const (
	cfgKeyOwner     = "user.packmule.owner"
	cfgKeyPool      = "user.packmule.pool"
	cfgKeyKind      = "user.packmule.kind"
	cfgKeySpec      = "user.packmule.spec"
	cfgKeyCacheDisk = "user.packmule.cache_disk"
	cfgKeyDisk      = "user.packmule.disk"
)

// ListDisks returns the persistent cache block volumes owned by this fleet in
// the configured Incus storage pool.
func (d *Driver) ListDisks(ctx context.Context) ([]vm.Disk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	srv, err := d.server()
	if err != nil {
		return nil, err
	}
	pool, err := d.resolveStoragePool(srv)
	if err != nil {
		return nil, err
	}
	vols, err := srv.GetStoragePoolVolumes(pool)
	if err != nil {
		return nil, fmt.Errorf("listing Incus volumes in pool %q failed: %w", pool, err)
	}
	var out []vm.Disk
	for _, v := range vols {
		if v.Type != "custom" || v.Config[cfgKeyOwner] != d.Owner {
			continue
		}
		out = append(out, vm.Disk{
			Name:     v.Name,
			Size:     parseByteSize(v.Config["size"]),
			Instance: parseVolumeInstance(v.UsedBy),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CreateDisk creates a persistent custom block storage volume in the configured
// Incus storage pool.
func (d *Driver) CreateDisk(ctx context.Context, name string, size config.Size) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	pool, err := d.resolveStoragePool(srv)
	if err != nil {
		return err
	}
	if existing, _, err := srv.GetStoragePoolVolume(pool, "custom", name); err == nil {
		if existing.Config[cfgKeyOwner] != d.Owner {
			return fmt.Errorf("Incus volume %q in pool %q already exists and does not belong to this packmule config (set incus.project to separate fleets)", name, pool)
		}
		return nil
	}
	req := api.StorageVolumesPost{
		Name:        name,
		Type:        "custom",
		ContentType: "block",
		StorageVolumePut: api.StorageVolumePut{
			Config: map[string]string{
				"size":      fmt.Sprintf("%dMiB", size.MiB()),
				cfgKeyOwner: d.Owner,
				cfgKeyDisk:  "true",
			},
		},
	}
	if err := srv.CreateStoragePoolVolume(pool, req); err != nil {
		return fmt.Errorf("creating Incus cache volume %s in pool %q failed: %w", name, pool, err)
	}
	return nil
}

// ResizeDisk grows an existing custom block storage volume to size.
func (d *Driver) ResizeDisk(ctx context.Context, name string, size config.Size) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	pool, err := d.resolveStoragePool(srv)
	if err != nil {
		return err
	}
	vol, etag, err := srv.GetStoragePoolVolume(pool, "custom", name)
	if err != nil {
		return fmt.Errorf("reading Incus cache volume %s failed: %w", name, err)
	}
	if vol.Config[cfgKeyOwner] != d.Owner {
		return fmt.Errorf("refusing to resize Incus volume %q: volume does not belong to this packmule config", name)
	}
	put := vol.Writable()
	if put.Config == nil {
		put.Config = map[string]string{}
	}
	put.Config["size"] = fmt.Sprintf("%dMiB", size.MiB())
	if err := srv.UpdateStoragePoolVolume(pool, "custom", name, put, etag); err != nil {
		return fmt.Errorf("resizing Incus cache volume %s failed: %w", name, err)
	}
	return nil
}

// DeleteDisk removes a custom block storage volume owned by this fleet.
func (d *Driver) DeleteDisk(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	pool, err := d.resolveStoragePool(srv)
	if err != nil {
		return err
	}
	vol, _, err := srv.GetStoragePoolVolume(pool, "custom", name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading Incus cache volume %s failed: %w", name, err)
	}
	if vol.Config[cfgKeyOwner] != d.Owner {
		return fmt.Errorf("refusing to delete Incus volume %q: volume does not belong to this packmule config", name)
	}
	if err := srv.DeleteStoragePoolVolume(pool, "custom", name); err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting Incus cache volume %s failed: %w", name, err)
	}
	return nil
}

// SetDiskIO applies disk I/O caps to an Incus VM's disk devices (live) and
// disk priority (when stopped; Incus 6.0 rejects live priority updates, so
// priority is applied declaratively in CreateBase and Clone).
func (d *Driver) SetDiskIO(ctx context.Context, name string, lim diskio.Limits, priority string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	srv, err := d.server()
	if err != nil {
		return nil, err
	}
	inst, etag, err := srv.GetInstance(name)
	if err != nil {
		return nil, fmt.Errorf("reading Incus VM %s failed: %w", name, err)
	}
	if inst.Config[cfgKeyOwner] != d.Owner {
		return nil, fmt.Errorf("refusing to modify Incus VM %s: VM does not belong to this packmule config", name)
	}
	put := inst.Writable()
	if put.Config == nil {
		put.Config = map[string]string{}
	}
	if put.Devices == nil {
		put.Devices = map[string]map[string]string{}
	}

	readVal := formatIOLimit(lim.ReadBps, lim.ReadIOPS)
	writeVal := formatIOLimit(lim.WriteBps, lim.WriteIOPS)

	var diskNames []string
	for devName, dev := range inst.ExpandedDevices {
		if dev["type"] == "disk" {
			diskNames = append(diskNames, devName)
		}
	}
	sort.Strings(diskNames)

	var changedDevs []string
	for _, devName := range diskNames {
		cur := inst.ExpandedDevices[devName]
		if cur["limits.read"] == readVal && cur["limits.write"] == writeVal {
			continue
		}
		dst := cloneMap(put.Devices[devName])
		if len(dst) == 0 {
			dst = cloneMap(cur)
		}
		if readVal == "" {
			delete(dst, "limits.read")
		} else {
			dst["limits.read"] = readVal
		}
		if writeVal == "" {
			delete(dst, "limits.write")
		} else {
			dst["limits.write"] = writeVal
		}
		put.Devices[devName] = dst
		changedDevs = append(changedDevs, devName)
	}

	var changed []string
	if len(changedDevs) > 0 {
		changed = append(changed, "caps on "+strings.Join(changedDevs, ", "))
	}

	wantPrio := priorityToIncus(priority)
	curPrio := inst.ExpandedConfig["limits.disk.priority"]
	if inst.StatusCode != api.Running && curPrio != wantPrio {
		if wantPrio == "" {
			delete(put.Config, "limits.disk.priority")
		} else {
			put.Config["limits.disk.priority"] = wantPrio
		}
		p := priority
		if p == "" {
			p = "normal"
		}
		changed = append(changed, "priority "+p)
	}

	if len(changed) == 0 {
		return nil, nil
	}
	op, err := srv.UpdateInstance(name, put, etag)
	if err != nil {
		return nil, fmt.Errorf("updating disk limits on Incus VM %s failed: %w", name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		return nil, fmt.Errorf("waiting for disk limits update on Incus VM %s failed: %w", name, err)
	}
	return changed, nil
}

// DiskIO reads the disk limits and I/O priority configured on an Incus VM.
func (d *Driver) DiskIO(ctx context.Context, name string) (vm.DiskState, error) {
	st := vm.DiskState{QEMU: true, Priority: "normal"}
	if err := ctx.Err(); err != nil {
		return st, err
	}
	srv, err := d.server()
	if err != nil {
		return st, err
	}
	inst, _, err := srv.GetInstance(name)
	if err != nil {
		return st, err
	}
	st.Priority = incusToPriority(inst.ExpandedConfig["limits.disk.priority"])
	if root, ok := inst.ExpandedDevices["root"]; ok {
		st.Limits.ReadBps, st.Limits.ReadIOPS = parseIOLimit(root["limits.read"])
		st.Limits.WriteBps, st.Limits.WriteIOPS = parseIOLimit(root["limits.write"])
	}
	return st, nil
}

// formatIOLimit formats a single direction's limit for Incus 6.0 disk devices
// (bandwidth takes precedence if both are non-zero; config validation rejects
// setting both on Incus).
func formatIOLimit(bps, iops int64) string {
	switch {
	case bps > 0:
		switch {
		case bps%(1<<20) == 0:
			return fmt.Sprintf("%dMiB", bps>>20)
		case bps%(1<<10) == 0:
			return fmt.Sprintf("%dKiB", bps>>10)
		default:
			return fmt.Sprintf("%dB", bps)
		}
	case iops > 0:
		return fmt.Sprintf("%diops", iops)
	default:
		return ""
	}
}

func parseIOLimit(s string) (bps, iops int64) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0
	}
	lower := strings.ToLower(s)
	if num, ok := strings.CutSuffix(lower, "iops"); ok {
		v, _ := strconv.ParseInt(strings.TrimSpace(num), 10, 64)
		return 0, v
	}
	return parseByteSize(s), 0
}

func priorityToIncus(p string) string {
	switch p {
	case "low":
		return "2"
	case "idle":
		return "0"
	default:
		return ""
	}
}

func incusToPriority(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "normal"
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return "normal"
	}
	switch {
	case n <= 0:
		return "idle"
	case n <= 3:
		return "low"
	default:
		return "normal"
	}
}

// parseVolumeInstance extracts the attached instance name from an Incus
// storage volume's UsedBy URL list (for example "/1.0/instances/packmule-ci-1").
func parseVolumeInstance(usedBy []string) string {
	for _, u := range usedBy {
		path := u
		if idx := strings.IndexByte(path, '?'); idx >= 0 {
			path = path[:idx]
		}
		for _, prefix := range []string{"/1.0/instances/", "/1.0/virtual-machines/", "/1.0/containers/"} {
			if rest, ok := strings.CutPrefix(path, prefix); ok && rest != "" && !strings.Contains(rest, "/") {
				if unesc, err := url.PathUnescape(rest); err == nil {
					return unesc
				}
				return rest
			}
		}
	}
	return ""
}

// parseByteSize parses Incus byte-size strings such as "4GiB", "512MiB",
// "60MB", "1000B", or raw byte counts into bytes.
func parseByteSize(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	units := []struct {
		suffix string
		mult   int64
	}{
		{"TiB", 1 << 40},
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"TB", 1000 * 1000 * 1000 * 1000},
		{"GB", 1000 * 1000 * 1000},
		{"MB", 1000 * 1000},
		{"KB", 1000},
		{"kB", 1000},
		{"B", 1},
	}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			num = strings.TrimSpace(num)
			if n, err := strconv.ParseInt(num, 10, 64); err == nil {
				return n * u.mult
			}
			if f, err := strconv.ParseFloat(num, 64); err == nil {
				return int64(f * float64(u.mult))
			}
		}
	}
	return 0
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
