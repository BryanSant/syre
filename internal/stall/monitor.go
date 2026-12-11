package stall

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// load reads the stored records once (again on the next call when the read fails). The
// read is done outside s.mu.
func (s *Service) load(ctx context.Context) {
	s.mu.Lock()
	done := s.loaded || s.store == nil
	s.mu.Unlock()
	if done {
		return
	}
	rows, err := s.store.ListSessionStalls(ctx)
	if err != nil {
		s.logger.Warn("load stall records failed", "err", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		return
	}
	s.loaded = true
	for id, js := range rows {
		live := s.recs[id]
		if live != nil && live.saved != "" {
			continue // stored since an earlier load failed: newer than this row
		}
		d, err := decodeDoc([]byte(js))
		if err != nil {
			continue
		}
		if live != nil {
			// Only heartbeats reached it (after a failed load): keep their progress.
			live.doc, live.saved, live.sent = d, js, d.snapshot()
			continue
		}
		s.recs[id] = &record{doc: d, saved: js, sent: d.snapshot()}
	}
}

// recLocked returns chatID's record, creating it. s.mu is held.
func (s *Service) recLocked(chatID string) *record {
	r := s.recs[chatID]
	if r == nil {
		r = &record{doc: doc{View: SessionStall{ChatID: chatID}}}
		s.recs[chatID] = r
	}
	return r
}

// OnProgress records what a heartbeat says of its machine's chats: sampled when the
// machine took it (its clock), received now. skew is the machine's clock minus the hub's
// (the connection's estimate, which a slow delivery does not move: hub_skew.go); the
// report's times are moved onto the hub's clock by it, and its commands are judged as of
// when it was sampled. The heartbeat's own delay is not skew: a report that took two
// seconds to arrive says neither that something happened two seconds later nor that a
// command stopped doing I/O two seconds earlier.
func (s *Service) OnProgress(ctx context.Context, list []protocol.SessionProgress, skew time.Duration, sampled time.Time) {
	s.onProgress(ctx, list, skew, sampled, s.Now())
}

// onProgress is OnProgress received at at.
func (s *Service) onProgress(ctx context.Context, list []protocol.SessionProgress, skew time.Duration, sampled, at time.Time) {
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
	if t := sampled.Add(-skew); !sampled.IsZero() && t.Before(at) {
		reported = t
	}
	s.load(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range list {
		if p.ChatID == "" {
			continue
		}
		r := s.recLocked(p.ChatID)
		r.progress, r.progressAt = p, reported
		if c := r.doc.View.Wait; c != nil && c.Condition != nil && c.Condition.Kind == ConditionJob {
			for _, j := range p.Jobs {
				if j.ID == c.Condition.JobID {
					r.doc.JobSeen = true
				}
			}
		}
	}
}

// Run sweeps every 15 s (four times per stall-settings minute when that is shorter) until
// ctx ends.
func (s *Service) Run(ctx context.Context) {
	every := 15 * time.Second
	if u := s.minuteLen(); u > 0 && u/4 < every {
		every = max(u/4, 250*time.Millisecond)
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep(ctx)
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

// Sweep advances every record (Run's tick; tests call it with a fake clock).
func (s *Service) Sweep(ctx context.Context) {
	if s.store == nil {
		return
	}
	s.load(ctx)
	s.mu.Lock()
	chats := make([]string, 0, len(s.recs))
	for id := range s.recs {
		chats = append(chats, id)
	}
	s.mu.Unlock()
	if len(chats) == 0 {
		return
	}
	cfg := s.config(ctx)
	// Chats are independent, and a step can wait on the network (a forge's CI checks, a
	// worker send): a few run at once so one slow chat doesn't hold up the rest, nor the
	// sweep the next tick.
	var wg sync.WaitGroup
	sem := make(chan struct{}, sweepParallel)
	for _, id := range chats {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			s.step(ctx, id, cfg)
		})
	}
	wg.Wait()
}

// sweepParallel is how many chats a sweep steps at once.
const sweepParallel = 8

// step advances one chat's record and carries out what it decided.
func (s *Service) step(ctx context.Context, chatID string, cfg config) {
	now := s.Now()
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		// A failed read says nothing of the chat: its record (and its declared wait) stays.
		s.logger.Warn("stall: read chat failed", "chat_id", chatID, "err", err)
		return
	}
	// Orchestrator chats (fleet tools) are left out: pulses drive them, and they have no
	// wait tools to answer a note with.
	if err != nil || cs.Backend != store.ChatBackendAgent || cs.QuestionID != "" || cs.FleetTools || cs.Status == protocol.ChatStatusReleased {
		s.forget(ctx, chatID)
		return
	}
	in, rt := s.stepInput(ctx, cs, now, cfg)
	// Declared waits are checked before the decision (the issue store, the forge).
	s.checkWait(ctx, cs, now)
	attempt := s.attemptKey(ctx, cs)

	s.mu.Lock()
	r := s.recs[chatID]
	if r == nil {
		s.mu.Unlock()
		return
	}
	in.progress, in.reportedAt = r.progress, r.progressAt
	in.starting = r.startTurn != ""
	if r.progressAt.IsZero() && !in.offline {
		// No heartbeat has said anything of it yet (a restored record): wait for one.
		s.mu.Unlock()
		return
	}
	if !in.offline && now.Sub(r.progressAt) > forgetAfter && !r.doc.View.Wait.Holds(now) && r.doc.View.StalledAt.IsZero() {
		// Its machine is up but no longer hosts it (the engine closed long ago).
		s.mu.Unlock()
		s.forget(ctx, chatID)
		return
	}
	d := &r.doc
	d.View.ChatID, d.View.TaskID, d.View.IssueID = cs.ID, cs.TaskID, cs.IssueID
	d.setAttempt(attempt)
	acts := decide(d, in)
	view := d.snapshot()
	changed := viewChanged(r.sent, view)
	if changed {
		r.sent = view
	}
	raw, err := d.encode()
	if err != nil {
		s.logger.Warn("encode stall record failed", "chat_id", chatID, "err", err)
	}
	save := string(raw) != r.saved
	if save {
		r.saved = string(raw)
	}
	for i := range acts {
		a := &acts[i]
		if a.kind == actInterrupt {
			r.interruptTurn, _, _ = rt.Turn()
			r.pendingNote = a.text
		}
		if a.kind == actNote && a.mode == noteSteer {
			d.SteerID = fmt.Sprintf("steer-%s-%d", cs.ID, d.View.Notes)
			a.id = d.SteerID
		}
	}
	s.mu.Unlock()

	if save {
		if err := s.store.PutSessionStall(ctx, chatID, string(raw), now); err != nil {
			s.logger.Warn("save stall record failed", "chat_id", chatID, "err", err)
		}
	}
	if changed {
		s.updates.Broadcast(protocol.FleetKindStall, view)
	}
	for _, a := range acts {
		s.act(ctx, cs, view, a)
	}
}

// stepInput is what a step knows of cs before it takes s.mu: who drives it, whether it
// can be reached, its turn and whether it waits on the user. It returns cs's runtime too,
// for the step to read the turn it interrupts.
func (s *Service) stepInput(ctx context.Context, cs store.ChatSession, now time.Time, cfg config) (input, Runtime) {
	in := input{
		now: now, cfg: cfg,
		automatic:    s.automatic(ctx, cs),
		suspended:    cs.Status == protocol.ChatStatusSuspended,
		offline:      !s.links.Linked(cs.WorkerID),
		canSteer:     protocol.EngineCanSteer(cs.Agent),
		canInterrupt: protocol.EngineCanInterrupt(cs.Agent),
	}
	rt := s.chats.Runtime(cs.ID)
	turnID, active, asks := rt.Turn()
	in.turnActive = active || turnID != ""
	in.question = cs.Status == protocol.ChatStatusAwaitingDecision || asks > 0
	if !in.question && cs.IssueID == "" {
		in.question = s.questions.Pending(ctx, cs.ID)
	}
	if t := cs.TaskID; t != "" {
		if task, err := s.store.GetTask(ctx, t); err == nil && task.TurnEndedAt != nil {
			in.lastTurnEnd = *task.TurnEndedAt
		}
	}
	return in, rt
}

// save stores a record and broadcasts its view when they changed (outside a sweep: a
// declaration, an Orchestrator grant).
func (s *Service) save(ctx context.Context, chatID string) {
	now := s.Now()
	s.mu.Lock()
	r := s.recs[chatID]
	if r == nil {
		s.mu.Unlock()
		return
	}
	r.doc.View.At = now
	view := r.doc.snapshot()
	if view.State == "" || view.Wait.Holds(now) {
		view.State = StallDeclared
		r.doc.View.State = view.State
	}
	changed := viewChanged(r.sent, view)
	if changed {
		r.sent = view
	}
	raw, err := r.doc.encode()
	if err != nil {
		s.logger.Warn("encode stall record failed", "chat_id", chatID, "err", err)
	}
	save := string(raw) != r.saved
	if save {
		r.saved = string(raw)
	}
	s.mu.Unlock()
	if save {
		if err := s.store.PutSessionStall(ctx, chatID, string(raw), now); err != nil {
			s.logger.Warn("save stall record failed", "chat_id", chatID, "err", err)
		}
	}
	if changed {
		s.updates.Broadcast(protocol.FleetKindStall, view)
	}
}

// viewChanged reports a change browsers must see (the quiet duration itself is computed
// in the browser from QuietSince).
func viewChanged(a, b SessionStall) bool {
	a.Quiet, b.Quiet, a.At, b.At = 0, 0, time.Time{}, time.Time{}
	ja, _ := json.Marshal(a, protocol.JSONOptions)
	jb, _ := json.Marshal(b, protocol.JSONOptions)
	return string(ja) != string(jb)
}

// forget drops a chat's record (deleted, released, a side conversation).
func (s *Service) forget(ctx context.Context, chatID string) {
	s.mu.Lock()
	_, had := s.recs[chatID]
	delete(s.recs, chatID)
	s.mu.Unlock()
	if had && s.store != nil {
		_ = s.store.DeleteSessionStall(ctx, chatID)
		s.updates.Broadcast(protocol.FleetKindStallDeleted, chatID)
	}
}

// List returns every record's view (the fleet snapshot).
func (s *Service) List(ctx context.Context) []SessionStall {
	s.load(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SessionStall, 0, len(s.recs))
	for _, r := range s.recs {
		if r.sent.State != "" {
			out = append(out, r.sent)
		}
	}
	return out
}

// View returns chatID's record as it stands (not only as last broadcast), and whether
// there is one.
func (s *Service) View(chatID string) (SessionStall, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs[chatID]
	if r == nil {
		return SessionStall{}, false
	}
	return r.doc.snapshot(), true
}

// automatic reports automatic work: an issue run, an Orchestrator-dispatched task or
// chat, an Autopilot chat. Everything else is a session the user drives (their chats and
// direct sessions, cross-review chats): notes only. Orchestrator chats are not watched.
func (s *Service) automatic(ctx context.Context, cs store.ChatSession) bool {
	if cs.FleetTools || cs.QuestionID != "" || cs.Origin == store.ChatOriginReview {
		return false
	}
	if cs.TaskID != "" {
		t, err := s.store.GetTask(ctx, cs.TaskID)
		if err != nil {
			return false
		}
		if t.Origin == protocol.TaskOriginDirect || t.Origin == protocol.TaskOriginScratch {
			return false
		}
		return cs.IssueID != "" || t.Origin == protocol.TaskOriginOrchestrator
	}
	return cs.Origin == store.ChatOriginOrchestrator || cs.Origin == store.ChatOriginAutopilot
}

// attemptKey names cs's attempt: its issue's attempt, else its task. It reads the store,
// so it is called before s.mu is taken.
func (s *Service) attemptKey(ctx context.Context, cs store.ChatSession) string {
	if cs.IssueID != "" {
		if tk, err := s.store.GetIssue(ctx, cs.IssueID); err == nil {
			return fmt.Sprintf("%s#%d", tk.ID, tk.Attempt)
		}
	}
	return cs.TaskID
}

// OnChatEvent follows a chat's turns: a turn someone else started (the user, or the hub
// with a pulse or a fleet-event note) restarts the clock; the end of a turn Syre
// interrupted sends the note; a steered note is heard.
func (s *Service) OnChatEvent(cs store.ChatSession, ev protocol.AgentChatEvent) {
	switch ev.Kind {
	case protocol.EventUserMessage, protocol.EventSessionReady, protocol.EventTurnEnd, protocol.EventError, protocol.EventSteerHeard:
	case protocol.EventSyreNote:
		if !ev.BeginsTurn() {
			return // a note with a prompt, or steered into a running turn
		}
	case protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventTitle, protocol.EventNotice, protocol.EventMachineSwitched, protocol.EventContinued:
		return
	}
	if cs.QuestionID != "" {
		return
	}
	now := s.Now()
	s.mu.Lock()
	var send, sendTurn string
	switch ev.Kind {
	case protocol.EventUserMessage, protocol.EventSyreNote: // the note that begins a turn (others returned above)
		s.turnStartedLocked(cs.ID, ev.TurnID, now)
	case protocol.EventSessionReady:
		r := s.recLocked(cs.ID)
		r.readyTurn = ev.TurnID
		if r.startTurn != "" && ev.TurnID == r.startTurn {
			// The agent has its prompt now: the turn's clock starts here.
			r.startTurn = ""
			r.doc.Floor = now
		}
	case protocol.EventContinued: // observed sessions only, returned above
	case protocol.EventSteerHeard, protocol.EventMachineSwitched:
		if r := s.recs[cs.ID]; r != nil && ev.MessageID != "" && ev.MessageID == r.doc.SteerID {
			r.doc.View.NoteHeard = true
		}
	case protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
		protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventTitle,
		protocol.EventNotice:
		send, sendTurn = s.turnEndedLocked(cs.ID, ev.TurnID, now)
	}
	s.mu.Unlock()
	if send != "" {
		s.background.Go(func(bctx context.Context) { s.sendTurn(bctx, cs.ID, sendTurn, send) })
	}
}

// turnStartedLocked records a turn chatID's user (or Syre's own work: a wake, a board
// pulse, a fleet-event note) started: a fresh clock, stopped until its session is ready.
// A turn the stall ladder's own note started (SyreTurn) is not one.
// s.mu is held.
func (s *Service) turnStartedLocked(chatID, turnID string, now time.Time) {
	r := s.recLocked(chatID)
	d := &r.doc
	if turnID != "" && turnID == d.SyreTurn {
		return
	}
	d.Floor = now
	d.View.StalledAt = time.Time{}
	d.resetLadder()
	if turnID != r.readyTurn {
		r.startTurn = turnID
	}
}

// turnEndedLocked follows an event that may end chatID's turn turnID ("" for any): a turn
// still starting no longer holds the clock, Syre's own turn ends, and the end of a turn
// Syre interrupted returns the note to send and the turn claimed for it. s.mu is held.
func (s *Service) turnEndedLocked(chatID, turnID string, now time.Time) (send, sendTurn string) {
	r := s.recs[chatID]
	if r == nil {
		return "", ""
	}
	if r.startTurn != "" && (turnID == r.startTurn || turnID == "") {
		r.startTurn = "" // the turn ended before its session was ready
	}
	if turnID != "" && turnID == r.doc.SyreTurn {
		r.doc.SyreTurn, r.doc.SyreUntil = "", now
	}
	if r.interruptTurn != "" && (turnID == r.interruptTurn || turnID == "") {
		send = r.pendingNote
		r.pendingNote = ""
		if send != "" {
			// Claimed now, with the note: the ladder sees Syre's turn coming, never a
			// gap that looks like the session waiting for the user.
			sendTurn = s.claimTurnLocked(r)
		}
		// interruptTurn stays set until the event is handled (Interrupted).
	}
	return send, sendTurn
}

// Interrupted reports a turn end Syre caused by its interrupt (not the run's end), and
// forgets it.
func (s *Service) Interrupted(chatID, turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs[chatID]
	if r == nil || r.interruptTurn == "" || (turnID != "" && turnID != r.interruptTurn) {
		return false
	}
	r.interruptTurn = ""
	return true
}

// HoldsRun reports a run held open by a declared wait_for: its turn end does not end the
// run, and its lease stays renewed while its machine is up.
func (s *Service) HoldsRun(chatID string) bool {
	now := s.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs[chatID]
	if r == nil || r.doc.View.Wait == nil {
		return false
	}
	w := r.doc.View.Wait
	return w.Kind == WaitFor && (w.Holds(now) || (!w.ResolvedAt.IsZero() && !w.Told))
}
