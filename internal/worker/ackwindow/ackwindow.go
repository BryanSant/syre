// Package ackwindow is the flow control of syred's chunked streams over the hub link
// (blob uploads, relayed transfers): the sender numbers its chunks from 1, the receiver
// acknowledges them by number, and at most a window of chunks is in flight.
package ackwindow

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	// ErrStalled: the receiver acknowledged nothing for the stall time.
	ErrStalled = errors.New("the receiver stopped acknowledging")
	// ErrGone: the link carrying the stream ended.
	ErrGone = errors.New("the link ended")
)

// Window is one stream's acknowledgements. The zero value is not usable: call New.
type Window struct {
	mu     sync.Mutex
	acked  uint64
	err    error
	signal chan struct{} // capacity 1: acked or err changed
	failed chan struct{} // closed by the first Fail
}

// New returns a window with nothing acknowledged.
func New() *Window { return &Window{signal: make(chan struct{}, 1), failed: make(chan struct{})} }

// Failed is closed once the stream failed (Fail); Err says why.
func (w *Window) Failed() <-chan struct{} { return w.failed }

// Err is the stream's error (nil until Fail).
func (w *Window) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Ack records that the receiver has every chunk up to seq.
func (w *Window) Ack(seq uint64) {
	w.mu.Lock()
	w.acked = max(w.acked, seq)
	w.mu.Unlock()
	w.wake()
}

// Fail ends the stream with err (the first one wins): Wait returns it.
func (w *Window) Fail(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	first := w.err == nil
	if first {
		w.err = err
	}
	w.mu.Unlock()
	if first {
		close(w.failed)
	}
	w.wake()
}

func (w *Window) wake() {
	select {
	case w.signal <- struct{}{}:
	default:
	}
}

// Wait returns once chunk sent+1 may go: fewer than size chunks are unacknowledged. It
// fails with the stream's error (Fail), ErrStalled when nothing is acknowledged for
// stall, ErrGone when gone is closed (nil: never), or the context's error.
func (w *Window) Wait(ctx context.Context, sent, size uint64, stall time.Duration, gone <-chan struct{}) error {
	var timer *time.Timer
	for {
		w.mu.Lock()
		acked, err := w.acked, w.err
		w.mu.Unlock()
		if err != nil {
			return err
		}
		if sent-acked < size {
			return nil
		}
		if timer == nil {
			timer = time.NewTimer(stall)
			defer timer.Stop()
		}
		select {
		case <-w.signal:
			timer.Reset(stall)
		case <-timer.C:
			return ErrStalled
		case <-gone:
			return ErrGone
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
