package incus

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/vm"
	incusclient "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"
)

func TestResolveImage(t *testing.T) {
	cases := []struct {
		in   string
		want ImageRef
	}{
		{"", ImageRef{Server: defaultImagesServer, Alias: "ubuntu/24.04/cloud"}},
		{"ubuntu-24.04", ImageRef{Server: defaultImagesServer, Alias: "ubuntu/24.04/cloud"}},
		{"debian-12", ImageRef{Server: defaultImagesServer, Alias: "debian/12/cloud"}},
		{"images:ubuntu/24.04/cloud", ImageRef{Server: defaultImagesServer, Alias: "ubuntu/24.04/cloud"}},
		{"ubuntu/22.04/cloud", ImageRef{Server: defaultImagesServer, Alias: "ubuntu/22.04/cloud"}},
		{"local:custom-base", ImageRef{Alias: "custom-base", Local: true}},
	}
	for _, tc := range cases {
		if got := ResolveImage(tc.in); got != tc.want {
			t.Errorf("ResolveImage(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestRenderCloudInitAndSpecHash(t *testing.T) {
	cfg := &config.Config{
		Host:  config.Host{Backend: config.BackendIncus},
		Incus: config.Incus{DNS: []string{"1.1.1.1", "8.8.8.8"}, Image: "ubuntu-24.04"},
	}
	pool := &config.Pool{
		Name:     "ci",
		Kind:     config.KindRunner,
		CPUs:     4,
		Memory:   6 * config.GiB,
		Disk:     40 * config.GiB,
		Template: "ubuntu-24.04",
		Egress:   config.EgressInternet,
		Docker:   true,
		Runner: &config.RunnerSpec{
			Repo:      "acme/app",
			Version:   "latest",
			KeepCache: true,
			CacheDisk: 40 * config.GiB,
		},
	}

	h1, err := ComputeSpecHash(cfg, pool)
	if err != nil || len(h1) != 16 {
		t.Fatalf("ComputeSpecHash = %q, err=%v", h1, err)
	}
	h2, err := ComputeSpecHash(cfg, pool)
	if err != nil || h1 != h2 {
		t.Fatalf("ComputeSpecHash not deterministic: %q vs %q", h1, h2)
	}

	// Changing cache_disk size alone does not rebuild the base image.
	poolBiggerDisk := *pool
	rCopy := *pool.Runner
	rCopy.CacheDisk = 80 * config.GiB
	poolBiggerDisk.Runner = &rCopy
	if h3, err := ComputeSpecHash(cfg, &poolBiggerDisk); err != nil || h3 != h1 {
		t.Fatalf("cache_disk size change should not change base hash: %q vs %q (err=%v)", h3, h1, err)
	}

	// Changing CPUs or DNS must change the base image hash.
	poolMoreCPU := *pool
	poolMoreCPU.CPUs = 6
	if hCPU, err := ComputeSpecHash(cfg, &poolMoreCPU); err != nil || hCPU == h1 {
		t.Fatalf("CPU change must alter base hash: %q vs %q", hCPU, h1)
	}

	baseUD, err := RenderCloudInit(cfg, pool, map[string]string{
		vm.MetaOwner: "owner1",
		vm.MetaPool:  "ci",
		vm.MetaKind:  config.KindRunner,
		vm.MetaSpec:  h1,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"#cloud-config",
		"/etc/packmule/env",
		"/etc/packmule/provision.sh",
		"/usr/local/sbin/packmule-boot.sh",
		"/etc/systemd/system/packmule-boot.service",
		"/etc/systemd/resolved.conf.d/60-packmule.conf",
		"scsi-0QEMU_QEMU_HARDDISK_incus_cache",
		"noatime,commit=30",
		"PARAM_PackmuleBase='1'",
		"trap on_exit EXIT",
		"blkid -p",
		"e2fsck -p ",
	} {
		if !strings.Contains(baseUD, want) {
			t.Errorf("base cloud-init missing %q", want)
		}
	}
	if strings.Contains(baseUD, "e2fsck -pf") {
		t.Error("base boot wrapper must not force full e2fsck -pf on every boot")
	}

	cloneUD, err := RenderCloudInit(cfg, pool, map[string]string{
		vm.MetaOwner:     "owner1",
		vm.MetaPool:      "ci",
		vm.MetaKind:      config.KindRunner,
		vm.MetaSpec:      h1,
		vm.MetaCacheDisk: "ci-1",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cloneUD, "PARAM_PackmuleCacheDisk='ci-1'") {
		t.Errorf("clone cloud-init missing cache disk param:\n%s", cloneUD)
	}
	if strings.Contains(cloneUD, "PARAM_PackmuleBase") {
		t.Errorf("clone cloud-init must not set PARAM_PackmuleBase:\n%s", cloneUD)
	}
	if strings.Contains(cloneUD, "/etc/packmule/provision.sh") {
		t.Errorf("clone cloud-init should not rewrite provision.sh")
	}

	nc, err := RenderNetworkConfig(cfg.Incus.DNS)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"driver: virtio_net", "dhcp-identifier: mac", "use-dns: false", "1.1.1.1", "8.8.8.8"} {
		if !strings.Contains(nc, want) {
			t.Errorf("network-config missing %q:\n%s", want, nc)
		}
	}

	// Changing buildbox.listen, buildbox.port, storage_pool, or network must alter SpecHash.
	boxPool := &config.Pool{
		Name: "build", Kind: config.KindBuildbox, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB,
		Template: "ubuntu-24.04", Egress: config.EgressInternet,
		Buildbox: &config.BuildboxSpec{Listen: "127.0.0.1", Port: 2222},
	}
	hb1, err := ComputeSpecHash(cfg, boxPool)
	if err != nil {
		t.Fatal(err)
	}
	boxPool2 := *boxPool
	boxPool2.Buildbox = &config.BuildboxSpec{Listen: "100.64.0.10", Port: 2222}
	if hb2, err := ComputeSpecHash(cfg, &boxPool2); err != nil || hb2 == hb1 {
		t.Fatalf("buildbox.listen change must alter spec hash: %q vs %q", hb2, hb1)
	}
	cfgPool2 := *cfg
	cfgPool2.Incus.StoragePool = "fast"
	if hb3, err := ComputeSpecHash(&cfgPool2, boxPool); err != nil || hb3 == hb1 {
		t.Fatalf("incus.storage_pool change must alter spec hash: %q vs %q", hb3, hb1)
	}
}

func TestDiskIOLimitConversions(t *testing.T) {
	if got := formatIOLimit(60<<20, 0); got != "60MiB" {
		t.Errorf("formatIOLimit(60MiB) = %q", got)
	}
	if got := formatIOLimit(512<<10, 0); got != "512KiB" {
		t.Errorf("formatIOLimit(512KiB) = %q", got)
	}
	if got := formatIOLimit(12345, 0); got != "12345B" {
		t.Errorf("formatIOLimit(12345) = %q", got)
	}
	if got := formatIOLimit(0, 1500); got != "1500iops" {
		t.Errorf("formatIOLimit(1500iops) = %q", got)
	}
	if got := formatIOLimit(0, 0); got != "" {
		t.Errorf("formatIOLimit(0) = %q", got)
	}

	if bps, iops := parseIOLimit("60MiB"); bps != 60<<20 || iops != 0 {
		t.Errorf("parseIOLimit(60MiB) = %d, %d", bps, iops)
	}
	if bps, iops := parseIOLimit("1500iops"); bps != 0 || iops != 1500 {
		t.Errorf("parseIOLimit(1500iops) = %d, %d", bps, iops)
	}
}

func TestPickStaticIPv4(t *testing.T) {
	used := map[netip.Addr]bool{
		netip.MustParseAddr("10.138.245.10"): true,
		netip.MustParseAddr("10.138.245.11"): true,
	}
	got, err := pickStaticIPv4("10.138.245.1/24", used)
	if err != nil || got != "10.138.245.12" {
		t.Fatalf("pickStaticIPv4 = %q, %v, want 10.138.245.12", got, err)
	}

	// Exhaust a tiny /30 (gateway .1, only usable host .2).
	got, err = pickStaticIPv4("10.0.0.1/30", map[netip.Addr]bool{})
	if err != nil || got != "10.0.0.2" {
		t.Fatalf("/30 free = %q, %v, want 10.0.0.2", got, err)
	}
	if _, err := pickStaticIPv4("10.0.0.1/30", map[netip.Addr]bool{netip.MustParseAddr("10.0.0.2"): true}); err == nil {
		t.Fatalf("/30 full should error")
	}
}

func TestParseVolumeInstanceAndByteSize(t *testing.T) {
	if got := parseVolumeInstance([]string{"/1.0/instances/packmule-ci-1?project=default"}); got != "packmule-ci-1" {
		t.Errorf("UsedBy = %q", got)
	}
	if got := parseVolumeInstance(nil); got != "" {
		t.Errorf("empty UsedBy = %q", got)
	}
	if got := parseByteSize("4GiB"); got != 4<<30 {
		t.Errorf("4GiB = %d", got)
	}
	if got := parseByteSize("4096MiB"); got != 4<<30 {
		t.Errorf("4096MiB = %d", got)
	}
	if got := parseByteSize("60MB"); got != 60_000_000 {
		t.Errorf("60MB = %d", got)
	}
}

func TestInstanceToVM(t *testing.T) {
	in := api.Instance{
		Name:       "packmule-build-1",
		StatusCode: api.Running,
		InstancePut: api.InstancePut{
			Config: map[string]string{
				cfgKeyOwner: "owner1",
				cfgKeyPool:  "build",
				cfgKeyKind:  config.KindBuildbox,
				cfgKeySpec:  "deadbeef",
			},
		},
		ExpandedConfig: map[string]string{
			"limits.cpu":           "4",
			"limits.memory":        "6GiB",
			"volatile.eth0.hwaddr": "00:16:3e:aa:bb:cc",
		},
	}
	st := &api.InstanceState{
		Pid: 4321,
		Network: map[string]api.InstanceStateNetwork{
			"lo":         {Addresses: []api.InstanceStateNetworkAddress{{Family: "inet", Scope: "local", Address: "127.0.0.1"}}},
			"cni0":       {Hwaddr: "00:11:22:33:44:55", Addresses: []api.InstanceStateNetworkAddress{{Family: "inet", Scope: "global", Address: "10.244.0.1"}}},
			"tailscale0": {Hwaddr: "00:11:22:33:44:66", Addresses: []api.InstanceStateNetworkAddress{{Family: "inet", Scope: "global", Address: "100.64.0.9"}}},
			"docker0":    {Addresses: []api.InstanceStateNetworkAddress{{Family: "inet", Scope: "global", Address: "172.17.0.1"}}},
			"enp5s0":     {Hwaddr: "00:16:3e:aa:bb:cc", Addresses: []api.InstanceStateNetworkAddress{{Family: "inet", Scope: "global", Address: "10.138.245.20"}}},
		},
	}
	got := instanceToVM(in, st)
	if got.Status != vm.StatusRunning || got.CPUs != 4 || got.Memory != 6<<30 || got.DriverPID != 4321 || !got.TracksRSS || got.VMType != "incus" || got.Address != "10.138.245.20" {
		t.Fatalf("instanceToVM = %+v", got)
	}
	if got.Meta(vm.MetaPool) != "build" || got.Meta(vm.MetaSpec) != "deadbeef" {
		t.Fatalf("metadata = %+v", got.Metadata)
	}

	// Stopping VM with live QEMU PID still reports DriverPID so OtherVMs ignores it.
	inStopping := in
	inStopping.StatusCode = api.Stopping
	gotStopping := instanceToVM(inStopping, &api.InstanceState{Pid: 4321})
	if gotStopping.Status != vm.StatusBroken || gotStopping.DriverPID != 4321 || gotStopping.Address != "" {
		t.Fatalf("stopping instanceToVM = %+v", gotStopping)
	}
}

type fakeIncusOp struct {
	incusclient.Operation
	err error
}

func (o *fakeIncusOp) Wait() error                           { return o.err }
func (o *fakeIncusOp) WaitContext(ctx context.Context) error { return o.err }
func (o *fakeIncusOp) Cancel() error                         { return nil }

type fakeRemoteOp struct {
	incusclient.RemoteOperation
	err error
}

func (o *fakeRemoteOp) Wait() error         { return o.err }
func (o *fakeRemoteOp) CancelTarget() error { return nil }

type fakeServer struct {
	incusclient.InstanceServer
	version     string
	instances   map[string]*api.InstanceFull
	volumes     map[string]*api.StorageVolume
	logs        map[string]map[string]string
	failUpdate  bool
	deletedInst []string
}

func newFakeServer() *fakeServer {
	return &fakeServer{
		version:   "6.0.0",
		instances: map[string]*api.InstanceFull{},
		volumes:   map[string]*api.StorageVolume{},
		logs:      map[string]map[string]string{},
	}
}

func (f *fakeServer) UseProject(string) incusclient.InstanceServer { return f }

func (f *fakeServer) GetServer() (*api.Server, string, error) {
	return &api.Server{
		Environment: api.ServerEnvironment{ServerVersion: f.version, Driver: "lxc | qemu"},
	}, "etag", nil
}

func (f *fakeServer) GetProject(name string) (*api.Project, string, error) {
	return &api.Project{Name: name}, "etag", nil
}

func (f *fakeServer) GetStoragePoolResources(string) (*api.ResourcesStoragePool, error) {
	return &api.ResourcesStoragePool{
		Space: api.ResourcesStoragePoolSpace{Total: 100 << 30, Used: 20 << 30},
	}, nil
}

func (f *fakeServer) GetImageAliasType(imageType, name string) (*api.ImageAliasesEntry, string, error) {
	return nil, "", api.StatusErrorf(404, "not found")
}

func (f *fakeServer) GetImages() ([]api.Image, error) { return nil, nil }

func (f *fakeServer) GetProfile(name string) (*api.Profile, string, error) {
	return &api.Profile{
		Name: name,
		ProfilePut: api.ProfilePut{
			Devices: map[string]map[string]string{
				"root": {"type": "disk", "path": "/", "pool": "default"},
				"eth0": {"type": "nic", "name": "eth0", "network": "incusbr0"},
			},
		},
	}, "etag", nil
}

func (f *fakeServer) GetStoragePool(name string) (*api.StoragePool, string, error) {
	return &api.StoragePool{
		Name:   name,
		Driver: "btrfs",
		StoragePoolPut: api.StoragePoolPut{
			Config: map[string]string{"source": "/var/lib/incus/disks/default.img"},
		},
	}, "etag", nil
}

func (f *fakeServer) GetNetwork(name string) (*api.Network, string, error) {
	return &api.Network{
		Name:    name,
		Managed: true,
		NetworkPut: api.NetworkPut{
			Config: map[string]string{"ipv4.address": "10.138.245.1/24"},
		},
	}, "etag", nil
}

func (f *fakeServer) GetNetworkLeases(string) ([]api.NetworkLease, error) { return nil, nil }

func (f *fakeServer) GetInstances(api.InstanceType) ([]api.Instance, error) {
	var out []api.Instance
	for _, in := range f.instances {
		out = append(out, in.Instance)
	}
	return out, nil
}

func (f *fakeServer) GetInstancesFull(api.InstanceType) ([]api.InstanceFull, error) {
	var out []api.InstanceFull
	for _, in := range f.instances {
		out = append(out, *in)
	}
	return out, nil
}

func (f *fakeServer) GetInstancesAllProjects(api.InstanceType) ([]api.Instance, error) {
	var out []api.Instance
	for _, in := range f.instances {
		out = append(out, in.Instance)
	}
	return out, nil
}

func (f *fakeServer) GetInstance(name string) (*api.Instance, string, error) {
	in, ok := f.instances[name]
	if !ok {
		return nil, "", api.StatusErrorf(404, "not found")
	}
	cp := in.Instance
	cp.Config = cloneMap(in.Config)
	cp.ExpandedConfig = cloneMap(in.ExpandedConfig)
	cp.Devices = map[string]map[string]string{}
	for k, v := range in.Devices {
		cp.Devices[k] = cloneMap(v)
	}
	cp.ExpandedDevices = map[string]map[string]string{}
	for k, v := range in.ExpandedDevices {
		cp.ExpandedDevices[k] = cloneMap(v)
	}
	return &cp, "etag", nil
}

func (f *fakeServer) CreateInstance(req api.InstancesPost) (incusclient.Operation, error) {
	inst := &api.InstanceFull{
		Instance: api.Instance{
			Name:            req.Name,
			Type:            string(req.Type),
			Status:          "Stopped",
			StatusCode:      api.Stopped,
			InstancePut:     req.InstancePut,
			ExpandedConfig:  cloneMap(req.Config),
			ExpandedDevices: map[string]map[string]string{},
		},
		State: &api.InstanceState{Status: "Stopped", StatusCode: api.Stopped},
	}
	for k, v := range req.Devices {
		inst.ExpandedDevices[k] = cloneMap(v)
	}
	f.instances[req.Name] = inst
	return &fakeIncusOp{}, nil
}

func (f *fakeServer) CopyInstance(_ incusclient.InstanceServer, source api.Instance, args *incusclient.InstanceCopyArgs) (incusclient.RemoteOperation, error) {
	src := f.instances[source.Name]
	cp := &api.InstanceFull{
		Instance: api.Instance{
			Name:       args.Name,
			Type:       src.Type,
			Status:     "Stopped",
			StatusCode: api.Stopped,
			InstancePut: api.InstancePut{
				Config:  cloneMap(source.Config),
				Devices: map[string]map[string]string{},
			},
			ExpandedConfig:  cloneMap(source.Config),
			ExpandedDevices: map[string]map[string]string{},
		},
		State: &api.InstanceState{Status: "Stopped", StatusCode: api.Stopped},
	}
	for k, v := range src.Devices {
		cp.Devices[k] = cloneMap(v)
	}
	for k, v := range src.ExpandedDevices {
		cp.ExpandedDevices[k] = cloneMap(v)
	}
	f.instances[args.Name] = cp
	return &fakeRemoteOp{}, nil
}

func (f *fakeServer) UpdateInstance(name string, put api.InstancePut, _ string) (incusclient.Operation, error) {
	if f.failUpdate {
		return nil, errors.New("injected update failure")
	}
	in, ok := f.instances[name]
	if !ok {
		return nil, api.StatusErrorf(404, "not found")
	}
	in.Config = cloneMap(put.Config)
	in.ExpandedConfig = cloneMap(put.Config)
	in.Devices = map[string]map[string]string{}
	in.ExpandedDevices = map[string]map[string]string{}
	for k, v := range put.Devices {
		in.Devices[k] = cloneMap(v)
		in.ExpandedDevices[k] = cloneMap(v)
	}
	return &fakeIncusOp{}, nil
}

func (f *fakeServer) DeleteInstance(name string) (incusclient.Operation, error) {
	f.deletedInst = append(f.deletedInst, name)
	delete(f.instances, name)
	return &fakeIncusOp{}, nil
}

func (f *fakeServer) GetInstanceState(name string) (*api.InstanceState, string, error) {
	in, ok := f.instances[name]
	if !ok {
		return nil, "", api.StatusErrorf(404, "not found")
	}
	return in.State, "etag", nil
}

func (f *fakeServer) GetStoragePoolVolumes(string) ([]api.StorageVolume, error) {
	var out []api.StorageVolume
	for _, v := range f.volumes {
		out = append(out, *v)
	}
	return out, nil
}

func (f *fakeServer) GetStoragePoolVolume(_ string, _ string, name string) (*api.StorageVolume, string, error) {
	v, ok := f.volumes[name]
	if !ok {
		return nil, "", api.StatusErrorf(404, "not found")
	}
	cp := *v
	cp.Config = cloneMap(v.Config)
	return &cp, "etag", nil
}

func (f *fakeServer) CreateStoragePoolVolume(_ string, req api.StorageVolumesPost) error {
	f.volumes[req.Name] = &api.StorageVolume{
		Name:             req.Name,
		Type:             req.Type,
		ContentType:      req.ContentType,
		StorageVolumePut: req.StorageVolumePut,
	}
	return nil
}

func (f *fakeServer) UpdateStoragePoolVolume(_ string, _ string, name string, put api.StorageVolumePut, _ string) error {
	v, ok := f.volumes[name]
	if !ok {
		return api.StatusErrorf(404, "not found")
	}
	v.StorageVolumePut = put
	return nil
}

func (f *fakeServer) DeleteStoragePoolVolume(_ string, _ string, name string) error {
	delete(f.volumes, name)
	return nil
}

func (f *fakeServer) GetInstanceLogfiles(name string) ([]string, error) {
	var out []string
	for k := range f.logs[name] {
		out = append(out, "/1.0/instances/"+name+"/logs/"+k)
	}
	return out, nil
}

func (f *fakeServer) GetInstanceLogfile(name, file string) (io.ReadCloser, error) {
	s, ok := f.logs[name][file]
	if !ok {
		return nil, api.StatusErrorf(404, "not found")
	}
	return io.NopCloser(bytes.NewBufferString(s)), nil
}

func TestDriverLifecycleAndIsolation(t *testing.T) {
	fs := newFakeServer()
	// Add a foreign non-packmule VM and foreign volume to verify isolation.
	fs.instances["user-dev-vm"] = &api.InstanceFull{
		Instance: api.Instance{
			Name:       "user-dev-vm",
			StatusCode: api.Running,
			InstancePut: api.InstancePut{
				Config: map[string]string{},
			},
		},
	}
	fs.volumes["other-vol"] = &api.StorageVolume{
		Name: "other-vol", Type: "custom", ContentType: "block",
		StorageVolumePut: api.StorageVolumePut{Config: map[string]string{"size": "10GiB", cfgKeyOwner: "other"}},
	}

	drv := &Driver{
		Owner:    "fleet-a",
		StateDir: t.TempDir(),
		connect:  func(string) (incusclient.InstanceServer, error) { return fs, nil },
	}
	ctx := t.Context()

	// Version and Inspect.
	if ver, err := drv.Version(ctx); err != nil || ver != "6.0.0" {
		t.Fatalf("Version = %q, %v", ver, err)
	}
	info, err := drv.Inspect(ctx)
	if err != nil || !info.QEMUAvailable || info.StoragePool != "default" || info.StorageDriver != "btrfs" || info.StorageTotal != 100<<30 || info.StorageFree != 80<<30 || info.Network != "incusbr0" {
		t.Fatalf("Inspect = %+v, err=%v", info, err)
	}

	// Empty Owner must be rejected on all fleet operations so foreign VMs/volumes are never adopted.
	emptyOwnerDrv := &Driver{
		Owner:   "",
		connect: func(string) (incusclient.InstanceServer, error) { return fs, nil },
	}
	if _, err := emptyOwnerDrv.List(ctx); err == nil {
		t.Fatal("empty Owner must reject List")
	}
	if _, err := emptyOwnerDrv.ListDisks(ctx); err == nil {
		t.Fatal("empty Owner must reject ListDisks")
	}
	if err := emptyOwnerDrv.Delete(ctx, "user-dev-vm"); err == nil {
		t.Fatal("empty Owner must reject Delete on foreign VM")
	}
	if _, err := emptyOwnerDrv.Shell(ctx, "user-dev-vm", nil, "true"); err == nil {
		t.Fatal("empty Owner must reject Shell")
	}

	// List hides foreign VMs.
	if insts, err := drv.List(ctx); err != nil || len(insts) != 0 {
		t.Fatalf("List should ignore foreign VM, got %+v err=%v", insts, err)
	}

	// CreateDisk, ListDisks, ResizeDisk, DeleteDisk.
	if err := drv.CreateDisk(ctx, "ci-1", 20*config.GiB); err != nil {
		t.Fatal(err)
	}
	if err := drv.CreateDisk(ctx, "other-vol", 10*config.GiB); err == nil {
		t.Fatal("CreateDisk must refuse foreign volume collision")
	}
	disks, err := drv.ListDisks(ctx)
	if err != nil || len(disks) != 1 || disks[0].Name != "ci-1" || disks[0].Size != int64(20*config.GiB) {
		t.Fatalf("ListDisks = %+v, err=%v", disks, err)
	}
	if err := drv.ResizeDisk(ctx, "ci-1", 40*config.GiB); err != nil {
		t.Fatal(err)
	}
	if got := parseByteSize(fs.volumes["ci-1"].Config["size"]); got != int64(40*config.GiB) {
		t.Fatalf("resized size = %d, want 40GiB", got)
	}

	// CreateBase + Clone for runner with cache_disk and disk_io.
	cfg := &config.Config{
		Host: config.Host{
			Backend: config.BackendIncus,
			DiskIO:  config.DiskIO{ReadBandwidth: 60 * config.MiB, WriteBandwidth: 30 * config.MiB, Priority: "low"},
		},
		Incus: config.Incus{Image: "local:ubuntu-24.04", DNS: []string{"1.1.1.1"}},
	}
	runnerPool := &config.Pool{
		Name: "ci", Kind: config.KindRunner, CPUs: 4, Memory: 6 * config.GiB, Disk: 40 * config.GiB,
		Template: "local:ubuntu-24.04", Egress: config.EgressInternet, Docker: true,
		Runner: &config.RunnerSpec{Repo: "acme/app", Version: "latest", KeepCache: true, CacheDisk: 40 * config.GiB},
	}
	if err := drv.CreateBase(ctx, "packmule-ci-base", vm.BaseSpec{Config: cfg, Pool: runnerPool}); err != nil {
		t.Fatal(err)
	}
	base := fs.instances["packmule-ci-base"]
	base.Config["volatile.eth0.hwaddr"] = "00:16:3e:11:22:33"
	base.Config["volatile.uuid"] = "old-uuid"
	base.Config["volatile.vsock_id"] = "12345"
	base.Config["volatile.cloud-init.instance-id"] = "old-ci-id"
	base.Config["volatile.base_image"] = "img-fp"
	if base.Config["boot.autostart"] != "false" {
		t.Errorf("base boot.autostart = %q, want false", base.Config["boot.autostart"])
	}
	if len(base.Profiles) != 0 {
		t.Errorf("base must not inherit default profile: %v", base.Profiles)
	}
	if base.Config["raw.qemu.conf"] != balloonQEMUConf {
		t.Errorf("missing balloon raw.qemu.conf: %q", base.Config["raw.qemu.conf"])
	}
	if base.Devices["root"]["io.cache"] != "none" || base.Devices["root"]["limits.read"] != "60MiB" {
		t.Errorf("unexpected root device: %+v", base.Devices["root"])
	}
	if _, ok := base.Config["limits.disk.priority"]; ok {
		t.Errorf("Incus QEMU VMs must not set inert limits.disk.priority: %q", base.Config["limits.disk.priority"])
	}
	for _, k := range []string{"security.port_isolation", "security.mac_filtering", "security.ipv4_filtering"} {
		if base.Devices["eth0"][k] != "true" {
			t.Errorf("eth0 missing %s=true: %+v", k, base.Devices["eth0"])
		}
	}

	if err := drv.Clone(ctx, "packmule-ci-base", "packmule-ci-1", vm.CloneSpec{Config: cfg, Pool: runnerPool, N: 1}); err != nil {
		t.Fatal(err)
	}
	cloned := fs.instances["packmule-ci-1"]
	for _, stripped := range []string{"volatile.eth0.hwaddr", "volatile.uuid", "volatile.vsock_id", "volatile.cloud-init.instance-id"} {
		if _, ok := cloned.Config[stripped]; ok {
			t.Errorf("Clone did not strip %s before CopyInstance", stripped)
		}
	}
	if cloned.Config["volatile.base_image"] != "img-fp" {
		t.Errorf("Clone dropped volatile.base_image: %q", cloned.Config["volatile.base_image"])
	}
	if cloned.Config[cfgKeySpec] != base.Config[cfgKeySpec] {
		t.Errorf("Clone did not restore cfgKeySpec: got %q want %q", cloned.Config[cfgKeySpec], base.Config[cfgKeySpec])
	}
	if cloned.Config[cfgKeyCacheDisk] != "ci-1" || cloned.Devices["cache"]["source"] != "ci-1" || cloned.Devices["cache"]["limits.write"] != "30MiB" || cloned.Devices["cache"]["io.bus"] != "virtio-scsi" {
		t.Errorf("unexpected cloned cache config: cfg=%+v dev=%+v", cloned.Config[cfgKeyCacheDisk], cloned.Devices["cache"])
	}

	// SetDiskIO updates live limits on both root and cache, and returns nil when unchanged.
	cloned.StatusCode = api.Running
	changed, err := drv.SetDiskIO(ctx, "packmule-ci-1", diskio.Limits{ReadBps: 80 << 20, WriteBps: 40 << 20}, "idle")
	if err != nil || len(changed) != 1 || changed[0] != "caps on cache, root" {
		t.Fatalf("SetDiskIO = %v, %v", changed, err)
	}
	if again, err := drv.SetDiskIO(ctx, "packmule-ci-1", diskio.Limits{ReadBps: 80 << 20, WriteBps: 40 << 20}, "idle"); err != nil || len(again) != 0 {
		t.Fatalf("second SetDiskIO should be no-op, got %v, %v", again, err)
	}
	st, err := drv.DiskIO(ctx, "packmule-ci-1")
	if err != nil || !st.QEMU || st.Limits.ReadBps != 80<<20 || st.Limits.WriteBps != 40<<20 || st.Priority != "normal" {
		t.Fatalf("DiskIO = %+v, err=%v", st, err)
	}

	// Buildbox with non-loopback listen allocates static IPv4 + NAT proxy device.
	boxPool := &config.Pool{
		Name: "build", Kind: config.KindBuildbox, CPUs: 4, Memory: 6 * config.GiB, Disk: 40 * config.GiB,
		Template: "local:ubuntu-24.04", Egress: config.EgressInternet,
		Buildbox: &config.BuildboxSpec{Listen: "100.64.0.10", Port: 2222},
	}
	if err := drv.CreateBase(ctx, "packmule-build-base", vm.BaseSpec{Config: cfg, Pool: boxPool}); err != nil {
		t.Fatal(err)
	}
	if err := drv.Clone(ctx, "packmule-build-base", "packmule-build-1", vm.CloneSpec{Config: cfg, Pool: boxPool, N: 1}); err != nil {
		t.Fatal(err)
	}
	box := fs.instances["packmule-build-1"]
	if box.Devices["eth0"]["ipv4.address"] != "10.138.245.10" {
		t.Errorf("buildbox static ip = %q, want 10.138.245.10", box.Devices["eth0"]["ipv4.address"])
	}
	if box.Devices["ssh"]["type"] != "proxy" || box.Devices["ssh"]["nat"] != "true" || box.Devices["ssh"]["listen"] != "tcp:100.64.0.10:2222" {
		t.Errorf("buildbox proxy = %+v", box.Devices["ssh"])
	}

	// Clone failure must clean up partial VM.
	fs.failUpdate = true
	if err := drv.Clone(ctx, "packmule-build-base", "packmule-build-2", vm.CloneSpec{Config: cfg, Pool: boxPool, N: 2}); err == nil {
		t.Fatal("expected clone error")
	}
	fs.failUpdate = false
	if _, exists := fs.instances["packmule-build-2"]; exists {
		t.Fatal("failed clone left partial VM behind")
	}

	// SaveLogs saves qemu.log and instance.yaml.
	fs.logs["packmule-ci-1"] = map[string]string{"qemu.log": "qemu stderr line\n"}
	logDir, err := drv.SaveLogs(ctx, "packmule-ci-1")
	if err != nil || logDir == "" {
		t.Fatalf("SaveLogs = %q, %v", logDir, err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "qemu.log")); err != nil {
		t.Fatalf("missing saved qemu.log: %v", err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "instance.yaml")); err != nil {
		t.Fatalf("missing saved instance.yaml: %v", err)
	}

	if err := drv.DeleteDisk(ctx, "ci-1"); err != nil {
		t.Fatal(err)
	}
	if disks, _ := drv.ListDisks(ctx); len(disks) != 0 {
		t.Fatalf("DeleteDisk did not remove ci-1: %+v", disks)
	}
}
