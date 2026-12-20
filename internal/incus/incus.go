// Package incus drives Incus VMs over the local incusd Unix socket using
// stdlib net/http and invokes the incus CLI for guest command execution.
package incus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
	"gopkg.in/yaml.v3"
)

const (
	cfgKeyOwner     = "user.packmule.owner"
	cfgKeyPool      = "user.packmule.pool"
	cfgKeyKind      = "user.packmule.kind"
	cfgKeySpec      = "user.packmule.spec"
	cfgKeyCacheDisk = "user.packmule.cache_disk"
	cfgKeyDisk      = "user.packmule.disk"

	statusStopped        = 102
	statusRunning        = 103
	statusSuccess        = 200
	keepLogs             = 5
	bootStoppedThreshold = 5
	bootRestartRetries   = 2
)

var (
	errEmptyOwner     = errors.New("incus driver requires a non-empty fleet owner")
	readyPollInterval = time.Second
	poweroffWait      = 30 * time.Second
	imagePullMu       sync.Mutex
)

// Driver manages Incus VMs and custom block volumes over the local Unix socket.
type Driver struct {
	Socket, Project, StoragePool, Network, StateDir, Owner, IncusBin string
	StartTimeout                                                     time.Duration
	Log                                                              io.Writer

	mu                       sync.Mutex
	hc                       *http.Client
	cachedStorage, cachedNet string
	access                   *AccessProbe // nil: probe the real host
}

var _ vm.Driver = (*Driver)(nil)

type ServerInfo struct {
	Version, Socket, Project, StoragePool, StorageDriver, StorageSource string
	QEMUAvailable, NetworkManaged                                       bool
	StorageTotal, StorageUsed, StorageFree                              int64
	Network, NetworkSubnet                                              string
}

type apiError struct {
	StatusCode int
	Msg        string
}

func (e *apiError) Error() string { return e.Msg }

type opError struct{ err error }

func (e *opError) Error() string { return e.err.Error() }
func (e *opError) Unwrap() error { return e.err }

func isAsyncOpErr(err error) bool {
	var oe *opError
	return errors.As(err, &oe)
}

func isNotFound(err error) bool {
	var ae *apiError
	return (errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound) ||
		(err != nil && strings.Contains(strings.ToLower(err.Error()), "not found"))
}

type envelope struct {
	Type, Status, Operation, Error string
	StatusCode                     int             `json:"status_code"`
	ErrorCode                      int             `json:"error_code"`
	Metadata                       json.RawMessage `json:"metadata"`
}

type incusInstance struct {
	Name, Type, Project, Status     string
	StatusCode                      int                          `json:"status_code,omitempty"`
	Profiles                        []string                     `json:"profiles"`
	Config                          map[string]string            `json:"config"`
	Devices                         map[string]map[string]string `json:"devices"`
	ExpandedConfig                  map[string]string            `json:"expanded_config,omitempty"`
	ExpandedDevices                 map[string]map[string]string `json:"expanded_devices,omitempty"`
	State                           *incusState                  `json:"state,omitempty"`
}

type incusState struct {
	Status     string                   `json:"status"`
	StatusCode int                      `json:"status_code"`
	Pid        int64                    `json:"pid"`
	Network    map[string]incusStateNet `json:"network"`
}

type incusStateNet struct {
	Hwaddr    string              `json:"hwaddr"`
	Addresses []incusStateNetAddr `json:"addresses"`
}

type incusStateNetAddr struct{ Family, Address, Scope string }

type incusVolume struct {
	Name, Type, ContentType string
	Config                  map[string]string `json:"config"`
	UsedBy                  []string          `json:"used_by,omitempty"`
}

type incusImage struct {
	Fingerprint, Type string
	Properties        map[string]string `json:"properties"`
	CreatedAt         time.Time         `json:"created_at"`
}

func (d *Driver) Name() string { return config.BackendIncus }
func (d *Driver) SpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	return ComputeSpecHash(cfg, pool)
}
func (d *Driver) owns(cfg map[string]string) bool { return d.Owner != "" && cfg[cfgKeyOwner] == d.Owner }
func (d *Driver) project() string {
	if d.Project != "" {
		return d.Project
	}
	return "default"
}
func (d *Driver) logw() io.Writer {
	if d.Log == nil {
		return io.Discard
	}
	return d.Log
}
func (d *Driver) socketPath() string {
	if d.Socket != "" {
		return d.Socket
	}
	if s := os.Getenv("INCUS_SOCKET"); s != "" {
		return s
	}
	return "/var/lib/incus/unix.socket"
}

func instPath(name string) string         { return "/1.0/instances/" + url.PathEscape(name) }
func volPath(pool, name string) string    { return "/1.0/storage-pools/" + url.PathEscape(pool) + "/volumes/custom/" + url.PathEscape(name) }

func (d *Driver) client() *http.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hc == nil {
		sock := d.socketPath()
		d.hc = &http.Client{Transport: &http.Transport{
			DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", sock) },
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 16,
		}}
	}
	return d.hc
}

func (d *Driver) rawReq(ctx context.Context, method, path string, scoped bool, body any, ifMatch string) (*http.Response, error) {
	u := "http://unix" + path
	if scoped {
		if proj := d.project(); proj != "" && proj != "default" {
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			u += sep + "project=" + url.QueryEscape(proj)
		}
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := d.client().Do(req)
	if err != nil {
		hint := "ensure incus is installed, running, and your user is in the incus-admin group"
		if errors.Is(err, os.ErrPermission) {
			p := d.access
			if p == nil {
				p = NewAccessProbe(d.socketPath())
			}
			if h := p.SelfHint(); h != "" {
				hint = h
			}
		}
		return nil, fmt.Errorf("cannot connect to Incus daemon at %s: %w (%s)", d.socketPath(), err, hint)
	}
	return resp, nil
}

func (d *Driver) do(ctx context.Context, method, path string, scoped bool, body, out any, ifMatch string) (string, error) {
	resp, err := d.rawReq(ctx, method, path, scoped, body, ifMatch)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return "", err
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		if resp.StatusCode >= 300 {
			return "", &apiError{StatusCode: resp.StatusCode, Msg: strings.TrimSpace(string(data))}
		}
		return "", err
	}
	if env.Type == "error" || resp.StatusCode >= 300 {
		code := env.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		msg := env.Error
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return "", &apiError{StatusCode: code, Msg: msg}
	}
	if env.Type == "async" {
		opPath := env.Operation
		if opPath == "" {
			var opMeta struct{ ID string }
			_ = json.Unmarshal(env.Metadata, &opMeta)
			if opMeta.ID != "" {
				opPath = "/1.0/operations/" + opMeta.ID
			}
		}
		if err := d.waitOp(ctx, opPath); err != nil {
			return "", &opError{err: err}
		}
		return resp.Header.Get("ETag"), nil
	}
	if out != nil && len(env.Metadata) > 0 {
		if err := json.Unmarshal(env.Metadata, out); err != nil {
			return "", err
		}
	}
	return resp.Header.Get("ETag"), nil
}

