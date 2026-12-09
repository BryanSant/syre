package stall

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// What the stall ladder does (docs/design/stall-handling.md). Every note, interrupt,
// Orchestrator wake and stalled ending is written to the audit log and shown in the
// session's transcript (a notice), with the facts that triggered it.

// Audit actions of stall handling.
const (
	AuditNote         = "stall.note"
	AuditInterrupt    = "stall.interrupt"
	AuditOrchestrator = "stall.orchestrator"
	AuditEnd          = "stall.stalled"
	AuditWait         = "stall.wait"
	AuditWaitResolved = "stall.wait_resolved"
)

// ladderCause attributes what the ladder does.
var ladderCause = store.Cause{Actor: store.ActorSystem, Source: "stall", Confidence: store.ConfidenceCertain}

// act carries out one decided action.
func (s *Service) act(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, a action) {
	ctx = cause.With(context.WithoutCancel(ctx), ladderCause)
	switch a.kind {
	case actNote:
		s.actNote(ctx, cs, v, a)
	case actInterrupt:
		s.notice(ctx, cs.ID, fmt.Sprintf("Syre interrupted the turn after %s with no progress: %s", fmtDur(v.Quiet), v.Facts))
		s.audit(ctx, cs, AuditInterrupt, fmt.Sprintf("Interrupted chat %s after %s with no progress: %s", cs.SID, fmtDur(v.Quiet), v.Facts), v, nil)
		_ = s.links.Send(cs.WorkerID, protocol.MsgAgentChatControl, protocol.AgentChatControl{ChatID: cs.ID, Cancel: true})
	case actWake, actTell:
		s.actResolved(ctx, cs, v, a)
	case actOrchestrator:
		s.wakeOrchestrator(ctx, cs, v, a.text)
	case actEnd:
		s.end(ctx, cs, v, a.text)
	}
}

// actNote sends a note the way its mode says, shows it in the transcript when it did not
// go out as a turn of its own, and audits it.
func (s *Service) actNote(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, a action) {
	notice := "Syre noted no progress: " + v.Facts
	switch a.mode {
	case noteNewTurn:
		s.sendNote(ctx, cs.ID, a.text)
	case noteSteer:
		if err := s.steer(ctx, cs, a.text, a.id); err != nil {
			notice += " (not delivered: " + err.Error() + ")"
		} else {
			notice += " (delivered into the running turn)"
		}
	case noteHeld:
		notice += " (not delivered: this agent takes no message during a turn)"
	case noteOff:
		notice += " (not sent: notes to your own sessions are off)"
	}
	if a.mode != noteNewTurn {
		s.notice(ctx, cs.ID, notice)
	}
	s.audit(ctx, cs, AuditNote, fmt.Sprintf("Stall %s for chat %s: %s", a.reason, cs.SID, v.Facts), v, map[string]any{"mode": a.mode})
}

// actResolved wakes (wait_for) or tells (waiting_on) the session that its declared wait
// resolved; one not delivered is untold, so the next sweep tries again.
func (s *Service) actResolved(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, a action) {
	if err := s.deliver(ctx, cs, a.text); err != nil {
		// Not told: the next sweep tries again.
		s.logger.Info("stall wake not delivered", "chat_id", cs.ID, "err", err)
		s.untell(cs.ID, v.Wait)
		return
	}
	verb := "Woke"
	if a.kind == actTell {
		verb = "Told"
	}
	s.audit(ctx, cs, AuditWaitResolved, fmt.Sprintf("%s chat %s: %s", verb, cs.SID, strings.TrimPrefix(a.text, hubchat.NotePrefix+" ")), v, map[string]any{"outcome": a.reason})
}

// sendNote sends text as a new turn Syre started (its answer is not progress).
func (s *Service) sendNote(ctx context.Context, chatID, text string) {
	s.mu.Lock()
	turnID := s.claimTurnLocked(s.recLocked(chatID))
	s.mu.Unlock()
	s.sendTurn(ctx, chatID, turnID, text)
}

// claimTurnLocked records a turn Syre is about to send, and returns its id. The span of
// Syre's turns in this quiet spell starts at the first one: a heartbeat may still report
// the previous answer's stream when the next note goes out. s.mu is held.
func (s *Service) claimTurnLocked(r *record) string {
	turnID := ids.UUID()
	if r.doc.SyreFrom.IsZero() {
		r.doc.SyreFrom = s.Now()
	}
	r.doc.SyreTurn, r.doc.SyreUntil = turnID, time.Time{}
	return turnID
}

