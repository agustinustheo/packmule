package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/fleet"
	"github.com/agustinustheo/packmule/internal/guest"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

func (a *app) logger() *log.Logger { return log.New(a.stderr, "", log.LstdFlags) }

func (a *app) converge(ctx context.Context, cfg *config.Config, st *state.Store, verbose bool) (*fleet.Report, error) {
	vmLog := io.Discard
	if verbose {
		vmLog = a.stderr
	}
	m := a.manager(cfg, st, a.logger(), vmLog)
	m.Wait, m.Foreground = true, true
	for range 8 {
		res, err := m.Pass(ctx)
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		changed, allEmpty := false, true
		for _, p := range res.Plans {
			if !p.Empty() {
				allEmpty = false
			}
			if len(p.Create)+len(p.Start)+len(p.Stop)+len(p.Delete)+len(p.Recycle)+len(p.Pause) > 0 {
				changed = true
			}
		}
		if !changed {
			if !res.Verdict.Allow {
				fmt.Fprintf(a.stderr, "packmule: this host takes no new work now (%s). New VMs and runners start when that changes, if the agent runs.\n", res.Verdict.Reason)
			}
			if allEmpty {
				return m.LastReport(ctx)
			}
			return m.Status(ctx)
		}
	}
	return m.Status(ctx)
}

func (a *app) refuseIfAgent(st *state.Store, what string) bool {
	if st.AgentRunning() {
		fmt.Fprintf(a.stderr, "packmule: an agent is running on this host and %s within one interval. Watch it with `packmule status`.\n", what)
		return true
	}
	return false
}

func (a *app) cmdUp(ctx context.Context, args []string) (int, error) {
	fs := newFlags("up", "up [--verbose]")
	verbose := fs.Bool("verbose", false, "show VM backend output while VMs are created")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	cfg, st, err := a.loadWithState()
	if err != nil {
		return 1, err
	}
	if a.refuseIfAgent(st, "applies the config") {
		return 0, nil
	}
	rep, err := a.converge(ctx, cfg, st, *verbose)
	if err != nil {
		return 1, err
	}
	return a.printStatus(cfg, st, rep, false)
}

func (a *app) cmdAgent(ctx context.Context, args []string) (int, error) {
	fs := newFlags("agent", "agent [--verbose]")
	verbose := fs.Bool("verbose", false, "show VM backend output while VMs are created")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	cfg, st, err := a.loadWithState()
	if err != nil {
		return 1, err
	}
	lock, ok, err := st.TryLock("agent")
	if err != nil {
		return 1, err
	}
	if !ok {
		return 1, fmt.Errorf("another packmule agent already runs with state directory %s", cfg.Host.StateDir)
	}
	defer lock.Release()
	logger := a.logger()
	vmLog := io.Discard
	if *verbose {
		vmLog = a.stderr
	}
	m := a.manager(cfg, st, logger, vmLog)
	sys := &hostload.System{}
	sys.Start(ctx, max(cfg.Host.Interval.D()/2, 5*time.Second))
	m.Sampler = sys
	if cfg.HasCoordinatedPools() {
		m.Coordinator = coordinatorFor(cfg)
	}
	var lastCfgMod time.Time
	var lastCfgSize int64
	if info, err := os.Stat(a.configPath); err == nil {
		lastCfgMod, lastCfgSize = info.ModTime(), info.Size()
	}
	logger.Printf("agent started for host %s with %d pools; config %s", cfg.Host.Name, len(cfg.Pools), cfg.Path)
	for {
		if _, err := m.Pass(ctx); err != nil && ctx.Err() == nil {
			logger.Printf("pass failed: %v", err)
		}
		if waitNextPass(ctx, m, cfg.Host.Interval.D()) {
			logger.Printf("agent stopping; waiting for VM actions in progress")
			m.DrainCoordinator()
			m.WaitIdle()
			restoreCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			m.RestoreAWDL(restoreCtx)
			cancel()
			return 0, nil
		}
		if m.Busy() {
			continue
		}
		if info, err := os.Stat(a.configPath); err == nil && info.ModTime().Equal(lastCfgMod) && info.Size() == lastCfgSize {
			continue
		} else if err == nil {
			lastCfgMod, lastCfgSize = info.ModTime(), info.Size()
		}
		if fresh, err := config.Load(a.configPath); err != nil {
			logger.Printf("config not reloaded: %v", err)
		} else if reflect.DeepEqual(cfg, fresh) {
			continue
		} else if fresh.Host.StateDir != cfg.Host.StateDir {
			logger.Printf("config not reloaded: fleet identity or state directory changed; restart the agent to use it")
		} else if fresh.Backend() != cfg.Backend() {
			logger.Printf("config not reloaded: host.backend changed (%s -> %s); restart the agent to switch backends", cfg.Backend(), fresh.Backend())
		} else if incusInfraChanged(cfg, fresh) {
			logger.Printf("config not reloaded: incus socket, project, storage_pool or network changed; restart the agent to use it")
		} else {
			cfg, m.Cfg = fresh, fresh
			m.VM = vmDriverFor(cfg, vmLog)
			if cfg.HasRunnerPools() && m.GH == nil {
				m.GH = githubFor(cfg)
			}
			if cfg.HasCoordinatedPools() {
				m.Coordinator = coordinatorFor(cfg)
			} else {
				m.Coordinator = nil
			}
		}
	}
}

