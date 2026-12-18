package vmspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/config"
	"gopkg.in/yaml.v3"
)

const testConfig = `
host: {name: test}
pools:
  - name: build
    kind: buildbox
    vms: {min: 1, max: 3}
    slots: 2
    packages: [python3]
    provision: |
      echo "it's provisioned" > /etc/motd
    buildbox: {listen: 0.0.0.0, port: 2400}
  - name: ci
    kind: runner
    vms: {min: 0, max: 2}
    docker: true
    runner: {repo: acme/app, labels: [packmule], version: 2.330.0}
`

func load(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Lima.Owner = strings.Repeat("a", 64)
	return cfg
}

func TestNames(t *testing.T) {
	if got := VMName("build", 3); got != "packmule-build-3" {
		t.Fatalf("VMName = %q", got)
	}
	pool, n, ok := ParseVMName("packmule-build-12")
	if !ok || pool != "build" || n != 12 {
		t.Fatalf("ParseVMName = %q %d %v", pool, n, ok)
	}
	for _, bad := range []string{"packmule-build-base", "packmule-build-0", "build-1", "packmule--1", "packmule-Build-1"} {
		if _, _, ok := ParseVMName(bad); ok {
			t.Errorf("ParseVMName(%q) accepted a name that is not a pool VM", bad)
		}
	}
}

func TestBaseTemplate(t *testing.T) {
	cfg := load(t)
	for i := range cfg.Pools {
		p := &cfg.Pools[i]
		body, hash, err := Base(cfg, p)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := yaml.Unmarshal(body, &doc); err != nil {
			t.Fatalf("%s: template is not YAML: %v", p.Name, err)
		}
		param := doc["param"].(map[string]any)
		if param[ParamOwner] != cfg.Lima.Owner || param[ParamPool] != p.Name || param[ParamSpec] != hash || param[ParamKind] != p.Kind {
			t.Errorf("%s: params = %v", p.Name, param)
		}
		if mounts := doc["mounts"].([]any); len(mounts) != 0 {
			t.Errorf("%s: VMs must not mount host directories, got %v", p.Name, mounts)
		}
		forwards := doc["portForwards"].([]any)
		if len(forwards) != 1 || forwards[0].(map[string]any)["ignore"] != true {
			t.Errorf("%s: the base VM must forward no ports, got %v", p.Name, forwards)
		}
		body2, hash2, _ := Base(cfg, p)
		if hash != hash2 || string(body) != string(body2) {
			t.Errorf("%s: rendering twice gave different results", p.Name)
		}
	}
}

func TestSpecHashFollowsBuildInputs(t *testing.T) {
	cfg := load(t)
	p := cfg.Pools[0]
	_, h1, _ := Base(cfg, &p)
	p.Slots = 7
	p.VMs.Max = 9
	_, h2, _ := Base(cfg, &p)
	if h1 != h2 {
		t.Error("slots and VM counts are runtime settings; they must not force a rebuild")
	}
	p.Packages = append(p.Packages, "jq")
	_, h3, _ := Base(cfg, &p)
	if h3 == h1 {
		t.Error("a package change must change the spec hash")
	}
	p.Memory = 8 * config.GiB
	_, h4, _ := Base(cfg, &p)
	if h4 == h3 {
		t.Error("a memory change must change the spec hash")
	}
}

