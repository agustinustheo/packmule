// Package incus drives Incus virtual machines directly through the official
// Incus Go client over the local incusd Unix socket.
package incus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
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
	incusclient "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"
	"gopkg.in/yaml.v3"
)

// Driver manages Incus VMs and custom block volumes via the Incus Go client.
type Driver struct {
	Socket       string
	Project      string
	StoragePool  string
	Network      string
	StateDir     string
	Owner        string
	StartTimeout time.Duration
	// Log receives progress messages for long VM operations.
	Log io.Writer

	mu           sync.Mutex
	srv          incusclient.InstanceServer
	connect      func(socket string) (incusclient.InstanceServer, error)
	connectImage func(uri string) (incusclient.ImageServer, error)
}

var _ vm.Driver = (*Driver)(nil)

// ServerInfo summarizes the connected Incus daemon, storage pool, and network
// for `packmule doctor`.
type ServerInfo struct {
	Version        string
	Socket         string
	Project        string
	QEMUAvailable  bool
	StoragePool    string
	StorageDriver  string
	StorageSource  string
	StorageTotal   int64
	StorageUsed    int64
	StorageFree    int64
	Network        string
	NetworkSubnet  string
	NetworkManaged bool
}

var errEmptyOwner = errors.New("incus driver requires a non-empty fleet owner")

func (d *Driver) requireOwner() error {
	if strings.TrimSpace(d.Owner) == "" {
		return errEmptyOwner
	}
	return nil
}

func (d *Driver) owns(cfg map[string]string) bool {
	return d.Owner != "" && cfg[cfgKeyOwner] == d.Owner
}

// Name returns the backend identifier.
func (d *Driver) Name() string { return config.BackendIncus }

// SpecHash returns the deterministic Incus base-image spec hash for pool.
func (d *Driver) SpecHash(cfg *config.Config, pool *config.Pool) (string, error) {
	return ComputeSpecHash(cfg, pool)
}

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

func (d *Driver) server() (incusclient.InstanceServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.srv != nil {
		return d.srv, nil
	}
	connFn := d.connect
	if connFn == nil {
		connFn = func(sock string) (incusclient.InstanceServer, error) {
			return incusclient.ConnectIncusUnix(sock, nil)
		}
	}
	sock := d.Socket
	srv, err := connFn(sock)
	if err != nil {
		return nil, fmt.Errorf("cannot connect to Incus daemon at %s: %w (ensure incus is installed, running, and your user is in the incus-admin group)", d.socketPath(), err)
	}
	if proj := d.project(); proj != "" && proj != "default" {
		srv = srv.UseProject(proj)
	}
	d.srv = srv
	return srv, nil
}

func (d *Driver) imageServer(uri string) (incusclient.ImageServer, error) {
	if d.connectImage != nil {
		return d.connectImage(uri)
	}
	return incusclient.ConnectSimpleStreams(uri, nil)
}

// Version returns the Incus daemon version string (for example "6.0.0").
func (d *Driver) Version(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	srv, err := d.server()
	if err != nil {
		return "", err
	}
	info, _, err := srv.GetServer()
	if err != nil {
		return "", fmt.Errorf("cannot query Incus server version: %w", err)
	}
	if info.Environment.ServerVersion == "" {
		return "", errors.New("Incus server returned an empty version")
	}
	return info.Environment.ServerVersion, nil
}

// Inspect returns Incus daemon, storage pool, and network details for doctor.
func (d *Driver) Inspect(ctx context.Context) (*ServerInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	srv, err := d.server()
	if err != nil {
		return nil, err
	}
	sv, _, err := srv.GetServer()
	if err != nil {
		return nil, err
	}
	out := &ServerInfo{
		Version:       sv.Environment.ServerVersion,
		Socket:        d.socketPath(),
		Project:       d.project(),
		QEMUAvailable: strings.Contains(strings.ToLower(sv.Environment.Driver), "qemu"),
	}
	if proj := d.project(); proj != "default" {
		if _, _, err := srv.GetProject(proj); err != nil {
			return nil, fmt.Errorf("Incus project %q is not accessible: %w", proj, err)
		}
	}
	if poolName, err := d.resolveStoragePool(srv); err == nil {
		out.StoragePool = poolName
		if sp, _, err := srv.GetStoragePool(poolName); err == nil {
			out.StorageDriver = sp.Driver
			out.StorageSource = sp.Config["source"]
		}
		if res, err := srv.GetStoragePoolResources(poolName); err == nil && res != nil {
			out.StorageTotal = int64(res.Space.Total)
			out.StorageUsed = int64(res.Space.Used)
			if res.Space.Total > res.Space.Used {
				out.StorageFree = int64(res.Space.Total - res.Space.Used)
			}
		}
	}
	if netName, err := d.resolveNetwork(srv); err == nil {
		out.Network = netName
		if nw, _, err := srv.GetNetwork(netName); err == nil {
			out.NetworkSubnet = nw.Config["ipv4.address"]
			out.NetworkManaged = nw.Managed
		}
	}
	return out, nil
}

