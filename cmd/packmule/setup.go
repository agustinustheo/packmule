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
	"sync"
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
	if *backend == config.BackendIncus && runtime.GOOS != "linux" {
		return 2, fmt.Errorf("--backend incus works only on Linux; use lima on %s", runtime.GOOS)
	}
	if *backend != config.BackendIncus && *backend != config.BackendLima {
		return 2, fmt.Errorf("--backend must be incus or lima, not %q", *backend)
	}
	if _, err := os.Stat(a.configPath); err == nil && !*force {
		return 1, fmt.Errorf("%s exists. Pass --force to replace it", a.configPath)
	}
	host, _ := os.Hostname()
	data := map[string]any{
		"ID": rand.Text(), "Host": strings.SplitN(host, ".", 2)[0],
		"Mac": runtime.GOOS == "darwin", "Incus": *backend == config.BackendIncus,
		"CPUs": max(2, runtime.NumCPU()/2), "Memory": "6GiB", "Repo": *repo,
	}
	var b strings.Builder
	if err := initTemplate.Execute(&b, data); err != nil {
		return 1, err
	}
	if _, err := config.Parse([]byte(b.String())); err != nil {
		return 1, fmt.Errorf("the starting config is not valid: %w", err)
	}
	if err := state.WriteAtomic(a.configPath, []byte(b.String()), 0o644); err != nil {
		return 1, err
	}
	fmt.Fprintf(a.stdout, "Wrote %s.\nNext: check it, run `packmule doctor`, then `packmule up`.\n", a.configPath)
	return 0, nil
}

type check struct {
	ok, warn bool
	message  string
}

