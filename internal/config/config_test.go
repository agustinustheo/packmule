package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	cases := map[string]Size{"8GiB": 8 * GiB, "8G": 8 * GiB, "512MiB": 512 * MiB, "1.5GiB": GiB + GiB/2, "100": 100, "1TiB": 1024 * GiB}
	for in, want := range cases {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "GiB", "8 parsecs", "-1G"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) accepted a bad size", bad)
		}
	}
	if (6*GiB).String() != "6GiB" || (512*MiB).String() != "512MiB" {
		t.Error("Size.String does not round-trip")
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
host: {name: box}
pools:
  - name: ci
    kind: runner
    runner: {repo: acme/app, labels: [packmule, GPU]}
  - name: build
    kind: buildbox
`))
	if err != nil {
		t.Fatal(err)
	}
	ci, _ := cfg.Pool("ci")
	if ci.Slots != 1 || ci.CPUs != 2 || ci.Memory != 4*GiB || ci.Disk != 40*GiB || ci.Egress != EgressInternet {
		t.Errorf("pool defaults: %+v", ci)
	}
	if ci.Runner.Recycle != RecycleSlot || ci.Runner.Version != "latest" || ci.Runner.Group != 1 {
		t.Errorf("runner defaults: %+v", ci.Runner)
	}
	want := []string{"self-hosted", "linux", GuestArch(), "packmule", "GPU"}
	if strings.Join(ci.Runner.Labels, ",") != strings.Join(want, ",") {
		t.Errorf("labels = %v, want %v", ci.Runner.Labels, want)
	}
	b, _ := cfg.Pool("build")
	if b.Buildbox == nil || b.Buildbox.Listen != "127.0.0.1" || b.Buildbox.Port != 2222 {
		t.Errorf("buildbox defaults: %+v", b.Buildbox)
	}
	if cfg.Host.Interval.D() != 15*time.Second || cfg.Remote.Fallback != "fail" || !*cfg.Remote.Local {
		t.Errorf("host or remote defaults: %+v %+v", cfg.Host, cfg.Remote)
	}
	if ci.Runner.Scope() != "repos/acme/app" || strings.Join(ci.Runner.QueueRepos(), ",") != "acme/app" {
		t.Error("repo scope is wrong")
	}
}

func TestOrgScope(t *testing.T) {
	cfg, err := Parse([]byte(`
pools:
  - name: ci
    kind: runner
    runner: {org: acme, repos: [app, other/lib]}
`))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Pools[0].Runner
	if r.Scope() != "orgs/acme" || strings.Join(r.QueueRepos(), ",") != "acme/app,other/lib" {
		t.Errorf("scope %s repos %v", r.Scope(), r.QueueRepos())
	}
}

func TestValidationNamesEveryProblem(t *testing.T) {
	_, err := Parse([]byte(`
pools:
  - name: Bad-Name
    kind: runner
    vms: {min: 3, max: 1}
    runner: {repo: acme/app, org: acme}
  - name: vm
    kind: runner
    slots: 2
    runner: {repo: acme/app, recycle: vm}
  - name: b1
    kind: buildbox
    vms: {max: 2}
    buildbox: {port: 2222}
  - name: b2
    kind: buildbox
    buildbox: {port: 2223}
  - name: what
    kind: kubernetes
`))
	if err == nil {
		t.Fatal("a bad config was accepted")
	}
	for _, want := range []string{
		"name must start with a letter",
		"vms.min must be 0 or more",
		"exactly one of repo or org",
		"slots must be 1",
		"port 127.0.0.1:2223 is also used",
		"kind must be runner or buildbox",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

func TestUnknownFieldsAreRejected(t *testing.T) {
	_, err := Parse([]byte("pools:\n  - name: a\n    kind: buildbox\n    cpu: 4\n"))
	if err == nil || !strings.Contains(err.Error(), "cpu") {
		t.Fatalf("a typo in a field name must fail, got %v", err)
	}
}

func TestEmptyConfigIsValid(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil || len(cfg.Pools) != 0 {
		t.Fatalf("Parse(nil) = %v, %v", cfg, err)
	}
}

func TestRemoteTargetsNeedHostKey(t *testing.T) {
	_, err := Parse([]byte("remote:\n  targets:\n    - address: 10.0.0.2:2222\n      key: ~/.ssh/k\n"))
	if err == nil || !strings.Contains(err.Error(), "host_key is required") {
		t.Fatalf("got %v", err)
	}
}

func TestRemoteTargets(t *testing.T) {
	const prefix = "remote:\n  local: false\n  targets:\n"
	const target = "    - {name: worker, address: '[2001:db8::1]:2222', host_key: example}\n"
	if _, err := Parse([]byte(prefix + target)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{target + target, strings.Replace(target, "2222", "0", 1), strings.Replace(target, "2222", "65536", 1), strings.Replace(target, "2222", "ssh", 1)} {
		if _, err := Parse([]byte(prefix + bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestCoordinatorConfig(t *testing.T) {
	cfg, err := Parse([]byte(`
coordinator:
  url: https://100.64.0.1:8787/
pools:
  - name: ci
    kind: runner
    runner:
      repo: acme/app
      labels: [packmule]
      coordinated: true
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Coordinator.URL != "https://100.64.0.1:8787" {
		t.Fatalf("url = %q", cfg.Coordinator.URL)
	}
	if cfg.Coordinator.TokenEnv != "PACKMULE_COORDINATOR_AGENT_TOKEN" {
		t.Fatalf("token_env = %q", cfg.Coordinator.TokenEnv)
	}
	if !cfg.Pools[0].IsCoordinatedRunner() {
		t.Fatal("pool should be coordinated")
	}

	if _, err := Parse([]byte(`
pools:
  - name: ci
    kind: runner
    runner: {repo: acme/app, coordinated: true}
`)); err == nil || !strings.Contains(err.Error(), "requires coordinator.url") {
		t.Fatalf("coordinated without url must fail, got %v", err)
	}

	for _, bad := range []string{"ftp://127.0.0.1:8787", "http://user:pass@127.0.0.1:8787", "http://127.0.0.1:8787?x=1", "not-a-url"} {
		if _, err := Parse([]byte("coordinator:\n  url: " + bad + "\n")); err == nil {
			t.Fatalf("bad coordinator url %q was accepted", bad)
		}
	}
}

