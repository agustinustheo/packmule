package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/template"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/diskio"
	"github.com/agustinustheo/packmule/internal/fleet"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/incus"
	"github.com/agustinustheo/packmule/internal/lima"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

var initTemplate = template.Must(template.New("init").Parse(`# packmule config. Reference: https://docs.packmule.run/config
id: "{{.ID}}"  # Keep this ID to keep managing the same VMs.
host:
  # name: {{.Host}}          # goes into runner names; defaults to the host name
{{- if .Incus}}
  backend: incus             # primary Linux backend; use lima to run Lima instead
{{- end}}
  reserve_memory: 3GiB       # no new work while less memory than this is free
  max_cpu_percent: 75        # no new work while the host is busier than this outside packmule VMs
{{- if .Mac}}
  idle_seconds: 600          # no new work until nobody touched this Mac for 10 minutes
  stop_vms_when_busy: true   # stop idle VMs while the owner uses the Mac
{{- end}}

{{- if .Incus}}

incus:
  image: ubuntu-24.04
{{- else}}

lima:
  template: ubuntu-24.04
{{- end}}

pools:
  # Build boxes: run any command on a snapshot of your checkout with
  # ` + "`packmule run -- <command>`" + `.
  - name: build
    kind: buildbox
    vms: {min: 1, max: 2}
    slots: 2                 # jobs at the same time in one VM
    cpus: {{.CPUs}}
    memory: {{.Memory}}
    disk: 60GiB
    packages: [build-essential, python3, unzip]
    buildbox:
      listen: 127.0.0.1      # use a LAN or Tailscale address to share with other machines
      port: 2222
      # authorized_keys: [~/.ssh/laptop-packmule.pub]
    # provision: |
    #   su - builder -c 'curl -fsSL https://raw.githubusercontent.com/nvm-sh/nvm/v0.40.3/install.sh | bash'
{{if .Repo}}
  # GitHub Actions runners. Jobs with runs-on: [self-hosted, packmule] land here.
  - name: runner
    kind: runner
    vms: {min: 0, max: 2}
    slots: 2
    cpus: {{.CPUs}}
    memory: {{.Memory}}
    disk: 60GiB
    docker: true
    packages: [build-essential, python3, unzip, zip, xz-utils]
    idle_timeout: 15m
    runner:
      repo: {{.Repo}}
      labels: [packmule]
      recycle: slot          # use vm with slots: 1 to get a fresh VM for every job
{{- else}}
  # GitHub Actions runners. Fill in the repository and uncomment this pool.
  # - name: runner
  #   kind: runner
  #   vms: {min: 0, max: 2}
  #   slots: 2
  #   cpus: {{.CPUs}}
  #   memory: {{.Memory}}
  #   disk: 60GiB
  #   docker: true
  #   runner:
  #     repo: owner/name
  #     labels: [packmule]
{{- end}}

# Build boxes on other machines. Get the entries with ` + "`packmule targets`" + ` there.
# remote:
#   targets: []
#   fallback: fail           # or local: run here when no build box is free
`))

func defaultInitBackend(goos string) string {
	if goos == "linux" {
		return config.BackendIncus
	}
	return config.BackendLima
}

