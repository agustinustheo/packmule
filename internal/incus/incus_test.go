package incus

import (
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/vm"
)

func TestResolveImage(t *testing.T) {
	cases := map[string]ImageRef{
		"":                         {Server: defaultImagesServer, Alias: "ubuntu/24.04/cloud"},
		"ubuntu-24.04":             {Server: defaultImagesServer, Alias: "ubuntu/24.04/cloud"},
		"debian-12":                {Server: defaultImagesServer, Alias: "debian/12/cloud"},
		"images:ubuntu/24.04/cloud": {Server: defaultImagesServer, Alias: "ubuntu/24.04/cloud"},
		"ubuntu/22.04/cloud":       {Server: defaultImagesServer, Alias: "ubuntu/22.04/cloud"},
		"local:custom-base":        {Alias: "custom-base", Local: true},
	}
	for in, want := range cases {
		if got := ResolveImage(in); got != want {
			t.Errorf("ResolveImage(%q) = %+v, want %+v", in, got, want)
		}
	}
}

func TestRenderCloudInitAndSpecHash(t *testing.T) {
	cfg := &config.Config{
		Host:  config.Host{Backend: config.BackendIncus},
		Incus: config.Incus{DNS: []string{"1.1.1.1", "8.8.8.8"}, Image: "ubuntu-24.04"},
	}
	pool := &config.Pool{
		Name: "ci", Kind: config.KindRunner, CPUs: 4, Memory: 6 * config.GiB, Disk: 40 * config.GiB,
		Template: "ubuntu-24.04", Egress: config.EgressInternet, Docker: true,
		Runner: &config.RunnerSpec{Repo: "acme/app", Version: "latest", KeepCache: true, CacheDisk: 40 * config.GiB},
	}
	h1, err := ComputeSpecHash(cfg, pool)
	if err != nil || len(h1) != 16 {
		t.Fatalf("ComputeSpecHash = %q, %v", h1, err)
	}
	if h2, _ := ComputeSpecHash(cfg, pool); h2 != h1 {
		t.Fatalf("non-deterministic: %q vs %q", h1, h2)
	}
	poolBigger := *pool
	rCopy := *pool.Runner
	rCopy.CacheDisk = 80 * config.GiB
	poolBigger.Runner = &rCopy
	if h3, _ := ComputeSpecHash(cfg, &poolBigger); h3 != h1 {
		t.Fatalf("cache_disk size changed spec hash: %q vs %q", h3, h1)
	}
	poolCPU := *pool
	poolCPU.CPUs = 6
	if hCPU, _ := ComputeSpecHash(cfg, &poolCPU); hCPU == h1 {
		t.Fatalf("CPU change must alter spec hash")
	}
	baseUD, err := RenderCloudInit(cfg, pool, map[string]string{vm.MetaOwner: "owner1", vm.MetaPool: "ci", vm.MetaKind: config.KindRunner, vm.MetaSpec: h1}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"#cloud-config", "/etc/packmule/env", "/etc/packmule/provision.sh", "/usr/local/sbin/packmule-boot.sh", "/etc/systemd/system/packmule-boot.service", "scsi-0QEMU_QEMU_HARDDISK_incus_cache", "noatime,commit=30", "PARAM_PackmuleBase='1'", "trap on_exit EXIT", "blkid -p", "e2fsck -p "} {
		if !strings.Contains(baseUD, want) {
			t.Errorf("base cloud-init missing %q", want)
		}
	}
	if strings.Contains(baseUD, "e2fsck -pf") {
		t.Error("must not force e2fsck -pf")
	}
	cloneUD, err := RenderCloudInit(cfg, pool, map[string]string{vm.MetaOwner: "owner1", vm.MetaPool: "ci", vm.MetaKind: config.KindRunner, vm.MetaSpec: h1, vm.MetaCacheDisk: "ci-1"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cloneUD, "PARAM_PackmuleCacheDisk='ci-1'") || strings.Contains(cloneUD, "PARAM_PackmuleBase") || strings.Contains(cloneUD, "/etc/packmule/provision.sh") {
		t.Fatalf("unexpected clone cloud-init:\n%s", cloneUD)
	}
	nc, err := RenderNetworkConfig(cfg.Incus.DNS)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"driver: virtio_net", "dhcp-identifier: mac", "critical: true", "use-dns: false", "1.1.1.1", "8.8.8.8"} {
		if !strings.Contains(nc, want) {
			t.Errorf("network-config missing %q", want)
		}
	}
}

