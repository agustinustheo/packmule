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

func (a *app) logger() *log.Logger {
	return log.New(a.stderr, "", log.LstdFlags)
}

// converge runs passes that wait for their work until nothing is left to do.
func (a *app) converge(ctx context.Context, cfg *config.Config, st *state.Store, verbose bool) error {
	limaLog := io.Discard
	if verbose {
		limaLog = a.stderr
	}
	m := a.manager(cfg, st, a.logger(), limaLog)
	m.Wait, m.Foreground = true, true
	for i := 0; i < 8; i++ {
		res, err := m.Pass(ctx)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		changed := false
		for _, p := range res.Plans {
			if len(p.Create)+len(p.Start)+len(p.Stop)+len(p.Delete)+len(p.Recycle)+len(p.Pause) > 0 {
				changed = true
			}
		}
		if !changed {
			if !res.Verdict.Allow {
				fmt.Fprintf(a.stderr, "packmule: this host takes no new work now (%s). New VMs and runners start when that changes, if the agent runs.\n", res.Verdict.Reason)
			}
			return nil
		}
	}
	return nil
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
	if err := a.converge(ctx, cfg, st, *verbose); err != nil {
		return 1, err
	}
	return a.cmdStatus(ctx, nil)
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
	limaLog := io.Discard
	if *verbose {
		limaLog = a.stderr
	}
	m := a.manager(cfg, st, logger, limaLog)
	// Only a persistent agent can accept reservations after this pass.
	if cfg.HasCoordinatedPools() {
		m.Coordinator = coordinatorFor(cfg)
	}
	logger.Printf("agent started for host %s with %d pools; config %s", cfg.Host.Name, len(cfg.Pools), cfg.Path)
	for {
		if _, err := m.Pass(ctx); err != nil && ctx.Err() == nil {
			logger.Printf("pass failed: %v", err)
		}
		if stop := waitNextPass(ctx, m, cfg.Host.Interval.D()); stop {
			logger.Printf("agent stopping; waiting for VM actions in progress")
			m.DrainCoordinator()
			m.WaitIdle()
			restoreCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			m.RestoreAWDL(restoreCtx)
			cancel()
			return 0, nil
		}
		// Background operations still use this config and Lima driver.
		if m.Busy() {
			continue
		}
		if fresh, err := config.Load(a.configPath); err != nil {
			logger.Printf("config not reloaded: %v", err)
		} else if reflect.DeepEqual(cfg, fresh) {
			continue // Keep cached credentials across frequent heartbeats.
		} else if fresh.Host.StateDir != cfg.Host.StateDir {
			logger.Printf("config not reloaded: fleet identity or state directory changed; restart the agent to use it")
		} else if fresh.Backend() != cfg.Backend() {
			logger.Printf("config not reloaded: host.backend changed (%s -> %s); restart the agent to switch backends", cfg.Backend(), fresh.Backend())
		} else if incusInfraChanged(cfg, fresh) {
			logger.Printf("config not reloaded: incus socket, project, storage_pool or network changed; restart the agent to use it")
		} else {
			cfg = fresh
			m.Cfg = cfg
			m.VM = vmDriverFor(cfg, limaLog)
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

func waitNextPass(ctx context.Context, m *fleet.Manager, interval time.Duration) (stop bool) {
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
	passTimer := time.NewTimer(interval)
	defer passTimer.Stop()
	hbInterval := 2 * time.Second
	if hbInterval > interval {
		hbInterval = interval
	}
	hbTicker := time.NewTicker(hbInterval)
	defer hbTicker.Stop()
	wakeCh := m.WakeCh()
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
	m := a.manager(cfg, st, log.New(io.Discard, "", 0), io.Discard)
	rep, err := m.Status(ctx)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return 0, enc.Encode(rep)
	}
	agent := "not running"
	if m.Store.AgentRunning() {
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
			fmt.Fprintf(a.stdout, "Other VM %s (%s) uses %s: packmule counts it only through the available memory.\n", o.Name, otherKind(o), sizeText(o.RSS))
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
	for _, p := range rep.Pools {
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
		if p.Warm && p.Warmed+p.Cold > 0 {
			fmt.Fprintf(a.stdout, "Pool %s: %d slots have warm caches, %d are cold. The agent warms idle cold slots one at a time, and jobs take warm slots first.\n", p.Name, p.Warmed, p.Cold)
		}
	}
	any := false
	for _, p := range rep.Pools {
		if len(p.VMs) > 0 {
			any = true
		}
	}
	if any {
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
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s%s\n", v.Name, vmState(v.VMView), v.CPUs, config.Size(v.Memory).String(), vmJobs(p, v.VMView), disk, vmNote(p, v))
			}
		}
		w.Flush()
	}
	if len(rep.LeftoverBases) > 0 {
		parts := make([]string, 0, len(rep.LeftoverBases))
		for _, lb := range rep.LeftoverBases {
			parts = append(parts, fmt.Sprintf("%s (%s)", lb.VM, lb.Reason))
		}
		fmt.Fprintf(a.stdout, "\nLeftover base VMs (cleaned up automatically when the agent runs): %s.\n", strings.Join(parts, ", "))
	}
	if len(rep.Strays) > 0 {
		if cfg.IsIncus() {
			proj := ""
			if cfg.Incus.Project != "" && cfg.Incus.Project != "default" {
				proj = " --project " + cfg.Incus.Project
			}
			fmt.Fprintf(a.stdout, "\nThese packmule VMs belong to no pool in the config: %s. Inspect them with `incus list%s`.\n", strings.Join(rep.Strays, ", "), proj)
		} else {
			fmt.Fprintf(a.stdout, "\nThese packmule VMs belong to no pool in the config: %s. Inspect them with LIMA_HOME=%q limactl list.\n", strings.Join(rep.Strays, ", "), cfg.Lima.Home)
		}
	}
	if len(rep.StrayDisks) > 0 {
		if cfg.IsIncus() {
			proj := ""
			if cfg.Incus.Project != "" && cfg.Incus.Project != "default" {
				proj = " --project " + cfg.Incus.Project
			}
			pool := cfg.Incus.StoragePool
			if pool == "" {
				pool = "default"
			}
			fmt.Fprintf(a.stdout, "\nThese cache volumes belong to no pool in the config: %s. Remove them with `incus storage volume delete%s %s <name>`.\n", strings.Join(rep.StrayDisks, ", "), proj, pool)
		} else {
			fmt.Fprintf(a.stdout, "\nThese cache disks belong to no pool in the config: %s. Remove them with LIMA_HOME=%q limactl disk delete <name>.\n", strings.Join(rep.StrayDisks, ", "), cfg.Lima.Home)
		}
	}
	return 0, nil
}

// memoryLine sums up the host's memory, such as "Memory: 4.3GiB available of
// 15.5GiB (reserve 2GiB), packmule VMs 4GiB of 4GiB max, pressure 9%."
func memoryLine(m *fleet.MemoryReport) string {
	s := "Memory: " + sizeText(m.Available) + " available"
	if m.Total > 0 {
		s += " of " + sizeText(m.Total)
	}
	s += " (reserve " + sizeText(m.Reserve)
	if m.MinAvailable > 0 && m.MinAvailable != m.Reserve {
		s += ", job floor " + sizeText(m.MinAvailable)
	}
	s += "), packmule VMs " + sizeText(m.VMs)
	if m.Budget > 0 {
		s += " of " + sizeText(m.Budget) + " max"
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

// sizeText shows bytes in GiB with one decimal, or in whole MiB below 1 GiB.
func sizeText(v int64) string {
	switch {
	case v%int64(config.GiB) == 0:
		return strconv.FormatInt(v/int64(config.GiB), 10) + "GiB"
	case v >= int64(config.GiB):
		return strconv.FormatFloat(float64(v)/float64(config.GiB), 'f', 1, 64) + "GiB"
	}
	return strconv.FormatInt(v/int64(config.MiB), 10) + "MiB"
}

func otherKind(o hostload.OtherVM) string {
	if o.Manager != "" {
		return o.Manager + ", pid " + strconv.Itoa(o.PID)
	}
	return "QEMU, pid " + strconv.Itoa(o.PID)
}

// vmDisk shows the caps a running VM has now: read/write bandwidth per
// second, read/write IOPS and the disk priority, such as
// "60MiB/30MiB 1500/600 low".
func vmDisk(d *vm.DiskState) string {
	switch {
	case d == nil:
		return "-"
	case !d.QEMU:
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
		// No client reaches it; the agent restarts it after a few minutes.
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

func vmNote(p fleet.PoolReport, v fleet.VMReport) string {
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

// parseScale reads "3", "2x4", "0-4", "1-3x2" or "auto".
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
	if err := a.converge(ctx, cfg, st, false); err != nil {
		return 1, err
	}
	return a.cmdStatus(ctx, nil)
}

// checkOverrides validates the config as it would be with the overrides, so a
// scale-up cannot give two build boxes the same port.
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
		var all []string
		for _, p := range cfg.Pools {
			all = append(all, p.Name)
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
	scaleArgs := make([]string, 0, len(names))
	for _, n := range names {
		scaleArgs = append(scaleArgs, n+"=0")
	}
	code, err := a.cmdScale(ctx, scaleArgs)
	if err == nil && code == 0 {
		fmt.Fprintf(a.stdout, "Start them again with `packmule scale %s`.\n", strings.Join(withSuffix(names, "=auto"), " "))
	}
	return code, err
}

func withSuffix(names []string, suffix string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = n + suffix
	}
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
	insts, err := drv.List(ctx)
	if err != nil {
		return 1, err
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var doomed []string
	for _, in := range insts {
		if p, _, ok := vmspec.ParseVMName(in.Name); ok && want[p] {
			doomed = append(doomed, in.Name)
		}
		for n := range want {
			if in.Name == vmspec.BaseName(n) {
				doomed = append(doomed, in.Name)
			}
		}
	}
	disks, err := drv.ListDisks(ctx)
	if err != nil {
		return 1, err
	}
	var doomedDisks []vm.Disk
	for _, d := range disks {
		for n := range want {
			if vmspec.CacheDiskBelongsToPool(d.Name, n) {
				doomedDisks = append(doomedDisks, d)
				break
			}
		}
	}
	sort.Slice(doomedDisks, func(i, j int) bool { return doomedDisks[i].Name < doomedDisks[j].Name })
	sort.Strings(doomed)
	if len(doomed) == 0 && len(doomedDisks) == 0 {
		fmt.Fprintln(a.stdout, "There are no VMs to delete.")
		return 0, nil
	}
	var diskNames []string
	for _, d := range doomedDisks {
		diskNames = append(diskNames, d.Name)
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
		// A VM or disk may have changed while the prompt waited: check again.
		if insts, err = drv.List(ctx); err != nil {
			return 1, err
		}
		if disks, err = drv.ListDisks(ctx); err != nil {
			return 1, err
		}
		doomedDisks = doomedDisks[:0]
		for _, d := range disks {
			for n := range want {
				if vmspec.CacheDiskBelongsToPool(d.Name, n) {
					doomedDisks = append(doomedDisks, d)
					break
				}
			}
		}
		sort.Slice(doomedDisks, func(i, j int) bool { return doomedDisks[i].Name < doomedDisks[j].Name })
	}
	m := a.manager(cfg, st, a.logger(), io.Discard)
	failed := 0
	failedVMs := map[string]bool{}
	for _, name := range doomed {
		if err := m.RemoveVM(ctx, name, insts); err != nil {
			fmt.Fprintf(a.stderr, "packmule: %s: %v\n", name, err)
			failed++
			failedVMs[name] = true
			continue
		}
		fmt.Fprintf(a.stdout, "Deleted %s.\n", name)
	}
	if len(doomedDisks) > 0 {
		remaining, listErr := drv.List(ctx)
		if listErr != nil {
			return 1, listErr
		}
		protected := map[string]string{}
		for _, in := range remaining {
			if d := in.Meta(vmspec.ParamCacheDisk); d != "" {
				protected[d] = in.Name
			}
			if p, n, ok := vmspec.ParseVMName(in.Name); ok {
				protected[vmspec.CacheDiskName(p, n)] = in.Name
			}
		}
		live := map[string]bool{}
		for _, in := range remaining {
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
			// A crashed VM deleted earlier may have left a stale disk lock.
			if d.Instance != "" {
				if u, ok := drv.(vm.DiskUnlocker); ok {
					_ = u.UnlockDisk(ctx, d.Name)
				}
			}
			if err := drv.DeleteDisk(ctx, d.Name); err != nil {
				fmt.Fprintf(a.stderr, "packmule: cache disk %s: %v\n", d.Name, err)
				failed++
				continue
			}
			fmt.Fprintf(a.stdout, "Deleted cache disk %s.\n", d.Name)
		}
	}
	overrides, err := st.Overrides()
	if err == nil {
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

// User-supplied VM names must refer to an instance in this fleet.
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
	out, err := drv.Shell(ctx, args[0], nil, "sudo", guest.GuestPath, "slot-log", slot, "300")
	a.stdout.Write(out)
	if err != nil {
		return 1, err
	}
	return 0, nil
}
