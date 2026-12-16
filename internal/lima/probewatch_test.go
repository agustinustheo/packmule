package lima

import (
	"reflect"
	"testing"
	"time"
)

func TestParseEtime(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"00:05":       5 * time.Second,
		"12:26":       12*time.Minute + 26*time.Second,
		"01:02:03":    time.Hour + 2*time.Minute + 3*time.Second,
		"2-01:00:00":  49 * time.Hour,
		"10-00:00:01": 240*time.Hour + time.Second,
	} {
		got, err := parseEtime(in)
		if err != nil || got != want {
			t.Errorf("parseEtime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "5", "a:b", "1-2"} {
		if _, err := parseEtime(bad); err == nil {
			t.Errorf("parseEtime(%q) must fail", bad)
		}
	}
}

func TestStuckSSH(t *testing.T) {
	ps := `  38583  38581   12:40 /opt/homebrew/bin/limactl
  38705  38583   12:26 /usr/bin/ssh
  38706  38583   00:40 /usr/bin/ssh
  38707  38583   05:00 /bin/sh
  38752      1   13:16 ssh: /x/ssh.sock [mux]
  38800  99999   30:00 ssh
  38801  38583 1-00:00:00 ssh
`
	got := stuckSSH(ps, 38583, 2*time.Minute)
	if want := []int{38705, 38801}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stuckSSH = %v, want %v", got, want)
	}
}