func (d *Driver) waitOp(ctx context.Context, opPath string) error {
	if opPath == "" {
		return nil
	}
	opPath, _, _ = strings.Cut(opPath, "?")
	resp, err := d.rawReq(ctx, http.MethodGet, opPath+"/wait", false, nil, "")
	if err != nil {
		if ctx.Err() != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if r, cerr := d.rawReq(cctx, http.MethodDelete, opPath, false, nil, ""); cerr == nil {
				r.Body.Close()
			}
			return ctx.Err()
		}
		return err
	}
	defer resp.Body.Close()
	var env envelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env); err != nil {
		return err
	}
	if env.Type == "error" || resp.StatusCode >= 300 {
		return &apiError{StatusCode: max(env.ErrorCode, resp.StatusCode), Msg: env.Error}
	}
	var op struct {
		StatusCode int    `json:"status_code"`
		Err        string `json:"err"`
	}
	_ = json.Unmarshal(env.Metadata, &op)
	if op.Err != "" || (op.StatusCode != 0 && op.StatusCode != statusSuccess) {
		msg := op.Err
		if msg == "" {
			msg = fmt.Sprintf("Incus operation %s failed (status %d)", opPath, op.StatusCode)
		}
		return &apiError{StatusCode: op.StatusCode, Msg: msg}
	}
	return nil
}

func (d *Driver) ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(d.Owner) == "" {
		return errEmptyOwner
	}
	return nil
}

func (d *Driver) Version(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var sv struct {
		Environment struct {
			ServerVersion string `json:"server_version"`
		}
	}
	if _, err := d.do(ctx, http.MethodGet, "/1.0", false, nil, &sv, ""); err != nil {
		return "", fmt.Errorf("cannot query Incus server version: %w", err)
	}
	if sv.Environment.ServerVersion == "" {
		return "", errors.New("Incus server returned an empty version")
	}
	return sv.Environment.ServerVersion, nil
}

func (d *Driver) Inspect(ctx context.Context) (*ServerInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var sv struct {
		Environment struct {
			ServerVersion string `json:"server_version"`
			Driver        string `json:"driver"`
		}
	}
	if _, err := d.do(ctx, http.MethodGet, "/1.0", false, nil, &sv, ""); err != nil {
		return nil, err
	}
	out := &ServerInfo{
		Version: sv.Environment.ServerVersion, Socket: d.socketPath(), Project: d.project(),
		QEMUAvailable: strings.Contains(strings.ToLower(sv.Environment.Driver), "qemu"),
	}
	if proj := d.project(); proj != "" && proj != "default" {
		if _, err := d.do(ctx, http.MethodGet, "/1.0/projects/"+url.PathEscape(proj), false, nil, nil, ""); err != nil {
			return nil, fmt.Errorf("Incus project %q is not accessible: %w", proj, err)
		}
	}
	if pool, err := d.resolveStoragePool(ctx); err == nil {
		out.StoragePool = pool
		var sp struct {
			Driver string
			Config map[string]string
		}
		if _, err := d.do(ctx, http.MethodGet, "/1.0/storage-pools/"+url.PathEscape(pool), false, nil, &sp, ""); err == nil {
			out.StorageDriver, out.StorageSource = sp.Driver, sp.Config["source"]
		}
		var res struct {
			Space struct{ Total, Used uint64 }
		}
		if _, err := d.do(ctx, http.MethodGet, "/1.0/storage-pools/"+url.PathEscape(pool)+"/resources", false, nil, &res, ""); err == nil {
			out.StorageTotal, out.StorageUsed = int64(res.Space.Total), int64(res.Space.Used)
			if res.Space.Total > res.Space.Used {
				out.StorageFree = int64(res.Space.Total - res.Space.Used)
			}
		}
	}
	if netName, err := d.resolveNetwork(ctx); err == nil {
		out.Network = netName
		var nw struct {
			Managed bool
			Config  map[string]string
		}
		if _, err := d.do(ctx, http.MethodGet, "/1.0/networks/"+url.PathEscape(netName), true, nil, &nw, ""); err == nil {
			out.NetworkSubnet, out.NetworkManaged = nw.Config["ipv4.address"], nw.Managed
		}
	}
	return out, nil
}

func (d *Driver) resolveStoragePool(ctx context.Context) (string, error) {
	if d.StoragePool != "" {
		return d.StoragePool, nil
	}
	d.mu.Lock()
	cached := d.cachedStorage
	d.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var prof struct{ Devices map[string]map[string]string }
	p := ""
	if _, err := d.do(ctx, http.MethodGet, "/1.0/profiles/default", true, nil, &prof, ""); err == nil {
		p = prof.Devices["root"]["pool"]
	}
	if p == "" {
		var urls []string
		if _, err := d.do(ctx, http.MethodGet, "/1.0/storage-pools", false, nil, &urls, ""); err == nil && len(urls) > 0 {
			p = filepath.Base(urls[0])
		}
	}
	if p == "" {
		return "", errors.New("no Incus storage pool found (run `sudo incus admin init` or set incus.storage_pool)")
	}
	d.mu.Lock()
	d.cachedStorage = p
	d.mu.Unlock()
	return p, nil
}

