package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stallPart is the Hub state of stall handling: the record of every agent chat (with
// the ladder's test override) and the clock (nil: time.Now).
type stallPart struct {
	stalls   stallMonitor
	stallNow func() time.Time
	// StallMinute, when set, is the length of one minute of the stall settings (the
	// e2e suites run the ladder in seconds; StallMinuteEnv); the sweep runs four times
	// per such minute.
	StallMinute time.Duration
	// stallCIPoll overrides how often a CI-checks condition reads the forge (tests).
	stallCIPoll time.Duration
}

// init registers the declared-wait tools of a chat's MCP server: every session Syre runs
// may declare one (the Orchestrator waits on pulses instead).
func (*stallPart) init(h *Hub) {
	h.addChatTools(func(srv *mcp.Server, c chatMCPContext) {
		if !c.cs.FleetTools {
			h.addStallTools(srv, c.cs.ID)
		}
	})
}

// Stall handling (docs/design/stall-handling.md). syred reports, in every heartbeat, when
// it last saw each kind of progress of each hosted chat (protocol.SessionProgress). The
// hub keeps one record per agent chat and, on the reaper's tick, classifies the session
// on a wall clock (active, waiting for the user, in a declared wait, quiet) and deals with
// a quiet one by a fixed ladder: a note with the facts, an interrupt of an inert command
// (automatic work), widening notes, one Orchestrator wake, and a stalled ending of the
// attempt (automatic work). Everything is decided here, by code: no model is asked
// whether a session is stuck, and no agent prose is read.
//
// This is the only quiet-turn detector: the chat engines' own watchdogs are gone.

// stallForgetAfter drops the record of a chat its (connected) machine stopped reporting.
const stallForgetAfter = 15 * time.Minute

// stallMonitor holds the stall record of every agent chat Syre watches.
type stallMonitor struct {
	mu     sync.Mutex
	recs   map[string]*stallRec // chat id → record
	loaded bool
	// timings overrides the ladder (tests: seconds; zero fields use the settings). A
	// test changes it while sweeps run, so it is read under mu.
	timings StallTimings
}

// stallRec is one chat's record: the persisted document and what only memory holds.
type stallRec struct {
	doc stallDoc
	// progress is the latest SessionProgress its machine reported, at progressAt.
	progress   protocol.SessionProgress
	progressAt time.Time
	// sent is the view last broadcast; saved the document last stored.
	sent  protocol.SessionStall
	saved string
	// interruptTurn is the turn Syre interrupted: its cancelled end is not the run's end,
	// and pendingNote goes out as a new turn when it comes.
	interruptTurn string
	pendingNote   string
	// startTurn is a turn someone else started whose session is not ready yet (its
	// checkouts being provisioned, its engine launching): that is Syre's work, not the
	// agent's silence, so the clock stops until the session is ready, and starts over
	// then. readyTurn is the last turn reported ready: the open goes out before the
	// turn's message is recorded, so its answer can come first.
	startTurn, readyTurn string
}

// stallDoc is the persisted part of a record (session_stalls.stall_json).
type stallDoc struct {
	View protocol.SessionStall `json:"view"`
	// AgentAt is the agent's last stream or tool progress outside Syre's own turns (its
	// answer to a note is not progress); Floor restarts the clock (a turn someone else
	// started, a declared wait ending, a wake).
	AgentAt time.Time `json:"agent_at,omitzero"`
	Floor   time.Time `json:"floor,omitzero"`
	// PausedFor is the clock time paused since the last progress; PauseStart is set
	// while paused.
	PausedFor  time.Duration `json:"-"`
	PauseStart time.Time     `json:"pause_start,omitzero"`
	// NoteQ and OrchQ are the quiet clock at the last note and at the Orchestrator wake.
	NoteQ time.Duration `json:"-"`
	OrchQ time.Duration `json:"-"`
	// SyreTurn is the turn a note started. SyreFrom is the start of the first such turn in
	// this quiet spell and SyreUntil the end of the last (zero while one runs): the agent's
	// stream in that span is its answer to notes, not progress. SteerID is the
	// note last steered into a turn.
	SyreTurn  string    `json:"syre_turn,omitempty"`
	SyreFrom  time.Time `json:"syre_from,omitzero"`
	SyreUntil time.Time `json:"syre_until,omitzero"`
	SteerID   string    `json:"steer_id,omitempty"`
	// Declared waiting of the current attempt (automatic work): WaitedFor counted against
	// the cap, WaitGrant extra time the Orchestrator allowed, CapTold once it was told.
	Attempt   string        `json:"attempt,omitempty"`
	WaitedFor time.Duration `json:"-"`
	WaitGrant time.Duration `json:"-"`
	CapTold   bool          `json:"cap_told,omitzero"`
	// RequestedUntil is the deadline a capped wait asked for.
	RequestedUntil time.Time `json:"requested_until,omitzero"`
	// LastCIPoll paces CI checks of a wait; JobSeen says a job condition's job showed in
	// a heartbeat after it was declared.
	LastCIPoll time.Time `json:"ci_poll,omitzero"`
	// Durs carries the durations above in JSON (encoding/json/v2 has no representation
	// for time.Duration): see encode and decodeStallDoc.
	Durs    stallDurs `json:"durs"`
	JobSeen bool      `json:"job_seen,omitzero"`
}

// snapshot is a copy of the record's view that shares nothing with it: views are
// broadcast, listed and marshalled after the monitor's lock is released, while the
// record's declared wait is changed under it.
func (d *stallDoc) snapshot() protocol.SessionStall {
	v := d.View
	if w := v.Wait; w != nil {
		c := *w
		if w.Condition != nil {
			cond := *w.Condition
			c.Condition = &cond
		}
		c.Extensions = slices.Clone(w.Extensions)
		v.Wait = &c
	}
	return v
}

// stallInput is what the decision needs about the session at one moment.
type stallInput struct {
	now          time.Time
	cfg          stallConfig
	automatic    bool
	turnActive   bool
	question     bool
	suspended    bool
	offline      bool
	starting     bool
	canSteer     bool
	canInterrupt bool
	progress     protocol.SessionProgress
	// reportedAt is when that report was sampled (on the hub's clock): a command's
	// activity is judged as of then, so neither a heartbeat's age nor its delay on the
	// way makes a polling command look inert.
	reportedAt time.Time
	// lastTurnEnd is when its last turn ended (between turns).
	lastTurnEnd time.Time
}

// Stall actions, executed outside the monitor's lock.
type stallActKind int

const (
	actNote      stallActKind = iota // a note with the facts (Mode says how it goes)
	actInterrupt                     // interrupt the turn, then the note as a new turn
	actWake                          // a wait_for resolved or timed out: wake the session
	actTell                          // a waiting_on condition resolved: tell the session
	actOrchestrator
	actEnd
)

// How a note reaches the session.
const (
	noteNewTurn = "new_turn" // between turns: a new message
	noteSteer   = "steer"    // mid-turn into the running turn (EngineCanSteer)
	noteHeld    = "held"     // mid-turn on an engine that takes no message: not delivered
	noteOff     = "off"      // a user's own session with notes turned off: not delivered
)

type stallAction struct {
	kind   stallActKind
	text   string // the message (note, wake, tell) or the fact sheet / stalled reason
	mode   string // actNote: noteNewTurn, noteSteer, noteHeld, noteOff
	id     string // a turn or steer id
	reason string // why (audit)
}

// unfinishedJob reports a job the session still has running (a busy shell, a sub-agent
// at work); an idle shell is not unfinished work.
func unfinishedJob(j protocol.JobProgress) bool {
	switch j.State {
	case protocol.NodeRunning, protocol.NodeThinking, protocol.NodeWorking, protocol.NodeSpeaking, protocol.NodeAsking:
		return true
	case protocol.NodeIdle, protocol.NodeDone, protocol.NodeFailed, protocol.NodeKilled:
	}
	return false
}

// commandState classifies the foreground command over the last window: working (CPU),
// polling (I/O without CPU), inert (neither, or its process already exited), unknown
// (the OS does not report it).
func commandState(c *protocol.CommandProgress, now time.Time, window time.Duration) protocol.CommandState {
	if c == nil {
		return ""
	}
	if !c.ExitedAt.IsZero() {
		return protocol.CommandInert
	}
	if !c.CPUKnown || !c.IOKnown || c.PID == 0 {
		return protocol.CommandUnknown
	}
	since := now.Add(-window)
	switch {
	case c.CPUAt.After(since):
		return protocol.CommandWorking
	case c.IOAt.After(since):
		return protocol.CommandPolling
	}
	return protocol.CommandInert
}

// stallDurs are a record's durations as integer nanoseconds.
type stallDurs struct {
	PausedFor int64 `json:"paused_ns,omitzero"`
	NoteQ     int64 `json:"note_q_ns,omitzero"`
	OrchQ     int64 `json:"orch_q_ns,omitzero"`
	WaitedFor int64 `json:"waited_ns,omitzero"`
	WaitGrant int64 `json:"wait_grant_ns,omitzero"`
	Quiet     int64 `json:"quiet_ns,omitzero"`
}

// encode is the record as stored.
func (d *stallDoc) encode() ([]byte, error) {
	d.Durs = stallDurs{PausedFor: int64(d.PausedFor), NoteQ: int64(d.NoteQ), OrchQ: int64(d.OrchQ),
		WaitedFor: int64(d.WaitedFor), WaitGrant: int64(d.WaitGrant), Quiet: int64(d.View.Quiet)}
	return json.Marshal(d, protocol.JSONOptions)
}

// decodeStallDoc reads a stored record.
func decodeStallDoc(raw []byte) (stallDoc, error) {
	var d stallDoc
	if err := json.Unmarshal(raw, &d, protocol.JSONOptions); err != nil {
		return d, err
	}
	x := d.Durs
	d.PausedFor, d.NoteQ, d.OrchQ = time.Duration(x.PausedFor), time.Duration(x.NoteQ), time.Duration(x.OrchQ)
	d.WaitedFor, d.WaitGrant, d.View.Quiet = time.Duration(x.WaitedFor), time.Duration(x.WaitGrant), time.Duration(x.Quiet)
	return d, nil
}

// syreTurnSlack covers the time between the end of a Syre turn and the heartbeat
// that still reports its last events.
const syreTurnSlack = 2 * time.Second

// inSyreTurn reports a moment within the turn a note started (its answer).
func (d *stallDoc) inSyreTurn(t time.Time) bool {
	if d.SyreFrom.IsZero() || t.Before(d.SyreFrom) {
		return false
	}
	return d.SyreUntil.IsZero() || !t.After(d.SyreUntil.Add(syreTurnSlack))
}

// resetLadder clears what Syre did about a quiet spell (progress came, or the session
// left the quiet shape).
func (d *stallDoc) resetLadder() {
	v := &d.View
	v.Notes, v.LastNoteAt, v.NoteDelivered, v.NoteHeard = 0, time.Time{}, false, false
	v.InterruptedAt, v.OrchestratorAt = time.Time{}, time.Time{}
	d.NoteQ, d.OrchQ, d.SteerID = 0, 0, ""
	if d.SyreTurn == "" {
		d.SyreFrom, d.SyreUntil = time.Time{}, time.Time{}
	}
}

// stallDecide advances one record at in.now and returns what to do. It is pure (no I/O):
// the ladder's unit tests drive it with a fake clock.
func stallDecide(d *stallDoc, in stallInput) []stallAction {
	now, cfg, p := in.now, in.cfg, in.progress
	v := &d.View
	v.At = now
	v.Automatic = in.automatic
	if !v.StalledAt.IsZero() {
		v.State = protocol.StallStalled
		return nil
	}

	// Progress. The agent's own stream counts outside Syre's turns (answering a note is
	// not progress); a command's I/O alone does not count (a command that only polls for
	// an hour has shown nothing the session can use) but tells polling from inert.
	for _, t := range []time.Time{p.StreamAt, p.ToolDoneAt} {
		if !d.inSyreTurn(t) {
			d.AgentAt = protocol.Latest(d.AgentAt, t)
		}
	}
	last := protocol.Latest(d.Floor, d.AgentAt, p.CPUAt, p.OutputAt, p.JobAt)
	if last.After(v.QuietSince) {
		v.QuietSince = last
		d.PausedFor = 0
		if !d.PauseStart.IsZero() {
			d.PauseStart = now
		}
		d.resetLadder()
	}

	var acts []stallAction

	// A declared wait that resolved (or ran out) is acted on first, once the session can
	// be reached: a wake sent to a suspended session or an offline machine is lost.
	if w := v.Wait; w != nil && !w.ResolvedAt.IsZero() && !w.Told && !in.suspended && !in.offline {
		w.Told = true
		switch w.Kind {
		case protocol.WaitFor:
			acts = append(acts, stallAction{kind: actWake, text: wakeText(*w, now), reason: string(w.Outcome)})
			d.Floor, v.QuietSince = now, now
			d.PausedFor = 0
			d.resetLadder()
		case protocol.WaitingOn:
			if w.Outcome != protocol.WaitTimedOut {
				acts = append(acts, stallAction{kind: actTell, text: tellText(*w), reason: string(w.Outcome)})
			} else if in.automatic && !v.QuietSince.After(w.DeclaredAt) && v.OrchestratorAt.IsZero() {
				// The deadline passed with no progress since the declaration: the
				// Orchestrator decides (step 4).
				v.OrchestratorAt = now
				d.OrchQ = max(0, now.Sub(v.QuietSince)-d.PausedFor)
				acts = append(acts, stallAction{kind: actOrchestrator, reason: "declared deadline passed",
					text: fmt.Sprintf("its declared wait on %s passed its deadline %s with no progress", w.Label(), clockHHMM(w.Until))})
			}
		}
	}

	// The clock stops while suspended, offline or waiting on the user's decision.
	paused := ""
	switch {
	case in.suspended:
		paused = "suspended"
	case in.offline:
		paused = "offline"
	case in.question:
		paused = "question"
	case in.starting:
		paused = "starting"
	}
	if paused != "" {
		if d.PauseStart.IsZero() {
			d.PauseStart = now
		}
		v.Paused = paused
		v.State = protocol.StallPaused
		if paused == "question" {
			v.State = protocol.StallWaitingUser
		}
		return acts
	}
	if !d.PauseStart.IsZero() {
		d.PausedFor += now.Sub(d.PauseStart)
		d.PauseStart = time.Time{}
	}
	v.Paused = ""
	q := max(0, now.Sub(v.QuietSince)-d.PausedFor)
	v.Quiet = q

	var jobs []protocol.JobProgress
	for _, j := range p.Jobs {
		if unfinishedJob(j) {
			jobs = append(jobs, j)
		}
	}
	v.Shape = protocol.StallMidTurn
	if !in.turnActive {
		v.Shape = protocol.StallBetweenTurns
	}
	if v.Wait.Holds(now) {
		v.State, v.Subject, v.CommandState, v.Facts = protocol.StallDeclared, "", "", ""
		return acts
	}
	if !in.turnActive && len(jobs) == 0 {
		if d.SyreTurn != "" {
			// Syre's own turn (an interrupt's note) is on its way: the same quiet spell,
			// not a wait for the user, so the ladder keeps where it is.
			return acts
		}
		// Between turns with nothing left running: the session waits for its next message.
		v.State, v.Subject, v.CommandState, v.Facts = protocol.StallWaitingUser, "", "", ""
		d.resetLadder()
		return acts
	}
	v.Subject, v.CommandState, v.Facts = stallFacts(in, jobs, q, now)
	if q < cfg.quiet {
		v.State = protocol.StallActive
		return acts
	}
	v.State = protocol.StallQuiet
	if !v.InterruptedAt.IsZero() {
		v.State = protocol.StallInterrupted
	}

	note := func(interrupt bool) {
		mode := noteNewTurn
		switch {
		case !in.automatic && !cfg.noteUser:
			mode = noteOff
		case interrupt:
			mode = noteNewTurn
		case in.turnActive && in.canSteer:
			mode = noteSteer
		case in.turnActive:
			mode = noteHeld
		}
		v.Notes++
		v.LastNoteAt = now
		d.NoteQ = q
		v.NoteDelivered = mode == noteNewTurn || mode == noteSteer
		// Heard stays true for the quiet spell once the session heard any note.
		v.NoteHeard = v.NoteHeard || mode == noteNewTurn
		text := noteText(q, now, v.Facts)
		kind := actNote
		if interrupt {
			kind = actInterrupt
			text = interruptText(q, now, v.Facts)
		}
		acts = append(acts, stallAction{kind: kind, text: text, mode: mode, reason: fmt.Sprintf("note %d", v.Notes)})
	}

	// Step 2 (automatic, mid-turn, no note heard, the Orchestrator not yet woken):
	// interrupt an inert command, never one that does I/O. A command using no CPU is
	// waiting on something external, which survives the interrupt, so a wrong interrupt
	// costs only the watcher; local computation shows CPU and is never interrupted by
	// this rule.
	inert := v.CommandState == protocol.CommandInert || (p.Foreground == nil && in.turnActive)
	if in.automatic && in.turnActive && in.canInterrupt && v.InterruptedAt.IsZero() && v.OrchestratorAt.IsZero() && !v.NoteHeard &&
		v.Notes >= 1 && inert && q >= cfg.interrupt {
		v.InterruptedAt = now
		v.State = protocol.StallInterrupted
		note(true)
		return acts
	}
	// Steps 1 and 3: notes at the quiet window, then after widening gaps.
	switch {
	case v.Notes == 0:
		note(false)
		return acts
	case v.Notes == 1 && q-d.NoteQ >= cfg.secondNote, v.Notes == 2 && q-d.NoteQ >= cfg.thirdNote:
		note(false)
		return acts
	}
	if !in.automatic {
		return acts // a user's own session is never interrupted or ended
	}
	// Step 4: the Orchestrator once, then the stalled ending.
	if v.Notes >= 3 && v.OrchestratorAt.IsZero() && q-d.NoteQ >= cfg.orchestrator {
		v.OrchestratorAt = now
		d.OrchQ = q
		acts = append(acts, stallAction{kind: actOrchestrator, reason: "three notes without progress",
			text: fmt.Sprintf("%d notes without progress", v.Notes)})
		return acts
	}
	if !v.OrchestratorAt.IsZero() && q-d.OrchQ >= cfg.end {
		v.StalledAt = now
		v.State = protocol.StallStalled
		acts = append(acts, stallAction{kind: actEnd, reason: "no progress after the Orchestrator was woken",
			text: stalledText(*v, q)})
	}
	return acts
}

// --- wording (deterministic) ---------------------------------------------------------

// fmtDur renders a duration as "12m" or "1h05m" (seconds below a minute).
func fmtDur(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	m := int(d / time.Minute)
	if m < 60 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dh%02dm", m/60, m%60)
}

func clockHHMM(t time.Time) string { return t.Local().Format("15:04") }

// stallFacts says what the session waits on, its foreground command's state and the
// sentence Syre tells the session and shows the user.
func stallFacts(in stallInput, jobs []protocol.JobProgress, q time.Duration, now time.Time) (subject string, cmdState protocol.CommandState, facts string) {
	p := in.progress
	if in.turnActive {
		c := p.Foreground
		if c == nil {
			return "the agent", "", fmt.Sprintf("The agent has reported nothing for %s and runs no command.", fmtDur(q))
		}
		subject = "the running command"
		if c.Command != "" {
			subject = protocol.QuoteCommand(c.Command)
		}
		cmdState = commandState(c, cmp.Or(in.reportedAt, now), in.cfg.quiet)
		silent := now.Sub(protocol.Latest(c.StartedAt, c.CPUAt, c.IOAt, c.OutputAt))
		started := clockHHMM(c.StartedAt)
		switch cmdState {
		case protocol.CommandInert:
			if !c.ExitedAt.IsZero() {
				facts = fmt.Sprintf("%s (started %s) is still a running tool call, but its process exited at %s.", subject, started, clockHHMM(c.ExitedAt))
			} else {
				facts = fmt.Sprintf("%s (started %s) has shown no CPU, no I/O and no output for %s.", subject, started, fmtDur(silent))
			}
		case protocol.CommandPolling:
			silent = now.Sub(protocol.Latest(c.StartedAt, c.CPUAt, c.OutputAt))
			facts = fmt.Sprintf("%s (started %s) shows I/O but no CPU and no output for %s: it is still talking to something.", subject, started, fmtDur(silent))
		case protocol.CommandWorking:
			facts = fmt.Sprintf("%s (started %s) uses CPU but has shown no output for %s.", subject, started, fmtDur(now.Sub(protocol.Latest(c.StartedAt, c.OutputAt))))
		case protocol.CommandUnknown, "":
			facts = fmt.Sprintf("%s (started %s) has shown no CPU and no output for %s (this machine does not report its I/O).", subject, started, fmtDur(silent))
		}
		return subject, cmdState, facts
	}
	names := make([]string, 0, 3)
	for _, j := range jobs {
		if len(names) == 3 {
			break
		}
		name := protocol.QuoteCommand(j.Command)
		if j.Command == "" {
			name = "a " + string(j.Kind) + " job"
		}
		if !j.StartedAt.IsZero() {
			name += " (started " + clockHHMM(j.StartedAt) + ")"
		}
		names = append(names, name)
	}
	subject = protocol.QuoteCommand(jobs[0].Command)
	if jobs[0].Command == "" {
		subject = "a background " + string(jobs[0].Kind)
	}
	what := "background job " + names[0]
	if len(jobs) > 1 {
		subject = fmt.Sprintf("%d background jobs", len(jobs))
		what = fmt.Sprintf("%d background jobs (%s)", len(jobs), strings.Join(names, ", "))
	}
	ended := ""
	if !in.lastTurnEnd.IsZero() {
		ended = fmt.Sprintf("Your turn ended %s ago; ", fmtDur(now.Sub(in.lastTurnEnd)))
	}
	verb := "has"
	if len(jobs) > 1 {
		verb = "have"
	}
	facts = fmt.Sprintf("%s%s %s shown no CPU, no output and no state change for %s.", ended, what, verb, fmtDur(q))
	return subject, "", facts
}

func noteText(q time.Duration, now time.Time, facts string) string {
	return fmt.Sprintf("%s No progress for %s (now %s). %s Act on it, or declare what you are waiting for and until when: waiting_on (you keep watching) or wait_for (Syre watches and wakes you).",
		eventNotePrefix, fmtDur(q), clockHHMM(now), facts)
}

func interruptText(q time.Duration, now time.Time, facts string) string {
	return fmt.Sprintf("%s Syre interrupted your turn after %s with no progress (now %s). %s The interrupt ended only the watcher: what it waited on keeps running. To wait for something, call wait_for (Syre checks the condition and wakes you) and end your turn, or declare it with waiting_on.",
		eventNotePrefix, fmtDur(q), clockHHMM(now), facts)
}

func wakeText(w protocol.DeclaredWait, now time.Time) string {
	what := w.Label()
	switch w.Outcome {
	case protocol.WaitTimedOut:
		return fmt.Sprintf("%s wait_for: %s timed out after %s (now %s).", eventNotePrefix, what, fmtDur(w.Until.Sub(w.DeclaredAt)), clockHHMM(now))
	case protocol.WaitFailed:
		return fmt.Sprintf("%s wait_for: %s failed at %s: %s", eventNotePrefix, what, clockHHMM(w.ResolvedAt), w.Detail)
	case protocol.WaitMet, protocol.WaitEnded, "":
	}
	return fmt.Sprintf("%s wait_for: %s met at %s: %s", eventNotePrefix, what, clockHHMM(w.ResolvedAt), w.Detail)
}

func tellText(w protocol.DeclaredWait) string {
	return fmt.Sprintf("%s The %s you declared with waiting_on resolved at %s: %s", eventNotePrefix, w.Label(), clockHHMM(w.ResolvedAt), w.Detail)
}

func stalledText(v protocol.SessionStall, q time.Duration) string {
	s := fmt.Sprintf("Stalled: no progress for %s. %s Syre sent %d notes", fmtDur(q), v.Facts, v.Notes)
	if !v.OrchestratorAt.IsZero() {
		s += " and woke the Orchestrator at " + clockHHMM(v.OrchestratorAt)
	}
	return s + "; nothing followed."
}

// --- the monitor ----------------------------------------------------------------------

func (h *Hub) stallClock() time.Time {
	if h.stallNow != nil {
		return h.stallNow()
	}
	return time.Now()
}

// stallLoad reads the stored records once (again on the next call when the read fails).
// The read is done outside h.stalls.mu.
func (h *Hub) stallLoad(ctx context.Context) {
	m := &h.stalls
	m.mu.Lock()
	done := m.loaded || h.store == nil
	m.mu.Unlock()
	if done {
		return
	}
	rows, err := h.store.ListSessionStalls(ctx)
	if err != nil {
		h.logger.Warn("load stall records failed", "err", err)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loaded {
		return
	}
	m.loaded = true
	if m.recs == nil {
		m.recs = map[string]*stallRec{}
	}
	for id, js := range rows {
		live := m.recs[id]
		if live != nil && live.saved != "" {
			continue // stored since an earlier load failed: newer than this row
		}
		d, err := decodeStallDoc([]byte(js))
		if err != nil {
			continue
		}
		if live != nil {
			// Only heartbeats reached it (after a failed load): keep their progress.
			live.doc, live.saved, live.sent = d, js, d.snapshot()
			continue
		}
		m.recs[id] = &stallRec{doc: d, saved: js, sent: d.snapshot()}
	}
}

// stallRecLocked returns chatID's record, creating it. h.stalls.mu is held.
func (h *Hub) stallRecLocked(chatID string) *stallRec {
	if h.stalls.recs == nil {
		h.stalls.recs = map[string]*stallRec{}
	}
	r := h.stalls.recs[chatID]
	if r == nil {
		r = &stallRec{doc: stallDoc{View: protocol.SessionStall{ChatID: chatID}}}
		h.stalls.recs[chatID] = r
	}
	return r
}

// stallOnProgress records what a heartbeat says of its machine's chats: sampled when the
// machine took it (its clock), received at at. skew is the machine's clock minus the
// hub's (the connection's estimate, which a slow delivery does not move: hub_skew.go);
// the report's times are moved onto the hub's clock by it, and its commands are judged
// as of when it was sampled. The heartbeat's own delay is not skew: a report that took
// two seconds to arrive says neither that something happened two seconds later nor that
// a command stopped doing I/O two seconds earlier.
func (h *Hub) stallOnProgress(ctx context.Context, list []protocol.SessionProgress, skew time.Duration, sampled, at time.Time) {
	if len(list) == 0 {
		return
	}
	if skew <= time.Second && skew >= -time.Second {
		skew = 0
	}
	if skew != 0 {
		for i := range list {
			shiftProgress(&list[i], -skew)
		}
	}
	reported := at
	if s := sampled.Add(-skew); !sampled.IsZero() && s.Before(at) {
		reported = s
	}
	h.stallLoad(ctx)
	h.stalls.mu.Lock()
	defer h.stalls.mu.Unlock()
	for _, p := range list {
		if p.ChatID == "" {
			continue
		}
		r := h.stallRecLocked(p.ChatID)
		r.progress, r.progressAt = p, reported
		if c := r.doc.View.Wait; c != nil && c.Condition != nil && c.Condition.Kind == protocol.ConditionJob {
			for _, j := range p.Jobs {
				if j.ID == c.Condition.JobID {
					r.doc.JobSeen = true
				}
			}
		}
	}
}

// stallLoop sweeps every 15 s (four times per StallMinute when that is shorter).
func (h *Hub) stallLoop(ctx context.Context) {
	every := 15 * time.Second
	if u := h.StallMinute; u > 0 && u/4 < every {
		every = max(u/4, 250*time.Millisecond)
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.stallSweep(ctx)
		}
	}
}

// shiftProgress moves a report's times by off (the machine's clock onto the hub's).
func shiftProgress(p *protocol.SessionProgress, off time.Duration) {
	sh := func(t *time.Time) {
		if !t.IsZero() {
			*t = t.Add(off)
		}
	}
	shp := func(pp *protocol.ProcessProgress) {
		sh(&pp.CPUAt)
		sh(&pp.IOAt)
		sh(&pp.OutputAt)
		sh(&pp.ExitedAt)
	}
	for _, t := range []*time.Time{&p.StreamAt, &p.ToolDoneAt, &p.CPUAt, &p.IOAt, &p.OutputAt, &p.JobAt} {
		sh(t)
	}
	if p.Foreground != nil {
		sh(&p.Foreground.StartedAt)
		shp(&p.Foreground.ProcessProgress)
	}
	for i := range p.Jobs {
		sh(&p.Jobs[i].StartedAt)
		sh(&p.Jobs[i].Since)
		shp(&p.Jobs[i].ProcessProgress)
	}
}

// stallSweep advances every record (the reaper's tick; tests call it with a fake clock).
func (h *Hub) stallSweep(ctx context.Context) {
	if h.store == nil {
		return
	}
	h.stallLoad(ctx)
	h.stalls.mu.Lock()
	ids := make([]string, 0, len(h.stalls.recs))
	for id := range h.stalls.recs {
		ids = append(ids, id)
	}
	h.stalls.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	cfg := h.stallConfig(ctx)
	// Chats are independent, and a step can wait on the network (a forge's CI checks, a
	// worker send): a few run at once so one slow chat doesn't hold up the rest, nor the
	// sweep the next tick.
	var wg sync.WaitGroup
	sem := make(chan struct{}, stallSweepParallel)
	for _, id := range ids {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			h.stallStep(ctx, id, cfg)
		})
	}
	wg.Wait()
}

