package clockskew

import (
	"testing"
	"time"
)

func TestEstimatorTakesTheLeastDelayedSample(t *testing.T) {
	var e Estimator
	if _, ok := e.Offset(); ok {
		t.Fatal("offset before any sample")
	}
	base := time.Now()
	skew := -114 * time.Second // the remote is slow
	// Delays of 400, 20 and 90 ms: the 20 ms one is the closest to the true offset.
	for i, d := range []time.Duration{400 * time.Millisecond, 20 * time.Millisecond, 90 * time.Millisecond} {
		local := base.Add(time.Duration(i) * time.Second)
		e.Observe(local.Add(skew).Add(-d), local)
	}
	if off, ok := e.Offset(); !ok || off != skew-20*time.Millisecond {
		t.Fatalf("offset %v %v, want %v", off, ok, skew-20*time.Millisecond)
	}
	e.Observe(time.Time{}, base) // ignored
	if off, _ := e.Offset(); off != skew-20*time.Millisecond {
		t.Fatalf("a zero stamp moved the offset to %v", off)
	}
}

// A remote clock that is corrected is followed within two windows, even when it moves
// back (the larger old samples age out).
func TestEstimatorFollowsAStepWithinTwoWindows(t *testing.T) {
	var e Estimator
	base := time.Now()
	e.Observe(base.Add(10*time.Minute), base)
	if off, _ := e.Offset(); off != 10*time.Minute {
		t.Fatalf("offset %v", off)
	}
	// The remote's clock is fixed: it now agrees with the local one.
	for i := 1; i <= 5; i++ {
		at := base.Add(time.Duration(i) * Window / 2)
		e.Observe(at, at)
	}
	if off, _ := e.Offset(); off != 0 {
		t.Fatalf("after the step the offset is still %v", off)
	}
}

func TestSavedOffsetIsPerHubAndAgesOut(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if got := HubOffset(dir, "hub-a", now); got != 0 {
		t.Fatalf("no file: %v", got)
	}
	if err := Save(dir, Saved{HubID: "hub-a", OffsetMS: 114_000, MeasuredAt: now}); err != nil {
		t.Fatal(err)
	}
	if got := HubOffset(dir, "hub-a", now); got != 114*time.Second {
		t.Fatalf("hub-a: %v", got)
	}
	if got := HubOffset(dir, "hub-b", now); got != 0 {
		t.Fatalf("another hub: %v", got)
	}
	if got := HubOffset(dir, "hub-a", now.Add(MaxFileAge+time.Minute)); got != 0 {
		t.Fatalf("stale: %v", got)
	}
}
