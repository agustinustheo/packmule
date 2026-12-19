package hostload

import (
	"bufio"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
)

func TestParseProcStat(t *testing.T) {
	ct, err := parseProcStat("cpu  100 0 50 800 50 0 0 0 30 0\ncpu0 1 2 3\n")
	if err != nil {
		t.Fatal(err)
	}
	if ct.total != 1000 || ct.busy != 150 {
		t.Fatalf("got %+v; guest time must not count twice and idle and iowait are not busy", ct)
	}
	if _, err := parseProcStat("intr 1 2 3"); err == nil {
		t.Fatal("a file without a cpu line must fail")
	}
}

func TestParsePIDStat(t *testing.T) {
	line := "1234 (qemu-system-x86) S 1 2 3 4 5 6 7 8 9 10 250 50 0 0 20 0"
	if got := parsePIDStat(line); got != 300 {
		t.Fatalf("utime+stime = %d, want 300", got)
	}
	if got := parsePIDStat("1 (odd) name) S 1 2 3 4 5 6 7 8 9 10 7 3 0"); got != 10 {
		t.Fatalf("a process name with a parenthesis gave %d", got)
	}
}

func TestParseMeminfo(t *testing.T) {
	v, err := parseMeminfo(bufio.NewScanner(strings.NewReader("MemTotal: 16000000 kB\nMemAvailable:    2048 kB\n")))
	if err != nil || v != 2048*1024 {
		t.Fatalf("%d %v", v, err)
	}
}

func TestParseTop(t *testing.T) {
	out := "CPU usage: 50.0% user, 10.0% sys, 40.0% idle\n...\nCPU usage: 5.5% user, 2.5% sys, 92.0% idle\n"
	v, err := parseTop(out)
	if err != nil || v != 8 {
		t.Fatalf("top gives %.1f %v; the second sample counts", v, err)
	}
}