// sendTurn sends text as Syre's claimed turn turnID; one not delivered is unclaimed.
func (s *Service) sendTurn(ctx context.Context, chatID, turnID, text string) {
	unclaim := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r := s.recs[chatID]; r != nil && r.doc.SyreTurn == turnID {
			r.doc.SyreTurn, r.doc.SyreFrom = "", time.Time{}
		}
	}
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil {
		unclaim()
		return
	}
	if err := s.chats.Send(cause.With(ctx, ladderCause), cs, hubchat.SendRequest{SessionID: cs.ID, Content: text, TurnID: turnID}); err != nil {
		s.logger.Info("stall note not delivered", "chat_id", chatID, "err", err)
		unclaim()
	}
}

// errNotSteered is a steer with no running turn or no connection to take it.
var errNotSteered = errors.New("no running turn on a connected machine to steer into")

// steer delivers text into the running turn (engines that take it).
func (s *Service) steer(ctx context.Context, cs store.ChatSession, text, steerID string) error {
	turnID, _, _ := s.chats.Runtime(cs.ID).Turn()
	if turnID == "" {
		return errNotSteered
	}
	if err := s.links.Send(cs.WorkerID, protocol.MsgAgentChatPrompt, protocol.AgentChatPrompt{ChatID: cs.ID, TurnID: turnID, Text: text, Steer: true, SteerID: steerID}); err != nil {
		return errNotSteered
	}
	s.chats.Emit(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: turnID, Text: text}, hubchat.EmitOpts{})
	return nil
}

// untell marks wait (the one a wake was decided for) as not told yet, so the next sweep
// delivers it again; a wait declared since is left alone.
func (s *Service) untell(chatID string, wait *protocol.DeclaredWait) {
	if wait == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.recs[chatID]; r != nil {
		if w := r.doc.View.Wait; w != nil && w.DeclaredAt.Equal(wait.DeclaredAt) && w.Kind == wait.Kind {
			w.Told = false
		}
	}
}

// deliver tells the session something now: a new turn between turns; mid-turn, steered
// in where the engine takes it, else as the next prompt when the turn ends. An error says
// it did not go out.
func (s *Service) deliver(ctx context.Context, cs store.ChatSession, text string) error {
	queued := ""
	if !protocol.EngineCanSteer(cs.Agent) {
		queued = text
	}
	mid := s.chats.Runtime(cs.ID).FollowUp(queued)
	switch {
	case !mid:
		return s.chats.Send(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: text, TurnID: ids.UUID()})
	case protocol.EngineCanSteer(cs.Agent):
		return s.steer(ctx, cs, text, "tell-"+ids.UUID())
	default:
		s.notice(ctx, cs.ID, "Syre queued a message for the end of the turn: "+strings.TrimPrefix(text, hubchat.NotePrefix+" "))
		return nil
	}
}

// notice shows a line in the session's transcript.
func (s *Service) notice(ctx context.Context, chatID, text string) {
	s.chats.Emit(ctx, chatID, protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: text}, hubchat.EmitOpts{})
}

// audit records a stall action in the audit log, with the facts.
func (s *Service) audit(ctx context.Context, cs store.ChatSession, action, msg string, v protocol.SessionStall, extra map[string]any) {
	meta := map[string]any{
		"chat_id": cs.ID, "issue_id": cs.IssueID, "state": v.State, "shape": v.Shape,
		"quiet_s": int(v.Quiet / time.Second), "subject": v.Subject, "command_state": v.CommandState,
		"facts": v.Facts, "notes": v.Notes, "automatic": v.Automatic,
	}
	for k, x := range extra {
		meta[k] = x
	}
	s.auditLog.Record(ctx, store.AuditEvent{
		Action:   action,
		User:     "syre",
		Source:   "stall",
		WorkerID: cs.WorkerID,
		TaskID:   cs.TaskID,
		Message:  msg,
		MetaJSON: audit.Meta(meta),
	})
}