// stallSweepParallel is how many chats a sweep steps at once.
const stallSweepParallel = 8

// stallStep advances one chat's record and carries out what it decided.
func (h *Hub) stallStep(ctx context.Context, chatID string, cfg stallConfig) {
	now := h.stallClock()
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		// A failed read says nothing of the chat: its record (and its declared wait) stays.
		h.logger.Warn("stall: read chat failed", "chat_id", chatID, "err", err)
		return
	}
	// Orchestrator chats (fleet tools) are left out: pulses drive them, and they have no
	// wait tools to answer a note with.
	if err != nil || cs.Backend != store.ChatBackendAgent || cs.QuestionID != "" || cs.FleetTools || cs.Status == protocol.ChatStatusReleased {
		h.stallForget(ctx, chatID)
		return
	}
	in := stallInput{
		now: now, cfg: cfg,
		automatic:    h.chatAutomatic(ctx, cs),
		suspended:    cs.Status == protocol.ChatStatusSuspended,
		offline:      h.workerConnFor(cs.WorkerID) == nil,
		canSteer:     protocol.EngineCanSteer(cs.Agent),
		canInterrupt: protocol.EngineCanInterrupt(cs.Agent),
	}
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	in.turnActive = rt.turnActive || rt.turnID != ""
	asks := len(rt.asks)
	rt.mu.Unlock()
	in.question = cs.Status == protocol.ChatStatusAwaitingDecision || asks > 0
	if !in.question && cs.IssueID == "" {
		_, in.question = h.questions.PendingChatQuestion(ctx, chatID)
	}
	if t := cs.TaskID; t != "" {
		if task, err := h.store.GetTask(ctx, t); err == nil && task.TurnEndedAt != nil {
			in.lastTurnEnd = *task.TurnEndedAt
		}
	}
	// Declared waits are checked before the decision (the issue store, the forge).
	h.stallCheckWait(ctx, cs, now)
	attempt := h.stallAttemptKey(ctx, cs)

	h.stalls.mu.Lock()
	r := h.stalls.recs[chatID]
	if r == nil {
		h.stalls.mu.Unlock()
		return
	}
	in.progress, in.reportedAt = r.progress, r.progressAt
	in.starting = r.startTurn != ""
	if r.progressAt.IsZero() && !in.offline {
		// No heartbeat has said anything of it yet (a restored record): wait for one.
		h.stalls.mu.Unlock()
		return
	}
	if !in.offline && now.Sub(r.progressAt) > stallForgetAfter && !r.doc.View.Wait.Holds(now) && r.doc.View.StalledAt.IsZero() {
		// Its machine is up but no longer hosts it (the engine closed long ago).
		h.stalls.mu.Unlock()
		h.stallForget(ctx, chatID)
		return
	}
	d := &r.doc
	d.View.ChatID, d.View.TaskID, d.View.IssueID = cs.ID, cs.TaskID, cs.IssueID
	d.setAttempt(attempt)
	acts := stallDecide(d, in)
	view := d.snapshot()
	changed := stallViewChanged(r.sent, view)
	if changed {
		r.sent = view
	}
	raw, err := d.encode()
	if err != nil {
		h.logger.Warn("encode stall record failed", "chat_id", chatID, "err", err)
	}
	save := string(raw) != r.saved
	if save {
		r.saved = string(raw)
	}
	for i := range acts {
		a := &acts[i]
		if a.kind == actInterrupt {
			rt.mu.Lock()
			r.interruptTurn = rt.turnID
			rt.mu.Unlock()
			r.pendingNote = a.text
		}
		if a.kind == actNote && a.mode == noteSteer {
			d.SteerID = fmt.Sprintf("steer-%s-%d", cs.ID, d.View.Notes)
			a.id = d.SteerID
		}
	}
	h.stalls.mu.Unlock()

	if save {
		if err := h.store.PutSessionStall(ctx, chatID, string(raw), now); err != nil {
			h.logger.Warn("save stall record failed", "chat_id", chatID, "err", err)
		}
	}
	if changed {
		h.broadcastFleetUpdate(protocol.FleetKindStall, view)
	}
	for _, a := range acts {
		h.stallAct(ctx, cs, view, a)
	}
}

