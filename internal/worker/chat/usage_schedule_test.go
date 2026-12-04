package chat

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// schedClock is a settable clock for schedule tests.
type schedClock struct{ t time.Time }

func (c *schedClock) Now() time.Time          { return c.t }
func (c *schedClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// fixedBetween picks a fixed fraction of every range (0: the low bound, 1: the high).
func fixedBetween(frac float64) func(lo, hi time.Duration) time.Duration {
	return func(lo, hi time.Duration) time.Duration { return lo + time.Duration(float64(hi-lo)*frac) }
}

func newTestSchedule(clock *schedClock, frac float64) *UsageSchedule {
	return NewUsageSchedule(UsageScheduleOptions{Now: clock.Now, Between: fixedBetween(frac)})
}

func TestRandBetweenStaysInBounds(t *testing.T) {
	for range 2000 {
		if d := randBetween(UsageIdleMin, UsageIdleMax); d < UsageIdleMin || d > UsageIdleMax {
			t.Fatalf("randBetween = %v", d)
		}
	}
	if d := randBetween(time.Minute, time.Minute); d != time.Minute {
		t.Fatalf("empty range = %v", d)
	}
}

func TestUsageScheduleIdleBounds(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	for _, frac := range []float64{0, 0.5, 1} {
		s := newTestSchedule(clock, frac)
		if !s.Due("a") {
			t.Fatal("a new account without a start spread is due at once")
		}
		s.Checked("a")
		next := s.Next("a").Sub(clock.Now())
		if next < UsageIdleMin || next > UsageIdleMax {
			t.Fatalf("frac %v: idle next = %v", frac, next)
		}
		if s.Due("a") {
			t.Fatal("due right after a check")
		}
	}
}

func TestUsageScheduleStartSpread(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := NewUsageSchedule(UsageScheduleOptions{Now: clock.Now, Between: fixedBetween(1), StartSpread: 2 * time.Minute})
	if s.Due("a") {
		t.Fatal("an account with nothing saved must wait within the start spread")
	}
	clock.Advance(2 * time.Minute)
	if !s.Due("a") {
		t.Fatal("not due after the start spread")
	}
}

func TestUsageScheduleRiderPushesPollOut(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := newTestSchedule(clock, 0)
	s.Checked("a") // next at +40
	clock.Advance(30 * time.Minute)
	s.Rider("a", time.Time{})
	if got := s.Next("a").Sub(clock.Now()); got != UsageIdleMin {
		t.Fatalf("rider next = %v from now, want %v", got, UsageIdleMin)
	}
	// An older rider never pulls the poll in.
	before := s.Next("a")
	s.Rider("a", clock.Now().Add(-time.Hour))
	if !s.Next("a").Equal(before) {
		t.Fatal("an old rider moved the poll")
	}
}

func TestUsageScheduleActivityPullsPollIn(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := newTestSchedule(clock, 1) // idle 80, active 30
	s.Checked("a")
	last := clock.Now()
	clock.Advance(5 * time.Minute)
	if !s.Active("a") {
		t.Fatal("activity did not pull the poll in")
	}
	if got := s.Next("a").Sub(last); got != UsageActiveMax {
		t.Fatalf("active next = %v after the last check", got)
	}
	// Drawn once per check: more activity doesn't move it again.
	s.between = fixedBetween(0)
	if s.Active("a") {
		t.Fatal("activity moved the poll twice in one check")
	}
	// After the next check it can pull in again, never sooner than 10 minutes.
	s.Checked("a")
	if !s.Active("a") || s.Next("a").Sub(clock.Now()) != UsageActiveMin {
		t.Fatalf("active next after a new check = %v", s.Next("a").Sub(clock.Now()))
	}
}

func TestUsageScheduleActivityIgnoredWhileRidersFlow(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := newTestSchedule(clock, 0)
	s.Checked("a")
	s.Rider("a", time.Time{})
	if s.Active("a") {
		t.Fatal("activity pulled in a poll although the sessions report usage")
	}
	clock.Advance(UsageActiveMax + time.Minute)
	if !s.Active("a") {
		t.Fatal("activity ignored long after the last rider")
	}
}

func TestUsageScheduleExpediteFloor(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := newTestSchedule(clock, 0)
	s.Checked("a")
	clock.Advance(2 * time.Minute)
	if s.Expedite("a") {
		t.Fatal("an explicit refresh 2 minutes after a check is due at once")
	}
	if got := s.Next("a").Sub(clock.Now()); got != 3*time.Minute {
		t.Fatalf("expedited next = %v from now, want 3m", got)
	}
	clock.Advance(3 * time.Minute)
	if !s.Due("a") {
		t.Fatal("not due at the floor")
	}
}

func TestUsageScheduleBlockAndRetry(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := newTestSchedule(clock, 1)
	until := clock.Now().Add(3 * time.Hour)
	s.Checked("a")
	s.Block("a", until)
	if got := s.Next("a"); !got.Equal(until.Add(usageBlockJitter)) {
		t.Fatalf("blocked next = %v", got)
	}
	// A failed poll retries sooner, but never before a service's wait.
	s.Retry("a")
	if got := s.Next("a"); !got.Equal(until.Add(usageBlockJitter)) {
		t.Fatalf("retry pulled in a blocked poll: %v", got)
	}
	s2 := newTestSchedule(clock, 0)
	s2.Checked("b")
	s2.Retry("b")
	if got := s2.Next("b").Sub(clock.Now()); got != UsageIdleMin {
		t.Fatalf("retry after a check = %v (the later poll stays)", got)
	}
	s3 := newTestSchedule(clock, 0)
	s3.Retry("c")
	if got := s3.Next("c").Sub(clock.Now()); got != UsageActiveMin {
		t.Fatalf("retry = %v, want %v", got, UsageActiveMin)
	}
}

func TestUsageScheduleRestoreClamps(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	s := newTestSchedule(clock, 0)
	s.restore("a", savedSlot{Last: clock.Now().Add(-time.Hour), Next: clock.Now().Add(48 * time.Hour)})
	if got := s.Next("a").Sub(clock.Now()); got != UsageIdleMax+usageBlockJitter {
		t.Fatalf("restored next = %v from now", got)
	}
}

// schedEngine records whether each probe was asked to read usage.
type schedEngine struct {
	wanted, skipped atomic.Int32
	usage           []protocol.AgentRateLimit
}

func (e *schedEngine) Agent() string { return "codex" }
func (e *schedEngine) Probe(ctx context.Context, _ Account) protocol.AgentAccount {
	a := protocol.AgentAccount{Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
	if UsageWanted(ctx) {
		e.wanted.Add(1)
		a.Usage = e.usage
	} else {
		e.skipped.Add(1)
	}
	return a
}
func (e *schedEngine) Open(context.Context, Account, protocol.AgentChatOpen, Emit) (Session, error) {
	return nil, nil
}

func newUsageCaps(t *testing.T, clock *schedClock, path string, eng *schedEngine) *Capabilities {
	t.Helper()
	home := isolateHome(t)
	accounts := NewAccountRegistry(AccountOptions{HomeDir: home, DisableWrappers: true, LookPath: fakeBins("/bin", "codex")})
	return NewCapabilities(CapabilitiesOptions{
		Accounts: accounts, Now: clock.Now, PersistPath: path,
		Schedule: newTestSchedule(clock, 0.5),
		Engine:   func(string) (Engine, bool) { return eng, true },
	})
}

// Login and model checks between polls reuse the last reading; usage is read only when
// the account's poll is due (SYR-1KR5E).
func TestCapabilitiesPollsUsageOnItsOwnSchedule(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	eng := &schedEngine{usage: []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 20, State: "ok"}}}
	caps := newUsageCaps(t, clock, "", eng)
	ctx := context.Background()

	rep := caps.Report(ctx, false)
	if eng.wanted.Load() != 1 || len(rep.Accounts[0].Usage) != 1 || rep.Accounts[0].Usage[0].ObservedAt == nil {
		t.Fatalf("first report: wanted=%d usage=%+v", eng.wanted.Load(), rep.Accounts[0].Usage)
	}
	read := *rep.Accounts[0].Usage[0].ObservedAt

	// Ten minutes later the login check runs without reading usage, and the last
	// reading is shown as it was.
	clock.Advance(10 * time.Minute)
	rep = caps.Report(ctx, false)
	if eng.wanted.Load() != 1 || eng.skipped.Load() != 1 {
		t.Fatalf("login check read usage: wanted=%d skipped=%d", eng.wanted.Load(), eng.skipped.Load())
	}
	if u := rep.Accounts[0].Usage; len(u) != 1 || u[0].UsedPercent != 20 || !u[0].ObservedAt.Equal(read) || rep.Accounts[0].UsageNote != "" {
		t.Fatalf("carried reading = %+v note %q", u, rep.Accounts[0].UsageNote)
	}
	if caps.PollDueUsage(ctx) {
		t.Fatal("polled before the account was due")
	}

	// At 60 minutes (the schedule's midpoint) the poll is due and reads usage.
	clock.Advance(50 * time.Minute)
	if !caps.PollDueUsage(ctx) || eng.wanted.Load() != 2 {
		t.Fatalf("due poll did not read usage: wanted=%d", eng.wanted.Load())
	}
}