// wakeOrchestrator raises the stalled_session pulse trigger once, with a compact fact
// sheet: elapsed, last progress, what it waits on, notes sent, tokens, diff so far.
func (s *Service) wakeOrchestrator(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, why string) {
	label := cs.SID
	var tk store.Issue
	if cs.IssueID != "" {
		if t, err := s.store.GetIssue(ctx, cs.IssueID); err == nil {
			tk = t
			label = t.SID
		}
	}
	summary := why + "; " + strings.Join(s.factSheet(ctx, cs, v), "; ")
	targetChat := ""
	if cs.TaskID != "" {
		if t, err := s.store.GetTask(ctx, cs.TaskID); err == nil && t.ParentChatID != "" && t.ParentChatID != cs.ID {
			if pc, err := s.store.GetChatSession(ctx, t.ParentChatID); err == nil && pc.FleetTools {
				targetChat = pc.ID
			}
		}
	}
	var projName string
	if cs.ProjectID != "" {
		if p, err := s.store.GetProject(ctx, cs.ProjectID); err == nil {
			projName = p.Name
		}
	}
	s.pulse.StalledSession(ctx, Wake{
		ProjectID:   cs.ProjectID,
		ProjectName: projName,
		IssueID:     tk.ID,
		IssueSID:    cmp.Or(tk.SID, label),
		Summary:     summary,
		WorkerID:    cs.WorkerID,
		TaskID:      cs.TaskID,
		TargetChat:  targetChat,
	})
	s.notice(ctx, cs.ID, "Syre woke the Orchestrator about this session: "+summary)
	s.audit(ctx, cs, AuditOrchestrator, fmt.Sprintf("Woke the Orchestrator about chat %s: %s", cs.SID, summary), v, map[string]any{"reason": why})
}

// factSheet is the Orchestrator wake's facts about the session, one phrase each.
func (s *Service) factSheet(ctx context.Context, cs store.ChatSession, v protocol.SessionStall) []string {
	var parts []string
	parts = append(parts, fmt.Sprintf("quiet %s (last progress %s)", fmtDur(v.Quiet), clockHHMM(v.QuietSince)))
	if v.Subject != "" {
		on := "on " + v.Subject
		if v.CommandState != "" {
			on += " (" + string(v.CommandState) + ")"
		}
		parts = append(parts, on)
	}
	if v.Wait != nil {
		parts = append(parts, "declared "+v.Wait.Label()+" until "+clockHHMM(v.Wait.Until))
	}
	parts = append(parts, fmt.Sprintf("%d notes", v.Notes))
	if tok := cs.InputTokens + cs.OutputTokens; tok > 0 {
		parts = append(parts, fmt.Sprintf("%dk tokens", (tok+500)/1000))
	}
	if d := s.diffStat(ctx, cs); d != "" {
		parts = append(parts, "diff "+d)
	}
	return parts
}

// diffStat is the session's diff so far ("3 files changed, 120 insertions(+)"), read from
// its machine; "" when unknown.
func (s *Service) diffStat(ctx context.Context, cs store.ChatSession) string {
	if cs.TaskID == "" || cs.WorkerID == "" || !s.links.Linked(cs.WorkerID) {
		return ""
	}
	t, err := s.store.GetTask(ctx, cs.TaskID)
	if err != nil {
		return ""
	}
	workdir := cmp.Or(t.EffectiveDir, t.Workdir)
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	env, err := s.links.Request(rctx, cs.WorkerID, protocol.MsgArtifactFetch, protocol.ArtifactFetchRequest{
		TaskID: t.ID, ChatID: cs.ID, Kind: "diff_stat", Workdir: workdir, MaxLines: 200,
	})
	if err != nil {
		return ""
	}
	page, err := protocol.DecodePayload[protocol.ArtifactFetchResult](env)
	if err != nil || page.Error != "" {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(page.Text), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last
	}
	return "none"
}

// end ends the attempt as stalled through the normal end-of-run path: an error of kind
// stalled on the chat, which finishes the attempt, applies the retry policy, releases the
// lease (and so the machine slot) and ends the task (and so the subscription run slot),
// then closes the engine.
func (s *Service) end(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, reason string) {
	s.audit(ctx, cs, AuditEnd, fmt.Sprintf("Ended chat %s as stalled: %s", cs.SID, reason), v, nil)
	s.chats.Error(ctx, cs.ID, protocol.AgentChatError{Kind: protocol.ErrKindStalled, Message: reason})
	// An issue run's chat is closed by its end; any other automatic chat is closed here
	// (its engine may still sit in the stuck turn).
	if cs.IssueID == "" {
		s.chats.Close(ctx, cs.ID)
	}
}
