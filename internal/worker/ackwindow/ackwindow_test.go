package ackwindow

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWait(t *testing.T) {
	ctx := context.Background()
	w := New()
	// Room in the window: no wait.
	if err := w.Wait(ctx, 3, 4, time.Second, nil); err != nil {
		t.Fatal(err)
	}
	// Full until an ack comes.
	go func() { time.Sleep(20 * time.Millisecond); w.Ack(2) }()
	if err := w.Wait(ctx, 4, 4, 5*time.Second, nil); err != nil {
		t.Fatal(err)
	}
	// An older ack changes nothing.
	w.Ack(1)
	if err := w.Wait(ctx, 5, 4, 50*time.Millisecond, nil); err != nil {
		t.Fatalf("acked went backwards: %v", err)
	}
	if err := w.Wait(ctx, 6, 4, 50*time.Millisecond, nil); !errors.Is(err, ErrStalled) {
		t.Fatalf("stalled: %v", err)
	}
	gone := make(chan struct{})
	close(gone)
	if err := w.Wait(ctx, 6, 4, time.Second, gone); !errors.Is(err, ErrGone) {
		t.Fatalf("gone: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := w.Wait(cctx, 6, 4, time.Second, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	// The first failure wins, and is reported even with room in the window.
	boom := errors.New("boom")
	w.Fail(boom)
	w.Fail(errors.New("later"))
	select {
	case <-w.Failed():
	default:
		t.Fatal("Failed not closed")
	}
	if err := w.Wait(ctx, 0, 4, time.Second, nil); !errors.Is(err, boom) || !errors.Is(w.Err(), boom) {
		t.Fatalf("failed: %v / %v", err, w.Err())
	}
}