func incusInfraChanged(old, fresh *config.Config) bool {
	if !old.IsIncus() || !fresh.IsIncus() {
		return false
	}
	return old.Incus.Socket != fresh.Incus.Socket ||
		old.Incus.Project != fresh.Incus.Project ||
		old.Incus.StoragePool != fresh.Incus.StoragePool ||
		old.Incus.Network != fresh.Incus.Network
}

var memCheckEvery = 2 * time.Second

func waitNextPass(ctx context.Context, m *fleet.Manager, interval time.Duration) bool {
	if !m.HasCoordinatedPools() {
		select {
		case <-ctx.Done():
			return true
		case <-time.After(interval):
			return false
		}
	}
	if m.HasActiveCoordination() {
		select {
		case <-ctx.Done():
			return true
		case <-m.WakeCh():
		case <-time.After(min(interval, 2*time.Second)):
		}
		return false
	}
	deadline := time.Now().Add(interval)
	wakeCh := m.WakeCh()
	if m.SupportsLongPoll() {
		memTicker := time.NewTicker(min(interval, memCheckEvery))
		defer memTicker.Stop()
		for {
			rem := time.Until(deadline)
			if rem <= 0 {
				return false
			}
			t0 := time.Now()
			lpCtx, cancel := context.WithCancel(ctx)
			done := make(chan bool, 1)
			go func(w time.Duration) { done <- m.HeartbeatWait(lpCtx, w) }(min(rem, 20*time.Second))
			for {
				select {
				case <-ctx.Done():
					cancel()
					<-done
					return true
				case <-wakeCh:
					cancel()
					<-done
					return false
				case <-memTicker.C:
					if m.MemoryGateFlipped(ctx) {
						cancel()
						<-done
						return false
					}
					if !time.Now().Before(deadline) {
						cancel()
						<-done
						return false
					}
				case wake := <-done:
					cancel()
					if wake {
						return false
					}
					if gap := min(time.Until(deadline), memCheckEvery-time.Since(t0)); gap > 0 {
						t := time.NewTimer(gap)
						select {
						case <-ctx.Done():
							t.Stop()
							return true
						case <-wakeCh:
							t.Stop()
							return false
						case <-t.C:
						}
					}
					goto nextWait
				}
			}
		nextWait:
		}
	}
	passTimer := time.NewTimer(interval)
	defer passTimer.Stop()
	hbTicker := time.NewTicker(min(interval, 2*time.Second))
	defer hbTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return true
		case <-passTimer.C:
			return false
		case <-wakeCh:
			return false
		case <-hbTicker.C:
			if m.HeartbeatOnly(ctx) {
				return false
			}
		}
	}
}