func (a *app) cmdDoctor(ctx context.Context, args []string) (int, error) {
	fs := newFlags("doctor", "doctor")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	var checks []check
	add := func(ok bool, f string, v ...any) { checks = append(checks, check{ok: ok, message: fmt.Sprintf(f, v...)}) }
	warn := func(f string, v ...any) { checks = append(checks, check{ok: true, warn: true, message: fmt.Sprintf(f, v...)}) }

	cfg, cfgErr := a.load()
	add(cfgErr == nil, "config %s: %s", a.configPath, errText(cfgErr, "valid"))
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
		if p, err := exec.LookPath("incus"); err != nil {
			add(false, "incus CLI: not found on PATH (%v). Install the incus client CLI so packmule can run guest commands", err)
		} else {
			add(true, "incus CLI: %s", p)
		}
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
				desc := info.StorageDriver
				if info.StorageSource != "" {
					desc += " (" + info.StorageSource + ")"
				}
				if info.StorageTotal > 0 {
					desc += fmt.Sprintf(", %s free of %s", config.HumanBytes(info.StorageFree), config.HumanBytes(info.StorageTotal))
				}
				add(true, "Incus storage pool %s: %s", info.StoragePool, desc)
				if info.StorageDriver == "dir" {
					warn("Incus storage pool %s uses the dir driver (full copies on clone). Use lvm thin, zfs, or btrfs on a real block device for instant copy-on-write VM clones", info.StoragePool)
				}
				if isLoopStorageSource(info.StorageSource) {
					warn("Incus storage pool %s is backed by a loop image file (%s). Running VMs pause or hit I/O errors if the pool fills up, and loop-backed btrfs adds write overhead on slow SSDs; prefer a dedicated partition, LVM thin pool, or ZFS pool", info.StoragePool, info.StorageSource)
				}
				if cfg != nil && info.StorageTotal > 0 {
					var maxFootprint int64
					for _, p := range cfg.Pools {
						maxFootprint += int64(p.Disk+p.CacheDiskSize()) * int64(p.VMs.Max)
					}
					if maxFootprint > 0 && info.StorageTotal < maxFootprint {
						warn("Incus storage pool %s has %s total (%s free), less than the %s configured across pool disks and cache volumes: thin-provisioned VMs can hit ENOSPC under heavy builds", info.StoragePool, config.HumanBytes(info.StorageTotal), config.HumanBytes(info.StorageFree), config.HumanBytes(maxFootprint))
					} else if maxFootprint > 0 && info.StorageFree < int64(10*config.GiB) {
						warn("Incus storage pool %s has only %s free of %s", info.StoragePool, config.HumanBytes(info.StorageFree), config.HumanBytes(info.StorageTotal))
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
			lc, storagePath = limactlFor(cfg, io.Discard), cfg.Lima.Home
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
		arch := lima.QEMUArch(runtime.GOARCH)
		if useIncus {
			_, err := os.Stat("/dev/kvm")
			add(err == nil, "KVM: %s", errText(err, "/dev/kvm present"))
			if incusInfo == nil {
				if _, err := exec.LookPath("qemu-system-" + arch); err != nil {
					warn("QEMU: qemu-system-%s not on PATH (ignore if using upstream Zabbly Incus packages under /opt/incus)", arch)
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
			if _, err := exec.LookPath("qemu-system-" + arch); err != nil {
				add(false, "QEMU: qemu-system-%s is missing. Install the qemu-system package", arch)
			} else {
				add(true, "QEMU: found")
				if lima.QEMUBalloonSupported() {
					add(true, "QEMU memory reclaim: virtio-balloon free-page-reporting supported")
				} else {
					warn("QEMU memory reclaim: qemu-system-%s does not report virtio-balloon free-page-reporting (needs QEMU 5.1+)", arch)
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
			// A process keeps the groups it started with. Doctor runs in a
			// new login, so check the manager that starts the agent service.
			if _, serr := os.Stat(unitPath); serr == nil && useIncus && runtime.GOOS == "linux" {
				if h := incus.NewAccessProbe(incusFor(cfg, io.Discard).SocketPath()).ManagerHint(ctx); h != "" {
					add(false, "agent service: %s", h)
				}
			}
		}
	}

	// Run host load sampling and VM listing in parallel.
	var (
		load    hostload.Load
		loadErr error
		insts   []vm.Instance
		listErr error
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() { defer wg.Done(); load, loadErr = (&hostload.System{}).Sample(ctx, nil) }()
	go func() { defer wg.Done(); insts, listErr = drv.List(ctx) }()
	wg.Wait()

	if loadErr != nil {
		add(false, "host load: %v", loadErr)
	} else if v := hostload.Decide(load, cfg.Host); v.Allow {
		add(true, "host load: takes new work (CPU %.0f%%, %s free)", load.CPUPercent, config.Size(load.MemAvailable))
	} else {
		warn("host load: takes no new work now: %s", v.Reason)
	}
	if useIncus {
		proj := cfg.Incus.Project
		if incusInfo != nil && incusInfo.Project != "" {
			proj = incusInfo.Project
		}
		add(listErr == nil, "Incus VMs (project %s): %s", proj, errText(listErr, "ready"))
	} else {
		add(listErr == nil, "Lima home %s: %s", cfg.Lima.Home, errText(listErr, "ready"))
		if listErr != nil {
			sshFailed()
		}
	}
	if listErr == nil && st != nil {
		for _, lb := range fleet.CheckLeftoverBases(cfg, st, drv, insts) {
			warn("pool %s: leftover base image VM %s (%s). Start the agent or run `packmule up` to clean it up", lb.Pool, lb.VM, lb.Reason)
		}
	}
	running, ownedPIDs, anyVMIP := map[string]bool{}, map[int]bool{}, false
	for _, in := range insts {
		running[in.Name] = in.Status == vm.StatusRunning
		if in.DriverPID > 0 {
			ownedPIDs[in.DriverPID] = true
		}
		anyVMIP = anyVMIP || in.Address != ""
	}
	if useIncus && incusInfo != nil && incusInfo.Network != "" {
		checkIncusUFW(ctx, incusInfo.Network, anyVMIP, warn)
	}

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

	var gh = githubFor(cfg)
	poolChecks := make([][]check, len(cfg.Pools))
	poolSSH := make([]bool, len(cfg.Pools))
	var coordChecks []check
	for i := range cfg.Pools {
		p := &cfg.Pools[i]
		wg.Add(1)
		go func(i int, p config.Pool) {
			defer wg.Done()
			var local []check
			addL := func(ok bool, f string, v ...any) { local = append(local, check{ok: ok, message: fmt.Sprintf(f, v...)}) }
			if p.Kind == config.KindBuildbox {
				if ip := net.ParseIP(p.Buildbox.Listen); useIncus && ip != nil && ip.IsLoopback() {
					addL(true, "pool %s: build boxes use the Incus bridge directly for local SSH", p.Name)
				} else {
					for n := 1; n <= p.VMs.Max; n++ {
						if running[vmspec.VMName(p.Name, n)] {
							continue
						}
						addr := net.JoinHostPort(p.Buildbox.Listen, strconv.Itoa(vmspec.BuilderPort(&p, n)))
						l, err := net.Listen("tcp", addr)
						if err != nil {
							addL(false, "pool %s: port %s is taken by another program: %v", p.Name, addr, err)
							continue
						}
						l.Close()
					}
					addL(true, "pool %s: build box ports from %d are free or in use by its VMs", p.Name, p.Buildbox.Port)
				}
			}
			if p.Kind == config.KindRunner {
				for _, repo := range p.Runner.QueueRepos() {
					r, err := gh.Repo(ctx, repo)
					if err != nil {
						addL(false, "pool %s: cannot read %s from GitHub: %v", p.Name, repo, err)
						poolSSH[i] = true
						continue
					}
					if !r.Private && !p.Runner.AllowPublicRepos {
						addL(false, "pool %s: %s is public. packmule starts no runners for it unless runner.allow_public_repos is true", p.Name, repo)
					} else {
						addL(true, "pool %s: %s is reachable (private: %v)", p.Name, repo, r.Private)
					}
				}
				if _, err := gh.ListRunners(ctx, p.Runner.Scope()); err != nil {
					addL(false, "pool %s: cannot list runners of %s. The token needs admin rights on the repository or organization: %v", p.Name, p.Runner.Scope(), err)
					poolSSH[i] = true
				} else {
					addL(true, "pool %s: the token may manage runners of %s", p.Name, p.Runner.Scope())
				}
			}
			poolChecks[i] = local
		}(i, *p)
	}
	if cfg.HasCoordinatedPools() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cc := coordinatorFor(cfg)
			if err := cc.Healthz(ctx); err != nil {
				coordChecks = append(coordChecks, check{ok: false, message: fmt.Sprintf("coordinator %s: unreachable: %v", cfg.Coordinator.URL, err)})
			} else if _, err := cc.Status(ctx); err != nil {
				coordChecks = append(coordChecks, check{ok: false, message: fmt.Sprintf("coordinator %s: agent auth failed: %v", cfg.Coordinator.URL, err)})
			} else {
				coordChecks = append(coordChecks, check{ok: true, message: fmt.Sprintf("coordinator %s: reachable and agent token accepted", cfg.Coordinator.URL)})
			}
		}()
	}
	wg.Wait()
	for i := range poolChecks {
		checks = append(checks, poolChecks[i]...)
		if poolSSH[i] {
			sshFailed()
		}
	}
	diskChecks(cfg, storagePath, ownedPIDs, add, warn)
	checks = append(checks, coordChecks...)
	return a.printChecks(checks)
}

func sshHint(goos string, getenv func(string) string, cfg *config.Config) string {
	if goos != "darwin" || (getenv("SSH_CONNECTION") == "" && getenv("SSH_TTY") == "") {
		return ""
	}
	tokenCmd := "`gh auth token`"
	if cfg != nil && len(cfg.GitHub.TokenCommand) > 0 && strings.Join(cfg.GitHub.TokenCommand, " ") != "gh auth token" {
		tokenCmd = "github.token_command"
	}
	return "this is an SSH session: its PATH and locked login keychain differ from the agent's. " +
		"The agent uses the PATH from its launchd job (~/Library/LaunchAgents/run.packmule.agent.plist) " +
		"and runs " + tokenCmd + " in the login session, where the keychain is unlocked. " +
		"Run doctor in a login session on the Mac, or run `security unlock-keychain` and set PATH as in that plist first"
}

func memoryChecks(cfg *config.Config, load hostload.Load, others []hostload.OtherVM, add func(bool, string, ...any), warn func(string, ...any)) {
	var most, largest, other int64
	for _, p := range cfg.Pools {
		most += int64(p.Memory) * int64(p.VMs.Max)
		largest = max(largest, int64(p.Memory))
	}
	if b := int64(cfg.Host.MaxVMMemory); b > 0 {
		most = min(most, b)
	}
	for _, o := range others {
		other += o.RSS
		fix := ""
		if o.Manager == "incus" {
			fix = fmt.Sprintf(" Cap it with `incus config set %s limits.memory=5GiB`, or move its jobs into a packmule pool.", o.Name)
		} else if o.Manager == "lxd" {
			fix = fmt.Sprintf(" Cap it with `lxc config set %s limits.memory=5GiB`, or move its jobs into a packmule pool.", o.Name)
		}
		warn("memory: other VM %s (pid %d) uses %s. packmule counts it only through the available memory.%s", o.Name, o.PID, config.HumanBytes(o.RSS), fix)
	}
	reserve := int64(cfg.Host.ReserveMemory)
	if load.MemTotal <= 0 {
		return
	}
	if most+other+reserve > load.MemTotal {
		msg := fmt.Sprintf("memory: packmule VMs may take up to %s, other VMs use %s and the reserve is %s: more than the %s of this host.",
			config.HumanBytes(most), config.HumanBytes(other), config.HumanBytes(reserve), config.HumanBytes(load.MemTotal))
		if fit := (load.MemTotal - other - reserve) / int64(config.GiB) * int64(config.GiB); fit >= largest && largest > 0 {
			warn("%s Set host.max_vm_memory to at most %s, or lower vms.max or memory", msg, config.HumanBytes(fit))
		} else {
			warn("%s Not even the largest VM (%s) fits: lower the pools' memory, the reserve or the other VMs' memory", msg, config.HumanBytes(largest))
		}
		return
	}
	add(true, "memory: up to %s of packmule VMs, %s of other VMs and the %s reserve fit in the %s of this host", config.HumanBytes(most), config.HumanBytes(other), config.HumanBytes(reserve), config.HumanBytes(load.MemTotal))
}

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
	hostLimaHome, hostPriority := cfg.Lima.Home, priority
	if cfg.IsIncus() {
		hostLimaHome, hostPriority = "", "normal"
	}
	findings := diskio.Host{LimaHome: hostLimaHome, StoragePath: storagePath, OwnedPIDs: ownedPIDs, Priority: hostPriority}.Check()
	for _, f := range findings {
		warn("disk: %s. Fix:\n        %s", f.Message, strings.ReplaceAll(f.Fix, "\n", "\n        "))
	}
	if len(findings) == 0 && runtime.GOOS == "linux" {
		add(true, "disk: the host settings let the disk caps and priority work")
	}
}

func isLoopStorageSource(src string) bool {
	src = strings.TrimSpace(src)
	return src != "" && (strings.HasPrefix(src, "/var/lib/incus/disks/") || strings.HasSuffix(src, ".img"))
}

func checkIncusUFW(ctx context.Context, bridge string, anyVMHasIP bool, warn func(string, ...any)) {
	if runtime.GOOS != "linux" || bridge == "" {
		return
	}
	const ufwFix = "sudo ufw allow in on %[1]s to any port 67 proto udp && sudo ufw route allow in on %[1]s && sudo ufw route allow out on %[1]s"
	if confBytes, err := os.ReadFile("/etc/ufw/ufw.conf"); err == nil && ufwEnabled(string(confBytes)) {
		if userRules, err := os.ReadFile("/etc/ufw/user.rules"); err == nil {
			combined := string(userRules)
			if before, err := os.ReadFile("/etc/ufw/before.rules"); err == nil {
				combined += "\n" + string(before)
			}
			if ufwBlocksBridge(string(confBytes), combined, bridge) {
				warn("firewall (UFW): UFW is active and does not allow DHCP and routing on %[1]s (VMs may get no IP or internet). Allow it with:\n        "+ufwFix, bridge)
			}
			return
		}
		if out, err := exec.CommandContext(ctx, "sudo", "-n", "ufw", "status").Output(); err == nil {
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
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "ENABLED" {
			enabled = strings.EqualFold(strings.Trim(strings.TrimSpace(v), `"'`), "yes")
		}
	}
	return enabled
}

func ufwBlocksBridge(ufwConf, rules, bridge string) bool {
	if bridge == "" || !ufwEnabled(ufwConf) || strings.TrimSpace(rules) == "" {
		return false
	}
	hasIn, hasRoute := false, false
	for _, raw := range strings.Split(rules, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' || !strings.Contains(line, bridge) {
			continue
		}
		upper := strings.ToUpper(line)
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
