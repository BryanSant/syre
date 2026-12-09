package chat

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// --- helpers --------------------------------------------------------------------------

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type collector struct {
	mu     sync.Mutex
	events []protocol.AgentChatEvent
	signal chan struct{}
}

func newCollector() *collector { return &collector{signal: make(chan struct{}, 1)} }

func (c *collector) sink(ev protocol.AgentChatEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	select {
	case c.signal <- struct{}{}:
	default:
	}
}

func (c *collector) all() []protocol.AgentChatEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.AgentChatEvent(nil), c.events...)
}

// waitFor returns the first event at index >= from matching pred, and its index.
func (c *collector) waitFor(t *testing.T, from int, what string, pred func(protocol.AgentChatEvent) bool) (protocol.AgentChatEvent, int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		evs := c.all()
		for i := from; i < len(evs); i++ {
			if pred(evs[i]) {
				return evs[i], i
			}
		}
		select {
		case <-c.signal:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for %s; events: %+v", what, evs)
		}
	}
}

func kind(k protocol.ChatEventKind) func(protocol.AgentChatEvent) bool {
	return func(e protocol.AgentChatEvent) bool { return e.Kind == k }
}

func errKind(k protocol.ErrorKind) func(protocol.AgentChatEvent) bool {
	return func(e protocol.AgentChatEvent) bool {
		return e.Kind == protocol.EventError && e.Error != nil && e.Error.Kind == k
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// mockLease is a mock subscription lease (the mock provider writes no files).
func mockLease(id string) *protocol.CredentialLease {
	return &protocol.CredentialLease{
		SubscriptionID: id, SubscriptionName: id, Provider: MockAgent,
		EnvVars: map[string]string{"SYRE_MOCK_ACCOUNT": id},
	}
}

// withLease adds a mock lease to an open that has none (account: AccountID, else
// "mock"), as the hub sends one with every open.
func withLease(o protocol.AgentChatOpen) protocol.AgentChatOpen {
	if o.CredentialLease == nil {
		id := o.AccountID
		if id == "" {
			id = MockAgent
		}
		o.CredentialLease = mockLease(id)
	}
	return o
}

// binFunc adapts a function to BinaryFinder.
type binFunc func(agent string) (string, bool)

func (f binFunc) Binary(agent string) (string, bool) { return f(agent) }

// anyBinary "finds" every agent's CLI except "missing".
var anyBinary = binFunc(func(agent string) (string, bool) {
	if agent == "missing" {
		return "", false
	}
	return "/bin/" + agent, true
})

// isolateState points syred's state dir (chat slot directories) at a temp dir.
func isolateState(t *testing.T) {
	t.Helper()
	t.Setenv("SYRE_STATE_DIR", t.TempDir())
}

type testManager struct {
	*Manager
	col   *collector
	clock *fakeClock
	mock  *MockEngine
}

func newTestManager(t *testing.T, mutate func(*ManagerOptions)) *testManager {
	t.Helper()
	isolateState(t)
	col := newCollector()
	clock := newFakeClock()
	mock := &MockEngine{StepDelay: time.Millisecond, SlowDuration: time.Minute}
	opts := ManagerOptions{
		Engines:       map[string]Engine{MockAgent: mock},
		Binaries:      anyBinary,
		Sink:          col.sink,
		SweepInterval: time.Hour, // tests call Sweep themselves
		SeqBase:       func() int64 { return 0 },
		Now:           clock.Now,
	}
	if mutate != nil {
		mutate(&opts)
	}
	m := NewManager(opts)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		m.Shutdown(ctx)
	})
	return &testManager{Manager: m, col: col, clock: clock, mock: mock}
}

// Open opens a chat, adding a mock subscription lease when the open has none.
func (tm *testManager) Open(o protocol.AgentChatOpen) { tm.Manager.Open(withLease(o)) }

func (tm *testManager) chatInfo(id string) ChatInfo {
	for _, c := range tm.Chats() {
		if c.ChatID == id {
			return c
		}
	}
	return ChatInfo{}
}