func (d *Driver) resolveStoragePool(srv incusclient.InstanceServer) (string, error) {
	if d.StoragePool != "" {
		return d.StoragePool, nil
	}
	prof, _, err := srv.GetProfile("default")
	if err == nil {
		if root, ok := prof.Devices["root"]; ok && root["pool"] != "" {
			return root["pool"], nil
		}
	}
	pools, err := srv.GetStoragePoolNames()
	if err == nil && len(pools) > 0 {
		return pools[0], nil
	}
	return "", errors.New("no Incus storage pool found (run `sudo incus admin init` or set incus.storage_pool)")
}

func (d *Driver) resolveNetwork(srv incusclient.InstanceServer) (string, error) {
	if d.Network != "" {
		return d.Network, nil
	}
	prof, _, err := srv.GetProfile("default")
	if err == nil {
		for _, dev := range prof.Devices {
			if dev["type"] == "nic" && dev["network"] != "" {
				return dev["network"], nil
			}
		}
	}
	if _, _, err := srv.GetNetwork("incusbr0"); err == nil {
		return "incusbr0", nil
	}
	return "", errors.New("no Incus bridge network found (run `sudo incus admin init` or set incus.network)")
}

// List returns all Incus VMs belonging to this packmule config.
// It queries instance metadata with recursion=1 first and fetches live guest
// state only for owned non-stopped VMs so unrelated VMs in the same project
// never trigger incus-agent RPCs.
func (d *Driver) List(ctx context.Context) ([]vm.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.requireOwner(); err != nil {
		return nil, err
	}
	srv, err := d.server()
	if err != nil {
		return nil, err
	}
	insts, err := srv.GetInstances(api.InstanceTypeVM)
	if err != nil {
		return nil, fmt.Errorf("listing Incus VMs failed: %w", err)
	}
	visible := make([]vm.Instance, 0, len(insts))
	for _, in := range insts {
		if !d.owns(in.Config) {
			continue
		}
		var st *api.InstanceState
		if in.StatusCode != api.Stopped {
			if s, _, serr := srv.GetInstanceState(in.Name); serr == nil {
				st = s
			}
		}
		visible = append(visible, instanceToVM(in, st))
	}
	sort.Slice(visible, func(i, j int) bool { return visible[i].Name < visible[j].Name })
	return visible, nil
}

func instanceToVM(in api.Instance, st *api.InstanceState) vm.Instance {
	status := vm.StatusBroken
	switch in.StatusCode {
	case api.Running:
		status = vm.StatusRunning
	case api.Stopped:
		status = vm.StatusStopped
	}
	cpus, _ := strconv.Atoi(strings.TrimSpace(in.ExpandedConfig["limits.cpu"]))
	mem := parseByteSize(in.ExpandedConfig["limits.memory"])
	var pid int
	var addr string
	if st != nil {
		if st.Pid > 0 {
			pid = int(st.Pid)
		}
		if in.StatusCode == api.Running {
			hwaddr := in.ExpandedConfig["volatile.eth0.hwaddr"]
			staticIP := ""
			if eth0, ok := in.ExpandedDevices["eth0"]; ok {
				staticIP = strings.TrimSpace(eth0["ipv4.address"])
			}
			addr = primaryIPv4(st.Network, hwaddr, staticIP)
		}
	}
	meta := map[string]string{
		vm.MetaOwner:     in.Config[cfgKeyOwner],
		vm.MetaPool:      in.Config[cfgKeyPool],
		vm.MetaKind:      in.Config[cfgKeyKind],
		vm.MetaSpec:      in.Config[cfgKeySpec],
		vm.MetaCacheDisk: in.Config[cfgKeyCacheDisk],
	}
	return vm.Instance{
		Name:      in.Name,
		Status:    status,
		CPUs:      cpus,
		Memory:    mem,
		DriverPID: pid,
		VMType:    config.BackendIncus,
		TracksRSS: true,
		Address:   addr,
		Metadata:  meta,
	}
}