func TestProvisionScript(t *testing.T) {
	cfg := load(t)
	build, _ := ProvisionScript(&cfg.Pools[0])
	runner, _ := ProvisionScript(&cfg.Pools[1])
	for _, want := range []string{"useradd --create-home --shell /bin/bash builder", "Port 2222", "nft -f /etc/packmule/egress.nft", " python3", "user-provision.sh", "vm.overcommit_memory = 1", "fs.inotify.max_user_watches = 655360", "fs.inotify.max_user_instances = 1280", "sysctl --quiet --load=/etc/sysctl.d/60-packmule.conf"} {
		if !strings.Contains(build, want) {
			t.Errorf("build box script lacks %q", want)
		}
	}
	if strings.Contains(build, "actions-runner") || strings.Contains(build, "docker.io") {
		t.Error("build box script installs runner or Docker parts it does not need")
	}
	for _, want := range []string{"version=2.330.0", "actions-runner-linux-${runner_arch}", "apt_install docker.io", "vm.overcommit_memory = 1"} {
		if !strings.Contains(runner, want) {
			t.Errorf("runner script lacks %q", want)
		}
	}
	// The runner reads /proc/1/cgroup to start service containers, and Docker
	// users are root in the VM anyway: no hidepid with Docker.
	if strings.Contains(runner, "hidepid") {
		t.Error("a runner pool with Docker hides /proc, so jobs with services: fail")
	}
	plain := cfg.Pools[1]
	plain.Docker = false
	noDocker, _ := ProvisionScript(&plain)
	if strings.Count(noDocker, "hidepid=invisible") != 2 {
		t.Error("a runner pool without Docker must hide the processes of other slots, in fstab and on each boot")
	}
	if strings.Contains(runner, "PARAM_PackmuleCacheDisk") {
		t.Error("runner pool without cache_disk must not include cache-disk boot steps (keeps existing spec hash on upgrade)")
	}
	cached := cfg.Pools[1]
	rc := *cached.Runner
	rc.CacheDisk = 40 * config.GiB
	cached.Runner = &rc
	cachedScript, _ := ProvisionScript(&cached)
	for _, want := range []string{"PARAM_PackmuleCacheDisk", "ConditionPathIsMountPoint=", "RequiresMountsFor=", "buildx_buildkit_", `"containerd-snapshotter": false`} {
		if !strings.Contains(cachedScript, want) {
			t.Errorf("cache_disk runner script lacks %q", want)
		}
	}
	checkDaemonJSONFilter(t, cachedScript)
	for name, script := range map[string]string{"build": build, "runner": runner, "runner-nodocker": noDocker, "runner-cached": cachedScript} {
		f := filepath.Join(t.TempDir(), name+".sh")
		os.WriteFile(f, []byte(script), 0o600)
		if out, err := exec.Command("bash", "-n", f).CombinedOutput(); err != nil {
			t.Errorf("%s script has a syntax error: %s", name, out)
		}
	}
}

func TestEgressOpen(t *testing.T) {
	cfg := load(t)
	p := cfg.Pools[0]
	p.Egress = config.EgressOpen
	s, _ := ProvisionScript(&p)
	if strings.Contains(s, "nft -f /etc/packmule/egress.nft") {
		t.Error("egress open must not load the egress rules")
	}
}

func TestCloneSets(t *testing.T) {
	cfg := load(t)
	sets, err := CloneSets(&cfg.Pools[0], 2)
	if err != nil {
		t.Fatal(err)
	}
	want := `.portForwards = [{"guestPort":2222,"hostIP":"0.0.0.0","hostPort":2401},{"guestIP":"0.0.0.0","guestIPMustBeZero":false,"guestPortRange":[1,65535],"proto":"any","ignore":true}]`
	if len(sets) != 1 || sets[0] != want {
		t.Fatalf("sets = %v", sets)
	}
	if sets, _ := CloneSets(&cfg.Pools[1], 1); len(sets) != 0 {
		t.Fatalf("runner VMs without cache_disk need no clone sets, got %v", sets)
	}
	withCache := cfg.Pools[1]
	r := *withCache.Runner
	r.CacheDisk = 40 * config.GiB
	withCache.Runner = &r
	sets, err = CloneSets(&withCache, 2)
	if err != nil {
		t.Fatal(err)
	}
	wantDisk := `.additionalDisks = [{"name":"ci-2","format":true,"fsType":"ext4"}]`
	wantParam := `.param.PackmuleCacheDisk = "ci-2"`
	if len(sets) != 2 || sets[0] != wantDisk || sets[1] != wantParam {
		t.Fatalf("cache disk clone sets = %v", sets)
	}
}