func (d *Driver) resolveNetwork(ctx context.Context) (string, error) {
	if d.Network != "" {
		return d.Network, nil
	}
	d.mu.Lock()
	cached := d.cachedNet
	d.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var prof struct{ Devices map[string]map[string]string }
	n := ""
	if _, err := d.do(ctx, http.MethodGet, "/1.0/profiles/default", true, nil, &prof, ""); err == nil {
		for _, dev := range prof.Devices {
			if dev["type"] == "nic" && dev["network"] != "" {
				n = dev["network"]
				break
			}
		}
	}
	if n == "" {
		if _, err := d.do(ctx, http.MethodGet, "/1.0/networks/incusbr0", true, nil, nil, ""); err == nil {
			n = "incusbr0"
		}
	}
	if n == "" {
		return "", errors.New("no Incus bridge network found (run `sudo incus admin init` or set incus.network)")
	}
	d.mu.Lock()
	d.cachedNet = n
	d.mu.Unlock()
	return n, nil
}

func (d *Driver) List(ctx context.Context) ([]vm.Instance, error) {
	if err := d.ready(ctx); err != nil {
		return nil, err
	}
	var insts []incusInstance
	if _, err := d.do(ctx, http.MethodGet, "/1.0/instances?recursion=1", true, nil, &insts, ""); err != nil {
		return nil, fmt.Errorf("listing Incus VMs failed: %w", err)
	}
	var owned []incusInstance
	for _, in := range insts {
		if (in.Type == "" || in.Type == "virtual-machine") && d.owns(in.Config) {
			owned = append(owned, in)
		}
	}
	visible := make([]vm.Instance, len(owned))
	var wg sync.WaitGroup
	for i, in := range owned {
		if in.StatusCode == statusStopped {
			visible[i] = instanceToVM(in, nil)
			continue
		}
		wg.Add(1)
		go func(idx int, inst incusInstance) {
			defer wg.Done()
			var stPtr *incusState
			if st, err := d.getState(ctx, inst.Name); err == nil {
				stPtr = &st
			}
			visible[idx] = instanceToVM(inst, stPtr)
		}(i, in)
	}
	wg.Wait()
	sort.Slice(visible, func(i, j int) bool { return visible[i].Name < visible[j].Name })
	return visible, nil
}

func instanceToVM(in incusInstance, st *incusState) vm.Instance {
	status := vm.StatusBroken
	if in.StatusCode == statusRunning {
		status = vm.StatusRunning
	} else if in.StatusCode == statusStopped {
		status = vm.StatusStopped
	}
	cpus, _ := strconv.Atoi(strings.TrimSpace(in.ExpandedConfig["limits.cpu"]))
	var pid int
	var addr string
	if st != nil {
		pid = max(0, int(st.Pid))
		if in.StatusCode == statusRunning {
			addr = primaryIPv4(st.Network, in.ExpandedConfig["volatile.eth0.hwaddr"], strings.TrimSpace(in.ExpandedDevices["eth0"]["ipv4.address"]))
		}
	}
	return vm.Instance{
		Name: in.Name, Status: status, CPUs: cpus, Memory: config.ParseBytesSI(in.ExpandedConfig["limits.memory"]),
		DriverPID: pid, VMType: config.BackendIncus, TracksRSS: true, Address: addr,
		Metadata: map[string]string{
			vm.MetaOwner: in.Config[cfgKeyOwner], vm.MetaPool: in.Config[cfgKeyPool],
			vm.MetaKind: in.Config[cfgKeyKind], vm.MetaSpec: in.Config[cfgKeySpec], vm.MetaCacheDisk: in.Config[cfgKeyCacheDisk],
		},
	}
}