func (a *app) cmdStatus(ctx context.Context, args []string) (int, error) {
	fs := newFlags("status", "status [--json]")
	asJSON := fs.Bool("json", false, "print JSON")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	cfg, st, err := a.loadWithState()
	if err != nil {
		return 1, err
	}
	if st.AgentRunning() {
		maxAge := max(2*cfg.Host.Interval.D(), 20*time.Second)
		if rep, ok := fleet.ReadCachedStatus(cfg.Host.StateDir, maxAge, cfg.Path, st.Path("overrides.json")); ok {
			return a.printStatus(cfg, st, rep, *asJSON)
		}
	}
	m := a.manager(cfg, st, log.New(io.Discard, "", 0), io.Discard)
	rep, err := m.Status(ctx)
	if err != nil {
		return 1, err
	}
	return a.printStatus(cfg, st, rep, *asJSON)
}

func warmLine(p fleet.PoolReport) string {
	if !p.Warm || p.Warmed+p.Outdated+p.Cold == 0 {
		return ""
	}
	if p.WarmUnchecked {
		return fmt.Sprintf("Pool %s: %d slots have warm caches, maybe for older warm files, and %d are cold. Only a running agent that can read the warm files knows which are current.", p.Name, p.Warmed, p.Cold)
	}
	return fmt.Sprintf("Pool %s: %d slots have warm caches, %d have caches for older warm files, %d are cold. The agent warms idle slots one at a time, and jobs take warm slots first.", p.Name, p.Warmed, p.Outdated, p.Cold)
}

