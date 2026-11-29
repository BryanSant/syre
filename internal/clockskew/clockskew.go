// Package clockskew estimates how far another machine's clock is from this one's
// (SYR-Q73K8).
//
// Liveness never depends on it: the hub tells a live heartbeat from a replayed one by
// spool sequence, not by age. The estimate is shown to the user (a skewed clock breaks
// other things: grant expiry, TTLs) and turns times another machine reports into local
// ones.
//
// Each message carries the time its sender stamped it; received at local time r, it
// gives the sample ts - r = offset - delay. Delay is never negative, so the largest
// sample in a window is the tightest estimate. Samples age out after two windows, so
// a clock that is stepped is followed within that time.
package clockskew

import (
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Window is how long one bucket of samples is kept; the estimate covers the current
// bucket and the previous one.
const Window = time.Minute

// WarnAfter is the skew above which a clock is reported as wrong.
const WarnAfter = 30 * time.Second

// Estimator tracks one remote clock's offset from the local one (remote minus local).
// The zero value is ready to use.
type Estimator struct {
	mu        sync.Mutex
	start     time.Time // start of the current bucket (local time)
	cur, prev sample
}

type sample struct {
	ok  bool
	off time.Duration
}

func (s *sample) add(off time.Duration) {
	if !s.ok || off > s.off {
		s.ok, s.off = true, off
	}
}

// Observe records a message the remote stamped at remote and that arrived at local.
// A zero remote is ignored.
func (e *Estimator) Observe(remote, local time.Time) {
	if remote.IsZero() {
		return
	}
	off := remote.Round(0).Sub(local.Round(0))
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.start.IsZero():
		e.start = local
	case local.Sub(e.start) >= 2*Window || local.Before(e.start):
		e.start, e.cur, e.prev = local, sample{}, sample{}
	case local.Sub(e.start) >= Window:
		e.start, e.prev, e.cur = local, e.cur, sample{}
	}
	e.cur.add(off)
}

// Offset returns the remote clock minus the local one, and false before any sample.
func (e *Estimator) Offset() (time.Duration, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.cur.ok && e.prev.ok:
		return max(e.cur.off, e.prev.off), true
	case e.cur.ok:
		return e.cur.off, true
	case e.prev.ok:
		return e.prev.off, true
	}
	return 0, false
}

// Abs is |d|.
func Abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// --- the daemon's offset to its hub, on disk ----------------------------------------

// FileName is the file in a daemon's state directory that holds its offset to the hub,
// for processes that are not the daemon (the direct transfer receiver sshd starts).
const FileName = "clock-offset.json"

// MaxFileAge is how old a saved offset may be and still be used.
const MaxFileAge = 24 * time.Hour

// Saved is a daemon's measured offset to its hub (hub minus local).
type Saved struct {
	HubID      string    `json:"hub_id,omitempty"`
	OffsetMS   int64     `json:"offset_ms"`
	MeasuredAt time.Time `json:"measured_at"`
}

// Save writes s to stateDir atomically.
func Save(stateDir string, s Saved) error {
	if stateDir == "" {
		return errors.New("no state directory")
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, FileName+".*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(stateDir, FileName)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// HubOffset returns the offset saved in stateDir for hubID (hub minus local), or 0
// when none is saved for that hub, or it is older than MaxFileAge at now. A file saved
// without a hub id applies to any hub.
func HubOffset(stateDir, hubID string, now time.Time) time.Duration {
	b, err := os.ReadFile(filepath.Join(stateDir, FileName))
	if err != nil {
		return 0
	}
	var s Saved
	if json.Unmarshal(b, &s) != nil {
		return 0
	}
	if s.HubID != "" && hubID != "" && s.HubID != hubID {
		return 0
	}
	if age := now.Sub(s.MeasuredAt); age < 0 || age > MaxFileAge {
		return 0
	}
	return time.Duration(s.OffsetMS) * time.Millisecond
}