func primaryIPv4(nets map[string]api.InstanceStateNetwork, hwaddr, staticIP string) string {
	if len(nets) == 0 {
		return ""
	}
	if hwaddr != "" {
		for _, n := range nets {
			if !strings.EqualFold(n.Hwaddr, hwaddr) {
				continue
			}
			for _, a := range n.Addresses {
				if a.Family == "inet" && a.Scope == "global" && a.Address != "" {
					return a.Address
				}
			}
			return ""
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
		if isIgnoredGuestIF(name) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, a := range nets[name].Addresses {
			if a.Family == "inet" && a.Scope == "global" && a.Address != "" {
				return a.Address
			}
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

// CreateBase creates the stopped base image VM for a pool.
func (d *Driver) CreateBase(ctx context.Context, name string, spec vm.BaseSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.requireOwner(); err != nil {
		return err
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	if err := d.ensureNotForeign(srv, name); err != nil {
		return err
	}
	poolName, err := d.resolveStoragePool(srv)
	if err != nil {
		return err
	}
	netName, err := d.resolveNetwork(srv)
	if err != nil {
		return err
	}
	hash, err := ComputeSpecHash(spec.Config, spec.Pool)
	if err != nil {
		return err
	}
	meta := map[string]string{
		vm.MetaOwner: d.Owner,
		vm.MetaPool:  spec.Pool.Name,
		vm.MetaKind:  spec.Pool.Kind,
		vm.MetaSpec:  hash,
	}
	userData, err := RenderCloudInit(spec.Config, spec.Pool, meta, true)
	if err != nil {
		return err
	}
	netCfg, err := RenderNetworkConfig(spec.Config.Incus.DNS)
	if err != nil {
		return err
	}

	instCfg := map[string]string{
		"boot.autostart":            "false",
		"limits.cpu":                strconv.Itoa(spec.Pool.CPUs),
		"limits.memory":             fmt.Sprintf("%dMiB", spec.Pool.Memory.MiB()),
		"security.secureboot":       "false",
		"raw.qemu.conf":             balloonQEMUConf,
		"cloud-init.user-data":      userData,
		"cloud-init.network-config": netCfg,
		cfgKeyOwner:                 d.Owner,
		cfgKeyPool:                  spec.Pool.Name,
		cfgKeyKind:                  spec.Pool.Kind,
		cfgKeySpec:                  hash,
	}
	rootDev := map[string]string{
		"type":     "disk",
		"path":     "/",
		"pool":     poolName,
		"size":     fmt.Sprintf("%dMiB", spec.Pool.Disk.MiB()),
		"io.cache": "none",
	}
	applyPoolDiskIOToDevice(spec.Config, spec.Pool, rootDev)

	eth0Dev := map[string]string{
		"type":                    "nic",
		"name":                    "eth0",
		"network":                 netName,
		"security.port_isolation": "true",
		"security.mac_filtering":  "true",
		"security.ipv4_filtering": "true",
	}

	req := api.InstancesPost{
		Name: name,
		Type: api.InstanceTypeVM,
		InstancePut: api.InstancePut{
			Profiles: []string{},
			Config:   instCfg,
			Devices: map[string]map[string]string{
				"root": rootDev,
				"eth0": eth0Dev,
			},
		},
	}

	imgRef := ResolveImage(spec.Pool.Template)
	fmt.Fprintf(d.logw(), "incus: creating base VM %s from %s\n", name, imgRef.Alias)
	if imgRef.Local {
		if alias, _, err := srv.GetImageAliasType("virtual-machine", imgRef.Alias); err == nil {
			req.Source = api.InstanceSource{Type: "image", Fingerprint: alias.Target}
		} else {
			req.Source = api.InstanceSource{Type: "image", Alias: imgRef.Alias}
		}
		op, err := srv.CreateInstance(req)
		if err != nil {
			return fmt.Errorf("creating base VM %s from local image %q failed: %w", name, imgRef.Alias, err)
		}
		if err := op.WaitContext(ctx); err != nil {
			d.cleanupPartial(name)
			return fmt.Errorf("creating base VM %s failed: %w", name, err)
		}
		return nil
	}

	img, imgSrv, remoteErr := d.resolveRemoteVMImage(imgRef)
	if remoteErr != nil {
		// Fall back to a locally cached VM image matching imgRef so base rebuilds
		// still work offline when the image was downloaded before.
		if fp := d.findCachedVMImage(srv, imgRef); fp != "" {
			req.Source = api.InstanceSource{Type: "image", Fingerprint: fp}
			op, err := srv.CreateInstance(req)
			if err != nil {
				return fmt.Errorf("creating base VM %s from cached image failed: %w", name, err)
			}
			if err := op.WaitContext(ctx); err != nil {
				d.cleanupPartial(name)
				return fmt.Errorf("creating base VM %s failed: %w", name, err)
			}
			return nil
		}
		return remoteErr
	}

	// Reuse the locally cached image if already present in incusd.
	if _, _, err := srv.GetImage(img.Fingerprint); err == nil {
		req.Source = api.InstanceSource{Type: "image", Fingerprint: img.Fingerprint}
		op, err := srv.CreateInstance(req)
		if err != nil {
			return fmt.Errorf("creating base VM %s from cached image failed: %w", name, err)
		}
		if err := op.WaitContext(ctx); err != nil {
			d.cleanupPartial(name)
			return fmt.Errorf("creating base VM %s failed: %w", name, err)
		}
		return nil
	}

	rop, err := srv.CreateInstanceFromImage(imgSrv, *img, req)
	if err != nil {
		return fmt.Errorf("creating base VM %s from %s failed: %w", name, imgRef.Alias, err)
	}
	if err := waitRemoteOp(ctx, rop); err != nil {
		d.cleanupPartial(name)
		return fmt.Errorf("downloading image and creating base VM %s failed: %w", name, err)
	}
	return nil
}

func (d *Driver) resolveRemoteVMImage(imgRef ImageRef) (*api.Image, incusclient.ImageServer, error) {
	imgSrv, err := d.imageServer(imgRef.Server)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to image server %s failed: %w", imgRef.Server, err)
	}
	aliasEntry, _, err := imgSrv.GetImageAliasType("virtual-machine", imgRef.Alias)
	if err != nil {
		if anyAlias, _, aerr := imgSrv.GetImageAlias(imgRef.Alias); aerr == nil {
			if anyImg, _, ierr := imgSrv.GetImage(anyAlias.Target); ierr == nil && anyImg.Type != "virtual-machine" {
				return nil, nil, fmt.Errorf("Incus image %q on %s is a %s image, not a virtual-machine image", imgRef.Alias, imgRef.Server, anyImg.Type)
			}
		}
		return nil, nil, fmt.Errorf("resolving Incus VM image %q on %s failed: %w", imgRef.Alias, imgRef.Server, err)
	}
	img, _, err := imgSrv.GetImage(aliasEntry.Target)
	if err != nil {
		return nil, nil, fmt.Errorf("reading image metadata for %q failed: %w", imgRef.Alias, err)
	}
	if img.Type != "" && img.Type != "virtual-machine" {
		return nil, nil, fmt.Errorf("Incus image %q is type %q, expected virtual-machine", imgRef.Alias, img.Type)
	}
	return img, imgSrv, nil
}

func (d *Driver) findCachedVMImage(srv incusclient.InstanceServer, imgRef ImageRef) string {
	if alias, _, err := srv.GetImageAliasType("virtual-machine", imgRef.Alias); err == nil && alias.Target != "" {
		return alias.Target
	}
	parts := strings.Split(strings.Trim(imgRef.Alias, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	wantOS, wantRel := strings.ToLower(parts[0]), strings.ToLower(parts[1])
	wantVariant := ""
	if len(parts) >= 3 {
		wantVariant = strings.ToLower(parts[2])
	}
	imgs, err := srv.GetImages()
	if err != nil {
		return ""
	}
	var best api.Image
	for _, img := range imgs {
		if img.Type != "virtual-machine" {
			continue
		}
		if !strings.EqualFold(img.Properties["os"], wantOS) || !strings.EqualFold(img.Properties["release"], wantRel) {
			continue
		}
		if wantVariant != "" && !strings.EqualFold(img.Properties["variant"], wantVariant) {
			continue
		}
		if best.Fingerprint == "" || img.CreatedAt.After(best.CreatedAt) {
			best = img
		}
	}
	return best.Fingerprint
}

// Clone copies the stopped base image VM into a pool VM and configures its
// cache volume, buildbox NAT proxy (when non-loopback), and disk limits.
func (d *Driver) Clone(ctx context.Context, from, to string, spec vm.CloneSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.requireOwner(); err != nil {
		return err
	}
	if d.StateDir != "" {
		lock, err := d.tryLock("clone-"+to, "already cloning "+to)
		if err != nil {
			return err
		}
		defer lock.Release()
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	if err := d.ensureNotForeign(srv, to); err != nil {
		return err
	}
	srcInst, _, err := srv.GetInstance(from)
	if err != nil {
		return fmt.Errorf("reading base VM %s failed: %w", from, err)
	}
	if !d.owns(srcInst.Config) {
		return fmt.Errorf("refusing to clone %s: base VM does not belong to this packmule config", from)
	}
	baseSpec := srcInst.Config[cfgKeySpec]

	// Strip instance-specific volatile keys (MAC address, UUID, vsock CID,
	// cloud-init instance-id) and cfgKeySpec so Incus assigns fresh identities
	// to the clone and an interrupted clone before configureClone is treated as
	// outdated rather than ready.
	copySrc := *srcInst
	copySrc.Config = stripVolatileForCopy(srcInst.Config)
	delete(copySrc.Config, cfgKeySpec)

	fmt.Fprintf(d.logw(), "incus: cloning %s to %s\n", from, to)
	rop, err := srv.CopyInstance(srv, copySrc, &incusclient.InstanceCopyArgs{
		Name:         to,
		InstanceOnly: true,
	})
	if err != nil {
		return fmt.Errorf("cloning %s to %s failed: %w", from, to, err)
	}
	if err := waitRemoteOp(ctx, rop); err != nil {
		d.cleanupPartial(to)
		return fmt.Errorf("cloning %s to %s failed: %w", from, to, err)
	}

	if err := d.configureClone(ctx, srv, to, baseSpec, spec); err != nil {
		d.cleanupPartial(to)
		return err
	}
	return nil
}

func (d *Driver) configureClone(ctx context.Context, srv incusclient.InstanceServer, name, baseSpec string, spec vm.CloneSpec) error {
	needStaticIP := spec.Pool.Kind == config.KindBuildbox && spec.Pool.Buildbox != nil && !isLoopbackIP(spec.Pool.Buildbox.Listen)
	var netName string
	if needStaticIP {
		var err error
		netName, err = d.resolveNetwork(srv)
		if err != nil {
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

	inst, etag, err := srv.GetInstance(name)
	if err != nil {
		return fmt.Errorf("reading cloned VM %s failed: %w", name, err)
	}
	put := inst.Writable()
	if put.Config == nil {
		put.Config = map[string]string{}
	}
	if put.Devices == nil {
		put.Devices = map[string]map[string]string{}
	}

	put.Config["boot.autostart"] = "false"
	cacheDisk := vmspec.CacheDiskFor(spec.Pool, spec.N)
	meta := map[string]string{
		vm.MetaOwner:     d.Owner,
		vm.MetaPool:      spec.Pool.Name,
		vm.MetaKind:      spec.Pool.Kind,
		vm.MetaSpec:      baseSpec,
		vm.MetaCacheDisk: cacheDisk,
	}
	userData, err := RenderCloudInit(spec.Config, spec.Pool, meta, false)
	if err != nil {
		return err
	}
	put.Config["cloud-init.user-data"] = userData
	put.Config[cfgKeySpec] = baseSpec
	if cacheDisk != "" {
		put.Config[cfgKeyCacheDisk] = cacheDisk
		poolName, err := d.resolveStoragePool(srv)
		if err != nil {
			return err
		}
		cacheDev := map[string]string{
			"type":     "disk",
			"pool":     poolName,
			"source":   cacheDisk,
			"io.bus":   "virtio-scsi",
			"io.cache": "none",
		}
		if spec.Config != nil {
			applyPoolDiskIOToDevice(spec.Config, spec.Pool, cacheDev)
		}
		put.Devices["cache"] = cacheDev
	} else {
		delete(put.Config, cfgKeyCacheDisk)
		delete(put.Devices, "cache")
	}

	if spec.Config != nil {
		rootDev := cloneMap(put.Devices["root"])
		if len(rootDev) == 0 {
			rootDev = cloneMap(inst.ExpandedDevices["root"])
		}
		applyPoolDiskIOToDevice(spec.Config, spec.Pool, rootDev)
		put.Devices["root"] = rootDev
	}

	if needStaticIP {
		staticIP, err := d.allocateStaticIPv4(srv, netName, name)
		if err != nil {
			return err
		}
		eth0 := cloneMap(put.Devices["eth0"])
		if len(eth0) == 0 {
			eth0 = cloneMap(inst.ExpandedDevices["eth0"])
		}
		if eth0["type"] == "" {
			eth0["type"] = "nic"
			eth0["name"] = "eth0"
			eth0["network"] = netName
		}
		eth0["ipv4.address"] = staticIP
		put.Devices["eth0"] = eth0
		put.Devices["ssh"] = map[string]string{
			"type":    "proxy",
			"listen":  "tcp:" + net.JoinHostPort(spec.Pool.Buildbox.Listen, strconv.Itoa(vmspec.BuilderPort(spec.Pool, spec.N))),
			"connect": fmt.Sprintf("tcp:0.0.0.0:%d", vmspec.BuilderGuestPort),
			"nat":     "true",
		}
	}

	op, err := srv.UpdateInstance(name, put, etag)
	if err != nil {
		return fmt.Errorf("configuring cloned VM %s failed: %w", name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		return fmt.Errorf("waiting for cloned VM %s configuration failed: %w", name, err)
	}
	return nil
}

func applyPoolDiskIOToDevice(cfg *config.Config, pool *config.Pool, dev map[string]string) {
	if cfg == nil || pool == nil {
		return
	}
	d := cfg.PoolDiskIO(pool)
	lim := diskio.Limits{
		ReadBps:   int64(d.ReadBandwidth),
		WriteBps:  int64(d.WriteBandwidth),
		ReadIOPS:  int64(d.ReadIOPS),
		WriteIOPS: int64(d.WriteIOPS),
	}
	if rv := formatIOLimit(lim.ReadBps, lim.ReadIOPS); rv != "" {
		dev["limits.read"] = rv
	} else {
		delete(dev, "limits.read")
	}
	if wv := formatIOLimit(lim.WriteBps, lim.WriteIOPS); wv != "" {
		dev["limits.write"] = wv
	} else {
		delete(dev, "limits.write")
	}
}

// Start boots the Incus VM and waits until incus-agent is responsive and
// packmule provisioning has created /run/packmule/ready.
func (d *Driver) Start(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.requireOwner(); err != nil {
		return err
	}
	if d.StateDir != "" {
		lock, err := d.tryLock(vm.StartLock(name), "already starting "+name)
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
	srv, err := d.server()
	if err != nil {
		return err
	}
	st, _, err := srv.GetInstanceState(name)
	if err != nil {
		return fmt.Errorf("reading state of Incus VM %s failed: %w", name, err)
	}
	if st.StatusCode != api.Running {
		fmt.Fprintf(d.logw(), "incus: starting VM %s\n", name)
		op, err := srv.UpdateInstanceState(name, api.InstanceStatePut{
			Action:  "start",
			Timeout: -1,
		}, "")
		if err != nil {
			return fmt.Errorf("starting Incus VM %s failed: %w", name, err)
		}
		if err := op.WaitContext(ctx); err != nil {
			return fmt.Errorf("starting Incus VM %s failed: %w", name, err)
		}
	}
	return d.waitReady(ctx, srv, name)
}

// readyPollInterval is how often Start checks guest readiness. Tests lower it.
var readyPollInterval = time.Second

// bootStoppedThreshold is how many consecutive non-Running state polls must be
// observed before Start concludes the VM stopped rather than rebooting briefly
// during first-boot cloud-init/incus-agent setup.
const bootStoppedThreshold = 5

func (d *Driver) waitReady(ctx context.Context, srv incusclient.InstanceServer, name string) error {
	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()

	const probeScript = `if [ -f /run/packmule/ready ]; then echo READY; elif [ -f /run/packmule/failed ] || systemctl is-failed --quiet packmule-boot.service 2>/dev/null; then echo FAILED; cat /run/packmule/failed 2>/dev/null || true; journalctl -u packmule-boot.service -n 25 --no-pager 2>/dev/null || true; else echo WAITING; fi`
	stoppedCount := 0
	for {
		st, _, err := srv.GetInstanceState(name)
		if err == nil {
			if st.StatusCode != api.Running {
				stoppedCount++
				if stoppedCount >= bootStoppedThreshold {
					return fmt.Errorf("starting Incus VM %s failed: VM stopped during boot (status %s)", name, st.Status)
				}
			} else {
				stoppedCount = 0
			}
		}

		if stoppedCount == 0 {
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			out, serr := d.Shell(probeCtx, name, nil, "sh", "-c", probeScript)
			cancel()
			if serr == nil {
				txt := strings.TrimSpace(string(out))
				if txt == "READY" {
					return nil
				}
				if strings.HasPrefix(txt, "FAILED") {
					detail := strings.TrimSpace(strings.TrimPrefix(txt, "FAILED"))
					if detail == "" {
						detail = "provisioning failed"
					}
					return fmt.Errorf("starting Incus VM %s failed: %s", name, detail)
				}
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for Incus VM %s readiness failed: %w", name, ctx.Err())
		case <-ticker.C:
		}
	}
}

// Stop shuts the Incus VM down cleanly. It issues a guest poweroff over
// virtio-vsock first (so minimal cloud images without acpid shut down cleanly
// in seconds), falling back to Incus's ACPI stop if the guest agent is down.
func (d *Driver) Stop(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.requireOwner(); err != nil {
		return err
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	st, _, err := srv.GetInstanceState(name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading state of Incus VM %s failed: %w", name, err)
	}
	if st.StatusCode == api.Stopped {
		return nil
	}

	fmt.Fprintf(d.logw(), "incus: stopping VM %s\n", name)
	// Trigger a clean guest shutdown directly via incus-agent.
	poCtx, cancelPO := context.WithTimeout(ctx, 5*time.Second)
	_, poErr := d.Shell(poCtx, name, nil, "systemctl", "poweroff", "--no-block")
	cancelPO()

	if poErr == nil {
		if stopped := d.waitStopped(ctx, srv, name, 30*time.Second); stopped {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// Fallback to Incus's own stop request with a bounded timeout.
	op, err := srv.UpdateInstanceState(name, api.InstanceStatePut{
		Action:  "stop",
		Force:   false,
		Timeout: 20,
	}, "")
	if err != nil {
		if st2, _, serr := srv.GetInstanceState(name); serr == nil && st2.StatusCode == api.Stopped {
			return nil
		}
		return fmt.Errorf("stopping Incus VM %s failed: %w", name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		if st2, _, serr := srv.GetInstanceState(name); serr == nil && st2.StatusCode == api.Stopped {
			return nil
		}
		return fmt.Errorf("stopping Incus VM %s failed: %w", name, err)
	}
	return nil
}

func (d *Driver) waitStopped(ctx context.Context, srv incusclient.InstanceServer, name string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if st, _, err := srv.GetInstanceState(name); err == nil && st.StatusCode == api.Stopped {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// ForceStop powers off the Incus VM immediately.
func (d *Driver) ForceStop(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.requireOwner(); err != nil {
		return err
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	st, _, err := srv.GetInstanceState(name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading state of Incus VM %s failed: %w", name, err)
	}
	if st.StatusCode == api.Stopped {
		return nil
	}
	op, err := srv.UpdateInstanceState(name, api.InstanceStatePut{
		Action:  "stop",
		Force:   true,
		Timeout: 30,
	}, "")
	if err != nil {
		if st2, _, serr := srv.GetInstanceState(name); serr == nil && st2.StatusCode == api.Stopped {
			return nil
		}
		return fmt.Errorf("force-stopping Incus VM %s failed: %w", name, err)
	}
	if err := op.WaitContext(ctx); err != nil {
		if st2, _, serr := srv.GetInstanceState(name); serr == nil && st2.StatusCode == api.Stopped {
			return nil
		}
		return err
	}
	return nil
}

// Delete removes the Incus VM and its root disk, force-stopping it first if
// needed.
func (d *Driver) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.requireOwner(); err != nil {
		return err
	}
	srv, err := d.server()
	if err != nil {
		return err
	}
	inst, _, err := srv.GetInstance(name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading Incus VM %s failed: %w", name, err)
	}
	if !d.owns(inst.Config) {
		return fmt.Errorf("refusing to delete Incus VM %s: VM does not belong to this packmule config", name)
	}
	if inst.StatusCode != api.Stopped {
		if err := d.ForceStop(ctx, name); err != nil {
			return err
		}
	}
	op, err := srv.DeleteInstance(name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("deleting Incus VM %s failed: %w", name, err)
	}
	return op.WaitContext(ctx)
}

const keepLogs = 5

// SaveLogs downloads the VM's Incus logfiles (such as qemu.log) and instance
// configuration into <state_dir>/broken/<vm>-<time>, keeping the newest 5.
func (d *Driver) SaveLogs(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := d.requireOwner(); err != nil {
		return "", err
	}
	if d.StateDir == "" {
		return "", nil
	}
	srv, err := d.server()
	if err != nil {
		return "", err
	}
	root := filepath.Join(d.StateDir, "broken")
	dst := filepath.Join(root, name+"-"+time.Now().UTC().Format("20060102T150405Z"))
	saved := 0

	if inst, _, err := srv.GetInstance(name); err == nil {
		if !d.owns(inst.Config) {
			return "", fmt.Errorf("refusing to read logs of Incus VM %s: VM does not belong to this packmule config", name)
		}
		if raw, merr := yaml.Marshal(inst); merr == nil {
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(dst, "instance.yaml"), raw, 0o600); err != nil {
				return "", err
			}
			saved++
		}
	}

	if files, err := srv.GetInstanceLogfiles(name); err == nil {
		for _, f := range files {
			base := filepath.Base(f)
			if base == "" || base == "." || base == "/" {
				continue
			}
			rc, err := srv.GetInstanceLogfile(name, base)
			if err != nil {
				continue
			}
			if err := os.MkdirAll(dst, 0o700); err != nil {
				rc.Close()
				return "", err
			}
			out, err := os.OpenFile(filepath.Join(dst, base), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				rc.Close()
				return "", err
			}
			_, copyErr := io.Copy(out, rc)
			closeErr := out.Close()
			rc.Close()
			if copyErr != nil {
				return "", copyErr
			}
			if closeErr != nil {
				return "", closeErr
			}
			saved++
		}
	}

	if saved == 0 {
		return "", nil
	}
	entries, err := os.ReadDir(root)
	if err == nil && len(entries) > keepLogs {
		sort.Slice(entries, func(i, j int) bool {
			a, _ := entries[i].Info()
			b, _ := entries[j].Info()
			return a != nil && b != nil && a.ModTime().After(b.ModTime())
		})
		for _, e := range entries[keepLogs:] {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
	return dst, nil
}

func (d *Driver) ensureNotForeign(srv incusclient.InstanceServer, name string) error {
	existing, _, err := srv.GetInstance(name)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("checking Incus VM %q in project %q failed: %w", name, d.project(), err)
	}
	if !d.owns(existing.Config) {
		return fmt.Errorf("Incus VM %q in project %q already exists and does not belong to this packmule config (set incus.project to separate fleets)", name, d.project())
	}
	return nil
}

func (d *Driver) cleanupPartial(name string) {
	cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = d.Delete(cleanCtx, name)
}

func (d *Driver) allocateStaticIPv4(srv incusclient.InstanceServer, netName, self string) (string, error) {
	nw, _, err := srv.GetNetwork(netName)
	if err != nil {
		return "", fmt.Errorf("reading Incus network %q failed: %w", netName, err)
	}
	subnet := strings.TrimSpace(nw.Config["ipv4.address"])
	if subnet == "" || subnet == "none" {
		return "", fmt.Errorf("Incus network %q has no IPv4 subnet configured", netName)
	}
	insts, err := srv.GetInstancesAllProjects(api.InstanceTypeAny)
	if err != nil {
		return "", fmt.Errorf("listing Incus instances across projects for static IP allocation failed: %w", err)
	}
	used := map[netip.Addr]bool{}
	sameNameOtherProject := false
	myProject := d.project()
	for _, in := range insts {
		inProj := in.Project
		if inProj == "" {
			inProj = "default"
		}
		if in.Name == self && inProj == myProject {
			continue
		}
		if in.Name == self && inProj != myProject {
			sameNameOtherProject = true
		}
		for _, devs := range []map[string]map[string]string{in.Devices, in.ExpandedDevices} {
			for _, dev := range devs {
				if ip, err := netip.ParseAddr(strings.TrimSpace(dev["ipv4.address"])); err == nil {
					used[ip] = true
				}
			}
		}
	}
	if leases, err := srv.GetNetworkLeases(netName); err == nil {
		for _, l := range leases {
			if l.Hostname == self && !sameNameOtherProject {
				continue
			}
			if ip, err := netip.ParseAddr(strings.TrimSpace(l.Address)); err == nil {
				used[ip] = true
			}
		}
	}
	return pickStaticIPv4(subnet, used)
}

// pickStaticIPv4 selects a free usable IPv4 address from a bridge CIDR string
// such as "10.138.245.1/24", skipping the network address, gateway address,
// broadcast address, and any address in used.
func pickStaticIPv4(cidr string, used map[netip.Addr]bool) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return "", fmt.Errorf("network ipv4.address %q is not a valid IPv4 CIDR", cidr)
	}
	gw := prefix.Addr()
	masked := prefix.Masked()
	netAddr := masked.Addr()
	// Compute broadcast address for IPv4.
	b := netAddr.As4()
	bits := uint(32 - masked.Bits())
	if bits < 2 {
		return "", fmt.Errorf("network subnet %q has no usable host addresses", cidr)
	}
	hostMask := uint32((1 << bits) - 1)
	baseU32 := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	bcastU32 := baseU32 | hostMask

	// Start at offset 10 when the subnet is large enough, leaving low IPs free,
	// then wrap around to offset 2..9 if needed.
	start := uint32(2)
	if hostMask >= 20 {
		start = 10
	}
	tryRange := func(lo, hi uint32) (string, bool) {
		for off := lo; off <= hi; off++ {
			candU32 := baseU32 + off
			if candU32 >= bcastU32 {
				break
			}
			cand := netip.AddrFrom4([4]byte{
				byte(candU32 >> 24),
				byte(candU32 >> 16),
				byte(candU32 >> 8),
				byte(candU32),
			})
			if cand == gw || cand == netAddr || used[cand] {
				continue
			}
			return cand.String(), true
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

// stripVolatileForCopy removes per-instance volatile keys (MAC address, UUID,
// vsock CID, cloud-init instance-id, power state) before CopyInstance while
// preserving volatile.base_image and all non-volatile config.
func stripVolatileForCopy(cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		if strings.HasPrefix(k, "volatile.") && k != "volatile.base_image" {
			continue
		}
		out[k] = v
	}
	return out
}

func waitRemoteOp(ctx context.Context, rop incusclient.RemoteOperation) error {
	done := make(chan error, 1)
	go func() {
		done <- rop.Wait()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = rop.CancelTarget()
		return ctx.Err()
	}
}

const (
	lockTries = 5
	lockRetry = 20 * time.Millisecond
)

func (d *Driver) tryLock(lockName, busyMsg string) (*state.Lock, error) {
	store, err := state.Open(d.StateDir)
	if err != nil {
		return nil, err
	}
	for try := 0; ; try++ {
		lock, ok, err := store.TryLock(lockName)
		if err != nil {
			return nil, err
		}
		if ok {
			return lock, nil
		}
		if try == lockTries-1 {
			return nil, errors.New(busyMsg)
		}
		time.Sleep(lockRetry)
	}
}

func (d *Driver) tryLockWait(ctx context.Context, lockName, busyMsg string, wait time.Duration) (*state.Lock, error) {
	store, err := state.Open(d.StateDir)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		lock, ok, err := store.TryLock(lockName)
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
		case <-time.After(lockRetry):
		}
	}
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	return api.StatusErrorCheck(err, 404) || strings.Contains(strings.ToLower(err.Error()), "not found")
}
