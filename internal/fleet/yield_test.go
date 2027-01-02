package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/hostload"
	"github.com/agustinustheo/packmule/internal/state"
	"github.com/agustinustheo/packmule/internal/vm"
)

// yieldHost is a 36 GiB Mac with a 12 GiB VM per pool. The ci VM runs and the
// build VM stopped. freed is what a stop of the ci VM returns to the host.
type yieldHost struct {
	t     *testing.T
	m     *Manager
	fl    *fakeLima
	now   time.Time
	freed float64
}

func newYieldHost(t *testing.T, freed float64) *yieldHost {
	m, fl, _, _ := newManager(t, `
host: {name: host1, reserve_memory: 3GiB, max_vm_memory: 24GiB}
pools:
  - {name: ci, kind: runner, vms: {min: 1, max: 1}, memory: 12GiB, slots: 2, runner: {repo: acme/app, labels: [packmule]}}
  - {name: build, kind: buildbox, vms: {min: 1, max: 1}, memory: 12GiB, buildbox: {port: 2222}}
`)
	h := &yieldHost{t: t, m: m, fl: fl, now: time.Now(), freed: freed}
	m.Now = func() time.Time { return h.now }
	for range 3 {
		pass(t, m)
	}
	for _, name := range []string{"packmule-ci-1", "packmule-build-1"} {
		if v := fl.vms[name]; v == nil {
			t.Fatalf("%s must exist, calls=%v", name, fl.calls)
		}
		fl.vms[name].inst.Memory = int64(12 * config.GiB)
	}
	fl.vms["packmule-build-1"].inst.Status = vm.StatusStopped
	fl.calls = nil
	return h
}

func (h *yieldHost) run(d time.Duration) string {
	start, step := h.now, 30*time.Second
	for ; h.now.Before(start.Add(d)); h.now = h.now.Add(step) {
		if h.now.Sub(start) > 10*time.Minute {
			step = 10 * time.Minute
		}
		avail := 14.0
		if h.fl.vms["packmule-ci-1"].inst.Status != vm.StatusRunning {
			avail += h.freed
		}
		if h.fl.vms["packmule-build-1"].inst.Status == vm.StatusRunning {
			avail -= 3 // a fresh VM uses little
		}
		h.m.Sampler = fixedLoad{hostload.Load{MemAvailable: int64(avail * float64(config.GiB)), MemTotal: int64(36 * config.GiB)}}
		pass(h.t, h.m)
	}
	var out []string
	for _, c := range h.fl.calls {
		if strings.HasPrefix(c, "stop ") || strings.HasPrefix(c, "start ") {
			out = append(out, c)
		}
	}
	return strings.Join(out, ", ")
}

func (h *yieldHost) scale(pool string, n int) {
	if err := h.m.Store.SetOverrides(map[string]state.Override{pool: {Min: &n, Max: &n}}); err != nil {
		h.t.Fatal(err)
	}
}

func TestIdleVMYieldsItsMemoryToABlockedPool(t *testing.T) {
	h := newYieldHost(t, 11)
	if got := h.run(time.Minute); got != "" {
		t.Fatalf("a short wait must stop nothing, got %q", got)
	}
	want := "stop packmule-ci-1, start packmule-build-1, start packmule-ci-1"
	if got := h.run(5 * time.Minute); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The stop frees too little: the ci VM comes back, and neither pool tries
// again soon.
func TestYieldThatDoesNotHelpIsNotRepeatedSoon(t *testing.T) {
	h := newYieldHost(t, 0.5)
	want := "stop packmule-ci-1, start packmule-ci-1"
	if got := h.run(3 * time.Hour); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The pools swap: after build started, ci does not fit any more.
func TestPoolsThatDoNotFitTogetherDoNotRestartEachOther(t *testing.T) {
	h := newYieldHost(t, 2)
	want := "stop packmule-ci-1, start packmule-build-1"
	if got := h.run(3 * time.Hour); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestYieldLeavesVMsAlone(t *testing.T) {
	for name, set := range map[string]func(*yieldHost){
		"no room for both":  func(h *yieldHost) { h.m.Cfg.Host.MaxVMMemory = 20 * config.GiB },
		"ci scaled by hand": func(h *yieldHost) { h.scale("ci", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newYieldHost(t, 11)
			set(h)
			if got := h.run(10 * time.Minute); got != "" {
				t.Fatalf("want no stop, got %q", got)
			}
		})
	}
}

func TestYieldNeverPicksAVMWithWork(t *testing.T) {
	reserved, warming, provisioning := runnerVM(1, "idle"), runnerVM(1, "idle"), runnerVM(1, "idle")
	reserved.Reserved, warming.Warming, provisioning.Guest.Ready = 1, true, false
	for _, v := range []VMView{runnerVM(1, "busy"), reserved, warming, provisioning} {
		v.IdleFor = time.Hour
		if plan := Decide(Input{Pool: runnerPool(1, 1, 1), Verdict: allow, Yield: true, VMs: []VMView{v}}); len(plan.Stop)+len(plan.Delete) > 0 {
			t.Fatalf("a VM with work must stay, got %+v", plan)
		}
	}
}