func (a *app) printStatus(cfg *config.Config, st *state.Store, rep *fleet.Report, asJSON bool) (int, error) {
	if asJSON {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return 0, enc.Encode(rep)
	}
	agent := "not running"
	if st.AgentRunning() {
		agent = "running"
	}
	if rep.Verdict.Allow {
		fmt.Fprintf(a.stdout, "Host %s takes new work. Agent: %s.\n\n", rep.Host, agent)
	} else {
		fmt.Fprintf(a.stdout, "Host %s takes no new work: %s. Agent: %s.\n", rep.Host, rep.Verdict.Reason, agent)
		if rep.Verdict.UserActive {
			for _, p := range rep.Pools {
				if p.SlotsWhenActive > 0 {
					fmt.Fprintf(a.stdout, "Pool %s still takes jobs on %d of %d slots per VM while the owner is active.\n", p.Name, p.SlotsWhenActive, p.Slots)
				}
			}
		}
		fmt.Fprintln(a.stdout)
	}
	if mem := rep.Memory; mem != nil {
		fmt.Fprintln(a.stdout, memoryLine(mem))
		for _, o := range mem.Other {
			fmt.Fprintf(a.stdout, "Other VM %s (%s) uses %s: packmule counts it only through the available memory.\n", o.Name, otherKind(o), config.HumanBytes(o.RSS))
		}
	}
	if p := rep.DiskPressure; p != nil && p.Some >= 1 {
		fmt.Fprintf(a.stdout, "Disk pressure: programs waited for the disk %.0f%% of the last 10 s (all at once %.0f%%).\n", p.Some, p.Full)
	}
	if rep.Memory != nil || (rep.DiskPressure != nil && rep.DiskPressure.Some >= 1) {
		fmt.Fprintln(a.stdout)
	}
	w := tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "POOL\tKIND\tVMS\tSLOTS/VM\tBUSY\tSCALE\tBASE IMAGE")
	anyVMs := false
	for _, p := range rep.Pools {
		if len(p.VMs) > 0 {
			anyVMs = true
		}
		scale := fmt.Sprintf("auto %d-%d", p.Min, p.Max)
		if p.MinWhenIdle != nil && !p.Pinned {
			scale += fmt.Sprintf(" (%d-%d when idle)", *p.MinWhenIdle, p.Max)
		}
		if p.Pinned {
			scale = fmt.Sprintf("fixed %d", p.Min)
		}
		if p.Coordinated {
			scale += " (coordinated)"
		}
		fmt.Fprintf(w, "%s\t%s\t%d running\t%d\t%d of %d\t%s\t%s\n", p.Name, p.Kind, p.Running, p.Slots, p.Busy, p.Capacity, scale, p.Base)
	}
	w.Flush()
	for _, p := range rep.Pools {
		if line := warmLine(p); line != "" {
			fmt.Fprintln(a.stdout, line)
		}
	}
	if anyVMs {
		fmt.Fprintln(a.stdout)
		w = tabwriter.NewWriter(a.stdout, 0, 2, 2, ' ', 0)
		capped, priority := cfg.DiskLimits()
		showDisk := capped || priority != "normal"
		head := "VM\tSTATE\tCPUS\tMEMORY\tJOBS\tNOTE"
		if showDisk {
			head = "VM\tSTATE\tCPUS\tMEMORY\tJOBS\tDISK\tNOTE"
		}
		fmt.Fprintln(w, head)
		for _, p := range rep.Pools {
			for _, v := range p.VMs {
				disk := ""
				if showDisk {
					disk = vmDisk(v.Disk) + "\t"
				}
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s%s\n", v.Name, vmState(v.VMView), v.CPUs, config.Size(v.Memory).String(), vmJobs(p, v.VMView), disk, vmNote(v))
			}
		}
		w.Flush()
	}
	if len(rep.LeftoverBases) > 0 {
		parts := make([]string, len(rep.LeftoverBases))
		for i, lb := range rep.LeftoverBases {
			parts[i] = fmt.Sprintf("%s (%s)", lb.VM, lb.Reason)
		}
		fmt.Fprintf(a.stdout, "\nLeftover base VMs (cleaned up automatically when the agent runs): %s.\n", strings.Join(parts, ", "))
	}
	incusProj := ""
	if cfg.Incus.Project != "" && cfg.Incus.Project != "default" {
		incusProj = " --project " + cfg.Incus.Project
	}
	if len(rep.Strays) > 0 {
		if cfg.IsIncus() {
			fmt.Fprintf(a.stdout, "\nThese packmule VMs belong to no pool in the config: %s. Inspect them with `incus list%s`.\n", strings.Join(rep.Strays, ", "), incusProj)
		} else {
			fmt.Fprintf(a.stdout, "\nThese packmule VMs belong to no pool in the config: %s. Inspect them with LIMA_HOME=%q limactl list.\n", strings.Join(rep.Strays, ", "), cfg.Lima.Home)
		}
	}
	if len(rep.StrayDisks) > 0 {
		if cfg.IsIncus() {
			pool := cfg.Incus.StoragePool
			if pool == "" {
				pool = "default"
			}
			fmt.Fprintf(a.stdout, "\nThese cache volumes belong to no pool in the config: %s. Remove them with `incus storage volume delete%s %s <name>`.\n", strings.Join(rep.StrayDisks, ", "), incusProj, pool)
		} else {
			fmt.Fprintf(a.stdout, "\nThese cache disks belong to no pool in the config: %s. Remove them with LIMA_HOME=%q limactl disk delete <name>.\n", strings.Join(rep.StrayDisks, ", "), cfg.Lima.Home)
		}
	}
	return 0, nil
}

