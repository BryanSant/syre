package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/clockskew"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/coder/websocket"
)

// skewedWorker is a fake syred whose clock is skew off the hub's: it stamps every
// envelope (TS, Sent) and heartbeat (At) with its own time, as a real one does.
type skewedWorker struct {
	*fakeWorker
	skew time.Duration
}

func (sw skewedWorker) now() time.Time { return time.Now().Add(sw.skew).UTC() }

// sendAt sends msgType stamped ts; seq > 0 makes it a spooled record streamed at sent.
func (sw skewedWorker) sendAt(seq uint64, msgType string, ts, sent time.Time, payload any) {
	sw.t.Helper()
	raw, err := json.Marshal(struct {
		Type    string    `json:"type"`
		TS      time.Time `json:"ts"`
		Payload any       `json:"payload"`
	}{msgType, ts, payload}, protocol.JSONOptions)
	if err != nil {
		sw.t.Fatal(err)
	}
	if seq > 0 {
		raw = protocol.WithSeqSent(raw, seq, sent)
	}
	if err := sw.conn.Write(sw.ctx, websocket.MessageText, raw); err != nil {
		sw.t.Fatalf("write %s: %v", msgType, err)
	}
}

// heartbeat sends a live heartbeat as spooled record seq, sampled and streamed now.
func (sw skewedWorker) heartbeat(seq uint64) {
	now := sw.now()
	sw.sendAt(seq, protocol.MsgWorkerHeartbeat, now, now, protocol.WorkerHeartbeatPayload{
		Metrics: &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 100, MemTotalMB: 1000}, At: now,
	})
}

// dialSkewed connects a spooling fake syred whose clock is skew off, with last records
// spooled before its hello.
func (th *testHub) dialSkewed(t *testing.T, id string, skew time.Duration, last uint64) skewedWorker {
	t.Helper()
	sw := skewedWorker{fakeWorker: th.dialPeer(t, "/ws/worker", false), skew: skew}
	now := sw.now()
	sw.sendAt(0, protocol.MsgWorkerHello, now, time.Time{}, protocol.WorkerHelloPayload{
		Worker: testWorkerInfo(id, id),
		Spool:  &protocol.SpoolHello{Epoch: "e1", FirstSeq: 1, LastSeq: last},
	})
	sw.expect(protocol.MsgWorkerSpoolResume, 5*time.Second)
	waitFor(t, 5*time.Second, "registration", func() bool { return th.h.IsWorkerConnected(id) })
	return sw
}

func workerOf(t *testing.T, th *testHub, id string) store.Worker {
	t.Helper()
	w, err := th.st.GetWorker(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// A machine whose clock is minutes off stays online: its live heartbeats count, so the
// reaper never drops it and its observed sessions do not flap to completed and back
// (SYR-Q73K8: bocaminipc, 114 s slow, was dropped every 2 min 45 s). Its skew shows in
// the fleet view with a warning.
func TestSkewedMachineStaysOnline(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		skew time.Duration
	}{
		{"2 minutes slow", -2 * time.Minute},
		{"10 minutes fast", 10 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			th := newTestHub(t)
			ctx := context.Background()
			th.h.StaleWorkerTimeout = time.Second
			const wid = "w-skew"
			sw := th.dialSkewed(t, wid, c.skew, 0)

			seq := uint64(1)
			sw.sendAt(seq, protocol.MsgExternalSession, sw.now(), sw.now(), protocol.ExternalSessionPayload{
				ExternalID: "pid-7", Agent: "claude", Cwd: "/r", Status: "working", Source: protocol.ObservedSourceHook,
			})
			var sessionID string
			waitFor(t, 5*time.Second, "observed session", func() bool {
				ts, _ := th.st.ListTasks(ctx, "", wid, 10)
				for _, tk := range ts {
					if tk.Origin == protocol.TaskOriginExternal {
						sessionID = tk.ID
						return true
					}
				}
				return false
			})

			registered := workerOf(t, th, wid).LastSeenAt
			// Three stale-worker timeouts with a heartbeat every 400 ms; the reaper runs
			// once the hub has applied each one. The reaper judges last_seen_at by the
			// hub's real clock, so the 400 ms are wall time that has to pass.
			for range 8 {
				time.Sleep(400 * time.Millisecond)
				seq++
				sw.heartbeat(seq)
				waitSpoolApplied(t, th.h, wid, seq)
				th.h.reapStaleWorkers(ctx)
				if !th.h.IsWorkerConnected(wid) || workerOf(t, th, wid).Status != store.WorkerOnline {
					t.Fatalf("machine reaped after heartbeat %d", seq)
				}
			}
			if w := workerOf(t, th, wid); !w.LastSeenAt.After(registered) {
				t.Fatalf("last_seen_at stayed at registration (%v)", w.LastSeenAt)
			}
			if th.h.WorkerMetrics(wid) == nil {
				t.Fatal("live vitals were not taken")
			}
			if st := mustTask(t, th.st, sessionID).Status; protocol.IsTerminalTaskStatus(st) {
				t.Fatalf("observed session went %s", st)
			}

			off, ok := th.h.workerSkew(wid)
			if !ok || clockskew.Abs(off-c.skew) > 2*time.Second {
				t.Fatalf("measured skew %v %v, want about %v", off, ok, c.skew)
			}
			v := toWorkerView(workerOf(t, th, wid), 0, nil)
			th.h.decorateSpool(&v)
			if v.ClockSkewMS == nil || !v.ClockSkewWarn || clockskew.Abs(time.Duration(*v.ClockSkewMS)*time.Millisecond-c.skew) > 2*time.Second {
				t.Fatalf("fleet view skew %v warn %v", v.ClockSkewMS, v.ClockSkewWarn)
			}
		})
	}
}