func primaryIPv4(nets map[string]incusStateNet, hwaddr, staticIP string) string {
	globalV4 := func(addrs []incusStateNetAddr) string {
		for _, a := range addrs {
			if a.Family == "inet" && a.Scope == "global" && a.Address != "" {
				return a.Address
			}
		}
		return ""
	}
	if hwaddr != "" {
		for _, n := range nets {
			if strings.EqualFold(n.Hwaddr, hwaddr) {
				return globalV4(n.Addresses)
			}
		}
	}
	if staticIP != "" {
		for _, n := range nets {
			for _, a := range n.Addresses {
				if a.Family == "inet" && a.Address == staticIP {
					return a.Address
				}
			}
		}
	}
	names := make([]string, 0, len(nets))
	for name := range nets {
		if !isIgnoredGuestIF(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if ip := globalV4(nets[name].Addresses); ip != "" {
			return ip
		}
	}
	return ""
}

func isIgnoredGuestIF(name string) bool {
	if name == "lo" || name == "docker0" {
		return true
	}
	for _, pfx := range []string{"br-", "veth", "cni", "virbr", "incusbr", "lxdbr", "tailscale", "wg", "flannel", "kube"} {
		if strings.HasPrefix(name, pfx) {
			return true
		}
	}
	return false
}

func (d *Driver) getInstance(ctx context.Context, name string) (incusInstance, string, error) {
	var in incusInstance
	etag, err := d.do(ctx, http.MethodGet, instPath(name), true, nil, &in, "")
	return in, etag, err
}

func (d *Driver) getOwnedInstance(ctx context.Context, name, verb string) (incusInstance, string, error) {
	in, etag, err := d.getInstance(ctx, name)
	if err != nil {
		return in, "", err
	}
	if !d.owns(in.Config) {
		return in, "", fmt.Errorf("refusing to %s Incus VM %s: VM does not belong to this packmule config", verb, name)
	}
	return in, etag, nil
}

func (d *Driver) getState(ctx context.Context, name string) (incusState, error) {
	var st incusState
	_, err := d.do(ctx, http.MethodGet, instPath(name)+"/state", true, nil, &st, "")
	return st, err
}

func (d *Driver) putState(ctx context.Context, name, action string, force bool, timeout int) error {
	req := map[string]any{"action": action, "timeout": timeout}
	if force {
		req["force"] = true
	} else if action == "stop" {
		req["force"] = false
	}
	_, err := d.do(ctx, http.MethodPut, instPath(name)+"/state", true, req, nil, "")
	return err
}

func (d *Driver) CreateBase(ctx context.Context, name string, spec vm.BaseSpec) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	if err := d.ensureNotForeign(ctx, name); err != nil {
		return err
	}
	poolName, err := d.resolveStoragePool(ctx)
	if err != nil {
		return err
	}
	netName, err := d.resolveNetwork(ctx)
	if err != nil {
		return err
	}
	hash, err := ComputeSpecHash(spec.Config, spec.Pool)
	if err != nil {
		return err
	}
	meta := map[string]string{vm.MetaOwner: d.Owner, vm.MetaPool: spec.Pool.Name, vm.MetaKind: spec.Pool.Kind, vm.MetaSpec: hash}
	userData, err := RenderCloudInit(spec.Config, spec.Pool, meta, true)
	if err != nil {
		return err
	}
	netCfg, err := RenderNetworkConfig(spec.Config.Incus.DNS)
	if err != nil {
		return err
	}
	rootDev := map[string]string{"type": "disk", "path": "/", "pool": poolName, "size": fmt.Sprintf("%dMiB", spec.Pool.Disk.MiB()), "io.cache": "none"}
	applyPoolDiskIOToDevice(spec.Config, spec.Pool, rootDev)
	body := map[string]any{
		"name": name, "type": "virtual-machine", "profiles": []string{},
		"config": map[string]string{
			"boot.autostart": "false", "limits.cpu": strconv.Itoa(spec.Pool.CPUs),
			"limits.memory": fmt.Sprintf("%dMiB", spec.Pool.Memory.MiB()), "security.secureboot": "false",
			"raw.qemu.conf": balloonQEMUConf, "cloud-init.user-data": userData, "cloud-init.network-config": netCfg,
			cfgKeyOwner: d.Owner, cfgKeyPool: spec.Pool.Name, cfgKeyKind: spec.Pool.Kind, cfgKeySpec: hash,
		},
		"devices": map[string]map[string]string{
			"root": rootDev,
			"eth0": {"type": "nic", "name": "eth0", "network": netName, "security.port_isolation": "true", "security.mac_filtering": "true", "security.ipv4_filtering": "true"},
		},
	}

	imgRef := ResolveImage(spec.Pool.Template)
	fmt.Fprintf(d.logw(), "incus: creating base VM %s from %s\n", name, imgRef.Alias)
	if imgRef.Local {
		body["source"] = map[string]any{"type": "image", "alias": imgRef.Alias}
		if _, err := d.do(ctx, http.MethodPost, "/1.0/instances", true, body, nil, ""); err != nil {
			if isAsyncOpErr(err) {
				d.cleanupPartial(name)
			}
			return fmt.Errorf("creating base VM %s from local image %q failed: %w", name, imgRef.Alias, err)
		}
		return nil
	}
	if d.StateDir != "" {
		lk, err := d.tryLockWait(ctx, "incus-image-pull", "another pool is downloading an Incus image", 15*time.Minute)
		if err != nil {
			return err
		}
		defer lk.Release()
	}
	imagePullMu.Lock()
	defer imagePullMu.Unlock()

	body["source"] = map[string]any{"type": "image", "mode": "pull", "protocol": "simplestreams", "server": imgRef.Server, "alias": imgRef.Alias}
	if _, err := d.do(ctx, http.MethodPost, "/1.0/instances", true, body, nil, ""); err == nil {
		return nil
	} else {
		if isAsyncOpErr(err) {
			d.cleanupPartial(name)
		}
		if fp := d.findCachedVMImage(ctx, imgRef); fp != "" {
			body["source"] = map[string]any{"type": "image", "fingerprint": fp}
			if _, cerr := d.do(ctx, http.MethodPost, "/1.0/instances", true, body, nil, ""); cerr == nil {
				return nil
			} else if isAsyncOpErr(cerr) {
				d.cleanupPartial(name)
			}
		}
		return fmt.Errorf("creating base VM %s from %s failed: %w", name, imgRef.Alias, err)
	}
}