// stallSave stores a record and broadcasts its view when they changed (outside a sweep:
// a declaration, an Orchestrator grant).
func (h *Hub) stallSave(ctx context.Context, chatID string) {
	now := h.stallClock()
	h.stalls.mu.Lock()
	r := h.stalls.recs[chatID]
	if r == nil {
		h.stalls.mu.Unlock()
		return
	}
	r.doc.View.At = now
	view := r.doc.snapshot()
	if view.State == "" || view.Wait.Holds(now) {
		view.State = protocol.StallDeclared
		r.doc.View.State = view.State
	}
	changed := stallViewChanged(r.sent, view)
	if changed {
		r.sent = view
	}
	raw, err := r.doc.encode()
	if err != nil {
		h.logger.Warn("encode stall record failed", "chat_id", chatID, "err", err)
	}
	save := string(raw) != r.saved
	if save {
		r.saved = string(raw)
	}
	h.stalls.mu.Unlock()
	if save {
		if err := h.store.PutSessionStall(ctx, chatID, string(raw), now); err != nil {
			h.logger.Warn("save stall record failed", "chat_id", chatID, "err", err)
		}
	}
	if changed {
		h.broadcastFleetUpdate(protocol.FleetKindStall, view)
	}
}

// stallViewChanged reports a change browsers must see (the quiet duration itself is
// computed in the browser from QuietSince).
func stallViewChanged(a, b protocol.SessionStall) bool {
	a.Quiet, b.Quiet, a.At, b.At = 0, 0, time.Time{}, time.Time{}
	ja, _ := json.Marshal(a, protocol.JSONOptions)
	jb, _ := json.Marshal(b, protocol.JSONOptions)
	return string(ja) != string(jb)
}