// --- tests ----------------------------------------------------------------------------

func TestManagerNormalTurnStampsSeq(t *testing.T) {
	tm := newTestManager(t, nil)
	cwd := t.TempDir() // the cwd must exist ("/tmp" doesn't on Windows)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent, Cwd: cwd})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hello"})
	_, end := tm.col.waitFor(t, 0, "turn_end", kind(protocol.EventTurnEnd))

	evs := tm.col.all()[:end+1]
	var sawReady, sawTool, sawDelta bool
	for i, ev := range evs {
		if ev.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d: %+v", i, ev.Seq, evs)
		}
		if ev.ChatID != "c1" || ev.At.IsZero() {
			t.Fatalf("event not stamped: %+v", ev)
		}
		switch ev.Kind {
		case protocol.EventSessionReady:
			sawReady = ev.AgentSessionID != ""
		case protocol.EventToolCall:
			sawTool = ev.TurnID == "t1"
		case protocol.EventMessageDelta:
			sawDelta = ev.TurnID == "t1"
		case protocol.EventStatus, protocol.EventMessage, protocol.EventThoughtDelta, protocol.EventPlan,
			protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
			protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob, protocol.EventError,
			protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
			protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	if !sawReady || !sawTool || !sawDelta {
		t.Fatalf("missing events (ready=%v tool=%v delta=%v): %+v", sawReady, sawTool, sawDelta, evs)
	}
	if evs[end].StopReason != "end_turn" || evs[end].TurnID != "t1" {
		t.Fatalf("bad turn_end: %+v", evs[end])
	}

	// Re-opening an open chat re-attaches (no new engine) and reports session_ready.
	sid := tm.chatInfo("c1").AgentSessionID
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent, Cwd: cwd})
	ev, _ := tm.col.waitFor(t, end+1, "re-attach session_ready", kind(protocol.EventSessionReady))
	if ev.AgentSessionID != sid {
		t.Fatalf("re-attach changed session: %q vs %q", ev.AgentSessionID, sid)
	}
}

func TestManagerDefaultSeqBaseIsMonotonicAcrossRestarts(t *testing.T) {
	m := NewManager(ManagerOptions{})
	defer m.Shutdown(context.Background())
	base := m.opts.SeqBase()
	if base < time.Now().Add(-time.Minute).UnixMilli()*1000 {
		t.Fatalf("seq base %d is not time based", base)
	}
}

func TestManagerOneTurnAtATime(t *testing.T) {
	tm := newTestManager(t, nil)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "be SLOW_TURN please"})
	_, i := tm.col.waitFor(t, 0, "slow delta", kind(protocol.EventMessageDelta))

	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t2", Text: "hello"})
	busy, j := tm.col.waitFor(t, i, "busy error", func(e protocol.AgentChatEvent) bool { return e.Kind == protocol.EventError && e.TurnID == "t2" })
	if busy.Error.Kind != protocol.ErrKindOther || !busy.Error.Retryable {
		t.Fatalf("busy error = %+v", busy.Error)
	}
	if !tm.chatInfo("c1").TurnActive {
		t.Fatal("the busy error must not end the running turn")
	}

	tm.Control(protocol.AgentChatControl{ChatID: "c1", Cancel: true})
	end, k := tm.col.waitFor(t, j, "cancelled turn_end", kind(protocol.EventTurnEnd))
	if end.StopReason != "cancelled" || end.TurnID != "t1" {
		t.Fatalf("turn_end = %+v", end)
	}
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t3", Text: "hello"})
	end, _ = tm.col.waitFor(t, k+1, "t3 turn_end", kind(protocol.EventTurnEnd))
	if end.TurnID != "t3" || end.StopReason != "end_turn" {
		t.Fatalf("t3 turn_end = %+v", end)
	}
}

