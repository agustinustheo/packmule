//go:build darwin

package hostload

import (
	"context"
	"testing"
	"time"
)

func TestSystemBackgroundSamplerAvoidsBlockingOnDarwin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &System{}
	s.Start(ctx, 5*time.Second)

	// Wait for the initial background 1s sample to populate cache.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, ok := s.cachedCPU(); ok {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, _, ok := s.cachedCPU(); !ok {
		t.Fatal("background sampler did not populate cached CPU within 5s")
	}
	t0 := time.Now()
	l, err := s.Sample(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > 500*time.Millisecond {
		t.Fatalf("Sample with active background sampler took %s, want < 500ms", d)
	}
	if l.MemTotal <= 0 || l.MemAvailable <= 0 {
		t.Fatalf("unexpected memory stats: %+v", l)
	}
}