func (d *Driver) findCachedVMImage(ctx context.Context, imgRef ImageRef) string {
	parts := strings.Split(strings.Trim(imgRef.Alias, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	wantOS, wantRel, wantVar := strings.ToLower(parts[0]), strings.ToLower(parts[1]), ""
	if len(parts) >= 3 {
		wantVar = strings.ToLower(parts[2])
	}
	var imgs []incusImage
	if _, err := d.do(ctx, http.MethodGet, "/1.0/images?recursion=1", true, nil, &imgs, ""); err != nil {
		return ""
	}
	var best incusImage
	for _, img := range imgs {
		if img.Type == "virtual-machine" && strings.EqualFold(img.Properties["os"], wantOS) && strings.EqualFold(img.Properties["release"], wantRel) &&
			(wantVar == "" || strings.EqualFold(img.Properties["variant"], wantVar)) && (best.Fingerprint == "" || img.CreatedAt.After(best.CreatedAt)) {
			best = img
		}
	}
	return best.Fingerprint
}

func (d *Driver) Clone(ctx context.Context, from, to string, spec vm.CloneSpec) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	if d.StateDir != "" {
		lock, err := d.tryLockWait(ctx, "clone-"+to, "already cloning "+to, 100*time.Millisecond)
		if err != nil {
			return err
		}
		defer lock.Release()
	}
	if err := d.ensureNotForeign(ctx, to); err != nil {
		return err
	}
	src, _, err := d.getOwnedInstance(ctx, from, "clone")
	if err != nil {
		return fmt.Errorf("reading base VM %s failed: %w", from, err)
	}
	baseSpec := src.Config[cfgKeySpec]
	cfg := stripVolatileForCopy(src.Config)
	delete(cfg, cfgKeySpec)

	fmt.Fprintf(d.logw(), "incus: cloning %s to %s\n", from, to)
	srcSpec := map[string]any{"type": "copy", "source": from, "instance_only": true}
	if bi := src.Config["volatile.base_image"]; bi != "" {
		srcSpec["base-image"] = bi
	}
	copyBody := map[string]any{
		"name": to, "type": "virtual-machine", "profiles": []string{},
		"config": cfg, "devices": src.Devices, "source": srcSpec,
	}
	if _, err := d.do(ctx, http.MethodPost, "/1.0/instances", true, copyBody, nil, ""); err != nil {
		if isAsyncOpErr(err) {
			d.cleanupPartial(to)
		}
		return fmt.Errorf("cloning %s to %s failed: %w", from, to, err)
	}
	if err := d.configureClone(ctx, to, baseSpec, spec); err != nil {
		d.cleanupPartial(to)
		return err
	}
	return nil
}

func (d *Driver) configureClone(ctx context.Context, name, baseSpec string, spec vm.CloneSpec) error {
	needStaticIP := spec.Pool.Kind == config.KindBuildbox && spec.Pool.Buildbox != nil && !isLoopbackIP(spec.Pool.Buildbox.Listen)
	var netName string
	if needStaticIP {
		var err error
		if netName, err = d.resolveNetwork(ctx); err != nil {
			return err
		}
		if d.StateDir != "" {
			ipLock, err := d.tryLockWait(ctx, "incus-ip-"+netName, "another clone is allocating an IP on "+netName, 5*time.Second)
			if err != nil {
				return err
			}
			defer ipLock.Release()
		}
	}
	inst, etag, err := d.getInstance(ctx, name)
	if err != nil {
		return fmt.Errorf("reading cloned VM %s failed: %w", name, err)
	}
	if inst.Config == nil {
		inst.Config = map[string]string{}
	}
	if inst.Devices == nil {
		inst.Devices = map[string]map[string]string{}
	}
	cacheDisk := vmspec.CacheDiskFor(spec.Pool, spec.N)
	meta := map[string]string{
		vm.MetaOwner: d.Owner, vm.MetaPool: spec.Pool.Name, vm.MetaKind: spec.Pool.Kind,
		vm.MetaSpec: baseSpec, vm.MetaCacheDisk: cacheDisk,
	}
	userData, err := RenderCloudInit(spec.Config, spec.Pool, meta, false)
	if err != nil {
		return err
	}
	inst.Config["boot.autostart"], inst.Config["cloud-init.user-data"], inst.Config[cfgKeySpec] = "false", userData, baseSpec
	if cacheDisk != "" {
		poolName, err := d.resolveStoragePool(ctx)
		if err != nil {
			return err
		}
		inst.Config[cfgKeyCacheDisk] = cacheDisk
		cacheDev := map[string]string{"type": "disk", "pool": poolName, "source": cacheDisk, "io.bus": "virtio-scsi", "io.cache": "none"}
		applyPoolDiskIOToDevice(spec.Config, spec.Pool, cacheDev)
		inst.Devices["cache"] = cacheDev
	} else {
		delete(inst.Config, cfgKeyCacheDisk)
		delete(inst.Devices, "cache")
	}
	if spec.Config != nil {
		rootDev := cloneDev(inst.Devices["root"], inst.ExpandedDevices["root"])
		applyPoolDiskIOToDevice(spec.Config, spec.Pool, rootDev)
		inst.Devices["root"] = rootDev
	}
	if needStaticIP {
		staticIP, err := d.allocateStaticIPv4(ctx, netName, name)
		if err != nil {
			return err
		}
		eth0 := cloneDev(inst.Devices["eth0"], inst.ExpandedDevices["eth0"])
		if len(eth0) == 0 {
			eth0 = map[string]string{"type": "nic", "name": "eth0", "network": netName}
		}
		eth0["ipv4.address"] = staticIP
		inst.Devices["eth0"] = eth0
		inst.Devices["ssh"] = map[string]string{
			"type": "proxy", "nat": "true",
			"listen":  "tcp:" + net.JoinHostPort(spec.Pool.Buildbox.Listen, strconv.Itoa(vmspec.BuilderPort(spec.Pool, spec.N))),
			"connect": fmt.Sprintf("tcp:0.0.0.0:%d", vmspec.BuilderGuestPort),
		}
	}
	put := map[string]any{"profiles": inst.Profiles, "config": inst.Config, "devices": inst.Devices}
	if _, err := d.do(ctx, http.MethodPut, instPath(name), true, put, nil, etag); err != nil {
		return fmt.Errorf("configuring cloned VM %s failed: %w", name, err)
	}
	return nil
}

func cloneDev(a, b map[string]string) map[string]string {
	if len(a) > 0 {
		return maps.Clone(a)
	}
	if len(b) > 0 {
		return maps.Clone(b)
	}
	return map[string]string{}
}

func setOpt(m map[string]string, k, v string) {
	if v == "" {
		delete(m, k)
	} else {
		m[k] = v
	}
}

func applyPoolDiskIOToDevice(cfg *config.Config, pool *config.Pool, dev map[string]string) {
	if cfg == nil || pool == nil {
		return
	}
	d := cfg.PoolDiskIO(pool)
	setOpt(dev, "limits.read", formatIOLimit(int64(d.ReadBandwidth), int64(d.ReadIOPS)))
	setOpt(dev, "limits.write", formatIOLimit(int64(d.WriteBandwidth), int64(d.WriteIOPS)))
}

func (d *Driver) Start(ctx context.Context, name string) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	if d.StateDir != "" {
		lock, err := d.tryLockWait(ctx, vm.StartLock(name), "already starting "+name, 100*time.Millisecond)
		if err != nil {
			return err
		}
		defer lock.Release()
	}
	if d.StartTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.StartTimeout)
		defer cancel()
	}
	st, err := d.getState(ctx, name)
	if err != nil {
		return fmt.Errorf("reading state of Incus VM %s failed: %w", name, err)
	}
	if st.StatusCode != statusRunning {
		fmt.Fprintf(d.logw(), "incus: starting VM %s\n", name)
		if err := d.putState(ctx, name, "start", false, -1); err != nil {
			return fmt.Errorf("starting Incus VM %s failed: %w", name, err)
		}
	}
	return d.waitReady(ctx, name)
}

func (d *Driver) checkGuestFile(ctx context.Context, name, guestPath string) (int, string, error) {
	resp, err := d.rawReq(ctx, http.MethodGet, instPath(name)+"/files?path="+url.QueryEscape(guestPath), true, nil, "")
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, "", nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, strings.TrimSpace(string(b)), nil
}

