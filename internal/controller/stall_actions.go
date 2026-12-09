package controller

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
	AuditStallNote         = "stall.note"
	AuditStallInterrupt    = "stall.interrupt"
	AuditStallOrchestrator = "stall.orchestrator"
	AuditStallEnd          = "stall.stalled"
	AuditStallWait         = "stall.wait"
	AuditStallWaitResolved = "stall.wait_resolved"
)

// stallCause attributes what the ladder does.
var stallCause = store.Cause{Actor: store.ActorSystem, Source: "stall", Confidence: store.ConfidenceCertain}

// stallAct carries out one decided action.
func (h *Hub) stallAct(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, a stallAction) {
	ctx = cause.With(context.WithoutCancel(ctx), stallCause)
	switch a.kind {
	case actNote:
		notice := "Syre noted no progress: " + v.Facts
		switch a.mode {
		case noteNewTurn:
			h.stallSendNote(ctx, cs.ID, a.text)
		case noteSteer:
			if err := h.stallSteer(ctx, cs, a.text, a.id); err != nil {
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
			h.stallNotice(ctx, cs.ID, notice)
		}
		h.stallAudit(ctx, cs, AuditStallNote, fmt.Sprintf("Stall %s for chat %s: %s", a.reason, cs.SID, v.Facts), v, map[string]any{"mode": a.mode})
	case actInterrupt:
		h.stallNotice(ctx, cs.ID, fmt.Sprintf("Syre interrupted the turn after %s with no progress: %s", fmtDur(v.Quiet), v.Facts))
		h.stallAudit(ctx, cs, AuditStallInterrupt, fmt.Sprintf("Interrupted chat %s after %s with no progress: %s", cs.SID, fmtDur(v.Quiet), v.Facts), v, nil)
		if wc := h.workerConnFor(cs.WorkerID); wc != nil {
			h.sendWorkerJSON(wc, protocol.MsgAgentChatControl, protocol.AgentChatControl{ChatID: cs.ID, Cancel: true})
		}
	case actWake, actTell:
		if err := h.stallDeliver(ctx, cs, a.text); err != nil {
			// Not told: the next sweep tries again.
			h.logger.Info("stall wake not delivered", "chat_id", cs.ID, "err", err)
			h.stallUntell(cs.ID, v.Wait)
			return
		}
		verb := "Woke"
		if a.kind == actTell {
			verb = "Told"
		}
		h.stallAudit(ctx, cs, AuditStallWaitResolved, fmt.Sprintf("%s chat %s: %s", verb, cs.SID, strings.TrimPrefix(a.text, eventNotePrefix+" ")), v, map[string]any{"outcome": a.reason})
	case actOrchestrator:
		h.stallWakeOrchestrator(ctx, cs, v, a.text)
	case actEnd:
		h.stallEnd(ctx, cs, v, a.text)
	}
}

// stallSendNote sends text as a new turn Syre started (its answer is not progress).
func (h *Hub) stallSendNote(ctx context.Context, chatID, text string) {
	h.stalls.mu.Lock()
	turnID := h.stallClaimTurnLocked(h.stallRecLocked(chatID))
	h.stalls.mu.Unlock()
	h.stallSendTurn(ctx, chatID, turnID, text)
}

// stallClaimTurnLocked records a turn Syre is about to send, and returns its id. The span
// of Syre's turns in this quiet spell starts at the first one: a heartbeat may still
// report the previous answer's stream when the next note goes out. h.stalls.mu is held.
func (h *Hub) stallClaimTurnLocked(r *stallRec) string {
	turnID := ids.UUID()
	if r.doc.SyreFrom.IsZero() {
		r.doc.SyreFrom = h.stallClock()
	}
	r.doc.SyreTurn, r.doc.SyreUntil = turnID, time.Time{}
	return turnID
}

// stallSendTurn sends text as Syre's claimed turn turnID; one not delivered is unclaimed.
func (h *Hub) stallSendTurn(ctx context.Context, chatID, turnID, text string) {
	unclaim := func() {
		h.stalls.mu.Lock()
		defer h.stalls.mu.Unlock()
		if r := h.stalls.recs[chatID]; r != nil && r.doc.SyreTurn == turnID {
			r.doc.SyreTurn, r.doc.SyreFrom = "", time.Time{}
		}
	}
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		unclaim()
		return
	}
	if err := h.sendAgentChat(cause.With(ctx, stallCause), cs, hubchat.SendRequest{SessionID: cs.ID, Content: text, TurnID: turnID}); err != nil {
		h.logger.Info("stall note not delivered", "chat_id", chatID, "err", err)
		unclaim()
	}
}