func TestManagerIdleCloseAndResume(t *testing.T) {
	tm := newTestManager(t, nil)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hello"})
	_, i := tm.col.waitFor(t, 0, "turn_end", kind(protocol.EventTurnEnd))
	sid := tm.chatInfo("c1").AgentSessionID

	tm.clock.Advance(14 * time.Minute)
	tm.Sweep()
	if !tm.chatInfo("c1").Open {
		t.Fatal("closed before the idle timeout")
	}
	tm.clock.Advance(2 * time.Minute)
	tm.Sweep()
	waitUntil(t, "idle close", func() bool { return !tm.chatInfo("c1").Open })
	idle, j := tm.col.waitFor(t, i, "idle status", kind(protocol.EventStatus))
	if idle.Status != protocol.ChatStatusIdle {
		t.Fatalf("idle status = %+v", idle)
	}

	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t2", Text: "again"})
	ready, _ := tm.col.waitFor(t, j, "resumed session_ready", kind(protocol.EventSessionReady))
	if ready.AgentSessionID != sid {
		t.Fatalf("resume used session %q, want %q", ready.AgentSessionID, sid)
	}
	end, _ := tm.col.waitFor(t, j, "t2 turn_end", kind(protocol.EventTurnEnd))
	if end.TurnID != "t2" {
		t.Fatalf("turn_end = %+v", end)
	}
}

func TestManagerCrashEmitsExitAndResumes(t *testing.T) {
	tm := newTestManager(t, nil)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "please CRASH_AGENT"})
	ev, i := tm.col.waitFor(t, 0, "exit error", errKind(protocol.ErrKindExit))
	if ev.Error.ExitCode == nil || *ev.Error.ExitCode != 3 || ev.Error.Stderr == "" || ev.TurnID != "t1" {
		t.Fatalf("exit error = %+v", ev.Error)
	}
	waitUntil(t, "session marked closed", func() bool { c := tm.chatInfo("c1"); return !c.Open && !c.TurnActive })
	sid := tm.chatInfo("c1").AgentSessionID

	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t2", Text: "hello"})
	ready, _ := tm.col.waitFor(t, i, "resumed session_ready", kind(protocol.EventSessionReady))
	if ready.AgentSessionID != sid {
		t.Fatalf("resumed %q, want %q", ready.AgentSessionID, sid)
	}
	end, _ := tm.col.waitFor(t, i, "t2 turn_end", kind(protocol.EventTurnEnd))
	if end.TurnID != "t2" || end.StopReason != "end_turn" {
		t.Fatalf("turn_end = %+v", end)
	}
	// Exactly one exit error (the mock's Done channel must not produce a duplicate).
	n := 0
	for _, e := range tm.col.all() {
		if e.Kind == protocol.EventError && e.Error.Kind == protocol.ErrKindExit {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d exit errors", n)
	}
}

// silentEngine accepts prompts and never emits anything (a hung agent).
type silentEngine struct{ closed chan struct{} }

func (e *silentEngine) Agent() string { return "silent" }
func (e *silentEngine) Probe(context.Context, Account) protocol.AgentAccount {
	return protocol.AgentAccount{}
}
func (e *silentEngine) Open(_ context.Context, _ Account, _ protocol.AgentChatOpen, emit Emit) (Session, error) {
	emit(protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: "s1"})
	return &silentSession{e: e}, nil
}

type silentSession struct{ e *silentEngine }

func (s *silentSession) Prompt(context.Context, protocol.AgentChatPrompt) error   { return nil }
func (s *silentSession) Respond(context.Context, protocol.AgentChatRespond) error { return nil }
func (s *silentSession) Control(context.Context, protocol.AgentChatControl) error { return nil }
func (s *silentSession) AgentSessionID() string                                   { return "s1" }
func (s *silentSession) Close() error {
	select {
	case <-s.e.closed:
	default:
		close(s.e.closed)
	}
	return nil
}

