package maintenance_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/maintenance/maintenancesql"
	"github.com/BryanSant/syre/internal/protocol"
)

// racingStore runs another writer's write (a tick, an edit) once, between a schedule's
// read and the next write of its row.
type racingStore struct {
	maintenance.Store
	mu     sync.Mutex
	before func()
}

func (r *racingStore) race(f func()) { r.mu.Lock(); r.before = f; r.mu.Unlock() }

func (r *racingStore) interleave() {
	r.mu.Lock()
	f := r.before
	r.before = nil
	r.mu.Unlock()
	if f != nil {
		f()
	}
}

func (r *racingStore) UpdateSchedule(ctx context.Context, s maintenance.Schedule, evs ...maintenance.Event) error {
	r.interleave()
	return r.Store.UpdateSchedule(ctx, s, evs...)
}

func (r *racingStore) FinishRun(ctx context.Context, res maintenance.Result, s maintenance.Schedule, evs ...maintenance.Event) (bool, error) {
	r.interleave()
	return r.Store.FinishRun(ctx, res, s, evs...)
}

// racingWorld is a world whose Service writes through a racingStore, and another
// Service (a second hub, or the same hub's tick, which takes no lock) over the plain
// store.
func racingWorld(t *testing.T) (*world, *racingStore, *maintenance.Service) {
	w := newWorld(t, maintenance.Config{})
	rs := &racingStore{Store: maintenancesql.New(w.db.DB(), w.ob)}
	w.svc = w.serviceOver(rs)
	return w, rs, w.service()
}

// A machine's late answer, judged while a tick defers the run it answers (still pending)
// to the next interval, keeps the tick's next run: it does not write back the next run
// it read, which would run the check again at once.
func TestAFinishRacingATickKeepsTheTicksNextRun(t *testing.T) {
	w, rs, other := racingWorld(t)
	v := w.create(t, maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "vps", Interval: "1h"})
	s := w.tickAt(t0)
	if len(s) != 1 {
		t.Fatalf("first tick sent %d, want 1", len(s))
	}
	late := t0.Add(time.Hour)
	w.clock.set(late)
	rs.race(func() { other.Tick(context.Background(), late) })
	w.answer(t, s[0], updates(0), "")
	w.checks() // the tick sent the outstanding run again

	got := w.schedule(t, v.SID)
	if !got.NextDue.Equal(t0.Add(2*time.Hour)) || got.Verdict != maintenance.VerdictOK {
		t.Fatalf("after the race: next due +%s, verdict %q; want +2h, ok", got.NextDue.Sub(t0), got.Verdict)
	}
	if again := w.tickAt(late.Add(5 * time.Minute)); len(again) != 0 {
		t.Fatalf("ran again in the interval the tick moved past: %+v", again)
	}
}

// An edit made while a tick starts the schedule's run keeps the tick's next run, and the
// tick's run is not started twice.
func TestAnEditRacingATickKeepsTheTicksNextRun(t *testing.T) {
	w, rs, other := racingWorld(t)
	v := w.create(t, maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "vps", Interval: "1h"})
	w.clock.set(t0)
	rs.race(func() { other.Tick(context.Background(), t0) })
	every := "2h"
	if _, err := w.svc.Update(context.Background(), v.SID, maintenance.Change{Interval: &every}); err != nil {
		t.Fatal(err)
	}
	if s := w.checks(); len(s) != 1 {
		t.Fatalf("the racing tick sent %d, want 1", len(s))
	}
	got := w.schedule(t, v.SID)
	if !got.NextDue.Equal(t0.Add(time.Hour)) || got.Interval() != 2*time.Hour {
		t.Fatalf("after the race: next due +%s, every %s; want +1h, 2h", got.NextDue.Sub(t0), got.Interval())
	}
	if again := w.tickAt(t0.Add(time.Minute)); len(again) != 0 {
		t.Fatalf("ran again before the tick's next run: %+v", again)
	}
}

// An answer judged while a person edits the schedule keeps the edit, and the verdict.
func TestAFinishRacingAnEditKeepsTheEdit(t *testing.T) {
	w, rs, other := racingWorld(t)
	v := w.create(t, maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "vps", Interval: "1h"})
	s := w.tickAt(t0)
	if len(s) != 1 {
		t.Fatalf("first tick sent %d, want 1", len(s))
	}
	off := false
	rs.race(func() {
		if _, err := other.Update(context.Background(), v.SID, maintenance.Change{Enabled: &off}); err != nil {
			t.Error(err)
		}
	})
	w.answer(t, s[0], updates(0), "")
	got := w.schedule(t, v.SID)
	if got.Enabled || got.Verdict != maintenance.VerdictOK {
		t.Fatalf("after the race: enabled %v, verdict %q; want false, ok", got.Enabled, got.Verdict)
	}
}