func (d *Driver) bootFailureDetail(ctx context.Context, name, failedText string) string {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, _ := d.runExec(pctx, name, nil, []string{"sh", "-c", "journalctl -u packmule-boot.service -n 25 --no-pager 2>/dev/null || true"})
	journal := strings.TrimSpace(string(out))
	detail := strings.TrimSpace(failedText)
	if detail != "" && journal != "" {
		return detail + "\n" + journal
	}
	if detail != "" {
		return detail
	}
	if journal != "" {
		return journal
	}
	return "provisioning failed"
}

func (d *Driver) waitReady(ctx context.Context, name string) error {
	stoppedCount, restarts, agentPolls := 0, 0, 0
	agentReplied := false
	for {
		if st, err := d.getState(ctx, name); err == nil {
			if st.StatusCode != statusRunning {
				agentReplied = false
				if stoppedCount++; stoppedCount >= bootStoppedThreshold {
					if restarts < bootRestartRetries {
						restarts, stoppedCount = restarts+1, 0
						fmt.Fprintf(d.logw(), "incus: %s stopped during boot (status %s); restarting (attempt %d/%d)\n", name, st.Status, restarts, bootRestartRetries)
						if serr := d.putState(ctx, name, "start", false, -1); serr != nil {
							return fmt.Errorf("starting Incus VM %s failed after boot reset: %w", name, serr)
						}
					} else {
						return fmt.Errorf("starting Incus VM %s failed: VM stopped during boot (status %s)", name, st.Status)
					}
				}
			} else {
				stoppedCount = 0
			}
		}
		if stoppedCount == 0 {
			// At most one in-flight agent request at a time, spaced by at least
			// readyPollInterval. Do not query /failed or invoke incus exec until
			// the VM agent has replied at least once (200 or 404).
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			code, _, ferr := d.checkGuestFile(pctx, name, "/run/packmule/ready")
			cancel()
			if ferr == nil && code == http.StatusOK {
				agentReplied = true
				ectx, ecancel := context.WithTimeout(ctx, 10*time.Second)
				_, serr := d.runExec(ectx, name, nil, []string{"true"})
				ecancel()
				if serr == nil {
					return nil
				}
			} else if ferr == nil && code == http.StatusNotFound {
				agentReplied = true
				agentPolls++
				fctx, fcancel := context.WithTimeout(ctx, 10*time.Second)
				fcode, detail, fperr := d.checkGuestFile(fctx, name, "/run/packmule/failed")
				fcancel()
				if fperr == nil && fcode == http.StatusOK {
					return fmt.Errorf("starting Incus VM %s failed: %s", name, d.bootFailureDetail(ctx, name, detail))
				}
				// Periodically check systemd unit state after the agent is up so an
				// OOM-killed or SIGKILLed packmule-boot.service fails fast with its
				// journal tail instead of waiting for start_timeout.
				if agentPolls%4 == 0 {
					sctx, scancel := context.WithTimeout(ctx, 10*time.Second)
					out, serr := d.runExec(sctx, name, nil, []string{"sh", "-c",
						`if systemctl is-failed --quiet packmule-boot.service 2>/dev/null; then echo FAILED; cat /run/packmule/failed 2>/dev/null || true; journalctl -u packmule-boot.service -n 25 --no-pager 2>/dev/null || true; fi`})
					scancel()
					if serr == nil {
						if rest, isFailed := strings.CutPrefix(strings.TrimSpace(string(out)), "FAILED"); isFailed {
							detail := strings.TrimSpace(rest)
							if detail == "" {
								detail = "provisioning failed"
							}
							return fmt.Errorf("starting Incus VM %s failed: %s", name, detail)
						}
					}
				}
			}
			_ = agentReplied
		}
		timer := time.NewTimer(readyPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("waiting for Incus VM %s readiness failed: %w", name, ctx.Err())
		case <-timer.C:
		}
	}
}

func (d *Driver) stopVM(ctx context.Context, name string, force bool) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	st, err := d.getState(ctx, name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading state of Incus VM %s failed: %w", name, err)
	}
	if st.StatusCode == statusStopped {
		return nil
	}
	if !force {
		fmt.Fprintf(d.logw(), "incus: stopping VM %s\n", name)
		poCtx, cancelPO := context.WithTimeout(ctx, 15*time.Second)
		_, poErr := d.Shell(poCtx, name, nil, "systemctl", "poweroff", "--no-block")
		cancelPO()
		if poErr == nil {
			deadline := time.Now().Add(poweroffWait)
			ticker := time.NewTicker(min(300*time.Millisecond, max(time.Millisecond, poweroffWait/4)))
			defer ticker.Stop()
			for {
				if s, err := d.getState(ctx, name); err == nil && s.StatusCode == statusStopped {
					return nil
				}
				if time.Now().After(deadline) || ctx.Err() != nil {
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-ticker.C:
				}
			}
		}
	}
	timeout := 20
	if force {
		timeout = 30
	}
	if err := d.putState(ctx, name, "stop", force, timeout); err != nil {
		if s, serr := d.getState(ctx, name); serr == nil && s.StatusCode == statusStopped {
			return nil
		}
		return fmt.Errorf("stopping Incus VM %s failed: %w", name, err)
	}
	return nil
}

func (d *Driver) Stop(ctx context.Context, name string) error      { return d.stopVM(ctx, name, false) }
func (d *Driver) ForceStop(ctx context.Context, name string) error { return d.stopVM(ctx, name, true) }

func (d *Driver) Delete(ctx context.Context, name string) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	inst, _, err := d.getOwnedInstance(ctx, name, "delete")
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if inst.StatusCode != statusStopped {
		if err := d.ForceStop(ctx, name); err != nil {
			return err
		}
	}
	if _, err := d.do(ctx, http.MethodDelete, instPath(name), true, nil, nil, ""); err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting Incus VM %s failed: %w", name, err)
	}
	return nil
}

