// Package config reads and checks packmule.yaml.
package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	KindRunner   = "runner"
	KindBuildbox = "buildbox"

	RecycleSlot = "slot"
	RecycleVM   = "vm"

	ScaleDownStop   = "stop"
	ScaleDownDelete = "delete"

	EgressInternet = "internet"
	EgressOpen     = "open"

	BackendLima  = "lima"
	BackendIncus = "incus"
)

// hostOS is runtime.GOOS; tests override it to verify cross-OS validation.
var hostOS = runtime.GOOS

// Config is the whole packmule.yaml file.
type Config struct {
	ID          string      `yaml:"id"`
	Host        Host        `yaml:"host"`
	Lima        Lima        `yaml:"lima"`
	Incus       Incus       `yaml:"incus"`
	GitHub      GitHub      `yaml:"github"`
	Coordinator Coordinator `yaml:"coordinator"`
	Pools       []Pool      `yaml:"pools"`
	Remote      Remote      `yaml:"remote"`

	Path  string `yaml:"-"`
	Owner string `yaml:"-"`
}

// Host describes this machine and when it accepts new work.
type Host struct {
	Name               string   `yaml:"name"`
	Backend            string   `yaml:"backend"`
	Preference         int      `yaml:"preference"`
	ReserveMemory      Size     `yaml:"reserve_memory"`
	MinAvailableMemory Size     `yaml:"min_available_memory"`
	MaxMemoryPSI       float64  `yaml:"max_memory_psi"`
	MaxVMMemory        Size     `yaml:"max_vm_memory"`
	MaxCPUPercent      float64  `yaml:"max_cpu_percent"`
	IdleSeconds        int      `yaml:"idle_seconds"`
	StopVMsWhenBusy    bool     `yaml:"stop_vms_when_busy"`
	AWDLOffWhileBusy   bool     `yaml:"awdl_off_while_busy"`
	Interval           Duration `yaml:"interval"`
	StateDir           string   `yaml:"state_dir"`
	DiskIO             DiskIO   `yaml:"disk_io"`
}

// DiskIO caps the disk use of one VM. 0 leaves a value without a cap.
type DiskIO struct {
	ReadBandwidth  Size   `yaml:"read_bandwidth"`
	WriteBandwidth Size   `yaml:"write_bandwidth"`
	ReadIOPS       int    `yaml:"read_iops"`
	WriteIOPS      int    `yaml:"write_iops"`
	Priority       string `yaml:"priority"`
}

func (d DiskIO) Capped() bool {
	return d.ReadBandwidth > 0 || d.WriteBandwidth > 0 || d.ReadIOPS > 0 || d.WriteIOPS > 0
}

// DiskIOOverride replaces individual host.disk_io fields (0 included).
type DiskIOOverride struct {
	ReadBandwidth  *Size  `yaml:"read_bandwidth"`
	WriteBandwidth *Size  `yaml:"write_bandwidth"`
	ReadIOPS       *int   `yaml:"read_iops"`
	WriteIOPS      *int   `yaml:"write_iops"`
	Priority       string `yaml:"priority"`
}

// PoolDiskIO returns the effective disk limits for pool p.
func (c *Config) PoolDiskIO(p *Pool) DiskIO {
	d := c.Host.DiskIO
	if o := p.DiskIO; o != nil {
		if o.ReadBandwidth != nil {
			d.ReadBandwidth = *o.ReadBandwidth
		}
		if o.WriteBandwidth != nil {
			d.WriteBandwidth = *o.WriteBandwidth
		}
		if o.ReadIOPS != nil {
			d.ReadIOPS = *o.ReadIOPS
		}
		if o.WriteIOPS != nil {
			d.WriteIOPS = *o.WriteIOPS
		}
		if o.Priority != "" {
			d.Priority = o.Priority
		}
	}
	if d.Priority == "" {
		d.Priority = "normal"
	}
	return d
}

// DiskLimits reports whether any pool caps disk I/O and the strictest priority.
func (c *Config) DiskLimits() (capped bool, priority string) {
	rank := map[string]int{"normal": 0, "idle": 1, "low": 2}
	priority = "normal"
	for i := range c.Pools {
		d := c.PoolDiskIO(&c.Pools[i])
		capped = capped || d.Capped()
		if rank[d.Priority] > rank[priority] {
			priority = d.Priority
		}
	}
	return capped, priority
}