func memoryLine(m *fleet.MemoryReport) string {
	s := "Memory: " + config.HumanBytes(m.Available) + " available"
	if m.Total > 0 {
		s += " of " + config.HumanBytes(m.Total)
	}
	s += " (reserve " + config.HumanBytes(m.Reserve)
	if m.MinAvailable > 0 && m.MinAvailable != m.Reserve {
		s += ", job floor " + config.HumanBytes(m.MinAvailable)
	}
	s += "), packmule VMs " + config.HumanBytes(m.VMs)
	if m.Budget > 0 {
		s += " of " + config.HumanBytes(m.Budget) + " max"
	}
	switch {
	case m.PSI >= 0:
		if m.MaxPSI > 0 {
			s += fmt.Sprintf(", pressure %.0f%% (limit %g%%)", m.PSI, m.MaxPSI)
		} else {
			s += fmt.Sprintf(", pressure %.0f%%", m.PSI)
		}
	case m.Pressure != "":
		s += ", pressure " + m.Pressure
	}
	return s + "."
}

func otherKind(o hostload.OtherVM) string {
	if o.Manager != "" {
		return o.Manager + ", pid " + strconv.Itoa(o.PID)
	}
	return "QEMU, pid " + strconv.Itoa(o.PID)
}

func vmDisk(d *vm.DiskState) string {
	if d == nil {
		return "-"
	}
	if !d.QEMU {
		return "no caps (not QEMU)"
	}
	num := func(v int64, size bool) string {
		switch {
		case v == 0:
			return "-"
		case size && v%int64(config.MiB) == 0:
			return strconv.FormatInt(v/int64(config.MiB), 10) + "MiB"
		case size && v%int64(config.KiB) == 0:
			return strconv.FormatInt(v/int64(config.KiB), 10) + "KiB"
		}
		return strconv.FormatInt(v, 10)
	}
	l := d.Limits
	return fmt.Sprintf("%s/%s %s/%s %s", num(l.ReadBps, true), num(l.WriteBps, true), num(l.ReadIOPS, false), num(l.WriteIOPS, false), d.Priority)
}

func vmState(v fleet.VMView) string {
	switch {
	case v.InFlight:
		return "changing"
	case v.Status == vm.StatusRunning && v.Guest == nil:
		return "running, not answering"
	case v.Status == vm.StatusRunning && v.PortClosed:
		return "running, port closed"
	case v.Status == vm.StatusRunning && v.Guest.Paused:
		return "running, paused"
	case v.Status == vm.StatusRunning:
		return "running"
	default:
		return strings.ToLower(v.Status)
	}
}

func vmJobs(p fleet.PoolReport, v fleet.VMView) string {
	if v.Guest == nil {
		return "-"
	}
	if p.Kind == config.KindBuildbox {
		return fmt.Sprintf("%d of %d", v.Guest.Jobs, v.Guest.Slots)
	}
	idle, busy, empty := 0, 0, 0
	for _, s := range v.Guest.SlotStates {
		switch {
		case s.Worker:
			busy++
		case s.Listener:
			idle++
		default:
			empty++
		}
	}
	parts := []string{fmt.Sprintf("%d busy", busy), fmt.Sprintf("%d waiting", idle)}
	if empty > 0 {
		parts = append(parts, fmt.Sprintf("%d empty", empty))
	}
	return strings.Join(parts, ", ")
}

func vmNote(v fleet.VMReport) string {
	var notes []string
	if v.Outdated {
		notes = append(notes, "old config, replaced when idle")
	}
	if v.CacheDisk != "" {
		notes = append(notes, "cache "+v.CacheDisk)
	}
	if v.Endpoint != "" {
		notes = append(notes, "ssh "+v.Endpoint)
	}
	return strings.Join(notes, "; ")
}

func parseScale(spec string) (state.Override, bool, error) {
	if spec == "auto" {
		return state.Override{}, true, nil
	}
	var o state.Override
	count, slots, hasSlots := strings.Cut(spec, "x")
	if hasSlots {
		n, err := strconv.Atoi(slots)
		if err != nil || n < 1 || n > 32 {
			return o, false, fmt.Errorf("slots in %q must be a number from 1 to 32", spec)
		}
		o.Slots = &n
	}
	lo, hi, isRange := strings.Cut(count, "-")
	minN, err := strconv.Atoi(lo)
	if err != nil || minN < 0 {
		return o, false, fmt.Errorf("%q is not a VM count. Use N, MIN-MAX, NxSLOTS or auto", spec)
	}
	maxN := minN
	if isRange {
		if maxN, err = strconv.Atoi(hi); err != nil || maxN < minN {
			return o, false, fmt.Errorf("%q is not a range from low to high", spec)
		}
	}
	o.Min, o.Max = &minN, &maxN
	return o, false, nil
}