func TestSlotsWhenActiveForRunnerPools(t *testing.T) {
	cfg, err := Parse([]byte(`
pools:
  - name: ci
    kind: runner
    slots: 4
    slots_when_active: 2
    runner: {repo: acme/app}
`))
	if err != nil || cfg.Pools[0].SlotsWhenActive != 2 {
		t.Fatalf("a runner pool takes slots_when_active: %v", err)
	}
	_, err = Parse([]byte(`
pools:
  - name: ci
    kind: runner
    slots: 2
    slots_when_active: 3
    runner: {repo: acme/app}
`))
	if err == nil || !strings.Contains(err.Error(), "slots_when_active must be between 0 and slots") {
		t.Fatalf("slots_when_active above slots: %v", err)
	}
}

func TestDiskIO(t *testing.T) {
	cfg, err := Parse([]byte(`
host:
  disk_io: {read_bandwidth: 60M, write_bandwidth: 30M, read_iops: 1500, write_iops: 600}
pools:
  - name: ci
    kind: runner
    runner: {repo: acme/app}
  - name: box
    kind: buildbox
    disk_io: {write_bandwidth: 50M, read_iops: 0}
`))
	if err != nil {
		t.Fatal(err)
	}
	ci, box := cfg.PoolDiskIO(&cfg.Pools[0]), cfg.PoolDiskIO(&cfg.Pools[1])
	if ci.ReadBandwidth != 60*MiB || ci.WriteBandwidth != 30*MiB || ci.ReadIOPS != 1500 || ci.WriteIOPS != 600 || ci.Priority != "normal" {
		t.Errorf("pool ci gets host.disk_io, got %+v", ci)
	}
	if box.ReadBandwidth != 60*MiB || box.WriteBandwidth != 50*MiB || box.ReadIOPS != 0 || box.WriteIOPS != 600 {
		t.Errorf("pool box overrides write_bandwidth and removes the read_iops cap, got %+v", box)
	}
	if capped, prio := cfg.DiskLimits(); !capped || prio != "normal" {
		t.Errorf("DiskLimits = %v, %q", capped, prio)
	}
	// low needs BFQ, idle does not: doctor must check for the stricter one.
	mixed := &Config{Pools: []Pool{{DiskIO: &DiskIOOverride{Priority: "idle"}}, {DiskIO: &DiskIOOverride{Priority: "low"}}, {}}}
	if capped, prio := mixed.DiskLimits(); capped || prio != "low" {
		t.Errorf("DiskLimits of idle and low pools = %v, %q, want low", capped, prio)
	}

	_, err = Parse([]byte(`
host:
  disk_io: {read_iops: -1, priority: slow}
`))
	for _, want := range []string{"read_iops and write_iops must not be negative", "priority must be normal, low or idle"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	_, err = Parse([]byte("host:\n  disk_io: {priority: low}\n"))
	if runtime.GOOS == "linux" && err != nil {
		t.Errorf("priority low on Linux: %v", err)
	}
	if runtime.GOOS != "linux" && (err == nil || !strings.Contains(err.Error(), "priority works only on Linux")) {
		t.Errorf("priority low outside Linux: %v", err)
	}
}

func TestMaxVMMemoryMustHoldEachPoolVM(t *testing.T) {
	_, err := Parse([]byte(`
host: {max_vm_memory: 4GiB}
pools:
  - name: big
    kind: buildbox
    memory: 8GiB
`))
	if err == nil || !strings.Contains(err.Error(), "memory 8GiB is more than host.max_vm_memory 4GiB") {
		t.Fatalf("a pool VM larger than max_vm_memory: %v", err)
	}
}

func TestRunnerCacheDisk(t *testing.T) {
	cfg, err := Parse([]byte(`
pools:
  - name: ci
    kind: runner
    docker: true
    runner: {repo: acme/app, keep_cache: true, cache_disk: 40GiB}
  - name: dock
    kind: runner
    docker: true
    runner: {repo: acme/app, cache_disk: 20GiB}
  - name: pnpm
    kind: runner
    runner: {repo: acme/app, keep_cache: true, cache_disk: 10GiB}
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pools[0].Runner.CacheDisk != 40*GiB || cfg.Pools[1].Runner.CacheDisk != 20*GiB || cfg.Pools[2].Runner.CacheDisk != 10*GiB {
		t.Fatalf("unexpected cache_disk values: %+v", cfg.Pools)
	}
	_, err = Parse([]byte(`
pools:
  - name: tiny
    kind: runner
    docker: true
    runner: {repo: acme/app, cache_disk: 512MiB}
  - name: unused
    kind: runner
    runner: {repo: acme/app, cache_disk: 10GiB}
  - name: vmrec
    kind: runner
    docker: true
    runner: {repo: acme/app, recycle: vm, cache_disk: 10GiB}
  - name: pub
    kind: runner
    docker: true
    runner: {repo: acme/app, allow_public_repos: true, cache_disk: 10GiB}
`))
	for _, want := range []string{
		"runner.cache_disk must be at least 1GiB",
		"runner.cache_disk needs runner.keep_cache or docker",
		"cannot be used with runner.recycle vm",
		"cannot be used with runner.allow_public_repos",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestHostMemoryAdmissionThresholds(t *testing.T) {
	cfg, err := Parse([]byte(`
host:
  reserve_memory: 2GiB
  min_available_memory: 3GiB
  max_memory_psi: 5
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host.JobMemoryFloor() != 3*GiB || cfg.Host.EffectiveMaxMemoryPSI() != 5 || cfg.Host.ReclaimThreshold() != 4*GiB {
		t.Fatalf("unexpected thresholds: floor=%v psi=%v reclaim=%v", cfg.Host.JobMemoryFloor(), cfg.Host.EffectiveMaxMemoryPSI(), cfg.Host.ReclaimThreshold())
	}
	def, err := Parse([]byte("host: {reserve_memory: 2GiB}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if def.Host.JobMemoryFloor() != 2*GiB || def.Host.EffectiveMaxMemoryPSI() != 10 || def.Host.ReclaimThreshold() != 3*GiB {
		t.Fatalf("unexpected defaults: floor=%v psi=%v reclaim=%v", def.Host.JobMemoryFloor(), def.Host.EffectiveMaxMemoryPSI(), def.Host.ReclaimThreshold())
	}
	for _, bad := range []string{"host: {max_memory_psi: -1}\n", "host: {max_memory_psi: 101}\n", "host: {max_memory_psi: .nan}\n"} {
		if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), "host.max_memory_psi must be between 0 and 100") {
			t.Errorf("Parse(%q) = %v", bad, err)
		}
	}
	if _, err := Parse([]byte("host: {reserve_memory: 2GiB, min_available_memory: 1GiB}\n")); err == nil || !strings.Contains(err.Error(), "host.min_available_memory must be at least host.reserve_memory") {
		t.Errorf("min_available_memory < reserve_memory should fail: %v", err)
	}
	iopsCfg, err := Parse([]byte(`
host:
  disk_io: {read_bandwidth: 60M, read_iops: 1500}
pools:
  - name: build
    kind: buildbox
`))
	if err != nil {
		t.Fatal(err)
	}
	if !iopsCfg.HasIOPSCaps() {
		t.Fatal("HasIOPSCaps should be true when read_iops is set")
	}
	if def.HasIOPSCaps() {
		t.Fatal("HasIOPSCaps should be false when no IOPS caps are set")
	}
}

func TestBuildboxJobMemory(t *testing.T) {
	cfg, err := Parse([]byte(`
pools:
  - name: build
    kind: buildbox
    memory: 12GiB
    slots: 3
    buildbox: {job_memory: 4GiB}
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pools[0].Buildbox.JobMemory != 4*GiB {
		t.Fatalf("job_memory = %v, want 4GiB", cfg.Pools[0].Buildbox.JobMemory)
	}
	_, err = Parse([]byte(`
pools:
  - name: tiny
    kind: buildbox
    memory: 4GiB
    buildbox: {job_memory: 32MiB}
  - name: huge
    kind: buildbox
    memory: 4GiB
    buildbox: {port: 2230, job_memory: 8GiB}
`))
	for _, want := range []string{
		"buildbox.job_memory must be at least 64MiB",
		"buildbox.job_memory 8GiB is more than pool memory 4GiB",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestIncusBackendConfig(t *testing.T) {
	origOS := hostOS
	t.Cleanup(func() { hostOS = origOS })

	// Existing configs without host.backend default to lima for backward compatibility.
	def, err := Parse([]byte("host: {name: box}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if def.Backend() != BackendLima || def.IsIncus() {
		t.Fatalf("omitted backend = %q, want %q", def.Backend(), BackendLima)
	}

	// Incus is rejected outside Linux.
	hostOS = "darwin"
	if _, err := Parse([]byte("host: {backend: incus}\n")); err == nil || !strings.Contains(err.Error(), "works only on Linux") {
		t.Fatalf("incus on darwin must fail, got %v", err)
	}

	// Incus defaults and image/pool overrides on Linux.
	hostOS = "linux"
	cfg, err := Parse([]byte(`
host:
  name: t480
  backend: incus
incus:
  project: packmule
  storage_pool: fast
  network: incusbr0
  image: images:ubuntu/24.04/cloud
  dns: [1.1.1.1, 9.9.9.9]
  start_timeout: 20m
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
  - name: ci
    kind: runner
    template: debian-12
    vms: {min: 0, max: 1}
    runner: {repo: acme/app}
`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsIncus() || cfg.Backend() != BackendIncus {
		t.Fatalf("backend = %q, want incus", cfg.Backend())
	}
	if cfg.Pools[0].Template != "images:ubuntu/24.04/cloud" {
		t.Errorf("pool build inherited template = %q", cfg.Pools[0].Template)
	}
	if cfg.Pools[1].Template != "debian-12" {
		t.Errorf("pool ci override template = %q", cfg.Pools[1].Template)
	}
	if cfg.StartTimeout() != 20*time.Minute {
		t.Errorf("StartTimeout = %v, want 20m", cfg.StartTimeout())
	}

	// Bad backend, project, image, DNS fail validation.
	_, err = Parse([]byte(`
host: {backend: kvm}
incus:
  project: ../bad
  storage_pool: bad/pool
  network: bad net
  image: ../escape
  dns: [not-an-ip]
`))
	for _, want := range []string{
		"host.backend must be incus or lima",
		"incus.project",
		"incus.storage_pool",
		"incus.network",
		"incus.image",
		"incus.dns",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}

	// Incus rejects wildcard buildbox.listen, non-loopback IPv6 listen,
	// non-cloud images, and combined bandwidth+IOPS per direction (reported once).
	_, err = Parse([]byte(`
host:
  backend: incus
  disk_io: {read_bandwidth: 60M, read_iops: 1500}
incus:
  image: images:ubuntu/24.04
pools:
  - name: build
    kind: buildbox
    buildbox: {listen: 0.0.0.0}
  - name: v6
    kind: buildbox
    buildbox: {listen: "2001:db8::1", port: 2230}
`))
	for _, want := range []string{
		"cannot be a wildcard address with host.backend incus",
		"must be an IPv4 address",
		"incus.image",
		"Incus supports either read_bandwidth or read_iops, not both",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if err != nil && strings.Count(err.Error(), "Incus supports either read_bandwidth or read_iops") != 1 {
		t.Errorf("host.disk_io conflict must not duplicate per pool: %v", err)
	}
	for _, badImg := range []string{"default", "ubuntu-lts", "images:ubuntu/24.04", "ubuntu/24.04"} {
		if validIncusImage(badImg) {
			t.Errorf("validIncusImage(%q) = true, want false", badImg)
		}
	}
	for _, goodImg := range []string{"ubuntu-24.04", "debian-12", "images:ubuntu/24.04/cloud", "ubuntu/24.04/cloud", "local:custom-vm"} {
		if !validIncusImage(goodImg) {
			t.Errorf("validIncusImage(%q) = false, want true", goodImg)
		}
	}

	// Independent Incus configs must get distinct Owner, StateDir, and Lima.Home.
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	pA, pB := filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")
	body := []byte("id: same\nhost: {backend: incus}\n")
	if err := os.WriteFile(pA, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pB, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cA, err := Load(pA)
	if err != nil {
		t.Fatal(err)
	}
	cB, err := Load(pB)
	if err != nil {
		t.Fatal(err)
	}
	if cA.Owner == cB.Owner || cA.Lima.Home == "" || cA.Lima.Home == cB.Lima.Home || cA.Host.StateDir == cB.Host.StateDir {
		t.Fatalf("independent Incus configs shared identity: A=%+v B=%+v", cA.Lima, cB.Lima)
	}
}

func TestWarmBuildboxCacheDiskAndMinVMsWhenIdle(t *testing.T) {
	origOS := hostOS
	t.Cleanup(func() { hostOS = origOS })
	hostOS = "darwin"
	cfg, err := Parse([]byte(`
host: {idle_seconds: 600}
coordinator: {url: "http://coord:8787", token_command: ["true"]}
pools:
  - name: ci
    kind: runner
    runner:
      repo: acme/app
      keep_cache: true
      coordinated: true
      cache_disk: 20GiB
      warm: {files: [pnpm-lock.yaml, apps/web/.nvmrc], script: pnpm fetch}
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    min_vms_when_idle: 0
    buildbox: {cache_disk: 30GiB}
`))
	if err != nil {
		t.Fatal(err)
	}
	ci, build := cfg.Pools[0], cfg.Pools[1]
	if ci.Runner.WarmRepo() != "acme/app" || len(ci.Runner.Warm.Files) != 2 || ci.CacheDiskSize() != 20*GiB {
		t.Fatalf("ci: %+v", ci.Runner)
	}
	if build.CacheDiskSize() != 30*GiB || build.MinVMs(true) != 1 || build.MinVMs(false) != 0 || ci.MinVMs(false) != ci.VMs.Min {
		t.Fatalf("build: cache %v, min active %d, idle %d", build.CacheDiskSize(), build.MinVMs(true), build.MinVMs(false))
	}
	_, err = Parse([]byte(`
pools:
  - name: ci
    kind: runner
    runner:
      repo: acme/app
      warm: {files: [/etc/passwd, ../x, a//b], script: " "}
  - name: org
    kind: runner
    runner:
      org: acme
      repos: [app]
      keep_cache: true
      recycle: vm
      warm: {script: "true"}
  - name: build
    kind: buildbox
    vms: {min: 1, max: 1}
    min_vms_when_idle: 2
    buildbox: {cache_disk: 512MiB}
`))
	for _, want := range []string{
		"runner.warm fills the kept caches and needs runner.keep_cache",
		"runner.warm.script must not be empty",
		`runner.warm.files entry "/etc/passwd"`,
		`runner.warm.files entry "../x"`,
		`runner.warm.files entry "a//b"`,
		"runner.warm.repo is required for org pools",
		"runner.warm cannot be used with runner.recycle vm",
		"runner.warm needs runner.coordinated: true",
		"min_vms_when_idle must be between 0 and vms.max",
		"min_vms_when_idle needs host.idle_seconds",
		"buildbox.cache_disk must be at least 1GiB",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestHostPreference(t *testing.T) {
	cfg, err := Parse([]byte("host: {name: a}\n"))
	if err != nil || cfg.Host.Preference != 0 {
		t.Fatalf("default preference = %d, err=%v; want 0", cfg.Host.Preference, err)
	}
	cfg, err = Parse([]byte("host: {name: mini, preference: -10}\n"))
	if err != nil || cfg.Host.Preference != -10 {
		t.Fatalf("negative preference = %d, err=%v; want -10", cfg.Host.Preference, err)
	}
	cfg, err = Parse([]byte("host: {name: fast, preference: 10}\n"))
	if err != nil || cfg.Host.Preference != 10 {
		t.Fatalf("positive preference = %d, err=%v; want 10", cfg.Host.Preference, err)
	}
}

func TestExplicitZeroAndEmptyUseDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
host:
  name: zero
  backend: ""
  reserve_memory: 0
  max_cpu_percent: 0
  interval: 0s
lima:
  limactl: ""
  template: ""
  start_timeout: 0s
incus:
  project: ""
  image: ""
  start_timeout: 0s
github:
  api_url: ""
  token_env: ""
coordinator:
  token_env: ""
remote:
  local: null
  fallback: ""
  timeout: 0s
`))
	if err != nil {
		t.Fatalf("explicit zero/empty/null config failed: %v", err)
	}
	checks := []struct {
		name string
		ok   bool
	}{
		{"host.backend", cfg.Host.Backend == BackendLima},
		{"host.reserve_memory", cfg.Host.ReserveMemory == 2*GiB},
		{"host.max_cpu_percent", cfg.Host.MaxCPUPercent == 75},
		{"host.interval", cfg.Host.Interval.D() == 15*time.Second},
		{"lima.limactl", cfg.Lima.Limactl == "limactl"},
		{"lima.template", cfg.Lima.Template == "ubuntu-24.04"},
		{"lima.start_timeout", cfg.Lima.StartTimeout.D() == 30*time.Minute},
		{"incus.project", cfg.Incus.Project == "default"},
		{"incus.image", cfg.Incus.Image == "ubuntu-24.04"},
		{"incus.start_timeout", cfg.Incus.StartTimeout.D() == 30*time.Minute},
		{"github.api_url", cfg.GitHub.APIURL == "https://api.github.com"},
		{"github.token_env", cfg.GitHub.TokenEnv == "GITHUB_TOKEN"},
		{"coordinator.token_env", cfg.Coordinator.TokenEnv == "PACKMULE_COORDINATOR_AGENT_TOKEN"},
		{"remote.local", cfg.Remote.Local != nil && *cfg.Remote.Local},
		{"remote.fallback", cfg.Remote.Fallback == "fail"},
		{"remote.timeout", cfg.Remote.Timeout.D() == 10*time.Minute},
	}
	for _, tc := range checks {
		if !tc.ok {
			t.Errorf("%s did not fall back to v0.9.1 default (cfg=%+v)", tc.name, cfg)
		}
	}
}