// Lima settings shared by all pools.
type Lima struct {
	Home         string   `yaml:"-"`
	Owner        string   `yaml:"-"`
	Limactl      string   `yaml:"limactl"`
	Template     string   `yaml:"template"`
	VMType       string   `yaml:"vm_type"`
	DNS          []string `yaml:"dns"`
	StartTimeout Duration `yaml:"start_timeout"`
}

// Incus settings shared by all pools when host.backend is "incus".
type Incus struct {
	Socket       string   `yaml:"socket"`
	Project      string   `yaml:"project"`
	StoragePool  string   `yaml:"storage_pool"`
	Network      string   `yaml:"network"`
	Image        string   `yaml:"image"`
	DNS          []string `yaml:"dns"`
	StartTimeout Duration `yaml:"start_timeout"`
}

// GitHub API access.
type GitHub struct {
	APIURL       string   `yaml:"api_url"`
	TokenEnv     string   `yaml:"token_env"`
	TokenCommand []string `yaml:"token_command"`
}

// Coordinator configures opt-in coordinated runner pools on this host.
type Coordinator struct {
	URL          string   `yaml:"url"`
	TokenEnv     string   `yaml:"token_env"`
	TokenCommand []string `yaml:"token_command"`
}

type VMRange struct {
	Min int `yaml:"min"`
	Max int `yaml:"max"`
}

// Pool is a group of identical VMs with one job.
type Pool struct {
	Name            string          `yaml:"name"`
	Kind            string          `yaml:"kind"`
	VMs             VMRange         `yaml:"vms"`
	Slots           int             `yaml:"slots"`
	SlotsWhenActive int             `yaml:"slots_when_active"`
	MinVMsWhenIdle  *int            `yaml:"min_vms_when_idle"`
	CPUs            int             `yaml:"cpus"`
	Memory          Size            `yaml:"memory"`
	Disk            Size            `yaml:"disk"`
	Template        string          `yaml:"template"`
	Egress          string          `yaml:"egress"`
	Packages        []string        `yaml:"packages"`
	Docker          bool            `yaml:"docker"`
	Provision       string          `yaml:"provision"`
	IdleTimeout     Duration        `yaml:"idle_timeout"`
	ScaleDown       string          `yaml:"scale_down"`
	DiskIO          *DiskIOOverride `yaml:"disk_io"`
	Runner          *RunnerSpec     `yaml:"runner"`
	Buildbox        *BuildboxSpec   `yaml:"buildbox"`
}

type RunnerSpec struct {
	Repo             string    `yaml:"repo"`
	Org              string    `yaml:"org"`
	Repos            []string  `yaml:"repos"`
	Labels           []string  `yaml:"labels"`
	Group            int       `yaml:"group"`
	Version          string    `yaml:"version"`
	Recycle          string    `yaml:"recycle"`
	Sudo             bool      `yaml:"sudo"`
	KeepCache        bool      `yaml:"keep_cache"`
	CacheDisk        Size      `yaml:"cache_disk"`
	AllowPublicRepos bool      `yaml:"allow_public_repos"`
	Coordinated      bool      `yaml:"coordinated"`
	Warm             *WarmSpec `yaml:"warm"`
}

type WarmSpec struct {
	Repo   string   `yaml:"repo"`
	Files  []string `yaml:"files"`
	Script string   `yaml:"script"`
}

func (r *RunnerSpec) WarmRepo() string {
	if r == nil || r.Warm == nil {
		return ""
	}
	if r.Warm.Repo != "" {
		return r.Warm.Repo
	}
	return r.Repo
}

type BuildboxSpec struct {
	Listen         string   `yaml:"listen"`
	Port           int      `yaml:"port"`
	AuthorizedKeys []string `yaml:"authorized_keys"`
	JobMemory      Size     `yaml:"job_memory"`
	CacheDisk      Size     `yaml:"cache_disk"`
}

func (p *Pool) CacheDiskSize() Size {
	switch {
	case p == nil:
		return 0
	case p.Kind == KindRunner && p.Runner != nil:
		return p.Runner.CacheDisk
	case p.Kind == KindBuildbox && p.Buildbox != nil:
		return p.Buildbox.CacheDisk
	}
	return 0
}

func (p *Pool) MinVMs(userActive bool) int {
	if p.MinVMsWhenIdle != nil && !userActive {
		return *p.MinVMsWhenIdle
	}
	return p.VMs.Min
}