// stallForget drops a chat's record (deleted, released, a side conversation).
func (h *Hub) stallForget(ctx context.Context, chatID string) {
	h.stalls.mu.Lock()
	_, had := h.stalls.recs[chatID]
	delete(h.stalls.recs, chatID)
	h.stalls.mu.Unlock()
	if had && h.store != nil {
		_ = h.store.DeleteSessionStall(ctx, chatID)
		h.broadcastFleetUpdate(protocol.FleetKindStallDeleted, chatID)
	}
}

// stallList returns every record's view (the fleet snapshot).
func (h *Hub) stallList(ctx context.Context) []protocol.SessionStall {
	h.stallLoad(ctx)
	h.stalls.mu.Lock()
	defer h.stalls.mu.Unlock()
	out := make([]protocol.SessionStall, 0, len(h.stalls.recs))
	for _, r := range h.stalls.recs {
		if r.sent.State != "" {
			out = append(out, r.sent)
		}
	}
	return out
}

// chatAutomatic reports automatic work: an issue run, an Orchestrator-dispatched task or
// chat, an Autopilot chat. Everything else is a session the user drives (their chats and
// direct sessions, cross-review chats): notes only. Orchestrator chats are not watched.
func (h *Hub) chatAutomatic(ctx context.Context, cs store.ChatSession) bool {
	if cs.FleetTools || cs.QuestionID != "" || cs.Origin == store.ChatOriginReview {
		return false
	}
	if cs.TaskID != "" {
		t, err := h.store.GetTask(ctx, cs.TaskID)
		if err != nil {
			return false
		}
		if isDirectChatSession(t) || t.Origin == protocol.TaskOriginDirect || t.Origin == protocol.TaskOriginScratch {
			return false
		}
		return cs.IssueID != "" || t.Origin == protocol.TaskOriginOrchestrator
	}
	return cs.Origin == store.ChatOriginOrchestrator || cs.Origin == store.ChatOriginAutopilot
}