func (d *Driver) SaveLogs(ctx context.Context, name string) (string, error) {
	if err := d.ready(ctx); err != nil || d.StateDir == "" {
		return "", err
	}
	root := filepath.Join(d.StateDir, "broken")
	dst := filepath.Join(root, name+"-"+time.Now().UTC().Format("20060102T150405Z"))
	saved := 0
	if inst, _, err := d.getOwnedInstance(ctx, name, "read logs of"); err == nil {
		if raw, merr := yaml.Marshal(inst); merr == nil && os.MkdirAll(dst, 0o700) == nil && os.WriteFile(filepath.Join(dst, "instance.yaml"), raw, 0o600) == nil {
			saved++
		}
	} else if !isNotFound(err) && strings.Contains(err.Error(), "does not belong") {
		return "", err
	}
	var files []string
	if _, err := d.do(ctx, http.MethodGet, instPath(name)+"/logs", true, nil, &files, ""); err == nil {
		for _, f := range files {
			base := filepath.Base(f)
			if base == "" || base == "." || base == "/" {
				continue
			}
			resp, err := d.rawReq(ctx, http.MethodGet, instPath(name)+"/logs/"+url.PathEscape(base), true, nil, "")
			if err != nil {
				continue
			}
			if resp.StatusCode == http.StatusOK && os.MkdirAll(dst, 0o700) == nil {
				if out, err := os.OpenFile(filepath.Join(dst, base), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
					_, _ = io.Copy(out, io.LimitReader(resp.Body, 16<<20))
					_ = out.Close()
					saved++
				}
			}
			resp.Body.Close()
		}
	}
	if saved == 0 {
		return "", nil
	}
	vm.PruneBrokenLogs(root, keepLogs)
	return dst, nil
}

