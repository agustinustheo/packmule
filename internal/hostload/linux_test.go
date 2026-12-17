//go:build linux

package hostload

import (
	"context"
	"testing"
	"time"
)

func TestSystemReusesRecentSnapshotOnLinux(t *testing.T) {
	s := &System{}
	t0 := time.Now()
	if _, err := s.Sample(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	firstDur := time.Since(t0)
	if firstDur < 900*time.Millisecond {
		t.Fatalf("first Sample took %s, expected ~1s measurement", firstDur)
	}
	// Simulate next agent pass 15s later: should reuse the cached snapshot with no 1s sleep.
	s.mu.Lock()
	s.prevAt = time.Now().Add(-15 * time.Second)
	s.mu.Unlock()
	t1 := time.Now()
	l, err := s.Sample(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	secondDur := time.Since(t1)
	if secondDur >= 500*time.Millisecond {
		t.Fatalf("cached Sample took %s, expected immediate delta without sleeping", secondDur)
	}
	if l.MemAvailable <= 0 {
		t.Fatalf("MemAvailable = %d, want > 0", l.MemAvailable)
	}
}