// stallAttemptKey names cs's attempt: its issue's attempt, else its task. It reads the
// store, so it is called before h.stalls.mu is taken.
func (h *Hub) stallAttemptKey(ctx context.Context, cs store.ChatSession) string {
	if cs.IssueID != "" {
		if tk, err := h.store.GetIssue(ctx, cs.IssueID); err == nil {
			return fmt.Sprintf("%s#%d", tk.ID, tk.Attempt)
		}
	}
	return cs.TaskID
}

// setAttempt starts the declared-waiting count over when the attempt changes.
func (d *stallDoc) setAttempt(key string) {
	if key != d.Attempt {
		d.Attempt, d.WaitedFor, d.WaitGrant, d.CapTold = key, 0, 0, false
	}
}

// stallOnChatEvent follows a chat's turns: a turn someone else started restarts the
// clock; the end of a turn Syre interrupted sends the note; a steered note is heard.
func (h *Hub) stallOnChatEvent(cs store.ChatSession, ev protocol.AgentChatEvent) {
	switch ev.Kind {
	case protocol.EventUserMessage, protocol.EventSessionReady, protocol.EventTurnEnd, protocol.EventError, protocol.EventSteerHeard:
	case protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventTitle, protocol.EventSyreNote, protocol.EventNotice, protocol.EventMachineSwitched, protocol.EventContinued:
		return
	}
	if cs.QuestionID != "" {
		return
	}
	now := h.stallClock()
	h.stalls.mu.Lock()
	var send, sendTurn string
	switch ev.Kind {
	case protocol.EventUserMessage:
		r := h.stallRecLocked(cs.ID)
		d := &r.doc
		if ev.TurnID != "" && ev.TurnID == d.SyreTurn {
			break
		}
		// A turn the user (or Syre's own work, a wake) started: a fresh clock, stopped
		// until its session is ready.
		d.Floor = now
		d.View.StalledAt = time.Time{}
		d.resetLadder()
		if ev.TurnID != r.readyTurn {
			r.startTurn = ev.TurnID
		}
	case protocol.EventSessionReady:
		r := h.stallRecLocked(cs.ID)
		r.readyTurn = ev.TurnID
		if r.startTurn != "" && ev.TurnID == r.startTurn {
			// The agent has its prompt now: the turn's clock starts here.
			r.startTurn = ""
			r.doc.Floor = now
		}
	case protocol.EventContinued: // observed sessions only, returned above
	case protocol.EventSteerHeard, protocol.EventMachineSwitched:
		if r := h.stalls.recs[cs.ID]; r != nil && ev.MessageID != "" && ev.MessageID == r.doc.SteerID {
			r.doc.View.NoteHeard = true
		}
	case protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
		protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventTitle,
		protocol.EventSyreNote, protocol.EventNotice:
		r := h.stalls.recs[cs.ID]
		if r == nil {
			break
		}
		if r.startTurn != "" && (ev.TurnID == r.startTurn || ev.TurnID == "") {
			r.startTurn = "" // the turn ended before its session was ready
		}
		if ev.TurnID != "" && ev.TurnID == r.doc.SyreTurn {
			r.doc.SyreTurn, r.doc.SyreUntil = "", now
		}
		if r.interruptTurn != "" && (ev.TurnID == r.interruptTurn || ev.TurnID == "") {
			send = r.pendingNote
			r.pendingNote = ""
			if send != "" {
				// Claimed now, with the note: the ladder sees Syre's turn coming, never a
				// gap that looks like the session waiting for the user.
				sendTurn = h.stallClaimTurnLocked(r)
			}
			// interruptTurn stays set until the event is handled (stallInterrupted).
		}
	}
	h.stalls.mu.Unlock()
	if send != "" {
		h.goBackground(func(bctx context.Context) { h.stallSendTurn(bctx, cs.ID, sendTurn, send) })
	}
}

// stallInterrupted reports a turn end Syre caused by its interrupt (not the run's end),
// and forgets it.
func (h *Hub) stallInterrupted(chatID, turnID string) bool {
	h.stalls.mu.Lock()
	defer h.stalls.mu.Unlock()
	r := h.stalls.recs[chatID]
	if r == nil || r.interruptTurn == "" || (turnID != "" && turnID != r.interruptTurn) {
		return false
	}
	r.interruptTurn = ""
	return true
}

// stallHoldsRun reports a run held open by a declared wait_for: its turn end does not end
// the run, and its lease stays renewed while its machine is up.
func (h *Hub) stallHoldsRun(chatID string) bool {
	now := h.stallClock()
	h.stalls.mu.Lock()
	defer h.stalls.mu.Unlock()
	r := h.stalls.recs[chatID]
	if r == nil || r.doc.View.Wait == nil {
		return false
	}
	w := r.doc.View.Wait
	return w.Kind == protocol.WaitFor && (w.Holds(now) || (!w.ResolvedAt.IsZero() && !w.Told))
}
