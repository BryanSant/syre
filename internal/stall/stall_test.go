package stall

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The stall ladder's decisions on a fake clock (docs/design/stall-handling.md).

var stallT0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func testStallConfig() config {
	return config{
		quiet: 10 * time.Minute, interrupt: 30 * time.Minute, secondNote: 30 * time.Minute, thirdNote: 90 * time.Minute,
		orchestrator: 30 * time.Minute, end: 30 * time.Minute, maxWait: 4 * time.Hour, noteUser: true,
	}
}

// stallRun drives one record minute by minute and collects what it decided, by minute.
type stallRun struct {
	t    *testing.T
	doc  doc
	in   input
	acts map[int][]action
}

func newStallRun(t *testing.T, in input) *stallRun {
	in.cfg = testStallConfig()
	in.canInterrupt = true
	return &stallRun{t: t, in: in, acts: map[int][]action{}}
}

// at runs the decision at minute m (progress and inputs as set).
func (r *stallRun) at(m int) []action {
	r.in.now = stallT0.Add(time.Duration(m) * time.Minute)
	acts := decide(&r.doc, r.in)
	if len(acts) > 0 {
		r.acts[m] = append(r.acts[m], acts...)
	}
	return acts
}

// through runs minutes from..to.
func (r *stallRun) through(from, to int) {
	for m := from; m <= to; m++ {
		r.at(m)
	}
}

// kinds lists what was decided, as "minute:kind" in order.
func (r *stallRun) kinds() []string {
	var out []string
	for m := 0; m <= 24*60; m++ {
		for _, a := range r.acts[m] {
			name := map[actKind]string{actNote: "note", actInterrupt: "interrupt", actWake: "wake", actTell: "tell", actOrchestrator: "orchestrator", actEnd: "end"}[a.kind]
			if a.kind == actNote {
				name += "/" + a.mode
			}
			out = append(out, itoaMin(m)+":"+name)
		}
	}
	return out
}

func itoaMin(m int) string { return (time.Duration(m) * time.Minute).String() }

func inertCommand(started time.Time) *protocol.CommandProgress {
	return &protocol.CommandProgress{ToolCallID: "t1", Command: "npm test", StartedAt: started,
		ProcessProgress: protocol.ProcessProgress{PID: 42, CPUKnown: true, IOKnown: true}}
}

func sameKinds(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("ladder:\n got  %v\n want %v", got, want)
	}
}

// Automatic work, mid-turn, an inert foreground command on an engine that takes no
// message during a turn: notes are held, the turn is interrupted at 30m and the note goes
// as a new turn; then the widening notes, one Orchestrator wake and the stalled ending.
func TestStallLadderAutomaticInertCommand(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, turnActive: true,
		progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: inertCommand(stallT0)}})
	r.at(0)
	if r.doc.View.State != StallActive {
		t.Fatalf("state at 0 = %q, want active", r.doc.View.State)
	}
	r.through(1, 300)
	sameKinds(t, r.kinds(), []string{
		// After the interrupt the note runs as a turn of its own: later notes are held
		// like the first (this engine takes no message during a turn).
		"10m0s:note/held", "30m0s:interrupt", "2h0m0s:note/held", "2h30m0s:orchestrator", "3h0m0s:end",
	})
	v := r.doc.View
	if v.State != StallStalled || v.CommandState != CommandInert || v.Subject != "`npm test`" {
		t.Fatalf("final view = %+v", v)
	}
	if !strings.Contains(v.Facts, "`npm test` (started") || !strings.Contains(v.Facts, "no CPU, no I/O and no output") {
		t.Fatalf("facts = %q", v.Facts)
	}
	end := r.acts[180][0]
	if !strings.HasPrefix(end.text, "Stalled: no progress for 3h0") || !strings.Contains(end.text, "`npm test`") {
		t.Fatalf("stalled reason = %q", end.text)
	}
	if note := r.acts[30][0].text; !strings.Contains(note, "interrupted your turn") || !strings.Contains(note, "ended only the watcher") || !strings.Contains(note, "wait_for") {
		t.Fatalf("interrupt note = %q", note)
	}
}