func (a *app) cmdScale(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(a.stderr, `Usage: packmule scale POOL=SPEC...

SPEC is one of:
  3        keep exactly 3 VMs
  2x4      keep exactly 2 VMs with 4 slots each
  0-4      scale between 0 and 4 VMs with the job queue
  auto     go back to the vms and slots of the config

Examples:
  packmule scale build=3
  packmule scale runner=2x4 build=1
  packmule scale runner=auto
`)
		return 2, nil
	}
	cfg, st, err := a.loadWithState()
	if err != nil {
		return 1, err
	}
	overrides, err := st.Overrides()
	if err != nil {
		return 1, err
	}
	for _, arg := range args {
		name, spec, ok := strings.Cut(arg, "=")
		if !ok {
			return 2, fmt.Errorf("%q must look like POOL=SPEC, such as build=3", arg)
		}
		if _, ok := cfg.Pool(name); !ok {
			return 2, fmt.Errorf("there is no pool %q in %s", name, cfg.Path)
		}
		o, clear, err := parseScale(spec)
		if err != nil {
			return 2, err
		}
		if clear {
			delete(overrides, name)
		} else {
			overrides[name] = o
		}
	}
	if err := checkOverrides(cfg, overrides); err != nil {
		return 2, err
	}
	if err := st.SetOverrides(overrides); err != nil {
		return 1, err
	}
	for _, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		p, _ := cfg.Pool(name)
		eff, pinned := fleet.EffectivePool(*p, overrides[name])
		if pinned {
			fmt.Fprintf(a.stdout, "Pool %s: %d VMs with %d slots each, until `packmule scale %s=auto`.\n", name, eff.VMs.Min, eff.Slots, name)
		} else {
			fmt.Fprintf(a.stdout, "Pool %s: %d to %d VMs with %d slots each.\n", name, eff.VMs.Min, eff.VMs.Max, eff.Slots)
		}
	}
	if a.refuseIfAgent(st, "applies the change") {
		return 0, nil
	}
	rep, err := a.converge(ctx, cfg, st, false)
	if err != nil {
		return 1, err
	}
	return a.printStatus(cfg, st, rep, false)
}

func checkOverrides(cfg *config.Config, overrides map[string]state.Override) error {
	cp := *cfg
	cp.Pools = append([]config.Pool(nil), cfg.Pools...)
	for i := range cp.Pools {
		cp.Pools[i], _ = fleet.EffectivePool(cp.Pools[i], overrides[cp.Pools[i].Name])
	}
	if err := cp.Validate(); err != nil {
		return fmt.Errorf("that scale is not possible: %w", err)
	}
	return nil
}

func (a *app) selectPools(cfg *config.Config, names []string) ([]string, error) {
	if len(names) == 0 {
		all := make([]string, len(cfg.Pools))
		for i, p := range cfg.Pools {
			all[i] = p.Name
		}
		return all, nil
	}
	for _, n := range names {
		if _, ok := cfg.Pool(n); !ok {
			return nil, fmt.Errorf("there is no pool %q in %s", n, cfg.Path)
		}
	}
	return names, nil
}

func (a *app) cmdDown(ctx context.Context, args []string) (int, error) {
	fs := newFlags("down", "down [POOL...]")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	cfg, err := a.load()
	if err != nil {
		return 1, err
	}
	names, err := a.selectPools(cfg, fs.Args())
	if err != nil {
		return 2, err
	}
	scaleArgs := make([]string, len(names))
	autoArgs := make([]string, len(names))
	for i, n := range names {
		scaleArgs[i], autoArgs[i] = n+"=0", n+"=auto"
	}
	code, err := a.cmdScale(ctx, scaleArgs)
	if err == nil && code == 0 {
		fmt.Fprintf(a.stdout, "Start them again with `packmule scale %s`.\n", strings.Join(autoArgs, " "))
	}
	return code, err
}