func (d *Driver) ListDisks(ctx context.Context) ([]vm.Disk, error) {
	if err := d.ready(ctx); err != nil {
		return nil, err
	}
	pool, err := d.resolveStoragePool(ctx)
	if err != nil {
		return nil, err
	}
	var vols []incusVolume
	if _, err := d.do(ctx, http.MethodGet, "/1.0/storage-pools/"+url.PathEscape(pool)+"/volumes?recursion=1", true, nil, &vols, ""); err != nil {
		return nil, fmt.Errorf("listing Incus volumes in pool %q failed: %w", pool, err)
	}
	var out []vm.Disk
	for _, v := range vols {
		if v.Type == "custom" && d.owns(v.Config) {
			out = append(out, vm.Disk{Name: v.Name, Size: config.ParseBytesSI(v.Config["size"]), Instance: parseVolumeInstance(v.UsedBy)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (d *Driver) CreateDisk(ctx context.Context, name string, size config.Size) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	pool, err := d.resolveStoragePool(ctx)
	if err != nil {
		return err
	}
	var existing incusVolume
	if _, err := d.do(ctx, http.MethodGet, volPath(pool, name), true, nil, &existing, ""); err == nil {
		if !d.owns(existing.Config) {
			return fmt.Errorf("Incus volume %q in pool %q already exists and does not belong to this packmule config (set incus.project to separate fleets)", name, pool)
		}
		return nil
	}
	body := map[string]any{
		"name": name, "type": "custom", "content_type": "block",
		"config": map[string]string{"size": fmt.Sprintf("%dMiB", size.MiB()), cfgKeyOwner: d.Owner, cfgKeyDisk: "true"},
	}
	_, err = d.do(ctx, http.MethodPost, "/1.0/storage-pools/"+url.PathEscape(pool)+"/volumes/custom", true, body, nil, "")
	return err
}

func (d *Driver) ResizeDisk(ctx context.Context, name string, size config.Size) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	pool, err := d.resolveStoragePool(ctx)
	if err != nil {
		return err
	}
	p := volPath(pool, name)
	var vol incusVolume
	etag, err := d.do(ctx, http.MethodGet, p, true, nil, &vol, "")
	if err != nil {
		return err
	}
	if !d.owns(vol.Config) {
		return fmt.Errorf("refusing to resize Incus volume %q: volume does not belong to this packmule config", name)
	}
	if vol.Config == nil {
		vol.Config = map[string]string{}
	}
	vol.Config["size"] = fmt.Sprintf("%dMiB", size.MiB())
	_, err = d.do(ctx, http.MethodPut, p, true, map[string]any{"config": vol.Config}, nil, etag)
	return err
}

func (d *Driver) DeleteDisk(ctx context.Context, name string) error {
	if err := d.ready(ctx); err != nil {
		return err
	}
	pool, err := d.resolveStoragePool(ctx)
	if err != nil {
		return err
	}
	p := volPath(pool, name)
	var vol incusVolume
	if _, err := d.do(ctx, http.MethodGet, p, true, nil, &vol, ""); err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if !d.owns(vol.Config) {
		return fmt.Errorf("refusing to delete Incus volume %q: volume does not belong to this packmule config", name)
	}
	if _, err := d.do(ctx, http.MethodDelete, p, true, nil, nil, ""); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func (d *Driver) SetDiskIO(ctx context.Context, name string, lim diskio.Limits, _ string) ([]string, error) {
	if err := d.ready(ctx); err != nil {
		return nil, err
	}
	inst, etag, err := d.getOwnedInstance(ctx, name, "modify")
	if err != nil {
		return nil, err
	}
	if inst.Devices == nil {
		inst.Devices = map[string]map[string]string{}
	}
	readVal, writeVal := formatIOLimit(lim.ReadBps, lim.ReadIOPS), formatIOLimit(lim.WriteBps, lim.WriteIOPS)
	var diskNames, changedDevs []string
	for devName, dev := range inst.ExpandedDevices {
		if dev["type"] == "disk" {
			diskNames = append(diskNames, devName)
		}
	}
	sort.Strings(diskNames)
	for _, devName := range diskNames {
		cur := inst.ExpandedDevices[devName]
		if cur["limits.read"] == readVal && cur["limits.write"] == writeVal {
			continue
		}
		dst := cloneDev(inst.Devices[devName], cur)
		setOpt(dst, "limits.read", readVal)
		setOpt(dst, "limits.write", writeVal)
		inst.Devices[devName] = dst
		changedDevs = append(changedDevs, devName)
	}
	if len(changedDevs) == 0 {
		return nil, nil
	}
	put := map[string]any{"profiles": inst.Profiles, "config": inst.Config, "devices": inst.Devices}
	if _, err := d.do(ctx, http.MethodPut, instPath(name), true, put, nil, etag); err != nil {
		return nil, fmt.Errorf("updating disk limits on Incus VM %s failed: %w", name, err)
	}
	return []string{"caps on " + strings.Join(changedDevs, ", ")}, nil
}

func (d *Driver) DiskIO(ctx context.Context, name string) (vm.DiskState, error) {
	st := vm.DiskState{QEMU: true, Priority: "normal"}
	if err := d.ready(ctx); err != nil {
		return st, err
	}
	inst, _, err := d.getOwnedInstance(ctx, name, "read")
	if err != nil {
		return st, err
	}
	if root, ok := inst.ExpandedDevices["root"]; ok {
		st.Limits.ReadBps, st.Limits.ReadIOPS = parseIOLimit(root["limits.read"])
		st.Limits.WriteBps, st.Limits.WriteIOPS = parseIOLimit(root["limits.write"])
	}
	return st, nil
}

func formatIOLimit(bps, iops int64) string {
	switch {
	case bps > 0 && bps%(1<<20) == 0:
		return fmt.Sprintf("%dMiB", bps>>20)
	case bps > 0 && bps%(1<<10) == 0:
		return fmt.Sprintf("%dKiB", bps>>10)
	case bps > 0:
		return fmt.Sprintf("%dB", bps)
	case iops > 0:
		return fmt.Sprintf("%diops", iops)
	default:
		return ""
	}
}

func parseIOLimit(s string) (bps, iops int64) {
	if num, ok := strings.CutSuffix(strings.ToLower(strings.TrimSpace(s)), "iops"); ok {
		v, _ := strconv.ParseInt(strings.TrimSpace(num), 10, 64)
		return 0, v
	}
	return config.ParseBytesSI(s), 0
}

func parseVolumeInstance(usedBy []string) string {
	for _, u := range usedBy {
		u, _, _ = strings.Cut(u, "?")
		for _, pfx := range []string{"/1.0/instances/", "/1.0/virtual-machines/", "/1.0/containers/"} {
			if rest, ok := strings.CutPrefix(u, pfx); ok && rest != "" && !strings.Contains(rest, "/") {
				if unesc, err := url.PathUnescape(rest); err == nil {
					return unesc
				}
				return rest
			}
		}
	}
	return ""
}

func (d *Driver) ensureNotForeign(ctx context.Context, name string) error {
	existing, _, err := d.getInstance(ctx, name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if !d.owns(existing.Config) {
		return fmt.Errorf("Incus VM %q in project %q already exists and does not belong to this packmule config (set incus.project to separate fleets)", name, d.project())
	}
	return nil
}

func (d *Driver) cleanupPartial(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = d.Delete(ctx, name)
}

func (d *Driver) allocateStaticIPv4(ctx context.Context, netName, self string) (string, error) {
	var nw struct{ Config map[string]string }
	if _, err := d.do(ctx, http.MethodGet, "/1.0/networks/"+url.PathEscape(netName), true, nil, &nw, ""); err != nil {
		return "", err
	}
	subnet := strings.TrimSpace(nw.Config["ipv4.address"])
	if subnet == "" || subnet == "none" {
		return "", fmt.Errorf("Incus network %q has no IPv4 subnet configured", netName)
	}
	var insts []incusInstance
	if _, err := d.do(ctx, http.MethodGet, "/1.0/instances?recursion=1&all-projects=true", false, nil, &insts, ""); err != nil {
		return "", err
	}
	used, sameNameOther, myProj := map[netip.Addr]bool{}, false, d.project()
	for _, in := range insts {
		p := in.Project
		if p == "" {
			p = "default"
		}
		if in.Name == self && p == myProj {
			continue
		}
		sameNameOther = sameNameOther || in.Name == self
		for _, devs := range []map[string]map[string]string{in.Devices, in.ExpandedDevices} {
			for _, dev := range devs {
				if ip, err := netip.ParseAddr(strings.TrimSpace(dev["ipv4.address"])); err == nil {
					used[ip] = true
				}
			}
		}
	}
	var leases []struct{ Hostname, Address string }
	if _, err := d.do(ctx, http.MethodGet, "/1.0/networks/"+url.PathEscape(netName)+"/leases", true, nil, &leases, ""); err == nil {
		for _, l := range leases {
			if l.Hostname == self && !sameNameOther {
				continue
			}
			if ip, err := netip.ParseAddr(strings.TrimSpace(l.Address)); err == nil {
				used[ip] = true
			}
		}
	}
	return pickStaticIPv4(subnet, used)
}

func pickStaticIPv4(cidr string, used map[netip.Addr]bool) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return "", fmt.Errorf("network ipv4.address %q is not a valid IPv4 CIDR", cidr)
	}
	gw, masked := prefix.Addr(), prefix.Masked()
	netAddr := masked.Addr()
	b, bits := netAddr.As4(), uint(32-masked.Bits())
	if bits < 2 {
		return "", fmt.Errorf("network subnet %q has no usable host addresses", cidr)
	}
	hostMask := uint32((1 << bits) - 1)
	base := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	bcast := base | hostMask
	start := uint32(2)
	if hostMask >= 20 {
		start = 10
	}
	tryRange := func(lo, hi uint32) (string, bool) {
		for off := lo; off <= hi && base+off < bcast; off++ {
			v := base + off
			cand := netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
			if cand != gw && cand != netAddr && !used[cand] {
				return cand.String(), true
			}
		}
		return "", false
	}
	if ip, ok := tryRange(start, hostMask-1); ok {
		return ip, nil
	}
	if start > 2 {
		if ip, ok := tryRange(2, start-1); ok {
			return ip, nil
		}
	}
	return "", fmt.Errorf("no free IPv4 address left in subnet %s", cidr)
}

func isLoopbackIP(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	return ip != nil && ip.IsLoopback()
}

func stripVolatileForCopy(cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		if !strings.HasPrefix(k, "volatile.") || k == "volatile.base_image" {
			out[k] = v
		}
	}
	return out
}

func (d *Driver) tryLockWait(ctx context.Context, lockName, busyMsg string, wait time.Duration) (*state.Lock, error) {
	st, err := state.Open(d.StateDir)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		lock, ok, err := st.TryLock(lockName)
		if err != nil {
			return nil, err
		}
		if ok {
			return lock, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New(busyMsg)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
