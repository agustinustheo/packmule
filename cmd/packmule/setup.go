package main

import (
	"context"
	"crypto/rand"
	"errors"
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
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/lima"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

var initTemplate = template.Must(template.New("init").Parse(`# packmule config. Reference: https://docs.packmule.run/config
id: "{{.ID}}"  # Keep this ID to keep managing the same VMs.
host:
  # name: {{.Host}}          # goes into runner names; defaults to the host name
  reserve_memory: 3GiB       # no new work while less memory than this is free
  max_cpu_percent: 75        # no new work while the host is busier than this outside packmule VMs
{{- if .Mac}}
  idle_seconds: 600          # no new work until nobody touched this Mac for 10 minutes
  stop_vms_when_busy: true   # stop idle VMs while the owner uses the Mac
{{- end}}

lima:
  template: ubuntu-24.04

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

func (a *app) cmdInit(args []string) (int, error) {
	fs := newFlags("init", "init [--force] [--repo owner/name]")
	force := fs.Bool("force", false, "replace the config and start a separate fleet, leaving old VMs in place")
	repo := fs.String("repo", "", "GitHub repository for a runner pool")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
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
	lc := &lima.Limactl{Path: "limactl"}
	if cfg != nil {
		lc = limactlFor(cfg, io.Discard)
	}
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
	for _, tool := range []string{"ssh", "ssh-keygen", "git"} {
		_, err := exec.LookPath(tool)
		add(err == nil, "%s: %s", tool, errText(err, "found"))
	}
	if runtime.GOOS == "linux" {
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

	insts, err := lc.List(ctx)
	add(err == nil, "Lima home %s: %s", lc.Home, errText(err, "ready"))
	if err != nil {
		sshFailed()
	}
	running := map[string]bool{}
	for _, in := range insts {
		running[in.Name] = in.Status == lima.StatusRunning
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
	memoryChecks(cfg, load, hostload.OtherVMs("/proc", cfg.Lima.Home), add, warn)
	for i := range cfg.Pools {
		p := &cfg.Pools[i]
		if p.Kind == config.KindBuildbox {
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
	diskChecks(cfg, add, warn)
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
func diskChecks(cfg *config.Config, add func(bool, string, ...any), warn func(string, ...any)) {
	capped, priority := cfg.DiskLimits()
	if !capped && priority == "normal" {
		return
	}
	if cfg.HasIOPSCaps() {
		warn("disk caps: read_iops or write_iops caps are set. Small-file workloads such as pnpm install and Docker builds slow down sharply under IOPS caps; prefer read_bandwidth and write_bandwidth instead")
	}
	if capped && runtime.GOOS == "darwin" && cfg.Lima.VMType != "qemu" {
		warn("disk caps: VMs on vz have no QEMU monitor, so packmule cannot cap their disks. Set lima.vm_type: qemu; VMs made after that get the caps")
	}
	findings := diskio.Host{LimaHome: cfg.Lima.Home, Priority: priority}.Check()
	for _, f := range findings {
		warn("disk: %s. Fix:\n        %s", f.Message, strings.ReplaceAll(f.Fix, "\n", "\n        "))
	}
	if len(findings) == 0 && runtime.GOOS == "linux" {
		add(true, "disk: the host settings let the disk caps and priority work")
	}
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
Description=packmule agent: Lima VMs for CI runners and build boxes
After=network-online.target

[Service]
ExecStart={{.Exe}} --config {{.Config}} agent
Restart=on-failure
RestartSec=10
TimeoutStopSec=15min
# The Lima host agents and QEMU of the VMs run in this unit's cgroup. Stop
# only the agent, so a restart or an upgrade leaves the VMs running: killing
# QEMU can corrupt a guest's disk.
KillMode=process
Environment=PATH={{.Path}}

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

func (a *app) cmdService(ctx context.Context, args []string) (int, error) {
	if len(args) != 1 {
		return 2, fmt.Errorf("usage: packmule service install|uninstall|status")
	}
	home, _ := os.UserHomeDir()
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	cfgPath, _ := filepath.Abs(a.configPath)
	data := map[string]string{
		"Exe": exe, "Config": cfgPath, "Path": os.Getenv("PATH"),
		"Log": filepath.Join(home, "Library", "Logs", "packmule-agent.log"),
	}
	var unitPath, body string
	var tmpl string
	switch runtime.GOOS {
	case "linux":
		unitPath = filepath.Join(home, ".config", "systemd", "user", "packmule-agent.service")
		tmpl = systemdUnit
	case "darwin":
		unitPath = filepath.Join(home, "Library", "LaunchAgents", "run.packmule.agent.plist")
		tmpl = launchdPlist
	default:
		return 1, fmt.Errorf("services are supported on Linux (systemd) and macOS (launchd), not %s", runtime.GOOS)
	}
	switch args[0] {
	case "install":
		if _, err := config.Load(a.configPath); err != nil {
			return 1, fmt.Errorf("fix the config before installing the service: %w", err)
		}
		var b strings.Builder
		if err := template.Must(template.New("unit").Parse(tmpl)).Execute(&b, data); err != nil {
			return 1, err
		}
		body = b.String()
		if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
			return 1, err
		}
		if err := os.WriteFile(unitPath, []byte(body), 0o644); err != nil {
			return 1, err
		}
		if runtime.GOOS == "linux" {
			if err := runAll(ctx, a.stderr, [][]string{
				{"systemctl", "--user", "daemon-reload"},
				{"systemctl", "--user", "enable", "--now", "packmule-agent.service"},
			}); err != nil {
				return 1, err
			}
			fmt.Fprintf(a.stdout, "Installed and started %s.\nLogs: journalctl --user -u packmule-agent -f\nTo keep it running after you log out: sudo loginctl enable-linger %s\n", unitPath, os.Getenv("USER"))
		} else {
			uid := strconv.Itoa(os.Getuid())
			_ = exec.CommandContext(ctx, "launchctl", "bootout", "gui/"+uid, unitPath).Run()
			if err := runAll(ctx, a.stderr, [][]string{{"launchctl", "bootstrap", "gui/" + uid, unitPath}}); err != nil {
				return 1, err
			}
			fmt.Fprintf(a.stdout, "Installed and started %s.\nLogs: tail -f %s\n", unitPath, data["Log"])
		}
		return 0, nil
	case "uninstall":
		if runtime.GOOS == "linux" {
			_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "packmule-agent.service").Run()
		} else {
			_ = exec.CommandContext(ctx, "launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid()), unitPath).Run()
		}
		if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 1, err
		}
		if runtime.GOOS == "linux" {
			_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		}
		fmt.Fprintf(a.stdout, "Removed the agent service. The VMs keep their state; stop them with `packmule down`.\n")
		return 0, nil
	case "status":
		if _, err := os.Stat(unitPath); err != nil {
			fmt.Fprintf(a.stdout, "The agent service is not installed (%s).\n", unitPath)
			return 0, nil
		}
		if runtime.GOOS == "linux" {
			return execPassthrough(ctx, "systemctl", []string{"--user", "status", "--no-pager", "packmule-agent.service"})
		}
		return execPassthrough(ctx, "launchctl", []string{"print", "gui/" + strconv.Itoa(os.Getuid()) + "/run.packmule.agent"})
	default:
		return 2, fmt.Errorf("usage: packmule service install|uninstall|status")
	}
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