func matchingDisks(disks []vm.Disk, want map[string]bool) []vm.Disk {
	var out []vm.Disk
	for _, d := range disks {
		for n := range want {
			if vmspec.CacheDiskBelongsToPool(d.Name, n) {
				out = append(out, d)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *app) cmdDestroy(ctx context.Context, args []string) (int, error) {
	fs := newFlags("destroy", "destroy [--yes] [POOL...]")
	yes := fs.Bool("yes", false, "do not ask")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	cfg, st, err := a.loadWithState()
	if err != nil {
		return 1, err
	}
	if st.AgentRunning() {
		return 1, fmt.Errorf("an agent is running and would recreate the VMs. Stop it first (`packmule service uninstall` or stop the process). Nothing was deleted")
	}
	names, err := a.selectPools(cfg, fs.Args())
	if err != nil {
		return 2, err
	}
	drv := vmDriverFor(cfg, io.Discard)
	listBoth := func() ([]vm.Instance, []vm.Disk, error) {
		var (
			insts   []vm.Instance
			disks   []vm.Disk
			iErr    error
			dErr    error
			wgFetch sync.WaitGroup
		)
		wgFetch.Add(2)
		go func() { defer wgFetch.Done(); insts, iErr = drv.List(ctx) }()
		go func() { defer wgFetch.Done(); disks, dErr = drv.ListDisks(ctx) }()
		wgFetch.Wait()
		if iErr != nil {
			return nil, nil, iErr
		}
		return insts, disks, dErr
	}
	insts, disks, err := listBoth()
	if err != nil {
		return 1, err
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	var doomed []string
	for _, in := range insts {
		if p, _, ok := vmspec.ParseVMName(in.Name); ok && want[p] {
			doomed = append(doomed, in.Name)
			continue
		}
		for n := range want {
			if in.Name == vmspec.BaseName(n) {
				doomed = append(doomed, in.Name)
				break
			}
		}
	}
	sort.Strings(doomed)
	doomedDisks := matchingDisks(disks, want)
	if len(doomed) == 0 && len(doomedDisks) == 0 {
		fmt.Fprintln(a.stdout, "There are no VMs to delete.")
		return 0, nil
	}
	diskNames := make([]string, len(doomedDisks))
	for i, d := range doomedDisks {
		diskNames[i] = d.Name
	}
	switch {
	case len(doomed) > 0 && len(diskNames) > 0:
		fmt.Fprintf(a.stdout, "This deletes %d VMs (%s) and %d cache disks (%s).\n", len(doomed), strings.Join(doomed, ", "), len(diskNames), strings.Join(diskNames, ", "))
	case len(doomed) > 0:
		fmt.Fprintf(a.stdout, "This deletes %d VMs and their disks: %s\n", len(doomed), strings.Join(doomed, ", "))
	default:
		fmt.Fprintf(a.stdout, "This deletes %d cache disks: %s\n", len(diskNames), strings.Join(diskNames, ", "))
	}
	if !*yes {
		fmt.Fprint(a.stdout, "Type yes to continue: ")
		var answer string
		fmt.Fscanln(os.Stdin, &answer)
		if answer != "yes" {
			fmt.Fprintln(a.stdout, "Nothing was deleted.")
			return 1, nil
		}
		if insts, disks, err = listBoth(); err != nil {
			return 1, err
		}
		doomedDisks = matchingDisks(disks, want)
	}

	m := a.manager(cfg, st, a.logger(), io.Discard)
	vmErrs := make([]error, len(doomed))
	var wg sync.WaitGroup
	for i, name := range doomed {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			vmErrs[i] = m.RemoveVM(ctx, name, insts)
		}(i, name)
	}
	wg.Wait()
	failed := 0
	failedVMs := map[string]bool{}
	for i, name := range doomed {
		if vmErrs[i] != nil {
			fmt.Fprintf(a.stderr, "packmule: %s: %v\n", name, vmErrs[i])
			failed++
			failedVMs[name] = true
		} else {
			fmt.Fprintf(a.stdout, "Deleted %s.\n", name)
		}
	}
	if len(doomedDisks) > 0 {
		remaining, listErr := drv.List(ctx)
		if listErr != nil {
			return 1, listErr
		}
		protected, live := map[string]string{}, map[string]bool{}
		for _, in := range remaining {
			if d := in.Meta(vmspec.ParamCacheDisk); d != "" {
				protected[d] = in.Name
			}
			if p, n, ok := vmspec.ParseVMName(in.Name); ok {
				protected[vmspec.CacheDiskName(p, n)] = in.Name
			}
			if in.Status == vm.StatusRunning || in.DriverPID > 0 {
				live[in.Name] = true
			}
		}
		for _, d := range doomedDisks {
			if owner := protected[d.Name]; owner != "" {
				fmt.Fprintf(a.stderr, "packmule: cache disk %s: keeping it because %s still exists\n", d.Name, owner)
				failed++
				continue
			}
			if d.Instance != "" && (failedVMs[d.Instance] || live[d.Instance]) {
				fmt.Fprintf(a.stderr, "packmule: cache disk %s: keeping it because %s is still using it\n", d.Name, d.Instance)
				failed++
				continue
			}
			if d.Instance != "" {
				if u, ok := drv.(vm.DiskUnlocker); ok {
					_ = u.UnlockDisk(ctx, d.Name)
				}
			}
			if err := drv.DeleteDisk(ctx, d.Name); err != nil {
				fmt.Fprintf(a.stderr, "packmule: cache disk %s: %v\n", d.Name, err)
				failed++
			} else {
				fmt.Fprintf(a.stdout, "Deleted cache disk %s.\n", d.Name)
			}
		}
	}
	if overrides, err := st.Overrides(); err == nil {
		for _, n := range names {
			delete(overrides, n)
		}
		_ = st.SetOverrides(overrides)
	}
	if failed > 0 {
		return 1, fmt.Errorf("%d items were not deleted", failed)
	}
	return 0, nil
}

func shellDriver(ctx context.Context, cfg *config.Config, name string) (vm.Driver, error) {
	drv := vmDriverFor(cfg, io.Discard)
	insts, err := drv.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, in := range insts {
		if in.Name == name {
			return drv, nil
		}
	}
	return nil, fmt.Errorf("no VM named %q in this config", name)
}

func shellCommandArgs(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

func (a *app) cmdShell(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		return 2, fmt.Errorf("usage: packmule shell VM [COMMAND...]")
	}
	cfg, err := a.load()
	if err != nil {
		return 1, err
	}
	drv, err := shellDriver(ctx, cfg, args[0])
	if err != nil {
		return 1, err
	}
	return drv.InteractiveShell(ctx, args[0], shellCommandArgs(args[1:]), os.Stdin, os.Stdout, os.Stderr)
}

func (a *app) cmdLogs(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 || len(args) > 2 {
		return 2, fmt.Errorf("usage: packmule logs VM [SLOT]")
	}
	cfg, err := a.load()
	if err != nil {
		return 1, err
	}
	slot := "1"
	if len(args) == 2 {
		slot = args[1]
	}
	drv, err := shellDriver(ctx, cfg, args[0])
	if err != nil {
		return 1, err
	}
	logCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := drv.Shell(logCtx, args[0], nil, "sudo", guest.GuestPath, "slot-log", slot, "300")
	a.stdout.Write(out)
	if err != nil {
		return 1, err
	}
	return 0, nil
}