type Remote struct {
	Targets   []Target `yaml:"targets"`
	Local     *bool    `yaml:"local"`
	Fallback  string   `yaml:"fallback"`
	Timeout   Duration `yaml:"timeout"`
	KeepLocal []string `yaml:"keep_local"`
}

type Target struct {
	Name    string `yaml:"name"`
	Host    string `yaml:"host"`
	Address string `yaml:"address"`
	User    string `yaml:"user"`
	Key     string `yaml:"key"`
	HostKey string `yaml:"host_key"`
}

var (
	poolName          = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	hostName          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,30}$`)
	nonHostChar       = regexp.MustCompile(`[^a-z0-9-]`)
	repoName          = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	ownerName         = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	labelName         = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	versionNum        = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	templateRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	incusImageRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*$`)
	incusShortImageRe = regexp.MustCompile(`^[a-z]+-[a-z0-9.]+$`)
	incusNameRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	packageRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9+.:=~-]*$`)
)

func validIncusImage(s string) bool {
	if !incusImageRe.MatchString(s) || strings.Contains(s, "..") || strings.HasSuffix(s, "/") || strings.HasSuffix(s, ":") {
		return false
	}
	if alias, ok := strings.CutPrefix(s, "local:"); ok {
		return alias != "" && !strings.HasPrefix(alias, "/")
	}
	if alias, ok := strings.CutPrefix(s, "images:"); ok {
		return strings.HasSuffix(alias, "/cloud") && strings.Count(alias, "/") >= 2
	}
	if strings.Contains(s, "/") {
		return strings.HasSuffix(s, "/cloud") && strings.Count(s, "/") >= 2
	}
	return s != "ubuntu-lts" && incusShortImageRe.MatchString(s)
}

// DefaultPath is where packmule looks for its config.
func DefaultPath() string {
	if p := os.Getenv("PACKMULE_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(xdgHome("XDG_CONFIG_HOME", ".config"), "packmule", "packmule.yaml")
}

func xdgHome(env string, fallback ...string) string {
	if d := os.Getenv(env); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(append([]string{home}, fallback...)...)
}

// Load reads, fills in defaults and checks a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no config at %s. Run `packmule init` to write one, or pass --config", path)
		}
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if cfg.Path, err = filepath.EvalSymlinks(absolute); err != nil {
		return nil, err
	}
	root := cfg.Host.StateDir
	if !filepath.IsAbs(root) {
		root = filepath.Join(filepath.Dir(cfg.Path), root)
	}
	root = filepath.Clean(root)
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(cfg.Path + "\x00" + root + "\x00" + cfg.ID))
	cfg.Owner = fmt.Sprintf("%x", sum)
	cfg.Lima.Owner = cfg.Owner
	short := cfg.Owner[:16]
	cfg.Host.StateDir = filepath.Join(root, short)
	cfg.Lima.Home = filepath.Join(home, ".packmule", short)
	return cfg, nil
}

// Parse reads a config from YAML, fills in defaults and checks it.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// GuestArch is the CPU architecture of VMs on this host, in GitHub runner terms.
func GuestArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "x64"
}

func (c *Config) applyDefaults() {
	if c.Host.Name == "" {
		h, _ := os.Hostname()
		h = strings.Trim(nonHostChar.ReplaceAllString(strings.ToLower(strings.SplitN(h, ".", 2)[0]), "-"), "-")
		if len(h) > 31 {
			h = h[:31]
		}
		if h == "" {
			h = "host"
		}
		c.Host.Name = h
	}
	defStr(&c.Host.Backend, BackendLima)
	if c.Host.ReserveMemory == 0 {
		c.Host.ReserveMemory = 2 * GiB
	}
	if c.Host.MaxCPUPercent == 0 {
		c.Host.MaxCPUPercent = 75
	}
	if c.Host.Interval == 0 {
		c.Host.Interval = Duration(15 * time.Second)
	}
	if c.Host.StateDir == "" {
		c.Host.StateDir = filepath.Join(xdgHome("XDG_STATE_HOME", ".local", "state"), "packmule")
	}
	c.Host.StateDir = ExpandHome(c.Host.StateDir)
	defStr(&c.Lima.Limactl, "limactl")
	defStr(&c.Lima.Template, "ubuntu-24.04")
	if len(c.Lima.DNS) == 0 {
		c.Lima.DNS = []string{"1.1.1.1", "8.8.8.8"}
	}
	if c.Lima.StartTimeout == 0 {
		c.Lima.StartTimeout = Duration(30 * time.Minute)
	}
	defStr(&c.Incus.Project, "default")
	defStr(&c.Incus.Image, "ubuntu-24.04")
	if len(c.Incus.DNS) == 0 {
		c.Incus.DNS = []string{"1.1.1.1", "8.8.8.8"}
	}
	if c.Incus.StartTimeout == 0 {
		c.Incus.StartTimeout = Duration(30 * time.Minute)
	}
	c.Incus.Socket = ExpandHome(c.Incus.Socket)
	defStr(&c.GitHub.APIURL, "https://api.github.com")
	c.GitHub.APIURL = strings.TrimRight(c.GitHub.APIURL, "/")
	defStr(&c.GitHub.TokenEnv, "GITHUB_TOKEN")
	if len(c.GitHub.TokenCommand) == 0 {
		c.GitHub.TokenCommand = []string{"gh", "auth", "token"}
	}
	c.Coordinator.URL = strings.TrimRight(strings.TrimSpace(c.Coordinator.URL), "/")
	defStr(&c.Coordinator.TokenEnv, "PACKMULE_COORDINATOR_AGENT_TOKEN")

	defTmpl := c.Lima.Template
	if c.IsIncus() {
		defTmpl = c.Incus.Image
	}
	for i := range c.Pools {
		p := &c.Pools[i]
		defInt(&p.Slots, 1)
		defInt(&p.CPUs, 2)
		if p.Memory == 0 {
			p.Memory = 4 * GiB
		}
		if p.Disk == 0 {
			p.Disk = 40 * GiB
		}
		defStr(&p.Template, defTmpl)
		defStr(&p.Egress, EgressInternet)
		if p.IdleTimeout == 0 {
			p.IdleTimeout = Duration(10 * time.Minute)
		}
		defStr(&p.ScaleDown, ScaleDownStop)
		if p.Kind == KindRunner && p.Runner != nil {
			defInt(&p.Runner.Group, 1)
			defStr(&p.Runner.Version, "latest")
			defStr(&p.Runner.Recycle, RecycleSlot)
			p.Runner.Labels = withDefaultLabels(p.Runner.Labels)
		}
		if p.Kind == KindBuildbox {
			if p.Buildbox == nil {
				p.Buildbox = &BuildboxSpec{}
			}
			defStr(&p.Buildbox.Listen, "127.0.0.1")
			defInt(&p.Buildbox.Port, 2222)
		}
	}
	if c.Remote.Local == nil {
		t := true
		c.Remote.Local = &t
	}
	defStr(&c.Remote.Fallback, "fail")
	if c.Remote.Timeout == 0 {
		c.Remote.Timeout = Duration(10 * time.Minute)
	}
	for i := range c.Remote.Targets {
		t := &c.Remote.Targets[i]
		defStr(&t.User, "builder")
		defStr(&t.Name, t.Address)
	}
}

func defStr(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

func defInt(dst *int, v int) {
	if *dst == 0 {
		*dst = v
	}
}

func withDefaultLabels(labels []string) []string {
	have := map[string]bool{}
	for _, l := range labels {
		have[strings.ToLower(l)] = true
	}
	var out []string
	for _, l := range []string{"self-hosted", "linux", GuestArch()} {
		if !have[l] {
			out = append(out, l)
		}
	}
	return append(out, labels...)
}

type checker struct{ errs []string }

func (ck *checker) add(cond bool, format string, args ...any) {
	if cond {
		ck.errs = append(ck.errs, fmt.Sprintf(format, args...))
	}
}

func (ck *checker) checkDNS(prefix string, ips []string) {
	for _, d := range ips {
		ck.add(net.ParseIP(d) == nil, "%s entry %q is not an IP address", prefix, d)
	}
}

func (ck *checker) checkDiskIO(where string, d DiskIO, isIncus bool) {
	ck.add(d.ReadIOPS < 0 || d.WriteIOPS < 0, "%s: read_iops and write_iops must not be negative", where)
	if isIncus {
		ck.add(d.ReadBandwidth > 0 && d.ReadIOPS > 0, "%s: Incus supports either read_bandwidth or read_iops, not both; prefer read_bandwidth", where)
		ck.add(d.WriteBandwidth > 0 && d.WriteIOPS > 0, "%s: Incus supports either write_bandwidth or write_iops, not both; prefer write_bandwidth", where)
	}
	ck.add(d.Priority != "" && d.Priority != "normal" && d.Priority != "low" && d.Priority != "idle", "%s: priority must be normal, low or idle, not %q", where, d.Priority)
	ck.add(d.Priority != "" && d.Priority != "normal" && hostOS != "linux", "%s: priority works only on Linux; remove it on %s", where, hostOS)
}

// Validate checks the config and names every problem it finds.
func (c *Config) Validate() error {
	var ck checker
	ck.add(!hostName.MatchString(c.Host.Name), "host.name %q must be letters, digits and dashes, at most 31 characters", c.Host.Name)
	switch c.Host.Backend {
	case BackendLima:
	case BackendIncus:
		ck.add(hostOS != "linux", "host.backend %q works only on Linux; use %q on %s", c.Host.Backend, BackendLima, hostOS)
	default:
		ck.add(true, "host.backend must be %s or %s, not %q", BackendIncus, BackendLima, c.Host.Backend)
	}
	ck.add(c.Host.MaxCPUPercent < 0 || c.Host.MaxCPUPercent > 100, "host.max_cpu_percent must be between 0 and 100")
	ck.add(math.IsNaN(c.Host.MaxMemoryPSI) || math.IsInf(c.Host.MaxMemoryPSI, 0) || c.Host.MaxMemoryPSI < 0 || c.Host.MaxMemoryPSI > 100, "host.max_memory_psi must be between 0 and 100")
	ck.add(c.Host.MinAvailableMemory > 0 && c.Host.MinAvailableMemory < c.Host.ReserveMemory, "host.min_available_memory must be at least host.reserve_memory")
	ck.add(c.Host.IdleSeconds < 0, "host.idle_seconds must not be negative")
	ck.add(c.Host.IdleSeconds > 0 && hostOS != "darwin", "host.idle_seconds works only on macOS; set it to 0 on %s", hostOS)
	ck.add(c.Host.AWDLOffWhileBusy && hostOS != "darwin", "host.awdl_off_while_busy works only on macOS; remove it on %s", hostOS)
	ck.add(c.Host.Interval.D() < 5*time.Second, "host.interval must be at least 5s")
	ck.checkDiskIO("host.disk_io", c.Host.DiskIO, c.IsIncus())

	ck.add(!templateRe.MatchString(c.Lima.Template), "lima.template %q is not a Lima template name such as ubuntu-24.04", c.Lima.Template)
	ck.add(c.Lima.VMType != "" && c.Lima.VMType != "vz" && c.Lima.VMType != "qemu" && c.Lima.VMType != "krunkit", "lima.vm_type must be vz, qemu, krunkit or empty, not %q", c.Lima.VMType)
	ck.checkDNS("lima.dns", c.Lima.DNS)

	ck.add(!incusNameRe.MatchString(c.Incus.Project), "incus.project %q is not a valid Incus project name", c.Incus.Project)
	ck.add(c.Incus.StoragePool != "" && !incusNameRe.MatchString(c.Incus.StoragePool), "incus.storage_pool %q is not a valid Incus storage pool name", c.Incus.StoragePool)
	ck.add(c.Incus.Network != "" && !incusNameRe.MatchString(c.Incus.Network), "incus.network %q is not a valid Incus network name", c.Incus.Network)
	ck.add(!validIncusImage(c.Incus.Image), "incus.image %q is not a valid Incus image name such as ubuntu-24.04 or images:ubuntu/24.04/cloud", c.Incus.Image)
	ck.checkDNS("incus.dns", c.Incus.DNS)

	if c.Coordinator.URL != "" {
		u, err := url.Parse(c.Coordinator.URL)
		ck.add(err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "",
			"coordinator.url %q must be an http:// or https:// URL with a host", c.Coordinator.URL)
	}

	seen, cachePrefixes, ports := map[string]bool{}, map[string]string{}, map[string]string{}
	for i := range c.Pools {
		p := &c.Pools[i]
		where := fmt.Sprintf("pools[%d]", i)
		if p.Name != "" {
			where = fmt.Sprintf("pool %q", p.Name)
		}
		ck.add(!poolName.MatchString(p.Name), "%s: name must start with a letter and use only lowercase letters and digits, at most 16", where)
		ck.add(seen[p.Name], "%s: two pools have this name", where)
		seen[p.Name] = true
		ck.add(p.VMs.Min < 0 || p.VMs.Max < p.VMs.Min, "%s: vms.min must be 0 or more and vms.max at least vms.min", where)
		ck.add(p.VMs.Max > 50, "%s: vms.max above 50 is not supported", where)
		ck.add(p.Slots < 1 || p.Slots > 32, "%s: slots must be between 1 and 32", where)
		if p.DiskIO != nil {
			eff := c.PoolDiskIO(p)
			// Validate pool overrides; only check Incus conflicts if the override touched a limit.
			ck.checkDiskIO(where+": disk_io", eff, c.IsIncus())
		}
		ck.add(p.SlotsWhenActive < 0 || p.SlotsWhenActive > p.Slots, "%s: slots_when_active must be between 0 and slots", where)
		if n := p.MinVMsWhenIdle; n != nil {
			ck.add(*n < 0 || *n > p.VMs.Max, "%s: min_vms_when_idle must be between 0 and vms.max", where)
			ck.add(c.Host.IdleSeconds <= 0, "%s: min_vms_when_idle needs host.idle_seconds, which tells packmule whether the owner uses the host", where)
		}
		ck.add(p.CPUs < 1, "%s: cpus must be at least 1", where)
		ck.add(p.Memory < 1*GiB, "%s: memory must be at least 1GiB", where)
		ck.add(c.Host.MaxVMMemory > 0 && p.Memory > c.Host.MaxVMMemory, "%s: memory %s is more than host.max_vm_memory %s, so its VMs could never start", where, p.Memory, c.Host.MaxVMMemory)
		ck.add(p.Disk < 10*GiB, "%s: disk must be at least 10GiB", where)
		if c.IsIncus() {
			ck.add(!validIncusImage(p.Template), "%s: template %q is not a valid Incus image name", where, p.Template)
		} else {
			ck.add(!templateRe.MatchString(p.Template), "%s: template %q is not a Lima template name", where, p.Template)
		}
		ck.add(p.Egress != EgressInternet && p.Egress != EgressOpen, "%s: egress must be internet or open", where)
		ck.add(p.ScaleDown != ScaleDownStop && p.ScaleDown != ScaleDownDelete, "%s: scale_down must be stop or delete", where)
		for _, pkg := range p.Packages {
			ck.add(!packageRe.MatchString(pkg), "%s: package %q is not a valid package name", where, pkg)
		}
		if p.Name != "" && p.CacheDiskSize() > 0 {
			pfx := CacheDiskPrefix(p.Name)
			ck.add(cachePrefixes[pfx] != "" && cachePrefixes[pfx] != p.Name, "%s: cache disk prefix %q collides with pool %q", where, pfx, cachePrefixes[pfx])
			cachePrefixes[pfx] = p.Name
		}
		c.validatePoolKind(&ck, where, p, ports)
	}

	ck.add(c.Remote.Fallback != "fail" && c.Remote.Fallback != "local", "remote.fallback must be fail or local")
	for i, g := range c.Remote.KeepLocal {
		ck.add(strings.TrimPrefix(g, "!") == "" || strings.ContainsAny(g, "\n\x00"), "remote.keep_local[%d]: %q is not a glob", i, g)
	}
	targetNames := map[string]bool{}
	for i, t := range c.Remote.Targets {
		ck.add(targetNames[t.Name], "duplicate remote target name %q", t.Name)
		targetNames[t.Name] = true
		host, port, err := net.SplitHostPort(t.Address)
		n, portErr := strconv.ParseUint(port, 10, 16)
		ck.add(err != nil || host == "" || portErr != nil || n == 0, "remote.targets[%d]: address %q must be host:port", i, t.Address)
		ck.add(t.HostKey == "", "remote.targets[%d]: host_key is required; copy it from `packmule targets` on that host", i)
		ck.add(t.Host != "" && !hostName.MatchString(t.Host), "remote.targets[%d]: host %q must be letters, digits and dashes", i, t.Host)
	}
	if len(ck.errs) > 0 {
		sort.Strings(ck.errs)
		return errors.New("config is not valid:\n  - " + strings.Join(ck.errs, "\n  - "))
	}
	return nil
}

func (c *Config) validatePoolKind(ck *checker, where string, p *Pool, ports map[string]string) {
	switch p.Kind {
	case KindRunner:
		ck.add(p.Buildbox != nil, "%s: a runner pool must not have a buildbox section", where)
		if p.Runner == nil {
			ck.add(true, "%s: a runner pool needs a runner section with repo or org", where)
			return
		}
		r := p.Runner
		ck.add((r.Repo == "") == (r.Org == ""), "%s: runner needs exactly one of repo or org", where)
		ck.add(r.Repo != "" && !repoName.MatchString(r.Repo), "%s: runner.repo %q must be owner/name", where, r.Repo)
		ck.add(r.Org != "" && !ownerName.MatchString(r.Org), "%s: runner.org %q is not a GitHub organization name", where, r.Org)
		ck.add(r.Org != "" && len(r.Repos) == 0, "%s: runner.repos must list the repositories whose jobs this pool serves", where)
		ck.add(r.Repo != "" && len(r.Repos) > 0, "%s: runner.repos is only for org pools", where)
		for _, rp := range r.Repos {
			full := rp
			if !strings.Contains(rp, "/") {
				full = r.Org + "/" + rp
			}
			ck.add(!repoName.MatchString(full), "%s: runner.repos entry %q is not a repository name", where, rp)
		}
		for _, l := range r.Labels {
			ck.add(!labelName.MatchString(l), "%s: label %q may use only letters, digits and _.:-", where, l)
		}
		ck.add(len(r.Labels) > 100, "%s: GitHub allows at most 100 labels", where)
		ck.add(r.Version != "latest" && !versionNum.MatchString(r.Version), "%s: runner.version must be latest or a version such as 2.330.0", where)
		ck.add(r.Recycle != RecycleSlot && r.Recycle != RecycleVM, "%s: runner.recycle must be slot or vm", where)
		ck.add(r.Recycle == RecycleVM && p.Slots != 1, "%s: runner.recycle vm throws the VM away after each job, so slots must be 1", where)
		ck.add(r.Group < 1, "%s: runner.group must be a runner group ID, 1 is the default group", where)
		ck.add(r.Coordinated && c.Coordinator.URL == "", "%s: runner.coordinated requires coordinator.url", where)
		if r.CacheDisk > 0 {
			ck.add(r.CacheDisk < 1*GiB, "%s: runner.cache_disk must be at least 1GiB", where)
			ck.add(!r.KeepCache && !p.Docker, "%s: runner.cache_disk needs runner.keep_cache or docker", where)
			ck.add(r.Recycle == RecycleVM, "%s: runner.cache_disk keeps caches across VM replacements and cannot be used with runner.recycle vm", where)
			ck.add(r.AllowPublicRepos, "%s: runner.cache_disk keeps caches across jobs and cannot be used with runner.allow_public_repos", where)
		}
		if w := r.Warm; w != nil {
			ck.add(!r.KeepCache, "%s: runner.warm fills the kept caches and needs runner.keep_cache", where)
			ck.add(r.Recycle == RecycleVM, "%s: runner.warm cannot be used with runner.recycle vm: each job gets a new VM with cold caches", where)
			ck.add(!r.Coordinated, "%s: runner.warm needs runner.coordinated: true, so that the coordinator sends jobs to warm slots first", where)
			ck.add(strings.TrimSpace(w.Script) == "", "%s: runner.warm.script must not be empty", where)
			ck.add(w.Repo != "" && !repoName.MatchString(w.Repo), "%s: runner.warm.repo %q must be owner/name", where, w.Repo)
			ck.add(r.WarmRepo() == "", "%s: runner.warm.repo is required for org pools", where)
			ck.add(len(w.Files) > 20, "%s: runner.warm.files lists more than 20 files", where)
			for _, f := range w.Files {
				ck.add(!ValidRelPath(f), "%s: runner.warm.files entry %q must be a relative path in the repository", where, f)
			}
		}
	case KindBuildbox:
		ck.add(p.Runner != nil, "%s: a buildbox pool must not have a runner section", where)
		b := p.Buildbox
		if ip := net.ParseIP(b.Listen); ip == nil {
			ck.add(true, "%s: buildbox.listen %q must be an IP address", where, b.Listen)
		} else if c.IsIncus() {
			ck.add(ip.IsUnspecified(), "%s: buildbox.listen %q cannot be a wildcard address with host.backend incus; use 127.0.0.1 for local-only access or a specific host LAN/Tailscale IP", where, b.Listen)
			ck.add(!ip.IsUnspecified() && !ip.IsLoopback() && ip.To4() == nil, "%s: buildbox.listen %q must be an IPv4 address (or ::1 for local-only access) with host.backend incus; Incus NAT proxy forwarding uses IPv4", where, b.Listen)
		}
		ck.add(b.Port < 1024 || b.Port+p.VMs.Max > 65535, "%s: buildbox.port must leave room for one port per VM between 1024 and 65535", where)
		for n := 0; n < max(p.VMs.Max, 1); n++ {
			key := b.Listen + ":" + strconv.Itoa(b.Port+n)
			ck.add(ports[key] != "" && ports[key] != p.Name, "%s: port %s is also used by pool %q", where, key, ports[key])
			ports[key] = p.Name
		}
		if b.JobMemory > 0 {
			ck.add(b.JobMemory < 64*MiB, "%s: buildbox.job_memory must be at least 64MiB", where)
			ck.add(b.JobMemory > p.Memory, "%s: buildbox.job_memory %s is more than pool memory %s", where, b.JobMemory, p.Memory)
		}
		ck.add(b.CacheDisk > 0 && b.CacheDisk < 1*GiB, "%s: buildbox.cache_disk must be at least 1GiB", where)
	default:
		ck.add(true, "%s: kind must be runner or buildbox, not %q", where, p.Kind)
	}
}

func (c *Config) Backend() string {
	if c.Host.Backend == "" {
		return BackendLima
	}
	return c.Host.Backend
}

func (c *Config) IsIncus() bool { return c.Backend() == BackendIncus }

func (c *Config) FleetOwner() string {
	if c.Owner != "" {
		return c.Owner
	}
	return c.Lima.Owner
}

func (c *Config) StartTimeout() time.Duration {
	if c.IsIncus() {
		return c.Incus.StartTimeout.D()
	}
	return c.Lima.StartTimeout.D()
}

func (c *Config) Pool(name string) (*Pool, bool) {
	for i := range c.Pools {
		if c.Pools[i].Name == name {
			return &c.Pools[i], true
		}
	}
	return nil, false
}

func (c *Config) HasRunnerPools() bool {
	for i := range c.Pools {
		if c.Pools[i].Kind == KindRunner {
			return true
		}
	}
	return false
}

func (c *Config) HasCoordinatedPools() bool {
	for i := range c.Pools {
		if c.Pools[i].IsCoordinatedRunner() {
			return true
		}
	}
	return false
}

func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

func (r *RunnerSpec) Scope() string {
	if r.Org != "" {
		return "orgs/" + r.Org
	}
	return "repos/" + r.Repo
}

func (r *RunnerSpec) QueueRepos() []string {
	if r.Repo != "" {
		return []string{r.Repo}
	}
	out := make([]string, 0, len(r.Repos))
	for _, rp := range r.Repos {
		if !strings.Contains(rp, "/") {
			rp = r.Org + "/" + rp
		}
		out = append(out, rp)
	}
	return out
}

func (p *Pool) IsCoordinatedRunner() bool {
	return p.Kind == KindRunner && p.Runner != nil && p.Runner.Coordinated
}

func (h Host) JobMemoryFloor() Size {
	if h.MinAvailableMemory > 0 {
		return h.MinAvailableMemory
	}
	return h.ReserveMemory
}

func (h Host) EffectiveMaxMemoryPSI() float64 {
	if h.MaxMemoryPSI > 0 {
		return h.MaxMemoryPSI
	}
	return 10
}

func (h Host) ReclaimThreshold() Size { return h.JobMemoryFloor() + 1*GiB }

func (c *Config) HasIOPSCaps() bool {
	if len(c.Pools) == 0 {
		return c.Host.DiskIO.ReadIOPS > 0 || c.Host.DiskIO.WriteIOPS > 0
	}
	for i := range c.Pools {
		d := c.PoolDiskIO(&c.Pools[i])
		if d.ReadIOPS > 0 || d.WriteIOPS > 0 {
			return true
		}
	}
	return false
}

func ValidHostName(s string) bool  { return hostName.MatchString(s) }
func ValidPoolName(s string) bool  { return poolName.MatchString(s) }
func ValidRepoName(s string) bool  { return repoName.MatchString(s) }
func ValidLabelName(s string) bool { return labelName.MatchString(s) }

// ValidRelPath reports whether f is a clean relative path without traversal.
func ValidRelPath(f string) bool {
	if f == "" || strings.HasPrefix(f, "/") || strings.ContainsAny(f, "\\\x00\n") {
		return false
	}
	for _, part := range strings.Split(f, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// CacheDiskPrefix returns a <=9-char prefix so "<prefix><n>" stays within
// Lima 2.0-2.2's 16-byte "lima-" + name ext4 label limit.
func CacheDiskPrefix(pool string) string {
	if len(pool) <= 8 {
		return pool + "-"
	}
	sum := sha256.Sum256([]byte(pool))
	return fmt.Sprintf("d-%x-", sum[:3])
}
