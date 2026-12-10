package controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// The hub's shutdown cancels its background group's work and waits for it before it
// returns (and the store is closed), and refuses new work from then on: what the xAI
// balance refresh, the delayed autopilot broadcast and the domains' Background rely on.
func TestShutdownWaitsForTheHubsBackgroundWork(t *testing.T) {
	th := newTestHub(t)
	started := make(chan struct{})
	var finished atomic.Bool
	if !th.h.goBackground(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // work that takes a while to wind down
		finished.Store(true)
	}) {
		t.Fatal("the running hub refused background work")
	}
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := th.h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if !finished.Load() {
		t.Fatal("the shutdown returned before its background work ended")
	}
	if th.h.goBackground(func(context.Context) { t.Error("background work ran after the shutdown") }) {
		t.Fatal("the shut-down hub accepted background work")
	}
}