func (a *app) cmdInit(args []string) (int, error) {
	fs := newFlags("init", "init [--force] [--repo owner/name] [--backend incus|lima]")
	force := fs.Bool("force", false, "replace the config and start a separate fleet, leaving old VMs in place")
	repo := fs.String("repo", "", "GitHub repository for a runner pool")
	backend := fs.String("backend", defaultInitBackend(runtime.GOOS), "VM backend: incus (default on Linux) or lima (macOS, or secondary on Linux)")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	switch *backend {
	case config.BackendIncus:
		if runtime.GOOS != "linux" {
			return 2, fmt.Errorf("--backend incus works only on Linux; use lima on %s", runtime.GOOS)
		}
	case config.BackendLima:
	default:
		return 2, fmt.Errorf("--backend must be incus or lima, not %q", *backend)
	}
	if _, err := os.Stat(a.configPath); err == nil && !*force {
		return 1, fmt.Errorf("%s exists. Pass --force to replace it", a.configPath)
	}
	host, _ := os.Hostname()
	cpus := max(2, runtime.NumCPU()/2)
	data := map[string]any{
		"ID":     rand.Text(),
		"Host":   strings.SplitN(host, ".", 2)[0],
		"Mac":    runtime.GOOS == "darwin",
		"Incus":  *backend == config.BackendIncus,
		"CPUs":   cpus,
		"Memory": "6GiB",
		"Repo":   *repo,
	}
	var b strings.Builder
	if err := initTemplate.Execute(&b, data); err != nil {
		return 1, err
	}
	if _, err := config.Parse([]byte(b.String())); err != nil {
		return 1, fmt.Errorf("the starting config is not valid: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(a.configPath), 0o755); err != nil {
		return 1, err
	}
	if err := os.WriteFile(a.configPath, []byte(b.String()), 0o644); err != nil {
		return 1, err
	}
	fmt.Fprintf(a.stdout, "Wrote %s.\nNext: check it, run `packmule doctor`, then `packmule up`.\n", a.configPath)
	return 0, nil
}

type check struct {
	ok      bool
	warn    bool
	message string
}

func (a *app) cmdDoctor(ctx context.Context, args []string) (int, error) {
	fs := newFlags("doctor", "doctor")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	var checks []check
	add := func(ok bool, format string, v ...any) {
		checks = append(checks, check{ok: ok, message: fmt.Sprintf(format, v...)})
	}
	warn := func(format string, v ...any) {
		checks = append(checks, check{ok: true, warn: true, message: fmt.Sprintf(format, v...)})
	}

	cfg, cfgErr := a.load()
	add(cfgErr == nil, "config %s: %s", a.configPath, errText(cfgErr, "valid"))
	// A check that fails because doctor runs over SSH on a Mac gets the
	// hint once, after the first such failure.
	hint := sshHint(runtime.GOOS, os.Getenv, cfg)
	sshFailed := func() {
		if hint != "" {
			warn("%s", hint)
			hint = ""
		}
	}
	useIncus := (cfg != nil && cfg.IsIncus()) || (cfg == nil && runtime.GOOS == "linux")
	var (
		drv         vm.Driver
		incusInfo   *incus.ServerInfo
		storagePath string
	)
	if useIncus {
		incusDrv := &incus.Driver{}
		if cfg != nil {
			incusDrv = incusFor(cfg, io.Discard)
		}
		drv = incusDrv
		info, err := incusDrv.Inspect(ctx)
		if err != nil {
			add(false, "Incus: %v", err)
		} else {
			incusInfo = info
			if lima.MajorVersion(info.Version) < 6 {
				add(false, "Incus: version %s is too old. packmule needs Incus 6.0 or newer", info.Version)
			} else {
				add(true, "Incus: version %s (project %s)", info.Version, info.Project)
			}
			if info.QEMUAvailable {
				add(true, "Incus VM driver: qemu available")
			} else {
				add(false, "Incus VM driver: qemu is not active in incusd. Install qemu-system and OVMF/AAVMF (or the upstream Zabbly Incus package) and restart incusd")
			}
			if info.StoragePool == "" {
				add(false, "Incus storage pool: none found. Run `sudo incus admin init` or set incus.storage_pool")
			} else {
				if filepath.IsAbs(info.StorageSource) {
					storagePath = info.StorageSource
				}
				poolDesc := info.StorageDriver
				if info.StorageSource != "" {
					poolDesc += " (" + info.StorageSource + ")"
				}
				if info.StorageTotal > 0 {
					poolDesc += fmt.Sprintf(", %s free of %s", sizeText(info.StorageFree), sizeText(info.StorageTotal))
				}
				add(true, "Incus storage pool %s: %s", info.StoragePool, poolDesc)
				if info.StorageDriver == "dir" {
					warn("Incus storage pool %s uses the dir driver (full copies on clone). Use lvm thin, zfs, or btrfs on a real block device for instant copy-on-write VM clones", info.StoragePool)
				}
				if isLoopStorageSource(info.StorageSource) {
					warn("Incus storage pool %s is backed by a loop image file (%s). Running VMs pause or hit I/O errors if the pool fills up, and loop-backed btrfs adds write overhead on slow SSDs; prefer a dedicated partition, LVM thin pool, or ZFS pool", info.StoragePool, info.StorageSource)
				}
				if cfg != nil && info.StorageTotal > 0 {
					var maxFootprint int64
					for _, p := range cfg.Pools {
						maxFootprint += int64(p.Disk) * int64(p.VMs.Max)
						if p.Kind == config.KindRunner && p.Runner != nil && p.Runner.CacheDisk > 0 {
							maxFootprint += int64(p.Runner.CacheDisk) * int64(p.VMs.Max)
						}
					}
					if maxFootprint > 0 && info.StorageTotal < maxFootprint {
						warn("Incus storage pool %s has %s total (%s free), less than the %s configured across pool disks and cache volumes: thin-provisioned VMs can hit ENOSPC under heavy builds", info.StoragePool, sizeText(info.StorageTotal), sizeText(info.StorageFree), sizeText(maxFootprint))
					} else if maxFootprint > 0 && info.StorageFree < int64(10*config.GiB) {
						warn("Incus storage pool %s has only %s free of %s", info.StoragePool, sizeText(info.StorageFree), sizeText(info.StorageTotal))
					}
				}
			}
			if info.Network == "" {
				add(false, "Incus network: none found. Run `sudo incus admin init` or set incus.network")
			} else {
				add(true, "Incus network %s: %s", info.Network, info.NetworkSubnet)
			}
		}
	} else {
		lc := &lima.Limactl{Path: "limactl"}
		if cfg != nil {
			lc = limactlFor(cfg, io.Discard)
			storagePath = cfg.Lima.Home
		}
		drv = lc
		ver, err := lc.Version(ctx)
		switch {
		case err != nil:
			add(false, "Lima: %v", err)
			sshFailed()
		case lima.MajorVersion(ver) < 2:
			add(false, "Lima: version %s is too old. packmule needs Lima 2.0 or newer", ver)
		default:
			add(true, "Lima: version %s", ver)
		}
	}
	for _, tool := range []string{"ssh", "ssh-keygen", "git"} {
		_, err := exec.LookPath(tool)
		add(err == nil, "%s: %s", tool, errText(err, "found"))
	}
	if runtime.GOOS == "linux" {
		if useIncus {
			_, err := os.Stat("/dev/kvm")
			add(err == nil, "KVM: %s", errText(err, "/dev/kvm present"))
			if incusInfo == nil {
				// Could not inspect incusd; check host QEMU/OVMF as a fallback hint.
				if _, err := exec.LookPath("qemu-system-" + qemuArch()); err != nil {
					warn("QEMU: qemu-system-%s not on PATH (ignore if using upstream Zabbly Incus packages under /opt/incus)", qemuArch())
				}
			}
		} else {
			f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
			if err == nil {
				f.Close()
			}
			add(err == nil, "KVM: %s", errText(err, "/dev/kvm is usable"))
			if err != nil {
				warn("add yourself to the kvm group (`sudo usermod -aG kvm $USER`) and log in again")
			}
			if _, err := exec.LookPath("qemu-system-" + qemuArch()); err != nil {
				add(false, "QEMU: qemu-system-%s is missing. Install the qemu-system package", qemuArch())
			} else {
				add(true, "QEMU: found")
				if lima.QEMUBalloonSupported() {
					add(true, "QEMU memory reclaim: virtio-balloon free-page-reporting supported")
				} else {
					warn("QEMU memory reclaim: qemu-system-%s does not report virtio-balloon free-page-reporting (needs QEMU 5.1+)", qemuArch())
				}
			}
		}
	}
	if cfg == nil {
		return a.printChecks(checks)
	}

	st, err := state.Open(cfg.Host.StateDir)
	add(err == nil, "state directory %s: %s", cfg.Host.StateDir, errText(err, "usable"))
	if err == nil {
		_, kerr := st.ClientKey()
		add(kerr == nil, "client SSH key: %s", errText(kerr, "ready"))
		if st.AgentRunning() {
			add(true, "agent: running")
		} else {
			warn("agent: not running. Start it with `packmule agent` or `packmule service install`")
		}
	}
	if home, herr := os.UserHomeDir(); herr == nil {
		if unitPath, uerr := serviceUnitPath(home, runtime.GOOS); uerr == nil {
			exe, _ := os.Executable()
			checkServicePath(unitPath, runtime.GOOS, runtime.GOARCH, cfg, exe, exec.LookPath, os.Stat, add, warn)
		}
	}

	load, err := (&hostload.System{}).Sample(ctx, nil)
	if err != nil {
		add(false, "host load: %v", err)
	} else {
		v := hostload.Decide(load, cfg.Host)
		if v.Allow {
			add(true, "host load: takes new work (CPU %.0f%%, %s free)", load.CPUPercent, config.Size(load.MemAvailable))
		} else {
			warn("host load: takes no new work now: %s", v.Reason)
		}
	}

	insts, err := drv.List(ctx)
	if useIncus {
		proj := cfg.Incus.Project
		if incusInfo != nil && incusInfo.Project != "" {
			proj = incusInfo.Project
		}
		add(err == nil, "Incus VMs (project %s): %s", proj, errText(err, "ready"))
	} else {
		add(err == nil, "Lima home %s: %s", cfg.Lima.Home, errText(err, "ready"))
		if err != nil {
			sshFailed()
		}
	}
	if err == nil && st != nil {
		for _, lb := range fleet.CheckLeftoverBases(cfg, st, drv, insts) {
			warn("pool %s: leftover base image VM %s (%s). Start the agent or run `packmule up` to clean it up", lb.Pool, lb.VM, lb.Reason)
		}
	}
	running := map[string]bool{}
	ownedPIDs := map[int]bool{}
	anyVMIP := false
	for _, in := range insts {
		running[in.Name] = in.Status == vm.StatusRunning
		if in.DriverPID > 0 {
			ownedPIDs[in.DriverPID] = true
		}
		if in.Address != "" {
			anyVMIP = true
		}
	}
	if useIncus && incusInfo != nil && incusInfo.Network != "" {
		checkIncusUFW(ctx, incusInfo.Network, anyVMIP, warn)
	}

	// The minimum VMs that do not run yet must fit; running ones already
	// take their memory out of what is available.
	var need config.Size
	for _, p := range cfg.Pools {
		runs := 0
		for n := 1; n <= p.VMs.Max; n++ {
			if running[vmspec.VMName(p.Name, n)] {
				runs++
			}
		}
		need += p.Memory * config.Size(max(0, p.VMs.Min-runs))
	}
	if need > 0 && load.MemAvailable > 0 && int64(need+cfg.Host.ReserveMemory) > load.MemAvailable {
		warn("memory: the minimum VMs that do not run yet ask for %s and the reserve is %s, but %s is available now: some of them will wait", need, cfg.Host.ReserveMemory, config.Size(load.MemAvailable))
	}
	limaHomeForScan := cfg.Lima.Home
	if useIncus {
		limaHomeForScan = ""
	}
	memoryChecks(cfg, load, hostload.OtherVMs("/proc", limaHomeForScan, ownedPIDs), add, warn)
	for i := range cfg.Pools {
		p := &cfg.Pools[i]
		if p.Kind == config.KindBuildbox {
			if ip := net.ParseIP(p.Buildbox.Listen); useIncus && ip != nil && ip.IsLoopback() {
				add(true, "pool %s: build boxes use the Incus bridge directly for local SSH", p.Name)
				continue
			}
			for n := 1; n <= p.VMs.Max; n++ {
				if running[vmspec.VMName(p.Name, n)] {
					continue
				}
				addr := net.JoinHostPort(p.Buildbox.Listen, strconv.Itoa(vmspec.BuilderPort(p, n)))
				l, err := net.Listen("tcp", addr)
				if err != nil {
					add(false, "pool %s: port %s is taken by another program: %v", p.Name, addr, err)
					continue
				}
				l.Close()
			}
			add(true, "pool %s: build box ports from %d are free or in use by its VMs", p.Name, p.Buildbox.Port)
		}
		if p.Kind == config.KindRunner {
			gh := githubFor(cfg)
			for _, repo := range p.Runner.QueueRepos() {
				r, err := gh.Repo(ctx, repo)
				if err != nil {
					add(false, "pool %s: cannot read %s from GitHub: %v", p.Name, repo, err)
					sshFailed()
					continue
				}
				if !r.Private && !p.Runner.AllowPublicRepos {
					add(false, "pool %s: %s is public. packmule starts no runners for it unless runner.allow_public_repos is true", p.Name, repo)
				} else {
					add(true, "pool %s: %s is reachable (private: %v)", p.Name, repo, r.Private)
				}
			}
			if _, err := gh.ListRunners(ctx, p.Runner.Scope()); err != nil {
				add(false, "pool %s: cannot list runners of %s. The token needs admin rights on the repository or organization: %v", p.Name, p.Runner.Scope(), err)
				sshFailed()
			} else {
				add(true, "pool %s: the token may manage runners of %s", p.Name, p.Runner.Scope())
			}
		}
	}
	diskChecks(cfg, storagePath, ownedPIDs, add, warn)
	if cfg.HasCoordinatedPools() {
		cc := coordinatorFor(cfg)
		if err := cc.Healthz(ctx); err != nil {
			add(false, "coordinator %s: unreachable: %v", cfg.Coordinator.URL, err)
		} else if _, err := cc.Status(ctx); err != nil {
			add(false, "coordinator %s: agent auth failed: %v", cfg.Coordinator.URL, err)
		} else {
			add(true, "coordinator %s: reachable and agent token accepted", cfg.Coordinator.URL)
		}
	}
	return a.printChecks(checks)
}

// sshHint says why the Lima and GitHub checks can fail over SSH on a Mac,
// though the agent works: a non-login SSH shell has a short PATH, without
// Homebrew, and the login keychain that gh keeps its token in is locked. The
// agent's launchd job sets PATH and runs in the login session.
func sshHint(goos string, getenv func(string) string, cfg *config.Config) string {
	if goos != "darwin" || (getenv("SSH_CONNECTION") == "" && getenv("SSH_TTY") == "") {
		return ""
	}
	// A custom command can hold a secret in its arguments: name it only.
	tokenCmd := "`gh auth token`"
	if cfg != nil && len(cfg.GitHub.TokenCommand) > 0 && strings.Join(cfg.GitHub.TokenCommand, " ") != "gh auth token" {
		tokenCmd = "github.token_command"
	}
	return "this is an SSH session: its PATH and locked login keychain differ from the agent's. " +
		"The agent uses the PATH from its launchd job (~/Library/LaunchAgents/run.packmule.agent.plist) " +
		"and runs " + tokenCmd + " in the login session, where the keychain is unlocked. " +
		"Run doctor in a login session on the Mac, or run `security unlock-keychain` and set PATH as in that plist first"
}

// memoryChecks warns when packmule's VMs, the other VMs of the host and the
// reserve together can take more memory than the host has.
func memoryChecks(cfg *config.Config, load hostload.Load, others []hostload.OtherVM, add func(bool, string, ...any), warn func(string, ...any)) {
	var most, largest int64
	for _, p := range cfg.Pools {
		most += int64(p.Memory) * int64(p.VMs.Max)
		largest = max(largest, int64(p.Memory))
	}
	if b := int64(cfg.Host.MaxVMMemory); b > 0 {
		most = min(most, b)
	}
	var other int64
	for _, o := range others {
		other += o.RSS
		fix := ""
		switch o.Manager {
		case "incus":
			fix = fmt.Sprintf(" Cap it with `incus config set %s limits.memory=5GiB`, or move its jobs into a packmule pool.", o.Name)
		case "lxd":
			fix = fmt.Sprintf(" Cap it with `lxc config set %s limits.memory=5GiB`, or move its jobs into a packmule pool.", o.Name)
		}
		warn("memory: other VM %s (pid %d) uses %s. packmule counts it only through the available memory.%s", o.Name, o.PID, sizeText(o.RSS), fix)
	}
	reserve := int64(cfg.Host.ReserveMemory)
	if load.MemTotal <= 0 {
		return
	}
	if most+other+reserve > load.MemTotal {
		msg := fmt.Sprintf("memory: packmule VMs may take up to %s, other VMs use %s and the reserve is %s: more than the %s of this host.",
			sizeText(most), sizeText(other), sizeText(reserve), sizeText(load.MemTotal))
		if fit := (load.MemTotal - other - reserve) / int64(config.GiB) * int64(config.GiB); fit >= largest && largest > 0 {
			warn("%s Set host.max_vm_memory to at most %s, or lower vms.max or memory", msg, sizeText(fit))
		} else {
			warn("%s Not even the largest VM (%s) fits: lower the pools' memory, the reserve or the other VMs' memory", msg, sizeText(largest))
		}
		return
	}
	add(true, "memory: up to %s of packmule VMs, %s of other VMs and the %s reserve fit in the %s of this host", sizeText(most), sizeText(other), sizeText(reserve), sizeText(load.MemTotal))
}

// diskChecks looks at the host settings that the disk caps and priority
// depend on. It runs only when the config sets them.
func diskChecks(cfg *config.Config, storagePath string, ownedPIDs map[int]bool, add func(bool, string, ...any), warn func(string, ...any)) {
	capped, priority := cfg.DiskLimits()
	if !capped && priority == "normal" {
		return
	}
	if cfg.IsIncus() && priority != "normal" {
		warn("disk caps: disk_io.priority (%s) is ignored by Incus QEMU VMs (Incus applies limits.disk.priority only to containers); set read_bandwidth and write_bandwidth instead", priority)
	}
	if cfg.HasIOPSCaps() {
		warn("disk caps: read_iops or write_iops caps are set. Small-file workloads such as pnpm install and Docker builds slow down sharply under IOPS caps; prefer read_bandwidth and write_bandwidth instead")
	}
	if capped && runtime.GOOS == "darwin" && cfg.Lima.VMType != "qemu" {
		warn("disk caps: VMs on vz have no QEMU monitor, so packmule cannot cap their disks. Set lima.vm_type: qemu; VMs made after that get the caps")
	}
	hostLimaHome := cfg.Lima.Home
	hostPriority := priority
	if cfg.IsIncus() {
		hostLimaHome = ""
		hostPriority = "normal"
	}
	findings := diskio.Host{
		LimaHome:    hostLimaHome,
		StoragePath: storagePath,
		OwnedPIDs:   ownedPIDs,
		Priority:    hostPriority,
	}.Check()
	for _, f := range findings {
		warn("disk: %s. Fix:\n        %s", f.Message, strings.ReplaceAll(f.Fix, "\n", "\n        "))
	}
	if len(findings) == 0 && runtime.GOOS == "linux" {
		add(true, "disk: the host settings let the disk caps and priority work")
	}
}

func isLoopStorageSource(src string) bool {
	src = strings.TrimSpace(src)
	if src == "" {
		return false
	}
	return strings.HasPrefix(src, "/var/lib/incus/disks/") || strings.HasSuffix(src, ".img")
}

// checkIncusUFW warns when a host firewall (UFW, firewalld, or Docker's
// FORWARD DROP policy) may block traffic on the Incus bridge.
func checkIncusUFW(ctx context.Context, bridge string, anyVMHasIP bool, warn func(string, ...any)) {
	if runtime.GOOS != "linux" || bridge == "" {
		return
	}
	const ufwFix = "sudo ufw allow in on %[1]s to any port 67 proto udp && sudo ufw route allow in on %[1]s && sudo ufw route allow out on %[1]s"
	confBytes, err := os.ReadFile("/etc/ufw/ufw.conf")
	if err == nil && ufwEnabled(string(confBytes)) {
		// /etc/ufw/user.rules holds user-added rules and is root-only (0640) on
		// Ubuntu, while before.rules may be 0644; only skip sudo fallback when
		// user.rules itself was readable.
		if userRules, uerr := os.ReadFile("/etc/ufw/user.rules"); uerr == nil {
			combined := string(userRules)
			if before, berr := os.ReadFile("/etc/ufw/before.rules"); berr == nil {
				combined += "\n" + string(before)
			}
			if ufwBlocksBridge(string(confBytes), combined, bridge) {
				warn("firewall (UFW): UFW is active and does not allow DHCP and routing on %[1]s (VMs may get no IP or internet). Allow it with:\n        "+ufwFix, bridge)
			}
			return
		}
		if out, serr := exec.CommandContext(ctx, "sudo", "-n", "ufw", "status").Output(); serr == nil {
			if ufwBlocksBridge(string(confBytes), string(out), bridge) {
				warn("firewall (UFW): UFW is active and does not allow DHCP and routing on %[1]s (VMs may get no IP or internet). Allow it with:\n        "+ufwFix, bridge)
			}
			return
		}
		if !anyVMHasIP {
			warn("firewall (UFW): UFW is active (rules need root to inspect). If VMs fail to get an IP or reach the internet, allow %[1]s with:\n        "+ufwFix, bridge)
		}
		return
	}
	// Check for other common Linux firewalls that drop bridge forwarding.
	if !anyVMHasIP {
		if _, err := os.Stat("/sys/class/net/docker0"); err == nil {
			warn("firewall (Docker): Docker is present on this host and sets the iptables FORWARD policy to DROP, which can block Incus VM internet access. If VMs lack internet, allow %[1]s in DOCKER-USER:\n        sudo iptables -I DOCKER-USER -i %[1]s -j ACCEPT && sudo iptables -I DOCKER-USER -o %[1]s -j ACCEPT", bridge)
		}
		if _, err := os.Stat("/run/firewalld/firewalld.pid"); err == nil {
			warn("firewall (firewalld): firewalld is active on this host; ensure %[1]s is in the trusted zone (`sudo firewall-cmd --zone=trusted --change-interface=%[1]s --permanent && sudo firewall-cmd --reload`)", bridge)
		}
	}
}

func ufwEnabled(ufwConf string) bool {
	enabled := false
	for _, line := range strings.Split(ufwConf, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "ENABLED" {
			enabled = strings.EqualFold(strings.Trim(strings.TrimSpace(v), `"'`), "yes")
		}
	}
	return enabled
}

// ufwBlocksBridge reports whether an active UFW configuration is missing
// either an input allow rule or a route/forward allow rule for bridge.
func ufwBlocksBridge(ufwConf, rules, bridge string) bool {
	if bridge == "" || !ufwEnabled(ufwConf) {
		return false
	}
	if strings.TrimSpace(rules) == "" {
		return false
	}
	hasIn := false
	hasRoute := false
	for _, raw := range strings.Split(rules, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, bridge) {
			continue
		}
		upper := strings.ToUpper(line)
		// Match both `ufw status` output ("ALLOW IN ... on incusbr0", "ALLOW FWD ...")
		// and `/etc/ufw/user.rules` iptables rules ("ufw-user-input -i incusbr0", "ufw-user-forward ...").
		if strings.Contains(upper, "ALLOW FWD") || strings.Contains(line, "ufw-user-forward") || strings.Contains(line, "ufw-before-forward") {
			hasRoute = true
		} else if strings.Contains(upper, "ALLOW IN") || strings.Contains(upper, " ALLOW ") || strings.Contains(line, "ufw-user-input") || strings.Contains(line, "ufw-before-input") {
			hasIn = true
		}
	}
	return !(hasIn && hasRoute)
}

