package worker

import (
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/clockskew"
)

// The daemon's clock against the hub's (SYR-Q73K8). Every message the hub sends is
// stamped with the hub's time (Envelope.TS); the daemon estimates hub minus local from
// them, so checks against times the hub set (transfer grant expiry) use hub time even
// when this machine's clock is off. The estimate is saved in the state dir for the
// direct transfer receiver, a separate process sshd starts.

// hubClockSaveEvery is how often an unchanged estimate is saved again (it ages out
// after clockskew.MaxFileAge); hubClockSaveDelta is how far it must move to be saved
// sooner.
const (
	hubClockSaveEvery = time.Hour
	hubClockSaveDelta = time.Second
)

// hubClock tracks the hub's clock for one daemon.
type hubClock struct {
	est clockskew.Estimator

	mu      sync.Mutex
	hubID   string
	saved   time.Duration
	savedAt time.Time
	warned  bool
}

// setHubID records which hub the estimate is for (from worker.spool.resume).
func (c *hubClock) setHubID(id string) {
	c.mu.Lock()
	if id != c.hubID {
		c.hubID, c.savedAt = id, time.Time{}
	}
	c.mu.Unlock()
}

// observeHub records a hub message stamped at ts that arrived now, and saves the
// estimate when it moved.
func (d *Daemon) observeHub(ts, now time.Time) {
	c := &d.hubClock
	c.est.Observe(ts, now)
	off, ok := c.est.Offset()
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if bad := clockskew.Abs(off) > clockskew.WarnAfter; bad != c.warned {
		c.warned = bad
		if bad {
			d.logger.Warn("this machine's clock is off from the hub's; fix its time sync", "hub_minus_local", off.Round(time.Second).String())
		}
	}
	if !c.savedAt.IsZero() && clockskew.Abs(off-c.saved) < hubClockSaveDelta && now.Sub(c.savedAt) < hubClockSaveEvery {
		return
	}
	dir := d.stateDir()
	if dir == "" {
		return
	}
	if err := clockskew.Save(dir, clockskew.Saved{HubID: c.hubID, OffsetMS: off.Milliseconds(), MeasuredAt: now.UTC()}); err != nil {
		d.logger.Debug("save hub clock offset failed", "err", err)
		return
	}
	c.saved, c.savedAt = off, now
}

// hubNow is the hub's time now, as far as this daemon can tell (local time before it
// heard from a hub).
func (d *Daemon) hubNow() time.Time {
	now := time.Now()
	if off, ok := d.hubClock.est.Offset(); ok {
		return now.Add(off)
	}
	return now
}