// Between the interrupted turn's end and Syre's note turn, the session is briefly between
// turns: that is the same quiet spell, not a wait for the user, so the ladder keeps its
// interrupt and does not start over (a fresh ladder, already past every threshold, would
// note and interrupt again at once).
func TestStallInterruptGapIsNotANewSpell(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, turnActive: true,
		progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: inertCommand(stallT0)}})
	r.through(0, 30)
	// The interrupted turn ended; Syre's note turn is queued (the hub claims its turn id
	// with the note) but has not started.
	r.doc.SyreTurn = "syre-note"
	r.in.turnActive, r.in.progress.TurnActive, r.in.progress.Foreground = false, false, nil
	r.at(31)
	// Syre's turn runs; a heartbeat may still report the interrupted command.
	r.in.turnActive, r.in.progress.TurnActive, r.in.progress.Foreground = true, true, inertCommand(stallT0)
	r.through(32, 90)
	sameKinds(t, r.kinds(), []string{"10m0s:note/held", "30m0s:interrupt"})
	if r.doc.View.InterruptedAt.IsZero() {
		t.Fatalf("the interrupt was forgotten: %+v", r.doc.View)
	}
}

// A command that keeps doing I/O without CPU is polling something: notes, but never an
// interrupt; three notes without progress wake the Orchestrator once, then it ends.
func TestStallPollingCommandIsNeverInterrupted(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, turnActive: true, canSteer: true})
	for m := 0; m <= 300; m++ {
		fg := inertCommand(stallT0)
		fg.IOAt = stallT0.Add(time.Duration(m) * time.Minute) // I/O every minute
		r.in.progress = protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: fg}
		r.at(m)
		if m == 15 && r.doc.View.CommandState != CommandPolling {
			t.Fatalf("command state = %q, want polling", r.doc.View.CommandState)
		}
	}
	sameKinds(t, r.kinds(), []string{
		"10m0s:note/steer", "40m0s:note/steer", "2h10m0s:note/steer", "2h40m0s:orchestrator", "3h10m0s:end",
	})
	if !r.doc.View.InterruptedAt.IsZero() {
		t.Fatal("a polling command was interrupted")
	}
}

// A polling command is judged as of its report, not of the sweep: a report as old as the
// window (the heartbeat's cadence) never turns it inert.
func TestStallPollingJudgedAsOfItsReport(t *testing.T) {
	t.Parallel()
	fg := inertCommand(stallT0)
	fg.IOAt = stallT0.Add(29 * time.Minute)
	r := newStallRun(t, input{automatic: true, turnActive: true,
		progress:   protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: fg},
		reportedAt: stallT0.Add(29*time.Minute + 30*time.Second)})
	r.through(0, 45)
	if r.doc.View.CommandState != CommandPolling || !r.doc.View.InterruptedAt.IsZero() {
		t.Fatalf("view = %+v", r.doc.View)
	}
}

// A note steered into the turn and heard: no interrupt (the session heard the facts).
func TestStallHeardNoteIsNotInterrupted(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, turnActive: true, canSteer: true,
		progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: inertCommand(stallT0)}})
	r.through(0, 10)
	r.doc.View.NoteHeard = true // EventSteerHeard
	r.through(11, 60)
	for _, k := range r.kinds() {
		if strings.Contains(k, "interrupt") {
			t.Fatalf("interrupted after the note was heard: %v", r.kinds())
		}
	}
}