// A quiet turn is the hub's call (docs/design/stall-handling.md): the manager never
// reports or ends one, however long it stays quiet, and its progress says when the agent
// was last heard from. A cancel the engine ignores ends after the grace period.
func TestManagerQuietTurnAndCancelGrace(t *testing.T) {
	eng := &silentEngine{closed: make(chan struct{})}
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.Engines = map[string]Engine{"silent": eng}
	})
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: "silent"})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hi"})
	_, j := tm.col.waitFor(t, 0, "working", func(e protocol.AgentChatEvent) bool { return e.Status == protocol.ChatStatusWorking })

	tm.clock.Advance(3 * time.Hour)
	tm.Sweep()
	for _, e := range tm.col.all() {
		if e.Kind == protocol.EventError {
			t.Fatalf("the manager reported a quiet turn: %+v", e)
		}
	}
	if !tm.chatInfo("c1").TurnActive {
		t.Fatal("the quiet turn must keep running")
	}
	if p := tm.Progress()["c1"]; !p.TurnActive || !p.StreamAt.IsZero() {
		t.Fatalf("progress = %+v, want a running turn the agent never reported on", p)
	}

	// The engine ignores the cancel: the manager ends the turn after the grace period.
	tm.Control(protocol.AgentChatControl{ChatID: "c1", Cancel: true})
	waitUntil(t, "cancel recorded", func() bool { return tm.chatInfo("c1").Cancelling })
	tm.clock.Advance(DefaultCancelGrace + time.Second)
	tm.Sweep()
	end, _ := tm.col.waitFor(t, j, "forced turn_end", kind(protocol.EventTurnEnd))
	if end.StopReason != "cancelled" || end.TurnID != "t1" {
		t.Fatalf("turn_end = %+v", end)
	}
	// The engine still holds the turn it ignored the cancel of: it is closed, so the next
	// prompt opens a fresh one instead of failing on a turn that never ends.
	select {
	case <-eng.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine that ignored the cancel was not closed")
	}
}

func TestManagerElicitationWaitsForTheUser(t *testing.T) {
	tm := newTestManager(t, nil)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "needs ASK_PERMISSION"})
	el, i := tm.col.waitFor(t, 0, "elicitation", kind(protocol.EventElicitation))
	if el.Elicitation.Kind != protocol.ElicitPermission || len(el.Elicitation.Options) == 0 {
		t.Fatalf("elicitation = %+v", el.Elicitation)
	}
	tm.clock.Advance(time.Hour)
	tm.Sweep()
	tm.Respond(protocol.AgentChatRespond{ChatID: "c1", ElicitationID: el.Elicitation.ID, OptionID: "allow_once"})
	end, _ := tm.col.waitFor(t, i, "turn_end", kind(protocol.EventTurnEnd))
	if end.StopReason != "end_turn" {
		t.Fatalf("turn_end = %+v", end)
	}
	for _, e := range tm.col.all() {
		if e.Kind == protocol.EventError {
			t.Fatalf("unexpected error while waiting for the user: %+v", e.Error)
		}
	}
}

func TestManagerAskQuestion(t *testing.T) {
	tm := newTestManager(t, nil)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "ASK_QUESTION me"})
	el, i := tm.col.waitFor(t, 0, "question", kind(protocol.EventElicitation))
	if el.Elicitation.Kind != protocol.ElicitQuestion || !el.Elicitation.AllowText {
		t.Fatalf("question = %+v", el.Elicitation)
	}
	tm.Respond(protocol.AgentChatRespond{ChatID: "c1", ElicitationID: el.Elicitation.ID, Text: "purple"})
	msg, _ := tm.col.waitFor(t, i, "answer message", kind(protocol.EventMessage))
	if msg.Text != "You answered: purple" {
		t.Fatalf("message = %q", msg.Text)
	}
}

