package controller

import (
	"time"

	"github.com/BryanSant/syre/internal/clockskew"
	"github.com/BryanSant/syre/internal/protocol"
)

// Machine clock skew (SYR-Q73K8). The hub estimates each connected daemon's clock
// minus its own from the times the daemon stamps on what it sends: worker.hello and
// unspooled messages (stamped just before sending) and spooled records (Envelope.Sent,
// stamped when streamed). Liveness never uses it: a heartbeat is live or replayed by
// spool sequence (onWorkerHeartbeat). It is shown on the machine, warned about past
// clockskew.WarnAfter, and turns replayed vitals' times into hub times.

// observeSkew records env's send stamp, received at now, and logs a clock that crosses
// the warning threshold. It reports whether it crossed (the fleet view changed).
func (h *Hub) observeSkew(wc *workerConn, env protocol.Envelope, now time.Time) bool {
	switch {
	case !env.Sent.IsZero():
		wc.skew.Observe(env.Sent, now)
	case env.Seq == 0:
		wc.skew.Observe(env.TS, now)
	default:
		return false // a spooled record from an older daemon: stamped when spooled, not sent
	}
	off, ok := wc.skew.Offset()
	if !ok {
		return false
	}
	bad := clockskew.Abs(off) > clockskew.WarnAfter
	if wc.skewBad.Swap(bad) == bad {
		return false
	}
	if bad {
		h.logger.Warn("machine's clock is off from the hub's; fix its time sync (grant expiry and other deadlines assume close clocks)",
			"worker_id", wc.id, "name", wc.name, "skew", skewText(off))
	} else {
		h.logger.Info("machine's clock is back in sync with the hub's", "worker_id", wc.id, "name", wc.name, "skew", skewText(off))
	}
	return true
}

// skewText is "114s slow" / "10m0s fast".
func skewText(off time.Duration) string {
	off = off.Round(time.Second)
	if off < 0 {
		return (-off).String() + " slow"
	}
	return off.String() + " fast"
}

// workerSkew returns the connected daemon's clock minus the hub's.
func (h *Hub) workerSkew(workerID string) (time.Duration, bool) {
	wc := h.workerConnFor(workerID)
	if wc == nil {
		return 0, false
	}
	return wc.skew.Offset()
}

// hubTime turns a time the daemon stamped into hub time.
func (wc *workerConn) hubTime(t time.Time) time.Time {
	if off, ok := wc.skew.Offset(); ok {
		return t.Add(-off)
	}
	return t
}

// decorateSkew adds the machine's clock skew to its fleet view.
func (h *Hub) decorateSkew(v *WorkerStatusView) {
	off, ok := h.workerSkew(v.ID)
	if !ok {
		return
	}
	ms := off.Milliseconds()
	v.ClockSkewMS = &ms
	v.ClockSkewWarn = clockskew.Abs(off) > clockskew.WarnAfter
}