// A session the user drives: notes at 10m, 40m and 130m, never an interrupt, an
// Orchestrator wake or an ending, however long it stays quiet.
func TestStallUserSessionOnlyNotes(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: false, turnActive: true,
		progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: inertCommand(stallT0)}})
	r.through(0, 24*60)
	sameKinds(t, r.kinds(), []string{"10m0s:note/held", "40m0s:note/held", "2h10m0s:note/held"})

	// Between turns with a silent background job: the notes are new messages.
	r = newStallRun(t, input{automatic: false, turnActive: false,
		progress: protocol.SessionProgress{ChatID: "c1", StreamAt: stallT0,
			Jobs: []protocol.JobProgress{{ID: "j1", Kind: protocol.NodeShell, State: protocol.NodeRunning, Command: "npm run e2e", StartedAt: stallT0}}}})
	r.through(0, 24*60)
	sameKinds(t, r.kinds(), []string{"10m0s:note/new_turn", "40m0s:note/new_turn", "2h10m0s:note/new_turn"})
	if v := r.doc.View; v.Shape != StallBetweenTurns || v.Subject != "`npm run e2e`" {
		t.Fatalf("view = %+v", v)
	}

	// Notes to the user's own sessions turned off: nothing is sent.
	r = newStallRun(t, input{automatic: false, turnActive: false,
		progress: protocol.SessionProgress{ChatID: "c1", StreamAt: stallT0,
			Jobs: []protocol.JobProgress{{ID: "j1", Kind: protocol.NodeShell, State: protocol.NodeRunning, Command: "x"}}}})
	r.in.cfg.noteUser = false
	r.through(0, 60)
	sameKinds(t, r.kinds(), []string{"10m0s:note/off", "40m0s:note/off"})
}

// Between turns with nothing left running, the session waits for the user: no ladder.
func TestStallBetweenTurnsWithoutJobsWaitsForUser(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: false, progress: protocol.SessionProgress{ChatID: "c1", StreamAt: stallT0,
		Jobs: []protocol.JobProgress{{ID: "j1", Kind: protocol.NodeShell, State: protocol.NodeIdle}}}})
	r.through(0, 300)
	if len(r.kinds()) != 0 || r.doc.View.State != StallWaitingUser {
		t.Fatalf("state %q, decided %v", r.doc.View.State, r.kinds())
	}
}

// Progress (CPU, output, a job's state, the agent's own stream) restarts the clock and
// the ladder; I/O alone and the agent's answer to a note do not.
func TestStallProgressResetsTheLadder(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, turnActive: true,
		progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: inertCommand(stallT0)}})
	r.through(0, 12)
	if r.doc.View.Notes != 1 {
		t.Fatalf("notes = %d", r.doc.View.Notes)
	}
	r.in.progress.CPUAt = stallT0.Add(12 * time.Minute)
	r.at(13)
	if v := r.doc.View; v.Notes != 0 || v.State != StallActive {
		t.Fatalf("after CPU: %+v", v)
	}
	r.in.progress.IOAt = stallT0.Add(20 * time.Minute) // I/O alone
	r.through(14, 23)
	if r.doc.View.Notes != 1 {
		t.Fatalf("I/O alone must not reset the ladder (notes %d)", r.doc.View.Notes)
	}
	// The agent answers a note Syre started as a turn: not progress.
	r.doc.SyreTurn, r.doc.SyreFrom = "syre-turn", stallT0.Add(23*time.Minute)
	r.in.progress.StreamAt = stallT0.Add(24 * time.Minute)
	r.at(24)
	if r.doc.View.Notes != 1 {
		t.Fatalf("the answer to a note reset the ladder (notes %d)", r.doc.View.Notes)
	}
	r.doc.SyreTurn, r.doc.SyreUntil = "", stallT0.Add(24*time.Minute+30*time.Second)
	r.at(25) // the heartbeat after the turn still reports the answer's stream
	if r.doc.View.Notes != 1 {
		t.Fatalf("the answer counted as progress once its turn ended (notes %d)", r.doc.View.Notes)
	}
	r.in.progress.StreamAt = stallT0.Add(25 * time.Minute)
	r.at(25)
	if r.doc.View.Notes != 0 {
		t.Fatalf("the agent's own stream must reset the ladder (notes %d)", r.doc.View.Notes)
	}
}