// errStallNotSteered is a steer with no running turn or no connection to take it.
var errStallNotSteered = errors.New("no running turn on a connected machine to steer into")

// stallSteer delivers text into the running turn (engines that take it).
func (h *Hub) stallSteer(ctx context.Context, cs store.ChatSession, text, steerID string) error {
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	turnID := rt.turnID
	rt.mu.Unlock()
	wc := h.workerConnFor(cs.WorkerID)
	if wc == nil || turnID == "" {
		return errStallNotSteered
	}
	if !h.sendWorkerJSON(wc, protocol.MsgAgentChatPrompt, protocol.AgentChatPrompt{ChatID: cs.ID, TurnID: turnID, Text: text, Steer: true, SteerID: steerID}) {
		return errStallNotSteered
	}
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: turnID, Text: text}, hubchat.EmitOpts{})
	return nil
}

// stallUntell marks wait (the one a wake was decided for) as not told yet, so the next
// sweep delivers it again; a wait declared since is left alone.
func (h *Hub) stallUntell(chatID string, wait *protocol.DeclaredWait) {
	if wait == nil {
		return
	}
	h.stalls.mu.Lock()
	defer h.stalls.mu.Unlock()
	if r := h.stalls.recs[chatID]; r != nil {
		if w := r.doc.View.Wait; w != nil && w.DeclaredAt.Equal(wait.DeclaredAt) && w.Kind == wait.Kind {
			w.Told = false
		}
	}
}

// stallDeliver tells the session something now: a new turn between turns; mid-turn,
// steered in where the engine takes it, else as the next prompt when the turn ends. An
// error says it did not go out.
func (h *Hub) stallDeliver(ctx context.Context, cs store.ChatSession, text string) error {
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	mid := rt.turnActive || rt.turnID != ""
	if mid && !protocol.EngineCanSteer(cs.Agent) {
		rt.followUps = append(rt.followUps, text)
	}
	rt.mu.Unlock()
	switch {
	case !mid:
		return h.sendAgentChat(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: text, TurnID: ids.UUID()})
	case protocol.EngineCanSteer(cs.Agent):
		return h.stallSteer(ctx, cs, text, "tell-"+ids.UUID())
	default:
		h.stallNotice(ctx, cs.ID, "Syre queued a message for the end of the turn: "+strings.TrimPrefix(text, eventNotePrefix+" "))
		return nil
	}
}

// stallNotice shows a line in the session's transcript.
func (h *Hub) stallNotice(ctx context.Context, chatID, text string) {
	h.emitChatEvent(ctx, chatID, protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: text}, hubchat.EmitOpts{})
}

// stallAudit records a stall action in the audit log, with the facts.
func (h *Hub) stallAudit(ctx context.Context, cs store.ChatSession, action, msg string, v protocol.SessionStall, extra map[string]any) {
	meta := map[string]any{
		"chat_id": cs.ID, "issue_id": cs.IssueID, "state": v.State, "shape": v.Shape,
		"quiet_s": int(v.Quiet / time.Second), "subject": v.Subject, "command_state": v.CommandState,
		"facts": v.Facts, "notes": v.Notes, "automatic": v.Automatic,
	}
	for k, x := range extra {
		meta[k] = x
	}
	h.recordAudit(ctx, store.AuditEvent{
		Action:   action,
		User:     "syre",
		Source:   "stall",
		WorkerID: cs.WorkerID,
		TaskID:   cs.TaskID,
		Message:  msg,
		MetaJSON: audit.Meta(meta),
	})
}