func TestManagerFailuresAndUsageLimit(t *testing.T) {
	var mu sync.Mutex
	var failures []protocol.AgentChatError
	var limits []protocol.AgentRateLimit
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.OnFailure = func(_, acct string, e protocol.AgentChatError) {
			mu.Lock()
			failures = append(failures, e)
			mu.Unlock()
		}
		o.OnRateLimit = func(acct string, rl protocol.AgentRateLimit) {
			mu.Lock()
			if acct == "mock2" {
				limits = append(limits, rl)
			}
			mu.Unlock()
		}
	})
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent, AccountID: "mock2"})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "FAIL_AUTH"})
	_, i := tm.col.waitFor(t, 0, "auth error", errKind(protocol.ErrKindAuth))
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t2", Text: "HIT_LIMIT now"})
	ev, _ := tm.col.waitFor(t, i, "usage_limit", errKind(protocol.ErrKindUsageLimit))
	if ev.Error.Window != "five_hour" || ev.Error.ResetsAt == nil {
		t.Fatalf("usage_limit = %+v", ev.Error)
	}
	waitUntil(t, "callbacks", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(failures) == 2 && len(limits) == 2
	})
	mu.Lock()
	for _, rl := range limits {
		if rl.State != "exhausted" || rl.Window != "five_hour" || rl.ResetsAt == nil {
			t.Errorf("rate limit = %+v", rl)
		}
	}
	mu.Unlock()
	// The usage_limit error does not kill the engine (nothing to reopen or retry).
	if !tm.chatInfo("c1").Open {
		t.Fatal("usage_limit closed the session")
	}
	// The mock's probe now reports the weekly window exhausted.
	acct := tm.mock.Probe(context.Background(), Account{ID: "mock2", Agent: MockAgent})
	found := false
	for _, u := range acct.Usage {
		if u.Window == "seven_day" {
			found = u.State == "exhausted" && u.UsedPercent == 100 && u.ResetsAt != nil && u.ResetsAt.After(time.Now())
		}
	}
	if !found {
		t.Fatalf("mock probe usage after limit = %+v", acct.Usage)
	}
	if other := tm.mock.Probe(context.Background(), Account{ID: "mock", Agent: MockAgent}); other.Usage[1].State == "exhausted" {
		t.Fatal("limit leaked to another account")
	}

	// RESET_LIMITS undoes it: the probe and the reported windows are the account's own again.
	mu.Lock()
	limits = nil
	mu.Unlock()
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t3", Text: "RESET_LIMITS"})
	tm.col.waitFor(t, i, "reset turn_end", func(e protocol.AgentChatEvent) bool { return e.Kind == protocol.EventTurnEnd && e.TurnID == "t3" })
	waitUntil(t, "reset windows", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(limits) == 2
	})
	mu.Lock()
	for _, rl := range limits {
		if rl.State == protocol.RateLimitExhausted {
			t.Errorf("window after reset = %+v", rl)
		}
	}
	mu.Unlock()
	for _, u := range tm.mock.Probe(context.Background(), Account{ID: "mock2", Agent: MockAgent}).Usage {
		if u.State == protocol.RateLimitExhausted {
			t.Fatalf("mock probe usage after reset = %+v", u)
		}
	}
}

func TestManagerOpenErrors(t *testing.T) {
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.Engines = map[string]Engine{MockAgent: o.Engines[MockAgent], "missing": failingEngine{}}
	})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "never-opened", TurnID: "t1", Text: "hi"})
	ev, _ := tm.col.waitFor(t, 0, "protocol error", errKind(protocol.ErrKindProtocol))
	if ev.TurnID != "t1" {
		t.Fatalf("error = %+v", ev)
	}
	// Open only records the target; the engine starts on the first prompt.
	tm.Open(protocol.AgentChatOpen{ChatID: "c2", Agent: "nope"})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c2", TurnID: "t2", Text: "hi"})
	tm.col.waitFor(t, 0, "no engine", func(e protocol.AgentChatEvent) bool {
		return e.ChatID == "c2" && e.Kind == protocol.EventError && e.Error.Kind == protocol.ErrKindNotFound
	})
	// Every chat needs the hub's subscription lease.
	tm.Manager.Open(protocol.AgentChatOpen{ChatID: "c3", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c3", TurnID: "t3", Text: "hi"})
	ev, _ = tm.col.waitFor(t, 0, "no lease", func(e protocol.AgentChatEvent) bool {
		return e.ChatID == "c3" && e.Kind == protocol.EventError && e.Error.Kind == protocol.ErrKindAuth
	})
	if !strings.Contains(ev.Error.Message, "no subscription lease") {
		t.Fatalf("no lease error = %+v", ev.Error)
	}
	// A real agent's CLI must be installed.
	tm.Open(protocol.AgentChatOpen{ChatID: "c4", Agent: "missing"})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c4", TurnID: "t4", Text: "hi"})
	ev, _ = tm.col.waitFor(t, 0, "not installed", func(e protocol.AgentChatEvent) bool {
		return e.ChatID == "c4" && e.Kind == protocol.EventError && e.Error.Kind == protocol.ErrKindNotFound
	})
	if !strings.Contains(ev.Error.Message, "not installed") {
		t.Fatalf("not installed error = %+v", ev.Error)
	}
}

// failingEngine fails Open after emitting its own classified error.
type failingEngine struct{}

func (failingEngine) Agent() string { return "failing" }
func (failingEngine) Probe(context.Context, Account) protocol.AgentAccount {
	return protocol.AgentAccount{}
}
func (failingEngine) Open(_ context.Context, _ Account, _ protocol.AgentChatOpen, emit Emit) (Session, error) {
	emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: &protocol.AgentChatError{Kind: protocol.ErrKindAuth, Message: "login"}})
	return nil, errors.New("not logged in")
}

