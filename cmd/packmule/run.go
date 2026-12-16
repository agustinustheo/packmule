package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/lima"
	"github.com/agustinustheo/packmule/internal/remoterun"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

func execPassthrough(ctx context.Context, name string, args []string) (int, error) {
	return passthrough(exec.CommandContext(ctx, name, args...))
}

func passthrough(c *exec.Cmd) (int, error) {
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// localTargets returns the running build boxes of this host.
func localTargets(ctx context.Context, cfg *config.Config, st *state.Store) ([]remoterun.Target, error) {
	var pools []*config.Pool
	for i := range cfg.Pools {
		if cfg.Pools[i].Kind == config.KindBuildbox {
			pools = append(pools, &cfg.Pools[i])
		}
	}
	if len(pools) == 0 {
		return nil, nil
	}
	key, err := st.ClientKey()
	if err != nil {
		return nil, err
	}
	insts, err := limactlFor(cfg, io.Discard).List(ctx)
	if err != nil {
		return nil, err
	}
	running := map[string]bool{}
	for _, in := range insts {
		running[in.Name] = in.Status == lima.StatusRunning
	}
	var out []remoterun.Target
	for _, p := range pools {
		_, pub, err := st.HostKey(p.Name)
		if err != nil {
			return nil, err
		}
		host := p.Buildbox.Listen
		if host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		for n := 1; n <= 50; n++ {
			name := vmspec.VMName(p.Name, n)
			if !running[name] {
				continue
			}
			out = append(out, remoterun.Target{
				Name:    name,
				Host:    host,
				Port:    vmspec.BuilderPort(p, n),
				User:    "builder",
				Key:     key,
				HostKey: pub,
			})
		}
	}
	return out, nil
}

// pickTargets keeps the targets with this name, or on the host with this name.
// hosts[i] is the host name of targets[i].
func pickTargets(targets []remoterun.Target, hosts []string, name string) []remoterun.Target {
	var only []remoterun.Target
	for i, t := range targets {
		if t.Name == name || hosts[i] != "" && hosts[i] == name {
			only = append(only, t)
		}
	}
	return only
}

func (a *app) cmdRun(ctx context.Context, args []string) (int, error) {
	fs := newFlags("run", "run [--target NAME] [--fallback local|fail] [--timeout 10m] [--staged] [--no-setup] [--] COMMAND...")
	target := fs.String("target", "", "use only the build box with this name, or the build boxes of the host with this name (remote.targets[].host)")
	fallback := fs.String("fallback", "", "local runs the command here when no build box takes it; fail does not")
	timeout := fs.Duration("timeout", 0, "how long to wait for a free build box")
	staged := fs.Bool("staged", false, "send the staged changes (the Git index) instead of the working tree, for a pre-commit hook")
	noSetup := fs.Bool("no-setup", false, "skip the dependency setup step in the build box")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	command := fs.Args()
	if len(command) == 0 {
		fs.Usage()
		return 2, nil
	}
	cfg, err := a.load()
	if err != nil {
		return 1, err
	}
	st, err := state.Open(cfg.Host.StateDir)
	if err != nil {
		return 1, err
	}
	var targets []remoterun.Target
	// hosts holds the host name of each target, which --target also accepts.
	var hosts []string
	if *cfg.Remote.Local {
		local, err := localTargets(ctx, cfg, st)
		if err != nil {
			return 1, err
		}
		targets = append(targets, local...)
		for range local {
			hosts = append(hosts, cfg.Host.Name)
		}
	}
	for _, t := range cfg.Remote.Targets {
		if t.Key == "" {
			t.Key, err = st.ClientKey()
			if err != nil {
				return 1, err
			}
		}
		host, portStr, _ := net.SplitHostPort(t.Address)
		port, _ := strconv.Atoi(portStr)
		targets = append(targets, remoterun.Target{
			Name: t.Name, Host: host, Port: port, User: t.User,
			Key: config.ExpandHome(t.Key), HostKey: t.HostKey,
		})
		hosts = append(hosts, t.Host)
	}
	if *target != "" {
		only := pickTargets(targets, hosts, *target)
		if len(only) == 0 {
			return 2, fmt.Errorf("no running build box is named %q or is on a host with that name. See `packmule status` and remote.targets", *target)
		}
		targets = only
	}
	fb := cfg.Remote.Fallback
	if *fallback != "" {
		if *fallback != "local" && *fallback != "fail" {
			return 2, fmt.Errorf("--fallback must be local or fail")
		}
		fb = *fallback
	}
	to := cfg.Remote.Timeout.D()
	if *timeout > 0 {
		to = *timeout
	}
	clientID, err := st.ClientID()
	if err != nil {
		return 1, err
	}
	dir, _ := os.Getwd()
	code, err := remoterun.Run(ctx, remoterun.Options{
		Targets:   targets,
		Fallback:  fb,
		Timeout:   to,
		ClientID:  clientID,
		Command:   command,
		Dir:       dir,
		Stdout:    a.stdout,
		Stderr:    a.stderr,
		Staged:    *staged,
		KeepLocal: cfg.Remote.KeepLocal,
		NoSetup:   *noSetup,
	})
	if err != nil && errors.Is(err, remoterun.ErrNothingRan) {
		return code, err
	}
	return code, err
}

func (a *app) cmdTargets(ctx context.Context, args []string) (int, error) {
	fs := newFlags("targets", "targets [--address HOST]")
	address := fs.String("address", "", "address other machines use to reach this host; defaults to buildbox.listen")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	cfg, err := a.load()
	if err != nil {
		return 1, err
	}
	st, err := state.Open(cfg.Host.StateDir)
	if err != nil {
		return 1, err
	}
	found := false
	fmt.Fprintf(a.stdout, "# Build boxes of %s. Add these to remote.targets on the other machine,\n", cfg.Host.Name)
	fmt.Fprintf(a.stdout, "# and add that machine's `packmule key` to buildbox.authorized_keys here.\n")
	fmt.Fprintln(a.stdout, "remote:\n  targets:")
	for i := range cfg.Pools {
		p := &cfg.Pools[i]
		if p.Kind != config.KindBuildbox {
			continue
		}
		found = true
		_, pub, err := st.HostKey(p.Name)
		if err != nil {
			return 1, err
		}
		host := p.Buildbox.Listen
		if *address != "" {
			host = *address
		}
		if host == "127.0.0.1" || host == "::1" {
			fmt.Fprintf(a.stderr, "packmule: pool %s listens on %s, so other machines cannot reach it. Set buildbox.listen to a LAN or Tailscale address, or pass --address after you forward the ports.\n", p.Name, host)
		}
		for n := 1; n <= p.VMs.Max; n++ {
			fmt.Fprintf(a.stdout, "    - name: %s-%s\n      host: %s\n      address: %q\n      host_key: %s\n",
				cfg.Host.Name, vmspec.VMName(p.Name, n), cfg.Host.Name, net.JoinHostPort(host, strconv.Itoa(vmspec.BuilderPort(p, n))), pub)
		}
	}
	if !found {
		return 1, fmt.Errorf("this host has no buildbox pool")
	}
	return 0, nil
}

func (a *app) cmdKey(args []string) (int, error) {
	if len(args) > 0 {
		return 2, fmt.Errorf("usage: packmule key")
	}
	cfg, err := a.load()
	if err != nil {
		return 1, err
	}
	st, err := state.Open(cfg.Host.StateDir)
	if err != nil {
		return 1, err
	}
	p, err := st.ClientKey()
	if err != nil {
		return 1, err
	}
	pub, err := state.PublicKey(p)
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(a.stdout, pub)
	return 0, nil
}