func TestDiskIOLimitsAndStaticIP(t *testing.T) {
	if formatIOLimit(60<<20, 0) != "60MiB" || formatIOLimit(512<<10, 0) != "512KiB" || formatIOLimit(12345, 0) != "12345B" || formatIOLimit(0, 1500) != "1500iops" || formatIOLimit(0, 0) != "" {
		t.Fatal("formatIOLimit mismatch")
	}
	if bps, iops := parseIOLimit("60MiB"); bps != 60<<20 || iops != 0 {
		t.Fatalf("parseIOLimit(60MiB) = %d, %d", bps, iops)
	}
	if bps, iops := parseIOLimit("1500iops"); bps != 0 || iops != 1500 {
		t.Fatalf("parseIOLimit(1500iops) = %d, %d", bps, iops)
	}
	if got := parseVolumeInstance([]string{"/1.0/instances/packmule-ci-1?project=default"}); got != "packmule-ci-1" {
		t.Fatalf("parseVolumeInstance = %q", got)
	}
	used := map[netip.Addr]bool{netip.MustParseAddr("10.138.245.10"): true, netip.MustParseAddr("10.138.245.11"): true}
	if got, err := pickStaticIPv4("10.138.245.1/24", used); err != nil || got != "10.138.245.12" {
		t.Fatalf("pickStaticIPv4 = %q, %v", got, err)
	}
	if got, err := pickStaticIPv4("10.0.0.1/30", nil); err != nil || got != "10.0.0.2" {
		t.Fatalf("/30 = %q, %v", got, err)
	}
	if _, err := pickStaticIPv4("10.0.0.1/30", map[netip.Addr]bool{netip.MustParseAddr("10.0.0.2"): true}); err == nil {
		t.Fatal("/30 full should fail")
	}
}

func TestInstanceToVM(t *testing.T) {
	in := incusInstance{
		Name: "packmule-build-1", StatusCode: statusRunning,
		Config:         map[string]string{cfgKeyOwner: "owner1", cfgKeyPool: "build", cfgKeyKind: config.KindBuildbox, cfgKeySpec: "deadbeef"},
		ExpandedConfig: map[string]string{"limits.cpu": "4", "limits.memory": "6GiB", "volatile.eth0.hwaddr": "00:16:3e:aa:bb:cc"},
	}
	st := &incusState{
		Pid: 4321,
		Network: map[string]incusStateNet{
			"lo":         {Addresses: []incusStateNetAddr{{Family: "inet", Scope: "local", Address: "127.0.0.1"}}},
			"tailscale0": {Hwaddr: "00:11:22:33:44:66", Addresses: []incusStateNetAddr{{Family: "inet", Scope: "global", Address: "100.64.0.9"}}},
			"enp5s0":     {Hwaddr: "00:16:3e:aa:bb:cc", Addresses: []incusStateNetAddr{{Family: "inet", Scope: "global", Address: "10.138.245.20"}}},
		},
	}
	got := instanceToVM(in, st)
	if got.Status != vm.StatusRunning || got.CPUs != 4 || got.Memory != 6<<30 || got.DriverPID != 4321 || !got.TracksRSS || got.Address != "10.138.245.20" {
		t.Fatalf("instanceToVM = %+v", got)
	}
}

type fakeIncusDaemon struct {
	mu          sync.Mutex
	instances   map[string]*incusInstance
	states      map[string]*incusState
	volumes     map[string]*incusVolume
	files       map[string]map[string]string
	logs        map[string]map[string]string
	resetOnce      map[string]bool
	neverReady     map[string]bool
	agentDownPolls map[string]int
	fileQueries    []string
	startCalls     map[string]int
	pullDelay   time.Duration
	activePulls int
	maxPulls    int
}