func TestCacheDiskNames(t *testing.T) {
	seen := map[string]string{}
	pools := []string{"ci", "runner", "abcdefgh", "longpoolname", "longpoolname2", "a123456789012345"}
	for _, pool := range pools {
		for _, n := range []int{1, 2, 10, 50} {
			name := CacheDiskName(pool, n)
			// Lima 2.0-2.2 formats ext4 with label "lima-" + name (16-byte max).
			if len(name) > 11 {
				t.Errorf("CacheDiskName(%q, %d) = %q (%d chars > 11)", pool, n, name, len(name))
			}
			key := pool + "#" + string(rune('0'+n))
			if prev, dup := seen[name]; dup {
				t.Errorf("collision: %q used by %s and %s", name, prev, key)
			}
			seen[name] = key
			if !CacheDiskBelongsToPool(name, pool) {
				t.Errorf("CacheDiskBelongsToPool(%q, %q) = false", name, pool)
			}
			for _, other := range pools {
				if other != pool && CacheDiskBelongsToPool(name, other) {
					t.Errorf("CacheDiskBelongsToPool(%q, %q) = true (belongs to %q)", name, other, pool)
				}
			}
		}
	}
	if CacheDiskName("ci", 1) != "ci-1" {
		t.Fatalf("short pool name = %q, want ci-1", CacheDiskName("ci", 1))
	}
	if CacheDiskBelongsToPool("ci-0", "ci") || CacheDiskBelongsToPool("ci-01", "ci") || CacheDiskBelongsToPool("ci-foo", "ci") {
		t.Error("invalid cache disk suffixes must not match")
	}
}

func TestTemplateValidatesWithLima(t *testing.T) {
	limactl, err := exec.LookPath("limactl")
	if err != nil {
		t.Skip("limactl is not installed")
	}
	cfg := load(t)
	for i := range cfg.Pools {
		body, _, err := Base(cfg, &cfg.Pools[i])
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "packmule-"+cfg.Pools[i].Name+".yaml")
		if err := os.WriteFile(f, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(limactl, "validate", f).CombinedOutput(); err != nil {
			t.Errorf("limactl validate rejected the %s template: %s", cfg.Pools[i].Name, out)
		}
	}
}

// checkDaemonJSONFilter runs the script's daemon.json jq filter, so Docker
// keeps images and BuildKit layers under data-root on the cache disk and
// existing daemon.json keys stay.
func checkDaemonJSONFilter(t *testing.T, script string) {
	t.Helper()
	m := regexp.MustCompile(`jq --arg root "\$cache_mnt/docker" '([^']+)' /etc/docker/daemon.json`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("cache_disk runner script has no daemon.json jq filter")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Log("jq not installed: daemon.json filter not run")
		return
	}
	for in, want := range map[string]string{
		`{}`: `{"data-root":"/mnt/c/docker","features":{"containerd-snapshotter":false}}`,
		`{"log-driver":"local","features":{"buildkit":true,"containerd-snapshotter":true}}`: `{"data-root":"/mnt/c/docker","features":{"buildkit":true,"containerd-snapshotter":false},"log-driver":"local"}`,
	} {
		cmd := exec.Command("jq", "-cS", "--arg", "root", "/mnt/c/docker", m[1])
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("jq filter on %s: %v", in, err)
		}
		if got := strings.TrimSpace(string(out)); got != want {
			t.Errorf("daemon.json from %s = %s, want %s", in, got, want)
		}
	}
}

// A build box with cache_disk gets the disk and mounts the builder's state on
// it; one without keeps its provision script, so its spec does not change.
func TestBuildboxCacheDisk(t *testing.T) {
	cfg := load(t)
	plain, _ := ProvisionScript(&cfg.Pools[0])
	if strings.Contains(plain, "PARAM_PackmuleCacheDisk") {
		t.Error("a build box without cache_disk must not include cache-disk boot steps")
	}
	p := cfg.Pools[0]
	b := *p.Buildbox
	b.CacheDisk = 30 * config.GiB
	p.Buildbox = &b
	script, _ := ProvisionScript(&p)
	for _, want := range []string{"PARAM_PackmuleCacheDisk", `d="$cache_mnt/builder"`, `mount --bind "$d" /home/builder/packmule`} {
		if !strings.Contains(script, want) {
			t.Errorf("cache_disk build box script lacks %q", want)
		}
	}
	f := filepath.Join(t.TempDir(), "build.sh")
	os.WriteFile(f, []byte(script), 0o600)
	if out, err := exec.Command("bash", "-n", f).CombinedOutput(); err != nil {
		t.Errorf("script has a syntax error: %s", out)
	}
	sets, err := CloneSets(&p, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(sets, `.additionalDisks = [{"name":"build-1","format":true,"fsType":"ext4"}]`) || !slices.Contains(sets, `.param.PackmuleCacheDisk = "build-1"`) {
		t.Fatalf("build box clone sets = %v", sets)
	}
}