// Usage seen in a chat (or an outside session, or another machine) is a rider: it
// pushes the poll out and is shown over the older carried reading.
func TestCapabilitiesRiderPushesPollAndWins(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	eng := &schedEngine{usage: []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 20, State: "ok"}}}
	caps := newUsageCaps(t, clock, "", eng)
	ctx := context.Background()
	caps.Report(ctx, false)

	clock.Advance(50 * time.Minute)
	caps.NoteRateLimit("codex", protocol.AgentRateLimit{Window: "five_hour", UsedPercent: 55, State: "ok"})
	if caps.PollDueUsage(ctx) {
		t.Fatal("polled although a chat just reported usage")
	}
	clock.Advance(10 * time.Minute)
	rep := caps.Report(ctx, false) // a login check, carrying the old reading
	if u := rep.Accounts[0].Usage; len(u) != 1 || u[0].UsedPercent != 55 {
		t.Fatalf("the chat's newer reading lost to the carried one: %+v", u)
	}
}

func TestCapabilitiesUsageSurvivesRestart(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "usage-cache.json")
	eng := &schedEngine{usage: []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 20, State: "ok"}}}
	caps := newUsageCaps(t, clock, path, eng)
	caps.Report(context.Background(), false)
	next := caps.sched.Next("codex")

	clock.Advance(5 * time.Minute)
	eng2 := &schedEngine{usage: eng.usage}
	caps2 := newUsageCaps(t, clock, path, eng2)
	if got := caps2.sched.Next("codex"); !got.Equal(next) {
		t.Fatalf("restored next poll = %v, want %v", got, next)
	}
	rep := caps2.Report(context.Background(), false)
	if eng2.wanted.Load() != 0 {
		t.Fatal("a restart polled an account that wasn't due")
	}
	if u := rep.Accounts[0].Usage; len(u) != 1 || u[0].UsedPercent != 20 {
		t.Fatalf("restart lost the last reading: %+v", u)
	}
}

