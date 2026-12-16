package config

import (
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
    runner: {repo: acme/app, labels: [corral, GPU]}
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
	want := []string{"self-hosted", "linux", GuestArch(), "corral", "GPU"}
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