// Real replays are still history, on any clock: heartbeats spooled before the hello
// (while the replay runs) and one that waited in syred's queue past lateVitalsAfter by
// syred's own clock are stored at their own time, hub-relative, and do not count as
// the machine being alive.
func TestReplayedHeartbeatsStayHistoryWithSkew(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	const wid = "w-replay"
	skew := 10 * time.Minute
	sw := th.dialSkewed(t, wid, skew, 3)
	registered := workerOf(t, th, wid).LastSeenAt
	m := &protocol.WorkerMetrics{CPUPercent: 50, MemUsedMB: 500, MemTotalMB: 1000}

	// Spooled before the hello: one sampled just now (still a replay), one 2 h ago.
	now := sw.now()
	sw.sendAt(1, protocol.MsgWorkerHeartbeat, now, now, protocol.WorkerHeartbeatPayload{Metrics: m, At: now})
	sw.sendAt(2, protocol.MsgWorkerHeartbeat, now.Add(-2*time.Hour), now, protocol.WorkerHeartbeatPayload{Metrics: m, At: now.Add(-2 * time.Hour)})
	waitFor(t, 5*time.Second, "replay applied", func() bool { return appliedSeq(th, wid) == 2 })
	sw.sendAt(0, protocol.MsgWorkerSpoolCaughtUp, sw.now(), time.Time{}, protocol.SpoolAck{Seq: 3})
	waitFor(t, 5*time.Second, "replay done", func() bool {
		wc := th.h.workerConnFor(wid)
		return wc != nil && wc.replayDone.Load()
	})
	// After the replay: one that sat 5 minutes in syred's queue.
	queued := sw.now().Add(-5 * time.Minute)
	sw.sendAt(4, protocol.MsgWorkerHeartbeat, queued, sw.now(), protocol.WorkerHeartbeatPayload{Metrics: m, At: queued})
	waitFor(t, 5*time.Second, "queued heartbeat applied", func() bool { return appliedSeq(th, wid) == 4 })

	if th.h.WorkerMetrics(wid) != nil {
		t.Fatal("a replayed heartbeat was taken as live vitals")
	}
	if w := workerOf(t, th, wid); w.LastSeenAt.After(registered) {
		t.Fatal("a replayed heartbeat touched the machine")
	}

	th.h.flushVitals(ctx, true)
	vs, err := th.st.ListVitals(ctx, time.Now().Add(-3*time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var sawOld, sawQueued bool
	for _, v := range vs {
		if v.WorkerID != wid {
			continue
		}
		if v.At.After(time.Now().Add(2 * time.Minute)) {
			t.Fatalf("replayed vitals stored at the machine's clock: %v", v.At)
		}
		sawOld = sawOld || clockskew.Abs(v.At.Sub(time.Now().Add(-2*time.Hour))) < 3*time.Minute
		sawQueued = sawQueued || clockskew.Abs(v.At.Sub(time.Now().Add(-5*time.Minute))) < 3*time.Minute
	}
	if !sawOld || !sawQueued {
		t.Fatalf("replayed vitals not stored at hub-relative times (old %v, queued %v): %+v", sawOld, sawQueued, vs)
	}

	// The next live one counts.
	sw.heartbeat(5)
	waitFor(t, 5*time.Second, "live heartbeat", func() bool { return th.h.WorkerMetrics(wid) != nil })
}

// waitSpoolApplied waits until the hub has applied workerID's spooled record seq.
func waitSpoolApplied(t *testing.T, h *Hub, workerID string, seq uint64) {
	t.Helper()
	waitFor(t, 20*time.Second, fmt.Sprintf("record %d of %s applied", seq, workerID), func() bool {
		h.mu.RLock()
		wc := h.workers[workerID]
		h.mu.RUnlock()
		if wc == nil || wc.spool == nil {
			return false
		}
		wc.spool.mu.Lock()
		defer wc.spool.mu.Unlock()
		return wc.spool.applied >= seq
	})
}