// The clock stops while suspended, while the machine is offline, while a question waits
// for the user and while the turn's session starts; it resumes where it stopped.
func TestStallClockStopsWhilePaused(t *testing.T) {
	t.Parallel()
	for _, pause := range []string{"suspended", "offline", "question", "starting"} {
		r := newStallRun(t, input{automatic: true, turnActive: true,
			progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: inertCommand(stallT0)}})
		r.through(0, 5)
		switch pause {
		case "suspended":
			r.in.suspended = true
		case "offline":
			r.in.offline = true
		case "question":
			r.in.question = true
		case "starting":
			r.in.starting = true
		}
		r.through(6, 120)
		if len(r.kinds()) != 0 || r.doc.View.Paused != pause {
			t.Fatalf("%s: decided %v (paused %q)", pause, r.kinds(), r.doc.View.Paused)
		}
		r.in.suspended, r.in.offline, r.in.question, r.in.starting = false, false, false, false
		r.through(121, 125) // quiet 5m before + 5m after = 10m at minute 125
		sameKinds(t, r.kinds(), []string{"2h5m0s:note/held"})
	}
}

// A declared wait holds off every note and interrupt until its deadline. A waiting_on
// deadline that passes with no progress wakes the Orchestrator (automatic work).
func TestStallDeclaredWaitSuppressesTheLadder(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, turnActive: true,
		progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: inertCommand(stallT0)}})
	r.at(0)
	until := stallT0.Add(90 * time.Minute)
	r.doc.View.Wait = &DeclaredWait{Kind: WaitingOn, What: "the release build", DeclaredAt: stallT0, Until: until}
	r.doc.Floor = stallT0
	r.through(1, 89)
	if len(r.kinds()) != 0 || r.doc.View.State != StallDeclared {
		t.Fatalf("decided %v in a declared wait (state %q)", r.kinds(), r.doc.View.State)
	}
	// The deadline: the wait checker marks it timed out.
	w := r.doc.View.Wait
	w.ResolvedAt, w.Outcome = until, WaitTimedOut
	r.through(90, 91)
	sameKinds(t, r.kinds(), []string{"1h30m0s:orchestrator", "1h30m0s:note/held"})
	r.through(92, 200)
	sameKinds(t, r.kinds(), []string{"1h30m0s:orchestrator", "1h30m0s:note/held", "2h0m0s:note/held", "2h1m0s:end"})
	if !strings.Contains(r.acts[90][0].text, "declared wait on the release build passed its deadline") {
		t.Fatalf("orchestrator reason = %q", r.acts[90][0].text)
	}
}

// A wait_for that resolves wakes the session with the facts; a waiting_on condition that
// resolves while the session still waits is told at once.
func TestStallWaitResolutionWakesOrTells(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, progress: protocol.SessionProgress{ChatID: "c1", StreamAt: stallT0}})
	r.at(0)
	r.doc.View.Wait = &DeclaredWait{Kind: WaitFor, DeclaredAt: stallT0, Until: stallT0.Add(2 * time.Hour),
		Condition: &WaitCondition{Kind: ConditionCIChecks, Repo: "r", PR: 12}}
	r.through(1, 40)
	w := r.doc.View.Wait
	w.ResolvedAt, w.Outcome, w.Detail = stallT0.Add(41*time.Minute), WaitMet, "the CI checks of PR 12 are passed"
	acts := r.at(41)
	if len(acts) != 1 || acts[0].kind != actWake || !strings.Contains(acts[0].text, "wait_for: CI checks of PR 12 met") {
		t.Fatalf("wake = %+v", acts)
	}
	if r.at(42) != nil {
		t.Fatal("woke twice")
	}

	r = newStallRun(t, input{automatic: false, turnActive: true, progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0}})
	r.at(0)
	r.doc.View.Wait = &DeclaredWait{Kind: WaitingOn, What: "CI", DeclaredAt: stallT0, Until: stallT0.Add(2 * time.Hour),
		Condition: &WaitCondition{Kind: ConditionIssue, Issue: "i7", Status: "done"}}
	r.doc.View.Wait.ResolvedAt, r.doc.View.Wait.Outcome, r.doc.View.Wait.Detail = stallT0.Add(5*time.Minute), WaitMet, "issue i7 is done"
	acts = r.at(5)
	if len(acts) != 1 || acts[0].kind != actTell || !strings.Contains(acts[0].text, "issue i7 to reach done") || !strings.Contains(acts[0].text, "issue i7 is done") {
		t.Fatalf("tell = %+v", acts)
	}
}