func TestManagerOpenFailureNotDuplicated(t *testing.T) {
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.Engines = map[string]Engine{"failing": failingEngine{}}
	})
	// The hub sends open then prompt: one failure must surface exactly once.
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: "failing"})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hi"})
	tm.col.waitFor(t, 0, "auth error", errKind(protocol.ErrKindAuth))
	time.Sleep(30 * time.Millisecond)
	n := 0
	for _, e := range tm.col.all() {
		if e.Kind == protocol.EventError {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d errors for one failed open: %+v", n, tm.col.all())
	}
}

func TestManagerShutdownClosesSessions(t *testing.T) {
	eng := &silentEngine{closed: make(chan struct{})}
	col := newCollector()
	isolateState(t)
	m := NewManager(ManagerOptions{Engines: map[string]Engine{"silent": eng}, Binaries: anyBinary, Sink: col.sink})
	m.Open(withLease(protocol.AgentChatOpen{ChatID: "c1", Agent: "silent"}))
	m.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t0", Text: "start"})
	col.waitFor(t, 0, "ready", kind(protocol.EventSessionReady))
	waitUntil(t, "open", func() bool { return len(m.Chats()) == 1 && m.Chats()[0].Open })
	m.Shutdown(context.Background())
	select {
	case <-eng.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("session not closed on shutdown")
	}
	// Operations after shutdown are ignored.
	m.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t", Text: "x"})
}

// An engine the OOM killer took reports oom, not an ordinary exit, and still resumes.
func TestManagerOOMKilledEngineReportsOOM(t *testing.T) {
	prev := ownerOOMKilled
	ownerOOMKilled = func(id string) bool { return id == "c1" }
	t.Cleanup(func() { ownerOOMKilled = prev })
	tm := newTestManager(t, nil)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "please CRASH_AGENT"})
	ev, _ := tm.col.waitFor(t, 0, "oom error", errKind(protocol.ErrKindOOM))
	if !strings.HasPrefix(ev.Error.Message, "Killed by the out-of-memory killer") {
		t.Fatalf("oom error = %+v", ev.Error)
	}
	waitUntil(t, "session marked closed", func() bool { c := tm.chatInfo("c1"); return !c.Open && !c.TurnActive })
}

