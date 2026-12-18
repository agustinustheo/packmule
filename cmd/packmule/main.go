// Command packmule manages Incus and Lima VMs that serve as GitHub Actions
// runners and as build boxes for remote builds.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/fleet"
	"github.com/agustinustheo/packmule/internal/github"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/incus"
	"github.com/agustinustheo/packmule/internal/lima"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
)

// version is set at build time with -ldflags "-X main.version=...".
// Without it, a binary from `go install ...@vX.Y.Z` reports its module version.
var version = "dev"

func init() {
	if version != "dev" {
		return
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	}
}

const usage = `packmule runs GitHub Actions runners and build boxes in Incus (Linux) or Lima VMs.

Usage:
  packmule [--config FILE] <command> [arguments]

Set up:
  init       Write a starting config file
  doctor     Check Incus/Lima, virtualization, keys, GitHub access and the config
  disable-sharing  Open a macOS profile to disable Handoff, Universal Control and AirDrop
  service    Install or remove the agent as a login service (install, uninstall, status)

Run the pools:
  up           Create and start VMs until each pool has what the config asks for
  agent        Keep the pools right forever: scale with the job queue and the host load
  coordinator  Run the HTTP coordinator for opt-in coordinated runner pools
  scale        Change the number of VMs or slots: packmule scale build=3 runner=2x4 runner=auto
  down         Stop the VMs of all or some pools and keep them stopped
  destroy      Delete the VMs and base images of all or some pools

Use them:
  run        Run a command in a build box on a snapshot of this checkout
  status     Show pools, VMs, slots and whether the host takes work
  targets    Print the build boxes of this host for the config of another machine
  key        Print the public SSH key that this machine uses for build boxes
  shell      Open a shell in a VM
  logs       Show the GitHub runner log of a VM slot
  version    Print the packmule version

The config is read from $PACKMULE_CONFIG or ~/.config/packmule/packmule.yaml.
`

func main() {
	code, err := run(os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "packmule: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

type app struct {
	configPath string
	stdout     io.Writer
	stderr     io.Writer
}

func run(args []string, stdout, stderr io.Writer) (int, error) {
	a := &app{configPath: config.DefaultPath(), stdout: stdout, stderr: stderr}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "--config" || args[0] == "-c":
			if len(args) < 2 {
				return 2, errors.New("--config needs a file")
			}
			a.configPath = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--config="):
			a.configPath = strings.TrimPrefix(args[0], "--config=")
			args = args[1:]
		case args[0] == "-h" || args[0] == "--help":
			fmt.Fprint(stdout, usage)
			return 0, nil
		case args[0] == "--version":
			fmt.Fprintln(stdout, version)
			return 0, nil
		default:
			return 2, fmt.Errorf("unknown option %s. See `packmule --help`", args[0])
		}
	}
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2, nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help":
		fmt.Fprint(stdout, usage)
		return 0, nil
	case "version":
		fmt.Fprintln(stdout, version)
		return 0, nil
	case "init":
		return a.cmdInit(rest)
	case "disable-sharing":
		return a.cmdDisableSharing(ctx, rest)
	case "doctor":
		return a.cmdDoctor(ctx, rest)
	case "up":
		return a.cmdUp(ctx, rest)
	case "agent":
		return a.cmdAgent(ctx, rest)
	case "coordinator":
		return a.cmdCoordinator(ctx, rest)
	case "status":
		return a.cmdStatus(ctx, rest)
	case "scale":
		return a.cmdScale(ctx, rest)
	case "down":
		return a.cmdDown(ctx, rest)
	case "destroy":
		return a.cmdDestroy(ctx, rest)
	case "run":
		return a.cmdRun(ctx, rest)
	case "targets":
		return a.cmdTargets(ctx, rest)
	case "key":
		return a.cmdKey(rest)
	case "shell":
		return a.cmdShell(ctx, rest)
	case "logs":
		return a.cmdLogs(ctx, rest)
	case "service":
		return a.cmdService(ctx, rest)
	default:
		return 2, fmt.Errorf("unknown command %q. See `packmule --help`", cmd)
	}
}

func (a *app) load() (*config.Config, error) {
	return config.Load(a.configPath)
}

func (a *app) loadWithState() (*config.Config, *state.Store, error) {
	cfg, err := a.load()
	if err != nil {
		return nil, nil, err
	}
	st, err := state.Open(cfg.Host.StateDir)
	if err != nil {
		return nil, nil, err
	}
	return cfg, st, nil
}

func newFlags(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: packmule %s\n", synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// parseFlags parses subcommand flags. When ok is false, the caller returns code.
func parseFlags(fs *flag.FlagSet, args []string) (ok bool, code int) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return false, 0
		}
		return false, 2
	}
	return true, 0
}

// vmDriverFor returns the configured VM driver.
func vmDriverFor(cfg *config.Config, logw io.Writer) vm.Driver {
	if cfg.IsIncus() {
		return incusFor(cfg, logw)
	}
	return limactlFor(cfg, logw)
}

// incusFor returns the Incus driver for a config.
func incusFor(cfg *config.Config, logw io.Writer) *incus.Driver {
	return &incus.Driver{
		Socket:       cfg.Incus.Socket,
		Project:      cfg.Incus.Project,
		StoragePool:  cfg.Incus.StoragePool,
		Network:      cfg.Incus.Network,
		StateDir:     cfg.Host.StateDir,
		Owner:        cfg.FleetOwner(),
		StartTimeout: cfg.Incus.StartTimeout.D(),
		Log:          logw,
	}
}

// limactlFor returns the Lima driver for a config.
func limactlFor(cfg *config.Config, logw io.Writer) *lima.Limactl {
	return &lima.Limactl{
		Path:         cfg.Lima.Limactl,
		Home:         cfg.Lima.Home,
		StateDir:     cfg.Host.StateDir,
		Owner:        cfg.FleetOwner(),
		StartTimeout: cfg.Lima.StartTimeout.D().String(),
		Log:          logw,
	}
}

func githubFor(cfg *config.Config) *github.Client {
	return &github.Client{
		BaseURL: cfg.GitHub.APIURL,
		Token:   github.TokenSource(cfg.GitHub.TokenEnv, cfg.GitHub.TokenCommand),
	}
}

func (a *app) manager(cfg *config.Config, st *state.Store, logger *log.Logger, vmLog io.Writer) *fleet.Manager {
	m := &fleet.Manager{
		Cfg:     cfg,
		VM:      vmDriverFor(cfg, vmLog),
		Store:   st,
		Sampler: &hostload.System{},
		Log:     logger,
	}
	if cfg.HasRunnerPools() {
		m.GH = githubFor(cfg)
	}
	return m
}