// A silent agent with no command running counts as inert (nothing survives to wait on).
func TestStallSilentAgentIsInterrupted(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: true, turnActive: true, progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0}})
	r.through(0, 31)
	sameKinds(t, r.kinds(), []string{"10m0s:note/held", "30m0s:interrupt"})
	if r.doc.View.Subject != "the agent" {
		t.Fatalf("subject = %q", r.doc.View.Subject)
	}
	// Unknown I/O (the OS does not say) is never treated as inert.
	r = newStallRun(t, input{automatic: true, turnActive: true})
	fg := inertCommand(stallT0)
	fg.IOKnown = false
	r.in.progress = protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: fg}
	r.through(0, 60)
	sameKinds(t, r.kinds(), []string{"10m0s:note/held", "40m0s:note/held"})
}

// A foreground command whose process already exited: inert, and the facts say when.
func TestStallExitedCommandFacts(t *testing.T) {
	t.Parallel()
	fg := inertCommand(stallT0)
	fg.ExitedAt = stallT0.Add(2 * time.Minute)
	r := newStallRun(t, input{automatic: true, turnActive: true, progress: protocol.SessionProgress{ChatID: "c1", TurnActive: true, StreamAt: stallT0, Foreground: fg}})
	r.through(0, 10)
	if v := r.doc.View; v.CommandState != CommandInert || !strings.Contains(v.Facts, "its process exited at") {
		t.Fatalf("view = %+v", v)
	}
}

// The record and its view round-trip through JSON (the store and the browsers).
func TestStallDocJSON(t *testing.T) {
	t.Parallel()
	d := doc{View: SessionStall{ChatID: "c1", State: StallQuiet, Quiet: 3 * time.Second,
		Wait: &DeclaredWait{Kind: WaitFor, Until: stallT0}}, PausedFor: time.Second, NoteQ: time.Minute,
		OrchQ: time.Minute, WaitedFor: time.Hour, WaitGrant: time.Hour}
	raw, err := d.encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := decodeDoc(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(d.View, protocol.JSONOptions); err != nil {
		t.Fatal(err)
	}
	if back.View.Quiet != 3*time.Second || back.WaitedFor != time.Hour || back.View.Wait == nil {
		t.Fatalf("round trip: %+v", back)
	}
}

// Answers to successive notes between turns never count as progress, even when the
// heartbeat at the next note still reports the previous answer's stream.
func TestStallSuccessiveAnswersAreNotProgress(t *testing.T) {
	t.Parallel()
	r := newStallRun(t, input{automatic: false, progress: protocol.SessionProgress{ChatID: "c1", StreamAt: stallT0,
		Jobs: []protocol.JobProgress{{ID: "j1", Kind: protocol.NodeShell, State: protocol.NodeRunning, Command: "x"}}}})
	answer := func(m int) {
		// Syre's note turn at m: the agent answers within the minute, the turn ends.
		if r.doc.SyreFrom.IsZero() {
			r.doc.SyreFrom = stallT0.Add(time.Duration(m) * time.Minute)
		}
		r.doc.SyreTurn = "n"
		r.in.progress.StreamAt = stallT0.Add(time.Duration(m)*time.Minute + 30*time.Second)
		r.doc.SyreTurn, r.doc.SyreUntil = "", stallT0.Add(time.Duration(m)*time.Minute+40*time.Second)
	}
	for m := 0; m <= 300; m++ {
		if acts := r.at(m); len(acts) > 0 && acts[0].kind == actNote {
			answer(m)
		}
	}
	sameKinds(t, r.kinds(), []string{"10m0s:note/new_turn", "40m0s:note/new_turn", "2h10m0s:note/new_turn"})
}

// A turn someone else started holds the clock until its session is ready, and the turn's
// clock starts then: provisioning its checkouts and launching its engine is Syre's work,
// not the agent's silence. The ready can come before the turn's message is recorded (the
// open goes out first); a turn that ends before its session is ready holds nothing.
func TestStallTurnClockStartsWhenItsSessionIsReady(t *testing.T) {
	t.Parallel()
	now := stallT0
	s := New(Deps{Now: func() time.Time { return now }})
	cs := store.ChatSession{ID: "c1", Backend: store.ChatBackendAgent}
	starting := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.recs["c1"].startTurn != ""
	}
	floor := func() time.Time {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.recs["c1"].doc.Floor
	}

	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventUserMessage, TurnID: "t1"})
	if !starting() || !floor().Equal(stallT0) {
		t.Fatalf("after the message: starting %v floor %v", starting(), floor())
	}
	now = stallT0.Add(3 * time.Minute)
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventSessionReady, TurnID: "t1"})
	if starting() || !floor().Equal(now) {
		t.Fatalf("after its session is ready: starting %v floor %v, want the clock to start at %v", starting(), floor(), now)
	}

	// The ready first, then the message: the session is ready already.
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventSessionReady, TurnID: "t2"})
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventUserMessage, TurnID: "t2"})
	if starting() {
		t.Fatal("a turn whose session reported ready first is starting")
	}

	// A turn that fails before its session is ready.
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventUserMessage, TurnID: "t3"})
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: "t3"})
	if starting() {
		t.Fatal("a turn that ended before its session was ready still holds the clock")
	}

	// A turn Syre started (a board pulse to an idle Orchestrator) has no user message:
	// its note starts the clock the same way.
	now = stallT0.Add(10 * time.Minute)
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: "t4", StartsTurn: true})
	if !starting() || !floor().Equal(now) {
		t.Fatalf("after the note of a Syre-started turn: starting %v floor %v, want a fresh clock at %v", starting(), floor(), now)
	}
	now = stallT0.Add(12 * time.Minute)
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventSessionReady, TurnID: "t4"})
	if starting() || !floor().Equal(now) {
		t.Fatalf("after the Syre-started turn's session is ready: starting %v floor %v, want the clock at %v", starting(), floor(), now)
	}
	// A note that goes with a prompt, or is steered into the running turn, starts none.
	now = stallT0.Add(20 * time.Minute)
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: "t4"})
	s.OnChatEvent(cs, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: "t5"})
	if starting() || !floor().Equal(stallT0.Add(12*time.Minute)) {
		t.Fatalf("a note that starts no turn moved the clock: starting %v floor %v", starting(), floor())
	}
}