func (a *app) printChecks(checks []check) (int, error) {
	failed := 0
	for _, c := range checks {
		mark := "ok  "
		if !c.ok {
			mark = "FAIL"
			failed++
		} else if c.warn {
			mark = "note"
		}
		fmt.Fprintf(a.stdout, "%s  %s\n", mark, c.message)
	}
	if failed > 0 {
		return 1, fmt.Errorf("%d checks failed", failed)
	}
	return 0, nil
}

func errText(err error, ok string) string {
	if err != nil {
		return err.Error()
	}
	return ok
}

func qemuArch() string {
	if runtime.GOARCH == "arm64" {
		return "aarch64"
	}
	return "x86_64"
}

const systemdUnit = `[Unit]
Description=packmule agent: VMs for CI runners and build boxes
After=network-online.target

[Service]
ExecStart={{.Exe}} --config {{.Config}} agent
Restart=on-failure
RestartSec=10
TimeoutStopSec=15min
# With Lima, host agents and QEMU run in this unit's cgroup (with Incus,
# incusd owns the VMs). Stop only the agent, so a restart or upgrade leaves
# running VMs intact.
KillMode=process
Environment={{.Path}}

[Install]
WantedBy=default.target
`

const launchdPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>run.packmule.agent</string>
  <key>ProgramArguments</key>
  <array>
    <string>{{.Exe}}</string>
    <string>--config</string>
    <string>{{.Config}}</string>
    <string>agent</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>{{.Path}}</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ExitTimeOut</key><integer>900</integer>
  <key>StandardOutPath</key><string>{{.Log}}</string>
  <key>StandardErrorPath</key><string>{{.Log}}</string>
</dict>
</plist>
`

func renderServiceTemplate(tmpl string, data map[string]string) (string, error) {
	var b strings.Builder
	if err := template.Must(template.New("unit").Parse(tmpl)).Execute(&b, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

func runAll(ctx context.Context, stderr io.Writer, cmds [][]string) error {
	for _, c := range cmds {
		cmd := exec.CommandContext(ctx, c[0], c[1:]...)
		cmd.Stdout, cmd.Stderr = stderr, stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s failed: %w", strings.Join(c, " "), err)
		}
	}
	return nil
}
