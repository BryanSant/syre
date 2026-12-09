package stall

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// forgetAfter drops the record of a chat its (connected) machine stopped reporting.
const forgetAfter = 15 * time.Minute

// notePrefix marks Syre's notes in prompts: the hub's own mark (the controller's
// eventNotePrefix), which the sessions and the mock engine look for.
const notePrefix = "[Syre]"

// record is one chat's record: the persisted document and what only memory holds.
type record struct {
	doc doc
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

// doc is the persisted part of a record (session_stalls.stall_json).
type doc struct {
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
	// for time.Duration): see encode and decodeDoc.
	Durs    durs `json:"durs"`
	JobSeen bool `json:"job_seen,omitzero"`
}

// snapshot is a copy of the record's view that shares nothing with it: views are
// broadcast, listed and marshalled after the monitor's lock is released, while the
// record's declared wait is changed under it.
func (d *doc) snapshot() protocol.SessionStall {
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

// input is what the decision needs about the session at one moment.
type input struct {
	now          time.Time
	cfg          config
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
type actKind int

const (
	actNote      actKind = iota // a note with the facts (Mode says how it goes)
	actInterrupt                // interrupt the turn, then the note as a new turn
	actWake                     // a wait_for resolved or timed out: wake the session
	actTell                     // a waiting_on condition resolved: tell the session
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

type action struct {
	kind   actKind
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

// durs are a record's durations as integer nanoseconds.
type durs struct {
	PausedFor int64 `json:"paused_ns,omitzero"`
	NoteQ     int64 `json:"note_q_ns,omitzero"`
	OrchQ     int64 `json:"orch_q_ns,omitzero"`
	WaitedFor int64 `json:"waited_ns,omitzero"`
	WaitGrant int64 `json:"wait_grant_ns,omitzero"`
	Quiet     int64 `json:"quiet_ns,omitzero"`
}

// encode is the record as stored.
func (d *doc) encode() ([]byte, error) {
	d.Durs = durs{PausedFor: int64(d.PausedFor), NoteQ: int64(d.NoteQ), OrchQ: int64(d.OrchQ),
		WaitedFor: int64(d.WaitedFor), WaitGrant: int64(d.WaitGrant), Quiet: int64(d.View.Quiet)}
	return json.Marshal(d, protocol.JSONOptions)
}

// decodeDoc reads a stored record.
func decodeDoc(raw []byte) (doc, error) {
	var d doc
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
func (d *doc) inSyreTurn(t time.Time) bool {
	if d.SyreFrom.IsZero() || t.Before(d.SyreFrom) {
		return false
	}
	return d.SyreUntil.IsZero() || !t.After(d.SyreUntil.Add(syreTurnSlack))
}

// resetLadder clears what Syre did about a quiet spell (progress came, or the session
// left the quiet shape).
func (d *doc) resetLadder() {
	v := &d.View
	v.Notes, v.LastNoteAt, v.NoteDelivered, v.NoteHeard = 0, time.Time{}, false, false
	v.InterruptedAt, v.OrchestratorAt = time.Time{}, time.Time{}
	d.NoteQ, d.OrchQ, d.SteerID = 0, 0, ""
	if d.SyreTurn == "" {
		d.SyreFrom, d.SyreUntil = time.Time{}, time.Time{}
	}
}

// setAttempt starts the declared-waiting count over when the attempt changes.
func (d *doc) setAttempt(key string) {
	if key != d.Attempt {
		d.Attempt, d.WaitedFor, d.WaitGrant, d.CapTold = key, 0, 0, false
	}
}

// decide advances one record at in.now and returns what to do. It is pure (no I/O): the
// ladder's unit tests drive it with a fake clock.
func decide(d *doc, in input) []action {
	now := in.now
	v := &d.View
	v.At = now
	v.Automatic = in.automatic
	if !v.StalledAt.IsZero() {
		v.State = protocol.StallStalled
		return nil
	}
	d.foldProgress(in)
	acts := d.resolvedWait(in)
	if d.pause(in) {
		return acts
	}
	q := max(0, now.Sub(v.QuietSince)-d.PausedFor)
	v.Quiet = q

	var jobs []protocol.JobProgress
	for _, j := range in.progress.Jobs {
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
	v.Subject, v.CommandState, v.Facts = sessionFacts(in, jobs, q, now)
	if q < in.cfg.quiet {
		v.State = protocol.StallActive
		return acts
	}
	v.State = protocol.StallQuiet
	if !v.InterruptedAt.IsZero() {
		v.State = protocol.StallInterrupted
	}
	l := ladder{d: d, in: in, q: q, acts: acts}
	l.climb()
	return l.acts
}

// foldProgress moves the quiet clock to the session's latest progress. The agent's own
// stream counts outside Syre's turns (answering a note is not progress); a command's I/O
// alone does not count (a command that only polls for an hour has shown nothing the
// session can use) but tells polling from inert.
func (d *doc) foldProgress(in input) {
	p, v := in.progress, &d.View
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
			d.PauseStart = in.now
		}
		d.resetLadder()
	}
}

// resolvedWait acts first on a declared wait that resolved (or ran out), once the session
// can be reached: a wake sent to a suspended session or an offline machine is lost.
func (d *doc) resolvedWait(in input) []action {
	now, v := in.now, &d.View
	w := v.Wait
	if w == nil || w.ResolvedAt.IsZero() || w.Told || in.suspended || in.offline {
		return nil
	}
	w.Told = true
	switch w.Kind {
	case protocol.WaitFor:
		d.Floor, v.QuietSince = now, now
		d.PausedFor = 0
		d.resetLadder()
		return []action{{kind: actWake, text: wakeText(*w, now), reason: string(w.Outcome)}}
	case protocol.WaitingOn:
		if w.Outcome != protocol.WaitTimedOut {
			return []action{{kind: actTell, text: tellText(*w), reason: string(w.Outcome)}}
		}
		if in.automatic && !v.QuietSince.After(w.DeclaredAt) && v.OrchestratorAt.IsZero() {
			// The deadline passed with no progress since the declaration: the
			// Orchestrator decides (step 4).
			v.OrchestratorAt = now
			d.OrchQ = max(0, now.Sub(v.QuietSince)-d.PausedFor)
			return []action{{kind: actOrchestrator, reason: "declared deadline passed",
				text: fmt.Sprintf("its declared wait on %s passed its deadline %s with no progress", w.Label(), clockHHMM(w.Until))}}
		}
	}
	return nil
}

// pause stops the clock while the session is suspended, offline, waiting on the user's
// decision or starting, and reports whether it is; once it is not, the pause ends and its
// length is kept out of the quiet clock.
func (d *doc) pause(in input) bool {
	v := &d.View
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
			d.PauseStart = in.now
		}
		v.Paused = paused
		v.State = protocol.StallPaused
		if paused == "question" {
			v.State = protocol.StallWaitingUser
		}
		return true
	}
	if !d.PauseStart.IsZero() {
		d.PausedFor += in.now.Sub(d.PauseStart)
		d.PauseStart = time.Time{}
	}
	v.Paused = ""
	return false
}

// ladder is one quiet session's climb: its record, the moment's input, the quiet clock
// and the actions decided so far.
type ladder struct {
	d    *doc
	in   input
	q    time.Duration
	acts []action
}

// climb takes the ladder's next step, if one is due.
func (l *ladder) climb() {
	d, in, q, cfg := l.d, l.in, l.q, l.in.cfg
	v := &d.View
	// Step 2 (automatic, mid-turn, no note heard, the Orchestrator not yet woken):
	// interrupt an inert command, never one that does I/O. A command using no CPU is
	// waiting on something external, which survives the interrupt, so a wrong interrupt
	// costs only the watcher; local computation shows CPU and is never interrupted by
	// this rule.
	inert := v.CommandState == protocol.CommandInert || (in.progress.Foreground == nil && in.turnActive)
	if in.automatic && in.turnActive && in.canInterrupt && v.InterruptedAt.IsZero() && v.OrchestratorAt.IsZero() && !v.NoteHeard &&
		v.Notes >= 1 && inert && q >= cfg.interrupt {
		v.InterruptedAt = in.now
		v.State = protocol.StallInterrupted
		l.note(true)
		return
	}
	// Steps 1 and 3: notes at the quiet window, then after widening gaps.
	switch {
	case v.Notes == 0:
		l.note(false)
		return
	case v.Notes == 1 && q-d.NoteQ >= cfg.secondNote, v.Notes == 2 && q-d.NoteQ >= cfg.thirdNote:
		l.note(false)
		return
	}
	if !in.automatic {
		return // a user's own session is never interrupted or ended
	}
	// Step 4: the Orchestrator once, then the stalled ending.
	if v.Notes >= 3 && v.OrchestratorAt.IsZero() && q-d.NoteQ >= cfg.orchestrator {
		v.OrchestratorAt = in.now
		d.OrchQ = q
		l.acts = append(l.acts, action{kind: actOrchestrator, reason: "three notes without progress",
			text: fmt.Sprintf("%d notes without progress", v.Notes)})
		return
	}
	if !v.OrchestratorAt.IsZero() && q-d.OrchQ >= cfg.end {
		v.StalledAt = in.now
		v.State = protocol.StallStalled
		l.acts = append(l.acts, action{kind: actEnd, reason: "no progress after the Orchestrator was woken",
			text: stalledText(*v, q)})
	}
}

// note sends the next note (with an interrupt: as the turn the interrupt frees), picking
// how it reaches the session.
func (l *ladder) note(interrupt bool) {
	d, in, q, now := l.d, l.in, l.q, l.in.now
	v := &d.View
	mode := noteNewTurn
	switch {
	case !in.automatic && !in.cfg.noteUser:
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
	l.acts = append(l.acts, action{kind: kind, text: text, mode: mode, reason: fmt.Sprintf("note %d", v.Notes)})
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

// sessionFacts says what the session waits on, its foreground command's state and the
// sentence Syre tells the session and shows the user.
func sessionFacts(in input, jobs []protocol.JobProgress, q time.Duration, now time.Time) (subject string, cmdState protocol.CommandState, facts string) {
	if in.turnActive {
		return commandFacts(in, q, now)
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

// commandFacts is sessionFacts mid-turn: the foreground command, if any, and its state.
func commandFacts(in input, q time.Duration, now time.Time) (subject string, cmdState protocol.CommandState, facts string) {
	c := in.progress.Foreground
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
		facts = fmt.Sprintf("%s (started %s) shows I/O but no sustained CPU and no output for %s: it is still talking to something.", subject, started, fmtDur(silent))
	case protocol.CommandWorking:
		facts = fmt.Sprintf("%s (started %s) uses CPU but has shown no output for %s.", subject, started, fmtDur(now.Sub(protocol.Latest(c.StartedAt, c.OutputAt))))
	case protocol.CommandUnknown, "":
		facts = fmt.Sprintf("%s (started %s) has shown no CPU and no output for %s (this machine does not report its I/O).", subject, started, fmtDur(silent))
	}
	return subject, cmdState, facts
}

func noteText(q time.Duration, now time.Time, facts string) string {
	return fmt.Sprintf("%s No progress for %s (now %s). %s Act on it, or declare what you are waiting for and until when: waiting_on (you keep watching) or wait_for (Syre watches and wakes you).",
		notePrefix, fmtDur(q), clockHHMM(now), facts)
}

func interruptText(q time.Duration, now time.Time, facts string) string {
	return fmt.Sprintf("%s Syre interrupted your turn after %s with no progress (now %s). %s The interrupt ended only the watcher: what it waited on keeps running. To wait for something, call wait_for (Syre checks the condition and wakes you) and end your turn, or declare it with waiting_on.",
		notePrefix, fmtDur(q), clockHHMM(now), facts)
}

func wakeText(w protocol.DeclaredWait, now time.Time) string {
	what := w.Label()
	switch w.Outcome {
	case protocol.WaitTimedOut:
		return fmt.Sprintf("%s wait_for: %s timed out after %s (now %s).", notePrefix, what, fmtDur(w.Until.Sub(w.DeclaredAt)), clockHHMM(now))
	case protocol.WaitFailed:
		return fmt.Sprintf("%s wait_for: %s failed at %s: %s", notePrefix, what, clockHHMM(w.ResolvedAt), w.Detail)
	case protocol.WaitMet, protocol.WaitEnded, "":
	}
	return fmt.Sprintf("%s wait_for: %s met at %s: %s", notePrefix, what, clockHHMM(w.ResolvedAt), w.Detail)
}

func tellText(w protocol.DeclaredWait) string {
	return fmt.Sprintf("%s The %s you declared with waiting_on resolved at %s: %s", notePrefix, w.Label(), clockHHMM(w.ResolvedAt), w.Detail)
}

func stalledText(v protocol.SessionStall, q time.Duration) string {
	s := fmt.Sprintf("Stalled: no progress for %s. %s Syre sent %d notes", fmtDur(q), v.Facts, v.Notes)
	if !v.OrchestratorAt.IsZero() {
		s += " and woke the Orchestrator at " + clockHHMM(v.OrchestratorAt)
	}
	return s + "; nothing followed."
}