// A heartbeat's times move onto the hub's clock by the machine's clock skew, never by
// the heartbeat's own delay: a report that arrived late says nothing happened later.
func TestStallProgressMovesBySkewNotDelay(t *testing.T) {
	t.Parallel()
	s := New(Deps{})
	stream := stallT0.Add(-time.Second)
	report := func() []protocol.SessionProgress {
		return []protocol.SessionProgress{{ChatID: "c1", StreamAt: stream}}
	}
	// Same clock, sampled at T0 and delivered three seconds later: its times stay, and
	// its commands are judged as of T0.
	s.onProgress(t.Context(), report(), 0, stallT0, stallT0.Add(3*time.Second))
	if r := s.recs["c1"]; !r.progress.StreamAt.Equal(stream) || !r.progressAt.Equal(stallT0) {
		t.Fatalf("a late heartbeat: stream %v judged as of %v, want %v as of %v", r.progress.StreamAt, r.progressAt, stream, stallT0)
	}
	// A machine ten minutes fast, its heartbeat sampled at T0 on the hub's clock.
	s.onProgress(t.Context(), report(), 10*time.Minute, stallT0.Add(10*time.Minute), stallT0.Add(time.Second))
	if r := s.recs["c1"]; !r.progress.StreamAt.Equal(stream.Add(-10*time.Minute)) || !r.progressAt.Equal(stallT0) {
		t.Fatalf("a fast machine: stream %v judged as of %v, want %v as of %v", r.progress.StreamAt, r.progressAt, stream.Add(-10*time.Minute), stallT0)
	}
}

