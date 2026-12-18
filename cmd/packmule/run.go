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
	"strings"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/remoterun"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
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
	insts, err := vmDriverFor(cfg, io.Discard).List(ctx)
	if err != nil {
		return nil, err
	}
	running := map[string]vm.Instance{}
	for _, in := range insts {
		if in.Status == vm.StatusRunning {
			running[in.Name] = in
		}
	}
	var out []remoterun.Target
	for _, p := range pools {
		_, pub, err := st.HostKey(p.Name)
		if err != nil {
			return nil, err
		}
		host := p.Buildbox.Listen
		listenIP := net.ParseIP(host)
		if host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		for n := 1; n <= 50; n++ {
			name := vmspec.VMName(p.Name, n)
			in, ok := running[name]
			if !ok {
				continue
			}
			targetHost := host
			targetPort := vmspec.BuilderPort(p, n)
			if listenIP != nil && listenIP.IsLoopback() {
				if in.Address != "" {
					targetHost = in.Address
					targetPort = vmspec.BuilderGuestPort
				} else if cfg.IsIncus() {
					// On Incus, nothing listens on 127.0.0.1:port; skip until
					// the VM reports its bridge IP.
					continue
				}
			}
			out = append(out, remoterun.Target{
				Name:    name,
				Host:    targetHost,
				Port:    targetPort,
				User:    "builder",
				Key:     key,
				HostKey: pub,
			})
		}
	}
	return out, nil
}

// shortHostName strips the default "packmule-" prefix when a host name has a
// non-empty remainder, so "packmule-mbp-max" also answers to "mbp-max".
func shortHostName(name string) string {
	if rest, ok := strings.CutPrefix(name, vmspec.Prefix); ok && rest != "" {
		return rest
	}
	return name
}

// osShortHostName returns the lowercased unqualified machine hostname (before
// the first dot), matching config.DefaultHostName normalization.
func osShortHostName(osHost string) string {
	short, _, _ := strings.Cut(strings.TrimSpace(osHost), ".")
	return strings.ToLower(short)
}

// pickTargets keeps the targets with this name, or on the host with this name.
// hosts[i] is the host name of targets[i]; both the full host name and its
// short name (without a leading "packmule-") match, as does "<host>-<box>".
func pickTargets(targets []remoterun.Target, hosts []string, name string) []remoterun.Target {
	return pickTargetsWithAliases(targets, hosts, nil, name)
}

func pickTargetsWithAliases(targets []remoterun.Target, hosts []string, extraAliases [][]string, name string) []remoterun.Target {
	if name == "" {
		return nil
	}
	var only []remoterun.Target
	for i, t := range targets {
		if targetMatches(t, hosts[i], aliasAt(extraAliases, i), name) {
			only = append(only, t)
		}
	}
	return only
}

func aliasAt(extra [][]string, i int) []string {
	if i < len(extra) {
		return extra[i]
	}
	return nil
}

func targetMatches(t remoterun.Target, host string, extra []string, name string) bool {
	if t.Name == name {
		return true
	}
	if host != "" {
		if host == name || host+"-"+t.Name == name {
			return true
		}
		if short := shortHostName(host); short != host && (short == name || short+"-"+t.Name == name) {
			return true
		}
	}
	for _, a := range extra {
		if a != "" && (a == name || a+"-"+t.Name == name) {
			return true
		}
	}
	return false
}

func (a *app) cmdRun(ctx context.Context, args []string) (int, error) {
	fs := newFlags("run", "run [--target NAME] [--memory SIZE] [--fallback local|fail] [--timeout 10m] [--staged] [--no-setup] [--] COMMAND...")
	target := fs.String("target", "", "use only the build box with this name, or the build boxes of the host with this name (remote.targets[].host or local host name)")
	memory := fs.String("memory", "", "per-job memory limit in the build box (e.g. 4GiB; capped at buildbox.job_memory when set)")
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
	var memLimit int64
	memSet := false
	if *memory != "" {
		sz, err := config.ParseSize(*memory)
		if err != nil {
			return 2, fmt.Errorf("--memory: %w", err)
		}
		if sz < 0 || int64(sz) > 999999999999999 {
			return 2, fmt.Errorf("--memory %q is out of range", *memory)
		}
		if sz > 0 && sz < 64*config.MiB {
			return 2, fmt.Errorf("--memory must be 0 (unlimited) or at least 64MiB")
		}
		memLimit = int64(sz)
		memSet = true
	}
	cfg, st, err := a.loadWithState()
	if err != nil {
		return 1, err
	}
	var targets []remoterun.Target
	// hosts holds the host name of each target, which --target also accepts.
	var hosts []string
	var extraAliases [][]string
	localCount := 0
	if *cfg.Remote.Local {
		local, err := localTargets(ctx, cfg, st)
		if err != nil {
			return 1, err
		}
		targets = append(targets, local...)
		localCount = len(local)
		for range local {
			hosts = append(hosts, cfg.Host.Name)
			extraAliases = append(extraAliases, nil)
		}
	}
	remoteClaimed := map[string]bool{}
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
		extraAliases = append(extraAliases, nil)
		remoteClaimed[strings.ToLower(t.Name)] = true
		if t.Host != "" {
			remoteClaimed[strings.ToLower(t.Host)] = true
			remoteClaimed[strings.ToLower(shortHostName(t.Host))] = true
		}
	}
	if localCount > 0 {
		if osHost, err := os.Hostname(); err == nil {
			rawShort, _, _ := strings.Cut(strings.TrimSpace(osHost), ".")
			lowerShort := osShortHostName(osHost)
			if lowerShort != "" && !remoteClaimed[lowerShort] {
				for i := 0; i < localCount; i++ {
					extraAliases[i] = append(extraAliases[i], lowerShort)
					if rawShort != "" && rawShort != lowerShort {
						extraAliases[i] = append(extraAliases[i], rawShort)
					}
				}
			}
		}
	}
	if *target != "" {
		only := pickTargetsWithAliases(targets, hosts, extraAliases, *target)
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
	return remoterun.Run(ctx, remoterun.Options{
		Targets:        targets,
		Fallback:       fb,
		Timeout:        to,
		ClientID:       clientID,
		Command:        command,
		Dir:            dir,
		Stdout:         a.stdout,
		Stderr:         a.stderr,
		Staged:         *staged,
		KeepLocal:      cfg.Remote.KeepLocal,
		NoSetup:        *noSetup,
		MemoryLimit:    memLimit,
		MemoryLimitSet: memSet,
	})
}

func (a *app) cmdTargets(ctx context.Context, args []string) (int, error) {
	fs := newFlags("targets", "targets [--address HOST]")
	address := fs.String("address", "", "address other machines use to reach this host; defaults to buildbox.listen")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	cfg, st, err := a.loadWithState()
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
			if cfg.IsIncus() {
				fmt.Fprintf(a.stderr, "packmule: pool %s listens on %s (local Incus bridge only), so other machines cannot reach it. Set buildbox.listen to a host LAN or Tailscale IPv4 address.\n", p.Name, host)
			} else {
				fmt.Fprintf(a.stderr, "packmule: pool %s listens on %s, so other machines cannot reach it. Set buildbox.listen to a LAN or Tailscale address, or pass --address after you forward the ports.\n", p.Name, host)
			}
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
	_, st, err := a.loadWithState()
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