func TestManagerOnOpenChatsChange(t *testing.T) {
	var mu sync.Mutex
	changes := 0
	tm := newTestManager(t, func(opts *ManagerOptions) {
		opts.OnOpenChatsChange = func() {
			mu.Lock()
			changes++
			mu.Unlock()
		}
	})
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return changes
	}
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hello"})
	_, idx := tm.col.waitFor(t, 0, "turn_end", kind(protocol.EventTurnEnd))
	waitUntil(t, "open change callback", func() bool { return count() >= 1 })
	beforeClose := count()
	sid := tm.chatInfo("c1").AgentSessionID
	if sid == "" {
		t.Fatal("expected non-empty AgentSessionID")
	}

	tm.CloseChat("c1")
	waitUntil(t, "closed and callback fired", func() bool { return !tm.chatInfo("c1").Open && count() > beforeClose })
	if got := tm.chatInfo("c1").AgentSessionID; got != sid {
		t.Fatalf("CloseChat dropped AgentSessionID: got %q, want %q", got, sid)
	}

	// Sending a new prompt revives the session using the preserved AgentSessionID.
	beforeReopen := count()
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t2", Text: "revive"})
	tm.col.waitFor(t, idx+1, "second turn_end", kind(protocol.EventTurnEnd))
	waitUntil(t, "reopen callback fired", func() bool { return tm.chatInfo("c1").Open && count() > beforeReopen })
}

// A note steered into a running turn (stall handling) reaches an engine that takes it and
// comes back as steer_heard; with no turn running it is dropped.
func TestManagerSteer(t *testing.T) {
	tm := newTestManager(t, nil)
	tm.mock.SlowDuration = 2 * time.Second
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent, Cwd: t.TempDir()})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "SLOW_TURN"})
	_, i := tm.col.waitFor(t, 0, "first delta", kind(protocol.EventMessageDelta))
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "[Syre] note", Steer: true, SteerID: "s1"})
	heard, _ := tm.col.waitFor(t, i, "steer heard", kind(protocol.EventSteerHeard))
	if heard.MessageID != "s1" || heard.TurnID != "t1" {
		t.Fatalf("heard = %+v", heard)
	}
	if p := tm.Progress()["c1"]; p.StreamAt.IsZero() || !p.TurnActive {
		t.Fatalf("progress = %+v", p)
	}
}

// The leased credential files are removed by whoever drops the engine, not only by a
// close: here a failed open and a shutdown.
func TestManagerRemovesLeasedCredentialFiles(t *testing.T) {
	state := t.TempDir()
	eng := &silentEngine{closed: make(chan struct{})}
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.StateDir = state
		o.Engines = map[string]Engine{"failing": failingEngine{}, "silent": eng}
	})
	lease := func() *protocol.CredentialLease {
		return &protocol.CredentialLease{SubscriptionID: "g", Provider: "grok", Files: map[string][]byte{"auth.json": []byte(`{"token":"secret"}`)}}
	}
	authFile := func(chat string) string { return filepath.Join(SlotDir(state, chat), "grok", "auth.json") }

	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: "failing", CredentialLease: lease()})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hi"})
	tm.col.waitFor(t, 0, "open error", kind(protocol.EventError))
	waitUntil(t, "failed open's credentials removed", func() bool { _, err := os.Stat(authFile("c1")); return errors.Is(err, fs.ErrNotExist) })

	tm.Open(protocol.AgentChatOpen{ChatID: "c2", Agent: "silent", CredentialLease: lease()})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c2", TurnID: "t1", Text: "hi"})
	waitUntil(t, "c2 open", func() bool { return tm.chatInfo("c2").Open })
	if _, err := os.Stat(authFile("c2")); err != nil {
		t.Fatalf("the open chat's credentials: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tm.Shutdown(ctx)
	if _, err := os.Stat(authFile("c2")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("after shutdown the credentials are still there: %v", err)
	}
}

// A chat deleted on the hub is forgotten: its engine closes and its state goes, so the
// manager does not keep every chat it ever ran.
func TestManagerForgetChatDropsState(t *testing.T) {
	tm := newTestManager(t, nil)
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hello"})
	tm.col.waitFor(t, 0, "turn_end", kind(protocol.EventTurnEnd))
	tm.ForgetChat("c1")
	waitUntil(t, "chat forgotten", func() bool { return tm.chat("c1", false) == nil })
	if len(tm.Chats()) != 0 {
		t.Fatalf("chats after forget: %+v", tm.Chats())
	}
}