// A resolved wait_for is not told while the session can't be reached (suspended, or its
// machine offline): the wake waits for it, and goes out once it is back.
func TestStallWakeWaitsForAReachableSession(t *testing.T) {
	t.Parallel()
	for _, cut := range []string{"offline", "suspended"} {
		r := newStallRun(t, input{automatic: true, progress: protocol.SessionProgress{ChatID: "c1", StreamAt: stallT0}})
		r.at(0)
		r.doc.View.Wait = &DeclaredWait{Kind: WaitFor, DeclaredAt: stallT0, Until: stallT0.Add(2 * time.Hour),
			ResolvedAt: stallT0.Add(5 * time.Minute), Outcome: WaitMet, Detail: "it is 12:05",
			Condition: &WaitCondition{Kind: ConditionTime, At: stallT0.Add(5 * time.Minute)}}
		r.in.offline, r.in.suspended = cut == "offline", cut == "suspended"
		r.through(5, 30)
		if len(r.acts) != 0 || r.doc.View.Wait.Told {
			t.Fatalf("%s: woke an unreachable session: %v", cut, r.kinds())
		}
		r.in.offline, r.in.suspended = false, false
		if acts := r.at(31); len(acts) != 1 || acts[0].kind != actWake {
			t.Fatalf("%s: no wake once reachable: %+v", cut, acts)
		}
	}
}

// A wake that did not go out is untold, so the next sweep tries again; a wait declared
// since is left alone.
func TestStallUntellRetriesOnlyTheSameWait(t *testing.T) {
	t.Parallel()
	s := New(Deps{})
	w := &DeclaredWait{Kind: WaitFor, DeclaredAt: stallT0, Told: true}
	s.mu.Lock()
	s.recLocked("c1").doc.View.Wait = w
	s.mu.Unlock()
	s.untell("c1", &DeclaredWait{Kind: WaitFor, DeclaredAt: stallT0.Add(-time.Minute)})
	if !w.Told {
		t.Fatal("untold a newer wait")
	}
	s.untell("c1", &DeclaredWait{Kind: WaitFor, DeclaredAt: stallT0})
	if w.Told {
		t.Fatal("the undelivered wake stays told")
	}
}

// A view handed out shares nothing with the record: changing the record's wait (under the
// lock) does not change a view being marshalled outside it.
func TestStallSnapshotSharesNoWait(t *testing.T) {
	t.Parallel()
	d := doc{View: SessionStall{ChatID: "c1", Wait: &DeclaredWait{Kind: WaitFor, Until: stallT0,
		Condition:  &WaitCondition{Kind: ConditionJob, Job: "make"},
		Extensions: []WaitExtension{{At: stallT0, Until: stallT0}}}}}
	v := d.snapshot()
	d.View.Wait.Until, d.View.Wait.Told, d.View.Wait.Condition.Job = stallT0.Add(time.Hour), true, "npm"
	d.View.Wait.Extensions[0].Until = stallT0.Add(time.Hour)
	if v.Wait == d.View.Wait || !v.Wait.Until.Equal(stallT0) || v.Wait.Told || v.Wait.Condition.Job != "make" || !v.Wait.Extensions[0].Until.Equal(stallT0) {
		t.Fatalf("the view changed with the record: %+v", v.Wait)
	}
}

// chatReadFails is a store whose chat reads fail (not "not found": a transient error).
type chatReadFails struct{ store.Store }

func (chatReadFails) GetChatSession(context.Context, string) (store.ChatSession, error) {
	return store.ChatSession{}, errors.New("database is locked")
}

// A failed read of the chat keeps its record (and its declared wait); only a chat that is
// gone is forgotten.
func TestStallStepKeepsTheRecordOnAReadError(t *testing.T) {
	t.Parallel()
	s := New(Deps{Store: chatReadFails{}, Logger: slog.New(slog.DiscardHandler)})
	s.mu.Lock()
	s.recLocked("c1").doc.View.Wait = &DeclaredWait{Kind: WaitFor, DeclaredAt: stallT0, Until: stallT0.Add(time.Hour)}
	s.mu.Unlock()
	s.step(context.Background(), "c1", testStallConfig())
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.recs["c1"]; r == nil || r.doc.View.Wait == nil {
		t.Fatal("a transient read error forgot the chat's declared wait")
	}
}