// stallWakeOrchestrator raises the stalled_session pulse trigger once, with a compact
// fact sheet: elapsed, last progress, what it waits on, notes sent, tokens, diff so far.
func (h *Hub) stallWakeOrchestrator(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, why string) {
	label := cs.SID
	var tk store.Issue
	if cs.IssueID != "" {
		if t, err := h.store.GetIssue(ctx, cs.IssueID); err == nil {
			tk = t
			label = t.SID
		}
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("quiet %s (last progress %s)", fmtDur(v.Quiet), clockHHMM(v.QuietSince)))
	if v.Subject != "" {
		s := "on " + v.Subject
		if v.CommandState != "" {
			s += " (" + string(v.CommandState) + ")"
		}
		parts = append(parts, s)
	}
	if v.Wait != nil {
		parts = append(parts, "declared "+v.Wait.Label()+" until "+clockHHMM(v.Wait.Until))
	}
	parts = append(parts, fmt.Sprintf("%d notes", v.Notes))
	if tok := cs.InputTokens + cs.OutputTokens; tok > 0 {
		parts = append(parts, fmt.Sprintf("%dk tokens", (tok+500)/1000))
	}
	if d := h.stallDiffStat(ctx, cs); d != "" {
		parts = append(parts, "diff "+d)
	}
	summary := why + "; " + strings.Join(parts, "; ")
	targetChat := ""
	if cs.TaskID != "" {
		if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil && t.ParentChatID != "" && t.ParentChatID != cs.ID {
			if pc, err := h.store.GetChatSession(ctx, t.ParentChatID); err == nil && pc.FleetTools {
				targetChat = pc.ID
			}
		}
	}
	var projName string
	if cs.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, cs.ProjectID); err == nil {
			projName = p.Name
		}
	}
	h.recordPulseTrigger(ctx, pulseTriggerMeta{
		Kind:        protocol.PulseTriggerStalledSession,
		ProjectID:   cs.ProjectID,
		ProjectName: projName,
		IssueID:     tk.ID,
		IssueSID:    cmp.Or(tk.SID, label),
		Summary:     summary,
	}, cs.WorkerID, cs.TaskID, targetChat)
	h.stallNotice(ctx, cs.ID, "Syre woke the Orchestrator about this session: "+summary)
	h.stallAudit(ctx, cs, AuditStallOrchestrator, fmt.Sprintf("Woke the Orchestrator about chat %s: %s", cs.SID, summary), v, map[string]any{"reason": why})
}

// stallDiffStat is the session's diff so far ("3 files changed, 120 insertions(+)"),
// read from its machine; "" when unknown.
func (h *Hub) stallDiffStat(ctx context.Context, cs store.ChatSession) string {
	if cs.TaskID == "" || cs.WorkerID == "" || !h.IsWorkerConnected(cs.WorkerID) {
		return ""
	}
	t, err := h.store.GetTask(ctx, cs.TaskID)
	if err != nil {
		return ""
	}
	workdir := cmp.Or(t.EffectiveDir, t.Workdir)
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	env, err := h.RequestWorker(rctx, cs.WorkerID, protocol.MsgArtifactFetch, protocol.ArtifactFetchRequest{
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

// stallEnd ends the attempt as stalled through the normal end-of-run path: an error of
// kind stalled on the chat, which finishes the attempt, applies the retry policy, releases
// the lease (and so the machine slot) and ends the task (and so the subscription run
// slot), then closes the engine.
func (h *Hub) stallEnd(ctx context.Context, cs store.ChatSession, v protocol.SessionStall, reason string) {
	h.stallAudit(ctx, cs, AuditStallEnd, fmt.Sprintf("Ended chat %s as stalled: %s", cs.SID, reason), v, nil)
	h.hubError(ctx, cs.ID, protocol.AgentChatError{Kind: protocol.ErrKindStalled, Message: reason})
	// An issue run's chat is closed by its end; any other automatic chat is closed here
	// (its engine may still sit in the stuck turn).
	if cs.IssueID == "" {
		h.closeChat(ctx, cs.ID)
	}
}
