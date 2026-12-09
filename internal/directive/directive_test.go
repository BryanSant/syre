package directive

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// fakeLinks has no machine linked.
type fakeLinks struct{}

func (fakeLinks) Linked(string) bool                             { return false }
func (fakeLinks) Label(_ context.Context, machine string) string { return machine }
func (fakeLinks) Send(string, string, any) error                 { return fleet.ErrNoLink }
func (fakeLinks) SendOn(fleet.Link, string, any) error           { return fleet.ErrNoLink }

// recorder records the fleet events, audit rows (with the cause in their context) and
// pulse notes the Service makes.
type recorder struct {
	mu     sync.Mutex
	events []store.FleetEvent
	audits []store.AuditEvent
	causes []store.Cause
	pulses []string
}

func (r *recorder) Record(_ context.Context, e store.FleetEvent) store.FleetEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return e
}

func (r *recorder) count(sub string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, s := range r.pulses {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

type recAudit struct{ r *recorder }

func (a recAudit) Record(ctx context.Context, e store.AuditEvent) {
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	a.r.audits = append(a.r.audits, e)
	a.r.causes = append(a.r.causes, cause.From(ctx))
}

type recHub struct{ r *recorder }

func (recHub) KickScheduler()                   {}
func (recHub) AutopilotChanged(context.Context) {}
func (h recHub) NotifyExpiring(_ context.Context, _, _, summary string) {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	h.r.pulses = append(h.r.pulses, summary)
}

type nopUpdates struct{}

func (nopUpdates) Broadcast(protocol.FleetKind, any) {}

type fakeMachines struct{}

func (fakeMachines) Resolve(_ context.Context, ref string) string          { return ref }
func (fakeMachines) Policy(store.Worker) *protocol.MachinePolicy           { return nil }
func (fakeMachines) Lifts(context.Context, string) []protocol.PolicyLift   { return nil }
func (fakeMachines) Pins(context.Context, store.Worker) protocol.AgentPins { return nil }
func (fakeMachines) Facts(string) *protocol.MachineFacts                   { return nil }
func (fakeMachines) OSName(os string) string                               { return os }
func (fakeMachines) NoteBlock(string, string, string, string)              {}

// clock is an injectable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func TestExpiryTiming(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertWorker(ctx, store.Worker{
		ID: "w1", Name: "box", HostGroup: "box", OS: "linux", Arch: "amd64",
		Agents: []string{"mock"}, Status: store.WorkerOnline, LastSeenAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 25, 14, 0, 0, 0, time.UTC)
	clk := &clock{t: start}
	rec := &recorder{}
	s := New(Deps{
		Store: st, Links: fakeLinks{}, Timeline: rec, Audit: recAudit{rec}, Updates: nopUpdates{},
		Machines: fakeMachines{}, Hub: recHub{rec}, Now: clk.now,
	})
	userCtx := cause.With(ctx, store.Cause{Actor: store.ActorUser, ActorID: "alice", Confidence: store.ConfidenceCertain})

	if got := s.nextWake(ctx, start); got != idleDelay {
		t.Fatalf("idle wake %s, want %s", got, idleDelay)
	}

	until := start.Add(30 * time.Minute)
	d, err := s.Create(userCtx, Input{Kind: store.DirectiveMachinePause, Target: "w1", Until: &until, Reason: "lunch"})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.nextWake(ctx, start); got != 25*time.Minute {
		t.Fatalf("wake at start %s, want 25m", got)
	}

	clk.set(until.Add(-6 * time.Minute))
	s.Sweep(ctx)
	if n := rec.count(") expiring"); n != 0 {
		t.Fatalf("warning %s before the window: %d pulses", until.Add(-6*time.Minute), n)
	}

	clk.set(until.Add(-4 * time.Minute))
	if got := s.nextWake(ctx, clk.now()); got != 4*time.Minute {
		t.Fatalf("wake inside the window %s, want 4m (expiry, warning still pending)", got)
	}
	s.Sweep(ctx)
	s.Sweep(ctx)
	if n := rec.count(") expiring"); n != 1 {
		t.Fatalf("warning count %d, want 1 (second pass must not repeat): %v", n, rec.pulses)
	}
	if n := rec.count(") expired"); n != 0 {
		t.Fatalf("expired early: %v", rec.pulses)
	}
	if cur, err := st.GetDirective(ctx, d.ID); err != nil || cur.EndedAt != nil {
		t.Fatalf("directive ended inside the warning window: %+v %v", cur, err)
	}

	clk.set(until)
	if got := s.nextWake(ctx, clk.now()); got != 0 {
		t.Fatalf("wake at until %s, want 0", got)
	}
	if got := s.nextDelay(ctx); got != time.Second {
		t.Fatalf("due delay %s, want 1s", got)
	}
	s.Sweep(ctx)
	cur, err := st.GetDirective(ctx, d.ID)
	if err != nil || cur.EndedAt == nil || cur.EndedBy != "system" {
		t.Fatalf("after until: %+v %v", cur, err)
	}
	if n := rec.count(") expiring"); n != 1 {
		t.Fatalf("expiring pulses %d, want 1: %v", n, rec.pulses)
	}
	if n := rec.count(") expired"); n != 1 {
		t.Fatalf("expired pulses %d, want 1: %v", n, rec.pulses)
	}
	var expireAudits int
	for i, a := range rec.audits {
		if a.Action != AuditExpire {
			continue
		}
		expireAudits++
		if c := rec.causes[i]; c.Actor != store.ActorSystem || c.Source != "directive" {
			t.Fatalf("expire audit cause %+v", c)
		}
	}
	if expireAudits != 1 {
		t.Fatalf("expire audits %d, want 1: %+v", expireAudits, rec.audits)
	}
	var expired bool
	for _, e := range rec.events {
		if e.Kind == store.EventKindDirective && e.Action == actionExpired && e.WorkerID == "w1" {
			expired = true
		}
	}
	if !expired {
		t.Fatalf("no expired fleet event: %+v", rec.events)
	}

	// A clock jump past until expires and notifies expiry only.
	jumpStart := until.Add(time.Hour)
	clk.set(jumpStart)
	jumpUntil := jumpStart.Add(30 * time.Minute)
	d2, err := s.Create(userCtx, Input{Kind: store.DirectiveMachineDrain, Target: "w1", Until: &jumpUntil})
	if err != nil {
		t.Fatal(err)
	}
	clk.set(jumpUntil.Add(time.Minute))
	s.Sweep(ctx)
	cur, err = st.GetDirective(ctx, d2.ID)
	if err != nil || cur.EndedAt == nil || cur.EndedBy != "system" {
		t.Fatalf("jump expiry: %+v %v", cur, err)
	}
	if n := rec.count(") expiring"); n != 1 {
		t.Fatalf("clock jump sent a warning (expiring count %d): %v", n, rec.pulses)
	}
	if n := rec.count(") expired"); n != 2 {
		t.Fatalf("clock jump expired count %d, want 2: %v", n, rec.pulses)
	}
}
