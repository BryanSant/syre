// Package events is the hub's event bus (docs/design/modules.md, "Events"). Domains
// react to each other through typed events instead of calling into each other or
// reading each other's tables: delivery publishes MergeLanded and the pipeline domain
// queues a run; the pipeline domain publishes pipeline.RunFinished and the controller
// records a pulse trigger (F3 builds a release from it).
//
// Delivery is at least once, from a durable outbox in the hub's database:
//
//   - Publish appends events to the outbox; a domain store appends them in the same
//     transaction as the change they describe (eventsql.Outbox.AppendTx), so an event
//     exists if and only if its change committed. Then it Kicks the bus.
//   - The bus delivers each event to every subscriber of its type, in process, one
//     event at a time. A subscriber that returns an error (or panics) is retried with
//     backoff (RetryMin doubling to RetryMax) until it succeeds or MaxAttempts is spent;
//     subscribers that succeeded are not called again for that event.
//   - Delivered events are kept Keep, then pruned; events given up on are kept longer
//     for inspection.
//
// So a handler may see an event twice (the hub stopped after the handler ran but before
// the outbox recorded it), and events may arrive out of order after a retry. Handlers
// must be idempotent: key what they create by the event (Meta.ID) or by the facts in
// it, or say in a comment why a repeat is harmless.
package events

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Event is a typed domain event. EventType names it in the outbox and on the bus:
// "<domain>.<what happened>" ("pipeline.run_finished"). The type must be a struct
// whose zero value answers EventType; it is stored as JSON.
type Event interface {
	EventType() string
}

// Draft is an event encoded for the outbox.
type Draft struct {
	Type    string
	Payload []byte
}

// Encode encodes ev for the outbox.
func Encode(ev Event) (Draft, error) {
	b, err := json.Marshal(ev, protocol.JSONOptions)
	if err != nil {
		return Draft{}, fmt.Errorf("encode %s: %w", ev.EventType(), err)
	}
	return Draft{Type: ev.EventType(), Payload: b}, nil
}

// Record is an event in the outbox.
type Record struct {
	ID        int64
	Type      string
	Payload   []byte
	CreatedAt time.Time
	// Attempts counts failed delivery attempts; Handled names the subscribers that
	// handled it already.
	Attempts int
	Handled  []string
}

// Meta is what a handler learns about the event besides its payload.
type Meta struct {
	// ID is the event's outbox id: unique and stable across redeliveries.
	ID int64
	At time.Time
}

// Store is the durable outbox.
type Store interface {
	// Append records events in a transaction of its own.
	Append(ctx context.Context, drafts ...Draft) error
	// Due returns undelivered events whose next attempt is at or before now, oldest
	// first.
	Due(ctx context.Context, now time.Time, limit int) ([]Record, error)
	// Handled records that subscriber handled event id.
	Handled(ctx context.Context, id int64, subscriber string) error
	// Retry records a failed attempt: attempts so far, when to try again, why.
	Retry(ctx context.Context, id int64, attempts int, next time.Time, why string) error
	// Delivered marks event id delivered to every subscriber; with dead set the bus gave
	// up on it instead.
	Delivered(ctx context.Context, id int64, at time.Time, dead bool) error
	// Prune deletes events delivered before delivered, and events given up on before
	// dead.
	Prune(ctx context.Context, delivered, dead time.Time) (int64, error)
}

// Defaults of a Bus's tunables.
const (
	DefaultRetryMin    = time.Second
	DefaultRetryMax    = 10 * time.Minute
	DefaultMaxAttempts = 50
	DefaultKeep        = 7 * 24 * time.Hour
	DefaultKeepDead    = 30 * 24 * time.Hour
	// pollEvery bounds how long a due retry waits when nothing kicks the bus.
	pollEvery = 30 * time.Second
	// pruneEvery is how often the bus prunes delivered events.
	pruneEvery = time.Hour
	// dueBatch is how many events one read of the outbox returns.
	dueBatch = 100
)

type subscriber struct {
	name string
	fn   func(ctx context.Context, rec Record) error
}

// Bus delivers the outbox's events to the subscribers registered in this process.
type Bus struct {
	store  Store
	logger *slog.Logger

	mu   sync.Mutex
	subs map[string][]subscriber // by event type
	seen map[string]bool         // subscriber names

	// deliverMu serializes delivery passes (Run's and Flush's).
	deliverMu sync.Mutex
	kick      chan struct{}

	// Tunables (tests shorten them); zero values take the defaults.
	RetryMin    time.Duration
	RetryMax    time.Duration
	MaxAttempts int
	Keep        time.Duration
	KeepDead    time.Duration
	Now         func() time.Time
}

// New returns a bus over st.
func New(st Store, logger *slog.Logger) *Bus {
	if logger == nil {
		logger = slog.Default()
	}
	return &Bus{store: st, logger: logger, subs: map[string][]subscriber{}, seen: map[string]bool{}, kick: make(chan struct{}, 1)}
}