func startFakeIncus(t *testing.T) (*fakeIncusDaemon, string) {
	t.Helper()
	d := &fakeIncusDaemon{
		instances: map[string]*incusInstance{
			"foreign-vm": {
				Name: "foreign-vm", Type: "virtual-machine", StatusCode: statusRunning,
				Config: map[string]string{cfgKeyOwner: "other-fleet"},
				Devices: map[string]map[string]string{"eth0": {"ipv4.address": "10.138.245.10"}},
			},
		},
		states: map[string]*incusState{"foreign-vm": {Status: "Running", StatusCode: statusRunning, Pid: 999}},
		volumes: map[string]*incusVolume{
			"foreign-disk": {Name: "foreign-disk", Type: "custom", Config: map[string]string{cfgKeyOwner: "other-fleet", "size": "10GiB"}},
		},
		files:      map[string]map[string]string{},
		logs:       map[string]map[string]string{},
		resetOnce:      map[string]bool{},
		neverReady:     map[string]bool{},
		agentDownPolls: map[string]int{},
		startCalls:     map[string]int{},
	}
	sockDir, err := os.MkdirTemp("/tmp", "pm-inc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	syncResp := func(w http.ResponseWriter, meta any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": meta})
	}
	errResp := func(w http.ResponseWriter, code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": code, "error": msg})
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/1.0" && r.Method == "GET":
			syncResp(w, map[string]any{"environment": map[string]any{"server_version": "6.0.7", "driver": "lxc | qemu"}})
		case p == "/1.0/profiles/default":
			syncResp(w, map[string]any{"devices": map[string]any{"root": map[string]string{"type": "disk", "pool": "default"}, "eth0": map[string]string{"type": "nic", "network": "incusbr0"}}})
		case p == "/1.0/storage-pools/default":
			syncResp(w, map[string]any{"driver": "btrfs", "config": map[string]string{"source": "/var/lib/incus/disks/default.img"}})
		case p == "/1.0/storage-pools/default/resources":
			syncResp(w, map[string]any{"space": map[string]uint64{"total": 100 << 30, "used": 20 << 30}})
		case p == "/1.0/networks/incusbr0":
			syncResp(w, map[string]any{"managed": true, "config": map[string]string{"ipv4.address": "10.138.245.1/24"}})
		case p == "/1.0/networks/incusbr0/leases":
			syncResp(w, []any{})
		case p == "/1.0/instances" && r.Method == "GET":
			out := make([]*incusInstance, 0, len(d.instances))
			for _, in := range d.instances {
				cp := *in
				cp.ExpandedConfig = cp.Config
				cp.ExpandedDevices = cp.Devices
				out = append(out, &cp)
			}
			syncResp(w, out)
		case p == "/1.0/instances" && r.Method == "POST":
			var req struct {
				Name    string                       `json:"name"`
				Config  map[string]string            `json:"config"`
				Devices map[string]map[string]string `json:"devices"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if delay := d.pullDelay; delay > 0 {
				d.activePulls++
				if d.activePulls > d.maxPulls {
					d.maxPulls = d.activePulls
				}
				d.mu.Unlock()
				time.Sleep(delay)
				d.mu.Lock()
				d.activePulls--
			}
			if _, exists := d.instances[req.Name]; exists {
				errResp(w, 400, "Instance already exists")
				return
			}
			d.instances[req.Name] = &incusInstance{Name: req.Name, Type: "virtual-machine", Status: "Stopped", StatusCode: statusStopped, Config: req.Config, Devices: req.Devices}
			d.states[req.Name] = &incusState{Status: "Stopped", StatusCode: statusStopped}
			d.logs[req.Name] = map[string]string{"qemu.log": "boot ok\n"}
			syncResp(w, nil)
		case strings.HasPrefix(p, "/1.0/instances/"):
			rest := strings.TrimPrefix(p, "/1.0/instances/")
			parts := strings.Split(rest, "/")
			name := parts[0]
			in := d.instances[name]
			if in == nil {
				errResp(w, 404, "Instance not found")
				return
			}
			switch {
			case len(parts) == 1 && r.Method == "GET":
				cp := *in
				cp.ExpandedConfig = cp.Config
				cp.ExpandedDevices = cp.Devices
				syncResp(w, cp)
			case len(parts) == 1 && r.Method == "PUT":
				var put struct {
					Config  map[string]string            `json:"config"`
					Devices map[string]map[string]string `json:"devices"`
				}
				_ = json.NewDecoder(r.Body).Decode(&put)
				in.Config, in.Devices = put.Config, put.Devices
				syncResp(w, nil)
			case len(parts) == 1 && r.Method == "DELETE":
				delete(d.instances, name)
				delete(d.states, name)
				syncResp(w, nil)
			case len(parts) == 2 && parts[1] == "state" && r.Method == "GET":
				syncResp(w, d.states[name])
			case len(parts) == 2 && parts[1] == "state" && r.Method == "PUT":
				var put struct{ Action string `json:"action"` }
				_ = json.NewDecoder(r.Body).Decode(&put)
				if put.Action == "start" {
					d.startCalls[name]++
					if d.resetOnce[name] && d.startCalls[name] == 1 {
						in.Status, in.StatusCode = "Stopped", statusStopped
						d.states[name] = &incusState{Status: "Stopped", StatusCode: statusStopped}
						syncResp(w, nil)
						return
					}
					in.Status, in.StatusCode = "Running", statusRunning
					d.states[name] = &incusState{Status: "Running", StatusCode: statusRunning, Pid: 1234, Network: map[string]incusStateNet{
						"enp5s0": {Addresses: []incusStateNetAddr{{Family: "inet", Scope: "global", Address: "10.138.245.20"}}},
					}}
					if d.files[name] == nil {
						d.files[name] = map[string]string{}
					}
					if !d.neverReady[name] {
						d.files[name]["/run/packmule/ready"] = "1\n"
					}
				} else {
					in.Status, in.StatusCode = "Stopped", statusStopped
					d.states[name] = &incusState{Status: "Stopped", StatusCode: statusStopped}
				}
				syncResp(w, nil)
			case len(parts) == 2 && parts[1] == "files" && r.Method == "GET":
				fpath := r.URL.Query().Get("path")
				d.fileQueries = append(d.fileQueries, fpath)
				if d.agentDownPolls[name] > 0 {
					d.agentDownPolls[name]--
					errResp(w, 500, "VM agent isn't currently running")
					return
				}
				if content, ok := d.files[name][fpath]; ok {
					w.WriteHeader(200)
					_, _ = w.Write([]byte(content))
				} else {
					errResp(w, 404, "not found")
				}
			case len(parts) == 2 && parts[1] == "logs":
				var names []string
				for k := range d.logs[name] {
					names = append(names, "/1.0/instances/"+name+"/logs/"+k)
				}
				syncResp(w, names)
			case len(parts) == 3 && parts[1] == "logs":
				_, _ = w.Write([]byte(d.logs[name][parts[2]]))
			}
		case p == "/1.0/storage-pools/default/volumes" && r.Method == "GET":
			out := make([]*incusVolume, 0, len(d.volumes))
			for _, v := range d.volumes {
				out = append(out, v)
			}
			syncResp(w, out)
		case p == "/1.0/storage-pools/default/volumes/custom" && r.Method == "POST":
			var v incusVolume
			_ = json.NewDecoder(r.Body).Decode(&v)
			d.volumes[v.Name] = &v
			syncResp(w, nil)
		case strings.HasPrefix(p, "/1.0/storage-pools/default/volumes/custom/"):
			vname := strings.TrimPrefix(p, "/1.0/storage-pools/default/volumes/custom/")
			v := d.volumes[vname]
			if v == nil {
				errResp(w, 404, "Storage volume not found")
				return
			}
			switch r.Method {
			case "GET":
				syncResp(w, v)
			case "PUT":
				var put struct{ Config map[string]string `json:"config"` }
				_ = json.NewDecoder(r.Body).Decode(&put)
				v.Config = put.Config
				syncResp(w, nil)
			case "DELETE":
				delete(d.volumes, vname)
				syncResp(w, nil)
			}
		default:
			errResp(w, 404, "unhandled: "+r.Method+" "+p)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	return d, sock
}

func TestDriverLifecycleAndIsolation(t *testing.T) {
	origPoll, origStop := readyPollInterval, poweroffWait
	readyPollInterval, poweroffWait = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { readyPollInterval, poweroffWait = origPoll, origStop })

	_, sock := startFakeIncus(t)
	fakeBin := filepath.Join(t.TempDir(), "incus")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	drv := &Driver{Socket: sock, Owner: "fleet-a", StateDir: t.TempDir(), IncusBin: fakeBin}
	ctx := t.Context()

	if ver, err := drv.Version(ctx); err != nil || ver != "6.0.7" {
		t.Fatalf("Version = %q, %v", ver, err)
	}
	info, err := drv.Inspect(ctx)
	if err != nil || !info.QEMUAvailable || info.StoragePool != "default" || info.Network != "incusbr0" {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
	if insts, err := drv.List(ctx); err != nil || len(insts) != 0 {
		t.Fatalf("List should hide foreign VMs, got %+v, %v", insts, err)
	}
	if err := drv.Delete(ctx, "foreign-vm"); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("Delete foreign VM must fail, got %v", err)
	}
	if err := drv.CreateDisk(ctx, "foreign-disk", 10*config.GiB); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("CreateDisk colliding with foreign disk must fail, got %v", err)
	}

	cfg := &config.Config{
		Host:  config.Host{Backend: config.BackendIncus, DiskIO: config.DiskIO{ReadBandwidth: 60 * config.MiB}},
		Incus: config.Incus{Image: "ubuntu-24.04", DNS: []string{"1.1.1.1"}},
	}
	pool := &config.Pool{
		Name: "build", Kind: config.KindBuildbox, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB,
		Template: "ubuntu-24.04", Egress: config.EgressInternet,
		Buildbox: &config.BuildboxSpec{Listen: "100.64.0.10", Port: 2222, CacheDisk: 20 * config.GiB},
	}

	if err := drv.CreateDisk(ctx, "build-1", 20*config.GiB); err != nil {
		t.Fatal(err)
	}
	if err := drv.ResizeDisk(ctx, "build-1", 40*config.GiB); err != nil {
		t.Fatal(err)
	}
	disks, err := drv.ListDisks(ctx)
	if err != nil || len(disks) != 1 || disks[0].Size != 40*int64(config.GiB) {
		t.Fatalf("ListDisks = %+v, %v", disks, err)
	}

	if err := drv.CreateBase(ctx, "packmule-build-base", vm.BaseSpec{Config: cfg, Pool: pool}); err != nil {
		t.Fatal(err)
	}
	if err := drv.Clone(ctx, "packmule-build-base", "packmule-build-1", vm.CloneSpec{Config: cfg, Pool: pool, N: 1}); err != nil {
		t.Fatal(err)
	}
	if err := drv.Start(ctx, "packmule-build-1"); err != nil {
		t.Fatal(err)
	}
	insts, err := drv.List(ctx)
	if err != nil || len(insts) != 2 {
		t.Fatalf("List = %+v, %v", insts, err)
	}
	if changed, err := drv.SetDiskIO(ctx, "packmule-build-1", diskio.Limits{ReadBps: 80 << 20}, "low"); err != nil || len(changed) == 0 {
		t.Fatalf("SetDiskIO = %v, %v", changed, err)
	}
	ds, err := drv.DiskIO(ctx, "packmule-build-1")
	if err != nil || ds.Limits.ReadBps != 80<<20 {
		t.Fatalf("DiskIO = %+v, %v", ds, err)
	}
	if dir, err := drv.SaveLogs(ctx, "packmule-build-1"); err != nil || dir == "" {
		t.Fatalf("SaveLogs = %q, %v", dir, err)
	}
	if err := drv.Stop(ctx, "packmule-build-1"); err != nil {
		t.Fatal(err)
	}
	if err := drv.Delete(ctx, "packmule-build-1"); err != nil {
		t.Fatal(err)
	}
	if err := drv.DeleteDisk(ctx, "build-1"); err != nil {
		t.Fatal(err)
	}
}

func TestWaitReadyRestartsAfterFirstBootReset(t *testing.T) {
	origPoll := readyPollInterval
	readyPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { readyPollInterval = origPoll })

	d, sock := startFakeIncus(t)
	fakeBin := filepath.Join(t.TempDir(), "incus")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	drv := &Driver{Socket: sock, Owner: "fleet-a", StateDir: t.TempDir(), IncusBin: fakeBin}
	cfg := &config.Config{Host: config.Host{Backend: config.BackendIncus}, Incus: config.Incus{Image: "ubuntu-24.04"}}
	pool := &config.Pool{Name: "ci", Kind: config.KindRunner, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB, Template: "ubuntu-24.04", Egress: config.EgressInternet, Runner: &config.RunnerSpec{Repo: "acme/app"}}
	if err := drv.CreateBase(t.Context(), "packmule-ci-base", vm.BaseSpec{Config: cfg, Pool: pool}); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.resetOnce["packmule-ci-base"] = true
	d.mu.Unlock()
	if err := drv.Start(t.Context(), "packmule-ci-base"); err != nil {
		t.Fatalf("Start should recover from first-boot reset, got: %v", err)
	}
	d.mu.Lock()
	starts := d.startCalls["packmule-ci-base"]
	d.mu.Unlock()
	if starts != 2 {
		t.Fatalf("startCalls = %d, want 2 (initial + 1 recovery restart)", starts)
	}
}

func TestCreateBaseSerializesConcurrentPulls(t *testing.T) {
	d, sock := startFakeIncus(t)
	d.mu.Lock()
	d.pullDelay = 40 * time.Millisecond
	d.mu.Unlock()

	drv := &Driver{Socket: sock, Owner: "fleet-a", StateDir: t.TempDir()}
	cfg := &config.Config{Host: config.Host{Backend: config.BackendIncus}, Incus: config.Incus{Image: "ubuntu-24.04"}}
	poolA := &config.Pool{Name: "a", Kind: config.KindRunner, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB, Template: "ubuntu-24.04", Egress: config.EgressInternet, Runner: &config.RunnerSpec{Repo: "acme/app"}}
	poolB := &config.Pool{Name: "b", Kind: config.KindRunner, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB, Template: "ubuntu-24.04", Egress: config.EgressInternet, Runner: &config.RunnerSpec{Repo: "acme/app"}}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = drv.CreateBase(t.Context(), "packmule-a-base", vm.BaseSpec{Config: cfg, Pool: poolA}) }()
	go func() { defer wg.Done(); errs[1] = drv.CreateBase(t.Context(), "packmule-b-base", vm.BaseSpec{Config: cfg, Pool: poolB}) }()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent CreateBase errors: %v, %v", errs[0], errs[1])
	}
	d.mu.Lock()
	maxP := d.maxPulls
	d.mu.Unlock()
	if maxP != 1 {
		t.Fatalf("max concurrent remote image pulls = %d, want 1", maxP)
	}
}

func TestWaitReadyDetectsFailedBootUnitWithJournal(t *testing.T) {
	origPoll := readyPollInterval
	readyPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { readyPollInterval = origPoll })

	d, sock := startFakeIncus(t)
	bin := filepath.Join(t.TempDir(), "incus")
	os.WriteFile(bin, []byte("#!/bin/sh\necho FAILED\necho 'OOM killed packmule-boot.service'\n"), 0o755)
	drv := &Driver{Socket: sock, Owner: "fleet-a", StateDir: t.TempDir(), IncusBin: bin}
	cfg := &config.Config{Host: config.Host{Backend: config.BackendIncus}, Incus: config.Incus{Image: "ubuntu-24.04"}}
	pool := &config.Pool{Name: "ci", Kind: config.KindRunner, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB, Template: "ubuntu-24.04", Egress: config.EgressInternet, Runner: &config.RunnerSpec{Repo: "acme/app"}}
	if err := drv.CreateBase(t.Context(), "packmule-ci-base", vm.BaseSpec{Config: cfg, Pool: pool}); err != nil {
		t.Fatal(err)
	}
	// Hold VM running without creating /run/packmule/ready or /run/packmule/failed.
	d.mu.Lock()
	d.neverReady["packmule-ci-base"] = true
	d.mu.Unlock()
	err := drv.Start(t.Context(), "packmule-ci-base")
	if err == nil || !strings.Contains(err.Error(), "OOM killed packmule-boot.service") {
		t.Fatalf("Start error = %v, want failed-unit journal tail", err)
	}
}

func TestCreateBaseDoesNotDeleteExistingOnPostError(t *testing.T) {
	d, sock := startFakeIncus(t)
	fakeBin := filepath.Join(t.TempDir(), "incus")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	drv := &Driver{Socket: sock, Owner: "fleet-a", StateDir: t.TempDir(), IncusBin: fakeBin}
	cfg := &config.Config{Host: config.Host{Backend: config.BackendIncus}, Incus: config.Incus{Image: "ubuntu-24.04"}}
	pool := &config.Pool{Name: "ci", Kind: config.KindRunner, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB, Template: "local:myimg", Egress: config.EgressInternet, Runner: &config.RunnerSpec{Repo: "acme/app"}}
	if err := drv.CreateBase(t.Context(), "packmule-ci-base", vm.BaseSpec{Config: cfg, Pool: pool}); err != nil {
		t.Fatal(err)
	}
	// Second CreateBase fails synchronously on POST (already exists); it must NOT delete the existing base VM.
	if err := drv.CreateBase(t.Context(), "packmule-ci-base", vm.BaseSpec{Config: cfg, Pool: pool}); err == nil {
		t.Fatal("expected duplicate CreateBase to fail")
	}
	d.mu.Lock()
	_, stillExists := d.instances["packmule-ci-base"]
	d.mu.Unlock()
	if !stillExists {
		t.Fatal("sync POST error must not delete an existing VM created concurrently")
	}
}

func TestWaitReadyWaitsForAgentBeforeFailedOrExecChecks(t *testing.T) {
	origPoll := readyPollInterval
	readyPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { readyPollInterval = origPoll })

	d, sock := startFakeIncus(t)
	execLog := filepath.Join(t.TempDir(), "exec.log")
	bin := filepath.Join(t.TempDir(), "incus")
	_ = os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+execLog+"\"\nexit 0\n"), 0o755)
	drv := &Driver{Socket: sock, Owner: "fleet-a", StateDir: t.TempDir(), IncusBin: bin}
	cfg := &config.Config{Host: config.Host{Backend: config.BackendIncus}, Incus: config.Incus{Image: "ubuntu-24.04"}}
	pool := &config.Pool{Name: "ci", Kind: config.KindRunner, CPUs: 2, Memory: 4 * config.GiB, Disk: 30 * config.GiB, Template: "ubuntu-24.04", Egress: config.EgressInternet, Runner: &config.RunnerSpec{Repo: "acme/app"}}
	if err := drv.CreateBase(t.Context(), "packmule-ci-base", vm.BaseSpec{Config: cfg, Pool: pool}); err != nil {
		t.Fatal(err)
	}
	// Simulate 5 polls where incus-agent is not running yet (HTTP 500), then becomes ready.
	d.mu.Lock()
	d.agentDownPolls["packmule-ci-base"] = 5
	d.mu.Unlock()
	if err := drv.Start(t.Context(), "packmule-ci-base"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	d.mu.Lock()
	queries := append([]string(nil), d.fileQueries...)
	d.mu.Unlock()
	for _, q := range queries {
		if q == "/run/packmule/failed" {
			t.Fatalf("waitReady must not query /run/packmule/failed before agent replies 404, got queries=%v", queries)
		}
	}
	execOut, _ := os.ReadFile(execLog)
	lines := strings.Split(strings.TrimSpace(string(execOut)), "\n")
	if len(lines) != 1 || !strings.HasSuffix(lines[0], "-- true") {
		t.Fatalf("expected only the single readiness `true` exec after /ready, got:\n%s", execOut)
	}
}
