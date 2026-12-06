package events_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

type pinged struct {
	N int `json:"n"`
}

func (pinged) EventType() string { return "test.pinged" }

type other struct{}

func (other) EventType() string { return "test.other" }

// clock is a settable time for the bus.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newBus(t *testing.T) (*events.Bus, *eventsql.Outbox, *sql.DB, *clock) {
	t.Helper()
	st, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ob := eventsql.New(st.DB())
	b := events.New(ob, nil)
	// Ahead of the wall clock the outbox stamps appends with, so what is published now is
	// due on the bus's clock.
	c := &clock{t: time.Now().Add(time.Minute)}
	b.Now = c.now
	b.RetryMin, b.RetryMax, b.MaxAttempts = time.Second, 4*time.Second, 4
	return b, ob, st.DB(), c
}

func outboxRows(t *testing.T, db *sql.DB, where string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM event_outbox WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Every subscriber of an event's type gets it once, with its outbox id; an event no one
// subscribes to is delivered to no one.
func TestPublishDeliversToEachSubscriberOnce(t *testing.T) {
	b, _, db, _ := newBus(t)
	ctx := context.Background()
	var mu sync.Mutex
	got := map[string][]int{}
	var ids []int64
	for _, name := range []string{"a", "b"} {
		events.On(b, name, func(_ context.Context, m events.Meta, ev pinged) error {
			mu.Lock()
			defer mu.Unlock()
			got[name] = append(got[name], ev.N)
			ids = append(ids, m.ID)
			return nil
		})
	}
	if err := b.Publish(ctx, pinged{N: 1}, pinged{N: 2}, other{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got["a"]) != 2 || got["a"][0] != 1 || got["a"][1] != 2 || len(got["b"]) != 2 {
		t.Fatalf("delivered %v", got)
	}
	if ids[0] == 0 || ids[0] != ids[1] {
		t.Fatalf("meta ids %v", ids)
	}
	if n := outboxRows(t, db, "delivered_at IS NULL"); n != 0 {
		t.Fatalf("%d events undelivered", n)
	}
}

// A failing handler is retried with backoff until it succeeds; a subscriber that already
// handled the event is not called again; a panic counts as a failure.
func TestFailingHandlerIsRetriedAlone(t *testing.T) {
	b, _, db, c := newBus(t)
	ctx := context.Background()
	var okCalls, flakyCalls int
	events.On(b, "ok", func(context.Context, events.Meta, pinged) error { okCalls++; return nil })
	events.On(b, "flaky", func(context.Context, events.Meta, pinged) error {
		flakyCalls++
		switch flakyCalls {
		case 1:
			return errors.New("the database is busy")
		case 2:
			panic("boom")
		}
		return nil
	})
	if err := b.Publish(ctx, pinged{N: 7}); err != nil {
		t.Fatal(err)
	}
	_ = b.Flush(ctx)
	if okCalls != 1 || flakyCalls != 1 {
		t.Fatalf("first pass: ok %d flaky %d", okCalls, flakyCalls)
	}
	_ = b.Flush(ctx) // not due yet
	if flakyCalls != 1 {
		t.Fatalf("retried before its backoff: %d", flakyCalls)
	}
	c.add(time.Second)
	_ = b.Flush(ctx) // panics
	c.add(2 * time.Second)
	_ = b.Flush(ctx) // succeeds
	if okCalls != 1 || flakyCalls != 3 {
		t.Fatalf("after retries: ok %d flaky %d", okCalls, flakyCalls)
	}
	if n := outboxRows(t, db, "delivered_at IS NOT NULL AND dead = 0 AND attempts = 2"); n != 1 {
		t.Fatal("the event is not recorded delivered after two failed attempts")
	}
}

// A handler that keeps failing is given up on after MaxAttempts; delivered events are
// pruned after Keep, dead ones after KeepDead.
func TestGivesUpAndPrunes(t *testing.T) {
	b, ob, db, c := newBus(t)
	ctx := context.Background()
	calls := 0
	events.On(b, "broken", func(context.Context, events.Meta, pinged) error { calls++; return errors.New("always") })
	_ = b.Publish(ctx, pinged{})
	for range 10 {
		_ = b.Flush(ctx)
		c.add(5 * time.Second)
	}
	if calls != 4 {
		t.Fatalf("calls %d, want MaxAttempts", calls)
	}
	if n := outboxRows(t, db, "dead = 1"); n != 1 {
		t.Fatal("not given up on")
	}
	_ = b.Publish(ctx, other{})
	_ = b.Flush(ctx)
	future := time.Now().Add(time.Hour)
	if n, err := ob.Prune(ctx, future, time.Now().Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune delivered: %d %v", n, err)
	}
	if n, err := ob.Prune(ctx, future, future); err != nil || n != 1 {
		t.Fatalf("prune dead: %d %v", n, err)
	}
}

// Run delivers what is published while it runs.
func TestRunDelivers(t *testing.T) {
	b, _, _, _ := newBus(t)
	b.Now = nil
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan int, 1)
	events.On(b, "x", func(_ context.Context, _ events.Meta, ev pinged) error { got <- ev.N; return nil })
	go b.Run(ctx)
	if err := b.Publish(ctx, pinged{N: 3}); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-got:
		if n != 3 {
			t.Fatalf("got %d", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not delivered")
	}
}

func TestSubscriberNamesAreUnique(t *testing.T) {
	b, _, _, _ := newBus(t)
	events.On(b, "same", func(context.Context, events.Meta, pinged) error { return nil })
	defer func() {
		if recover() == nil {
			t.Fatal("a second subscriber with the same name was accepted")
		}
	}()
	events.On(b, "same", func(context.Context, events.Meta, other) error { return nil })
}