// On subscribes fn, under the unique and stable name, to every event of E's type. The
// outbox remembers per event which names handled it, so a name must not change across
// restarts. Subscribe everything before Run starts: an event delivered while nobody is
// subscribed to its type counts as delivered.
func On[E Event](b *Bus, name string, fn func(ctx context.Context, m Meta, ev E) error) {
	var zero E
	typ := zero.EventType()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seen[name] {
		panic("events: two subscribers are named " + name)
	}
	b.seen[name] = true
	b.subs[typ] = append(b.subs[typ], subscriber{name: name, fn: func(ctx context.Context, rec Record) error {
		var ev E
		if err := json.Unmarshal(rec.Payload, &ev, protocol.JSONOptions); err != nil {
			return fmt.Errorf("decode %s %d: %w", typ, rec.ID, err)
		}
		return fn(ctx, Meta{ID: rec.ID, At: rec.CreatedAt}, ev)
	}})
}

// Publish appends events to the outbox and kicks the bus.
func (b *Bus) Publish(ctx context.Context, evs ...Event) error {
	drafts := make([]Draft, 0, len(evs))
	for _, ev := range evs {
		d, err := Encode(ev)
		if err != nil {
			return err
		}
		drafts = append(drafts, d)
	}
	if err := b.store.Append(ctx, drafts...); err != nil {
		return err
	}
	b.Kick()
	return nil
}

// Kick asks the bus to deliver soon (an event was appended).
func (b *Bus) Kick() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// Run delivers events until ctx ends.
func (b *Bus) Run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	nextPrune := b.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.kick:
		case <-timer.C:
		}
		wait := pollEvery
		if next, err := b.deliverDue(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			b.logger.Warn("event delivery pass failed", "err", err)
		} else if !next.IsZero() {
			wait = min(wait, max(next.Sub(b.now()), 0))
		}
		if now := b.now(); !now.Before(nextPrune) {
			nextPrune = now.Add(pruneEvery)
			if n, err := b.store.Prune(ctx, now.Add(-b.keep()), now.Add(-b.keepDead())); err != nil {
				b.logger.Warn("pruning delivered events failed", "err", err)
			} else if n > 0 {
				b.logger.Debug("pruned delivered events", "events", n)
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
	}
}

// Flush delivers every due event now, as Run would.
func (b *Bus) Flush(ctx context.Context) error {
	_, err := b.deliverDue(ctx)
	return err
}

// deliverDue delivers the due events; it returns when the earliest retry it scheduled
// is due (zero: none).
func (b *Bus) deliverDue(ctx context.Context) (time.Time, error) {
	b.deliverMu.Lock()
	defer b.deliverMu.Unlock()
	var next time.Time
	for {
		recs, err := b.store.Due(ctx, b.now(), dueBatch)
		if err != nil {
			return next, err
		}
		for _, rec := range recs {
			at, err := b.deliver(ctx, rec)
			if err != nil {
				return next, err
			}
			if !at.IsZero() && (next.IsZero() || at.Before(next)) {
				next = at
			}
		}
		if len(recs) < dueBatch {
			return next, nil
		}
	}
}

// deliver hands rec to each subscriber that has not handled it yet. It returns when to
// try again (zero: delivered or given up); an error is the outbox's own.
func (b *Bus) deliver(ctx context.Context, rec Record) (time.Time, error) {
	b.mu.Lock()
	subs := slices.Clone(b.subs[rec.Type])
	b.mu.Unlock()
	var failed []error
	for _, s := range subs {
		if slices.Contains(rec.Handled, s.name) {
			continue
		}
		if err := call(ctx, s, rec); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", s.name, err))
			continue
		}
		if err := b.store.Handled(ctx, rec.ID, s.name); err != nil {
			return time.Time{}, err
		}
	}
	now := b.now()
	if len(failed) == 0 {
		return time.Time{}, b.store.Delivered(ctx, rec.ID, now, false)
	}
	err := errors.Join(failed...)
	attempts := rec.Attempts + 1
	if attempts >= b.maxAttempts() {
		b.logger.Error("event delivery gave up", "event", rec.Type, "id", rec.ID, "attempts", attempts, "err", err)
		return time.Time{}, b.store.Delivered(ctx, rec.ID, now, true)
	}
	at := now.Add(b.backoff(attempts))
	b.logger.Warn("event handler failed; retrying", "event", rec.Type, "id", rec.ID, "attempt", attempts, "at", at, "err", err)
	return at, b.store.Retry(ctx, rec.ID, attempts, at, err.Error())
}

// call runs one handler, turning a panic into an error.
func call(ctx context.Context, s subscriber, rec Record) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return s.fn(ctx, rec)
}

// backoff is the wait after the attempts-th failure: RetryMin doubling to RetryMax.
func (b *Bus) backoff(attempts int) time.Duration {
	lo, hi := b.RetryMin, b.RetryMax
	if lo <= 0 {
		lo = DefaultRetryMin
	}
	if hi <= 0 {
		hi = DefaultRetryMax
	}
	d := lo
	for i := 1; i < attempts && d < hi; i++ {
		d *= 2
	}
	return min(d, hi)
}

func (b *Bus) maxAttempts() int {
	if b.MaxAttempts > 0 {
		return b.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (b *Bus) keep() time.Duration {
	if b.Keep > 0 {
		return b.Keep
	}
	return DefaultKeep
}

func (b *Bus) keepDead() time.Duration {
	if b.KeepDead > 0 {
		return b.KeepDead
	}
	return DefaultKeepDead
}

func (b *Bus) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}