// A usage cache in any other shape is ignored, not converted.
func TestCapabilitiesIgnoresUnreadableUsageCache(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "usage-cache.json")
	reset := clock.Now().Add(time.Hour).Format(time.RFC3339)
	bare := `[{"account":"claude2","limit":{"window":"seven_day","state":"exhausted","used_percent":100},"until":"` + reset + `"}]`
	if err := os.WriteFile(path, []byte(bare), 0o600); err != nil {
		t.Fatal(err)
	}
	caps := NewCapabilities(CapabilitiesOptions{PersistPath: path, Now: clock.Now})
	if _, ok := caps.Exhausted("claude2"); ok {
		t.Fatal("a bare-array usage cache was read")
	}
}

// A reading older than the one held (a transcript read late) is ignored.
func TestNoteRateLimitIgnoresOlderReading(t *testing.T) {
	clock := &schedClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	caps := NewCapabilities(CapabilitiesOptions{Now: clock.Now})
	caps.NoteRateLimit("a", protocol.AgentRateLimit{Window: "five_hour", UsedPercent: 50, State: "ok"})
	old := clock.Now().Add(-10 * time.Minute)
	if caps.NoteRateLimit("a", protocol.AgentRateLimit{Window: "five_hour", UsedPercent: 10, State: "ok", ObservedAt: &old}) {
		t.Fatal("an older reading replaced a newer one")
	}
}