func TestParseVMStat(t *testing.T) {
	out := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               1000.
Pages active:                           100000.
Pages inactive:                           2000.
Pages speculative:                         500.
Pages purgeable:                           300.
`
	v, err := parseVMStat(out)
	if err != nil || v != 3500*16384 {
		t.Fatalf("%d %v", v, err)
	}
}

func TestParseIdle(t *testing.T) {
	d, ok := parseIdle(`    |   "HIDIdleTime" = 125000000000`)
	if !ok || d != 125*time.Second {
		t.Fatalf("%v %v", d, ok)
	}
	if _, ok := parseIdle("nothing"); ok {
		t.Fatal("missing idle time must be unknown")
	}
}

func TestParseVMCPU(t *testing.T) {
	out := " 200.0 /System/Library/Frameworks/Virtualization.framework/Versions/A/XPCServices/com.apple.Virtualization.VirtualMachine.xpc/Contents/MacOS/com.apple.Virtualization.VirtualMachine\n 50.0 /Applications/Safari.app\n"
	if v := parseVMCPU(out, 8); v != 25 {
		t.Fatalf("VM CPU = %.1f, want 25 (200%% of 8 cores)", v)
	}
}

func TestDecide(t *testing.T) {
	h := config.Host{ReserveMemory: 2 * config.GiB, MaxCPUPercent: 50}
	ok := Load{CPUPercent: 70, VMCPUPercent: 40, MemAvailable: int64(4 * config.GiB)}
	if v := Decide(ok, h); !v.Allow {
		t.Fatalf("CPU used by VMs must not count against the host: %+v", v)
	}
	if v := Decide(Load{CPUPercent: 60, MemAvailable: int64(4 * config.GiB)}, h); v.Allow || !strings.Contains(v.Reason, "CPU") {
		t.Fatalf("%+v", v)
	}
	if v := Decide(Load{MemAvailable: int64(config.GiB)}, h); v.Allow || !strings.Contains(v.Reason, "memory") {
		t.Fatalf("%+v", v)
	}
	if v := Decide(Load{MemAvailable: int64(8 * config.GiB), MemPressure: "warning"}, h); v.Allow {
		t.Fatalf("memory pressure must stop new work: %+v", v)
	}
	h.IdleSeconds = 600
	if v := Decide(Load{MemAvailable: int64(8 * config.GiB), UserIdle: time.Minute, IdleKnown: true}, h); v.Allow || !v.UserActive {
		t.Fatalf("an active owner must stop new work: %+v", v)
	}
	if v := Decide(Load{MemAvailable: int64(8 * config.GiB)}, h); v.Allow {
		t.Fatalf("unknown idle time must not count as idle: %+v", v)
	}
	if v := Decide(Load{MemAvailable: int64(8 * config.GiB), UserIdle: time.Hour, IdleKnown: true}, h); !v.Allow {
		t.Fatalf("%+v", v)
	}
}

func TestDisplayAwake(t *testing.T) {
	const out = `Assertion status system-wide:
   BackgroundTask                 0
   UserIsActive                   1
   PreventUserIdleDisplaySleep    %s
   PreventUserIdleSystemSleep     1
Listed by owning process:
   pid 516(powerd): [0x1] 450:05:46 PreventUserIdleSystemSleep named: "Powerd - Prevent sleep while display is on"
`
	if parseDisplayAwake(fmt.Sprintf(out, "0")) {
		t.Fatal("0 assertions: display is not kept awake")
	}
	if !parseDisplayAwake(fmt.Sprintf(out, "2")) {
		t.Fatal("2 assertions: an app keeps the display awake")
	}
	if parseDisplayAwake("") {
		t.Fatal("no output")
	}
	h := config.Host{ReserveMemory: config.GiB, MaxCPUPercent: 75, IdleSeconds: 600}
	l := Load{MemAvailable: int64(8 * config.GiB), UserIdle: time.Hour, IdleKnown: true, DisplayAwake: true}
	if v := Decide(l, h); v.Allow || !v.UserActive {
		t.Fatalf("a video or a call means the owner is active: %+v", v)
	}
	h.IdleSeconds = 0
	if v := Decide(l, h); !v.Allow {
		t.Fatalf("without idle_seconds the display does not matter: %+v", v)
	}
}

func TestParsePSI(t *testing.T) {
	for in, want := range map[string]string{
		"some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n":   "normal",
		"some avg10=12.50 avg60=3.00 avg300=1.00 total=5\nfull avg10=40.00 avg60=0.00 avg300=0.00 total=0\n": "warning",
		"some avg10=31.00 avg60=3.00 avg300=1.00 total=5\n":                                                  "critical",
		"": "",
	} {
		if got := parsePSI(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestDecideConfigurableMemoryThresholds(t *testing.T) {
	h := config.Host{
		ReserveMemory:      2 * config.GiB,
		MinAvailableMemory: 3 * config.GiB,
		MaxMemoryPSI:       5,
		MaxCPUPercent:      75,
	}
	// Below min_available_memory (3GiB) even though above reserve_memory (2GiB).
	if v := Decide(Load{MemAvailable: int64(2500 * config.MiB), MemPSI: 0}, h); v.Allow || v.Cause != "low memory" || !strings.Contains(v.Reason, "min_available_memory") {
		t.Fatalf("expected low memory below min_available_memory, got %+v", v)
	}
	// Above max_memory_psi (5%) even though below hardcoded 10% warning.
	if v := Decide(Load{MemAvailable: int64(6 * config.GiB), MemPSI: 6.5, MemPressure: "normal"}, h); v.Allow || v.Cause != "memory pressure" || !strings.Contains(v.Reason, "limit 5%") {
		t.Fatalf("expected memory pressure above 5%%, got %+v", v)
	}
	// Within both limits.
	if v := Decide(Load{MemAvailable: int64(4 * config.GiB), MemPSI: 4.9, MemPressure: "normal"}, h); !v.Allow {
		t.Fatalf("within thresholds should allow: %+v", v)
	}
	// Raising max_memory_psi above 10% allows 12% PSI even though parsePSI labeled it warning.
	h.MaxMemoryPSI = 20
	if v := Decide(Load{MemAvailable: int64(4 * config.GiB), MemPSI: 12.5, MemPressure: "warning"}, h); !v.Allow {
		t.Fatalf("PSI below raised 20%% limit should allow: %+v", v)
	}
	// macOS (MemPSI == -1) still respects MemPressure warning/critical.
	if v := Decide(Load{MemAvailable: int64(8 * config.GiB), MemPSI: -1, MemPressure: "warning"}, h); v.Allow || v.Cause != "memory pressure" {
		t.Fatalf("macOS warning pressure must block: %+v", v)
	}
	// Fractional PSI limit formats cleanly without rounding to 0%.
	h.MaxMemoryPSI = 0.5
	if v := Decide(Load{MemAvailable: int64(8 * config.GiB), MemPSI: 0.8}, h); v.Allow || !strings.Contains(v.Reason, "limit 0.5%") {
		t.Fatalf("fractional PSI limit: %+v", v)
	}
}

func TestDecideMemoryWithHysteresis(t *testing.T) {
	h := config.Host{
		ReserveMemory:      2 * config.GiB,
		MinAvailableMemory: 3 * config.GiB,
		MaxMemoryPSI:       10,
	}
	// Not blocked: 3.1GiB and 8% PSI are allowed.
	if v := DecideMemoryWithHysteresis(Load{MemAvailable: int64(3100 * config.MiB), MemPSI: 8}, h, false); !v.Allow {
		t.Fatalf("open gate should allow above floor and below limit: %+v", v)
	}
	// Blocked: 3.2GiB (< 3GiB + 512MiB = 3.5GiB) stays blocked.
	if v := DecideMemoryWithHysteresis(Load{MemAvailable: int64(3200 * config.MiB), MemPSI: 1}, h, true); v.Allow || v.Cause != "low memory" {
		t.Fatalf("closed gate must require 512MiB reopen margin: %+v", v)
	}
	// Blocked: 6% PSI (> 10% * 0.5 = 5%) stays blocked even with 6GiB free.
	if v := DecideMemoryWithHysteresis(Load{MemAvailable: int64(6 * config.GiB), MemPSI: 6}, h, true); v.Allow || v.Cause != "memory pressure" {
		t.Fatalf("closed gate must require PSI <= half limit: %+v", v)
	}
	// Blocked: 3.5GiB free and 5% PSI reopens.
	if v := DecideMemoryWithHysteresis(Load{MemAvailable: int64(3584 * config.MiB), MemPSI: 5}, h, true); !v.Allow {
		t.Fatalf("past both hysteresis margins should reopen: %+v", v)
	}
}

func TestParseIOStatCPU(t *testing.T) {
	sample := `      cpu    load average
 us sy id   1m   5m   15m
 13  6 81  3.71 5.68 5.52
 42 18 40  3.71 5.68 5.52
`
	got, err := parseIOStatCPU(sample)
	if err != nil || got != 60 {
		t.Fatalf("parseIOStatCPU = (%v, %v), want (60, nil)", got, err)
	}
	// Single-row output (only boot average) must be rejected.
	onlyOne := `      cpu    load average
 us sy id   1m   5m   15m
 13  6 81  3.71 5.68 5.52
`
	if _, err := parseIOStatCPU(onlyOne); err == nil {
		t.Fatal("expected error when iostat prints fewer than 2 samples")
	}
}
