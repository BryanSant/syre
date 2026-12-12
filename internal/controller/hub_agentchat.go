package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Agent chat, hub side (docs/design/agent-chat.md).
//
// Browser messages (hub-local; payloads below):
//
//	chat.send     {session_id, content, attachments?}  -> agent.chat.open + agent.chat.prompt
//	chat.respond  {session_id, elicitation_id, option_id?, text?}
//	chat.control  {session_id, cancel?, model?, effort?, approval_mode?}
//	chat.close    {session_id}
//	agent.chat.event (hub -> browser): protocol.AgentChatEvent with the hub-assigned seq.
//
// Sequence numbers: the hub assigns every stored and broadcast event's Seq itself
// (per chat, max stored seq + 1, under the chat's lock). Worker events keep their
// worker-assigned seq only for de-duplication; hub-generated events (the user's
// message, ask_user questions, refusals, "connection lost") take the next hub seq
// like any other event. One sequence per chat therefore never collides, survives a
// syred restart that resets the worker's counter, and is what
// GET /api/chats/{id}/events?after_seq= pages on.
const (
	msgChatRespond = "chat.respond"
	msgChatControl = "chat.control"
	msgChatClose   = "chat.close"

	// defaultAskUserTimeout bounds how long ask_user waits for the user.
	defaultAskUserTimeout = 30 * time.Minute

	// orchestratorChatSetting stores the default orchestrator chat's ID.
	orchestratorChatSetting = "orchestrator_chat_id"
)

// hubchat.SendRequest is the browser chat.send payload (protocol.ChatSendPayload plus attachments).
type chatRespondRequest struct {
	SessionID     string `json:"session_id"`
	ElicitationID string `json:"elicitation_id"`
	OptionID      string `json:"option_id,omitempty"`
	Text          string `json:"text,omitempty"`
}

type chatControlRequest struct {
	SessionID    string                `json:"session_id"`
	Cancel       bool                  `json:"cancel,omitzero"`
	Model        string                `json:"model,omitempty"`
	Effort       string                `json:"effort,omitempty"`
	ApprovalMode protocol.ApprovalMode `json:"approval_mode,omitempty"`
}

type chatCloseRequest struct {
	SessionID string `json:"session_id"`
}

// agentCapabilitiesRefresh is the agent.capabilities.refresh payload.
type agentCapabilitiesRefresh struct {
	AccountID string `json:"account_id,omitempty"`
	Usage     string `json:"usage,omitempty"` // "auto" | "now": also read a setup-token account's usage
}

// agentChatRT is the hub's in-memory state for one agent chat.
type agentChatRT struct {
	mu        sync.Mutex
	seq       int64 // last hub-assigned seq
	seqLoaded bool
	// lastWorkerSeq de-duplicates worker events per worker connection.
	lastWorkerSeq int64
	seqConn       fleet.Link
	turnID        string // the turn in flight (for hub events raised during it)
	turnActive    bool   // whether the underlying engine is currently running a turn
	token         string // plaintext MCP bearer token (memory only)
	mcp           http.Handler
	mcpSrv        *mcp.Server
	mcpFleet      bool
	mcpIssueID    string
	mcpProfileKey string
	asks          map[string]*question.PendingAsk
	// followUps are messages for the agent queued while it was mid-turn (Fleet's "Ask
	// agent to stop it"); sent as the next prompt when the turn ends.
	followUps []string
	// activityNoted is when the agent's activity was last written to the chat's direct
	// session (noteDirectChatActivity).
	activityNoted time.Time
}

func (h *Hub) chatRT(chatID string) *agentChatRT {
	h.mu.Lock()
	defer h.mu.Unlock()
	rt := h.agentChats[chatID]
	if rt == nil {
		rt = &agentChatRT{asks: make(map[string]*question.PendingAsk)}
		h.agentChats[chatID] = rt
	}
	return rt
}

// chatTurnIdle reports whether a chat's underlying engine turn is idle and can accept
// a new turn now. Unlike cs.Status.Idle(), a parked awaiting_decision session whose engine
// turn already ended (e.g. after ask_user hit an MCP call limit or a prose question)
// is turn-idle and can be woken immediately when an answer arrives.
func (h *Hub) chatTurnIdle(cs store.ChatSession) bool {
	if cs.Status == protocol.ChatStatusSuspended || cs.Status == protocol.ChatStatusReleased ||
		cs.Status == protocol.ChatStatusStarting || cs.Status == protocol.ChatStatusWorking {
		return false
	}
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	active := rt.turnActive || rt.turnID != "" || len(rt.asks) > 0
	rt.mu.Unlock()
	if active {
		return false
	}
	return cs.Status.Idle() || cs.Status == protocol.ChatStatusAwaitingDecision
}

// AgentAccountView is an agent account with the worker hosting it.
type AgentAccountView struct {
	// WorkerID is the machine keeping the subscription (it reads its login and usage;
	// "" while no machine with the CLI is connected).
	WorkerID     string `json:"worker_id"`
	WorkerName   string `json:"worker_name,omitempty"`
	WorkerOnline bool   `json:"worker_online"`
	protocol.AgentAccount
	UpdatedAt time.Time `json:"updated_at"`
	// Exhausted is true while a usage window is used up (state "exhausted" with a
	// future or unknown reset); ExhaustedWindow/ExhaustedUntil describe it.
	Exhausted       bool       `json:"exhausted"`
	ExhaustedWindow string     `json:"exhausted_window,omitempty"`
	ExhaustedUntil  *time.Time `json:"exhausted_until,omitzero"`
	// Substitute is the account work moves to while this one cannot take it (used up,
	// signed out, off): the next usable one in the person's order. Empty when this one
	// can take work, or nothing else can.
	Substitute string `json:"substitute,omitempty"`
	// Spend is what an API-key account's chats cost (no subscription windows; SYR-BA6HV).
	Spend *subscription.AccountSpend `json:"spend,omitzero"`
	// XAIManagementKey says a management key is stored for this Grok account (never the key
	// itself); BalanceNote says why its prepaid balance is missing (SYR-WKC7A).
	XAIManagementKey bool   `json:"xai_management_key,omitzero"`
	BalanceNote      string `json:"balance_note,omitempty"`
}

// --- event emission -------------------------------------------------------------

// emitChatEvent assigns the next hub seq, persists ev, applies its state to the
// session, coalesces the turn when it ends, and fans it out to chat subscribers
// as agent.chat.event. It reports false when the event was a duplicate or the
// chat does not exist.
func (h *Hub) emitChatEvent(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	ctx = context.WithoutCancel(ctx)
	cs, out, ok := h.emitChatEventLocked(ctx, chatID, ev, o)
	if ok && out.BeginsTurn() && cs.QuestionID == "" {
		// Only a person's message can be the reply to a guessed question: a turn Syre
		// started has no reply text.
		reply := ""
		if out.Kind == protocol.EventUserMessage {
			reply = out.Text
		}
		h.questions.CloseProseOnTurnStart(ctx, chatID, reply, cause.From(ctx))
	}
	if ok && out.Kind == protocol.EventTurnEnd && cs.QuestionID == "" {
		h.questions.CreateFromProse(ctx, cs, out)
	}
	if ok {
		h.stalls.OnChatEvent(cs, out)
	}
	if ok && o.FromMachine() {
		// The agent reported something: the user's open session on an issue records it.
		h.noteDirectChatActivity(ctx, cs, out.At, out.Kind == protocol.EventTurnEnd || out.Kind == protocol.EventError)
	}
	if ok && cs.IssueID != "" && cs.QuestionID == "" {
		h.syncIssueFromChatEvent(ctx, cs, out)
	} else if ok && cs.TaskID != "" && cs.QuestionID == "" {
		h.syncTaskFromChatEvent(ctx, cs, out)
	}
	// A reviewer's turn end is its verdict or guide (the review domain's).
	if ok && cs.Origin == store.ChatOriginReview && (out.Kind == protocol.EventTurnEnd || out.Kind == protocol.EventError) && h.mods.reviews != nil {
		failed := out.Kind == protocol.EventError
		h.goBackground(func(bctx context.Context) { h.mods.reviews.ReviewerDone(bctx, chatID, failed) })
	}
	return out, ok
}

// syncTaskFromChatEvent keeps a non-issue Orchestrator-dispatched Task row in sync with its
// backing ChatSession so GetTaskResult/WaitForTask and Live Work reflect turn completion.
// Chats on an issue go by syncIssueFromChatEvent.
func (h *Hub) syncTaskFromChatEvent(ctx context.Context, cs store.ChatSession, ev protocol.AgentChatEvent) {
	if cs.TaskID == "" || cs.IssueID != "" || cs.QuestionID != "" {
		return
	}
	t, err := h.store.GetTask(ctx, cs.TaskID)
	if err != nil {
		return
	}
	switch ev.Kind {
	case protocol.EventSessionReady:
		if ev.Workdir != "" && t.EffectiveDir != ev.Workdir {
			h.warnOnErr(h.store.UpdateTaskAssignment(ctx, t.ID, cs.WorkerID, ev.Workdir), "store chat task directory", "task_id", t.ID)
		}
	case protocol.EventTurnEnd:
		if protocol.IsTerminalTaskStatus(t.Status) {
			return
		}
		if ev.StopReason != protocol.StopCanceled && ev.StopReason != protocol.StopError && cs.Status == protocol.ChatStatusAwaitingDecision {
			return
		}
		if ev.StopReason == protocol.StopCanceled && h.stalls.Interrupted(cs.ID, ev.TurnID) {
			return // Syre interrupted the turn (stall handling): the task goes on with its note
		}
		if ev.StopReason != protocol.StopCanceled && ev.StopReason != protocol.StopError && h.stalls.HoldsRun(cs.ID) {
			return // a declared wait_for: Syre wakes the session, the task stays open
		}
		status := protocol.TaskStatusCompleted
		// Agents report the turn's text in message events; turn_end rarely carries it.
		summary := strings.TrimSpace(ev.Text)
		if summary == "" {
			summary = strings.TrimSpace(h.questions.TurnAssistantText(ctx, cs.ID, ev))
		}
		switch ev.StopReason {
		case protocol.StopCanceled:
			status = protocol.TaskStatusCanceled
		case protocol.StopError:
			status = protocol.TaskStatusFailed
		case protocol.StopEndTurn, protocol.StopMaxTokens, protocol.StopMaxTurns, protocol.StopRefusal, protocol.StopInferredIdle, "":
		}
		// The attempt is recorded before the task ends, as for a PTY task (onTaskStatus):
		// whoever sees the task end (wait_for, a status poll) finds its attempt.
		h.recordAdHocAttempt(ctx, t, cs.WorkerID, chatTaskDigest(cs, ev, summary), status, nil)
		if updated, err := h.setTaskStatus(ctx, t.ID, status, summary, "", nil, cause.From(ctx)); err == nil {
			h.notifyTaskDone(updated)
		}
	case protocol.EventError:
		if protocol.IsTerminalTaskStatus(t.Status) {
			return
		}
		msg := "chat turn failed"
		if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
			msg = strings.TrimSpace(ev.Error.Message)
		}
		h.recordAdHocAttempt(ctx, t, cs.WorkerID, chatTaskDigest(cs, ev, msg), protocol.TaskStatusFailed, nil)
		if updated, err := h.setTaskStatus(ctx, t.ID, protocol.TaskStatusFailed, msg, "", nil, cause.From(ctx)); err == nil {
			h.notifyTaskDone(updated)
		}
	case protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage, protocol.EventThoughtDelta,
		protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK,
		protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
		protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
		protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// chatTaskDigest is the run digest of a chat-backed task's turn: the worker's own digest
// when it sent one, else the chat's agent and model with the turn's summary and, for a
// classified error, its failure category.
func chatTaskDigest(cs store.ChatSession, ev protocol.AgentChatEvent, summary string) protocol.RunDigest {
	if ev.Digest != nil {
		return *ev.Digest
	}
	d := protocol.RunDigest{Agent: cs.Agent, Model: cs.Model, Summary: summary}
	if ev.Error != nil && ev.Error.Kind != "" {
		d.Failure = &protocol.DigestFailure{Category: ev.Error.Kind}
	}
	return d
}

// emitChatEventLocked stamps, persists and applies one chat event under the chat's
// lock: it updates the chat's turn state and session row, runs the question and
// turn-end hooks, and broadcasts the event in seq order.
func (h *Hub) emitChatEventLocked(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (store.ChatSession, protocol.AgentChatEvent, bool) {
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	defer rt.mu.Unlock()

	if !rt.acceptWorkerSeq(ev, o) {
		return store.ChatSession{}, ev, false
	}
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return store.ChatSession{}, ev, false
	}
	e := &chatEmit{h: h, chatID: chatID, rt: rt, o: o, ev: ev, before: cs, wasTurnActive: rt.turnActive || rt.turnID != ""}
	if !e.persist(ctx, cs) {
		return store.ChatSession{}, e.ev, false
	}
	ev = e.ev
	rt.trackTurn(ev)

	cs = e.deriveSession(ctx, cs)
	transition := e.saveSession(ctx, cs)
	e.runQuestionHooks(ctx, cs, transition)
	e.finishTurn(ctx)
	if e.keepAsking != nil {
		h.questions.SetAskingActivity(cs, *e.keepAsking)
	} else if !o.FromMachine() {
		h.hubChatActivity(cs, ev)
	}
	// Broadcast under the chat lock so subscribers see events in seq order
	// (sendChatEvent only enqueues).
	h.sendChatEvent(chatID, protocol.MsgAgentChatEvent, ev)
	return cs, ev, true
}

// chatEmit is one event emitChatEventLocked applies to a chat, with the chat's
// runtime and the session as it was before the event.
type chatEmit struct {
	h      *Hub
	chatID string
	rt     *agentChatRT
	o      hubchat.EmitOpts
	ev     protocol.AgentChatEvent
	before store.ChatSession
	// wasTurnActive is whether an engine turn was running before the event.
	wasTurnActive bool
	// keepAsking is the open question that keeps the chat awaiting a decision.
	keepAsking *store.Question
}

// acceptWorkerSeq drops a machine event whose seq the same link has already sent
// and records the seq of one it has not; hub events always pass.
func (rt *agentChatRT) acceptWorkerSeq(ev protocol.AgentChatEvent, o hubchat.EmitOpts) bool {
	if o.FromMachine() && ev.Seq > 0 {
		if rt.seqConn == o.FromWorker && ev.Seq <= rt.lastWorkerSeq {
			return false
		}
		rt.seqConn, rt.lastWorkerSeq = o.FromWorker, ev.Seq
	}
	return true
}

// persist stamps the event (turn, time, chat, the chat's next seq, the issue's
// attempt on its digest, kept tool detail and images) and appends it to the chat's
// log; it reports false when the event was not stored.
func (e *chatEmit) persist(ctx context.Context, cs store.ChatSession) bool {
	h, rt, chatID := e.h, e.rt, e.chatID
	if !rt.seqLoaded {
		maxSeq, err := h.store.MaxChatEventSeq(ctx, chatID)
		if err != nil {
			h.logger.Warn("load chat seq failed", "chat_id", chatID, "err", err)
			return false
		}
		rt.seq, rt.seqLoaded = maxSeq, true
	}
	ev := e.ev
	if ev.TurnID == "" {
		ev.TurnID = rt.turnID
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	} else if e.o.FromMachine() {
		ev = normalizeWorkerEventTimes(ev, h.dispatch.conn(e.o.FromWorker))
	}
	ev.ChatID = chatID
	ev.Seq = rt.seq + 1
	if ev.Digest != nil && cs.IssueID != "" {
		if tk, err := h.store.GetIssue(ctx, cs.IssueID); err == nil && tk.Attempt > 0 {
			d := *ev.Digest
			d.Attempt = tk.Attempt
			ev.Digest = &d
		}
	}
	ev = h.keepToolDetail(ctx, chatID, ev)
	ev = h.keepChatImages(ctx, chatID, ev)
	e.ev = ev
	raw, err := json.Marshal(ev, protocol.JSONOptions)
	if err != nil {
		return false
	}
	if _, err := h.store.AppendChatEvent(ctx, store.ChatEvent{
		ChatID: chatID, Seq: ev.Seq, TurnID: ev.TurnID, Kind: ev.Kind, JSON: string(raw), CreatedAt: ev.At,
	}); err != nil {
		h.logger.Warn("persist chat event failed", "chat_id", chatID, "kind", ev.Kind, "err", err)
		return false
	}
	rt.seq = ev.Seq
	return true
}

// trackTurn tracks the underlying engine turn state independently of user-facing
// session status, so parked waiting sessions (awaiting_decision with an open
// question) know when the engine turn is actually idle and ready to be woken.
func (rt *agentChatRT) trackTurn(ev protocol.AgentChatEvent) {
	switch ev.Kind {
	case protocol.EventUserMessage, protocol.EventSyreNote:
		// A note that goes with a prompt or into a running turn starts nothing.
		if !ev.BeginsTurn() {
			return
		}
		rt.turnActive = true
		if ev.TurnID != "" && rt.turnID == "" {
			rt.turnID = ev.TurnID
		}
	case protocol.EventStatus:
		switch {
		case ev.Status == protocol.ChatStatusWorking:
			rt.turnActive = true
		case ev.Status.Idle():
			rt.turnActive = false
			rt.turnID = ""
		}
	case protocol.EventTurnEnd:
		rt.turnActive = false
		if rt.turnID == ev.TurnID || ev.TurnID == "" {
			rt.turnID = ""
		}
	case protocol.EventError:
		rt.turnActive = false
		if rt.turnID == ev.TurnID || ev.TurnID == "" {
			rt.turnID = ""
		}
	case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
		protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// deriveSession applies the event and the caller's update to the session, then
// holds the statuses the event must not change: awaiting a decision while a
// question is open, suspended until the user resumes, and released or dormant
// against a closing engine's last reports.
func (e *chatEmit) deriveSession(ctx context.Context, cs store.ChatSession) store.ChatSession {
	ev, before := e.ev, e.before
	applyEventToSession(&cs, ev)
	if e.o.Update != nil {
		e.o.Update(&cs)
	}
	// Preserve honest waiting status (awaiting_decision / ActivityAsking) while any open/pending
	// question exists, hiding per-agent MCP call limits and underlying engine dormancy.
	if cs.QuestionID == "" {
		e.keepAskingStatus(ctx, &cs)
	}
	// A chat stays suspended until the user resumes it, whatever the (frozen) engine
	// last reported.
	if before.Status == protocol.ChatStatusSuspended && cs.SuspendedBy != "" && e.o.Cause == nil {
		cs.Status = protocol.ChatStatusSuspended
	}
	// A released or dormant chat keeps its status against what the engine we just closed
	// reports as it shuts down (Manager.closeSession): the idle status, and a cancelled
	// turn's end when one ran. A dormant chat revived by a new message is working first
	// (sendAgentChat), so later reports apply again.
	if (before.Status == protocol.ChatStatusReleased || before.Status == protocol.ChatStatusDormant) && e.o.FromMachine() &&
		(ev.Kind == protocol.EventStatus && ev.Status == protocol.ChatStatusIdle || ev.Kind == protocol.EventTurnEnd) {
		cs.Status = before.Status
	}
	return cs
}

// keepAskingStatus keeps the chat awaiting a decision (and sets keepAsking) when
// its turn ends or idles, or a question resolves, while another question is still
// open; the last question resolving on a parked turn settles the chat to done.
func (e *chatEmit) keepAskingStatus(ctx context.Context, cs *store.ChatSession) {
	h, ev, rt := e.h, e.ev, e.rt
	switch ev.Kind {
	case protocol.EventTurnEnd:
		if ev.StopReason != protocol.StopCanceled && ev.StopReason != protocol.StopError {
			if pq, ok := h.questions.PendingChatQuestion(ctx, e.chatID); ok {
				cs.Status = protocol.ChatStatusAwaitingDecision
				e.keepAsking = &pq
			}
		}
	case protocol.EventStatus:
		if ev.Status == protocol.ChatStatusIdle || ev.Status == protocol.ChatStatusDone {
			if pq, ok := h.questions.PendingChatQuestion(ctx, e.chatID); ok {
				cs.Status = protocol.ChatStatusAwaitingDecision
				e.keepAsking = &pq
			}
		}
	case protocol.EventElicitationOK:
		if pq, ok := h.questions.PendingChatQuestion(ctx, e.chatID); ok {
			cs.Status = protocol.ChatStatusAwaitingDecision
			e.keepAsking = &pq
		} else if e.before.Status == protocol.ChatStatusAwaitingDecision && !rt.turnActive && rt.turnID == "" && len(rt.asks) == 0 {
			// Last open question resolved while the engine turn was already parked/idle:
			// settle to done rather than flipping to working with no active turn.
			cs.Status = protocol.ChatStatusDone
		}
	case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
		protocol.EventError, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
		protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// saveSession gives a status change its cause, stores a changed session and
// broadcasts what every browser's chat list shows; it returns the transition's
// cause, or nil when the status did not change.
func (e *chatEmit) saveSession(ctx context.Context, cs store.ChatSession) *store.Cause {
	h, before := e.h, e.before
	var transition *store.Cause
	if cs.Status != before.Status {
		c := h.chatEventCause(ctx, cs, e.ev, e.o)
		cs.Cause = &c
		transition = &c
	}
	if cs == before {
		return transition
	}
	if err := h.store.UpdateChatSession(ctx, cs); err != nil {
		h.logger.Warn("update chat session failed", "chat_id", e.chatID, "err", err)
	} else if cs.Status != before.Status || cs.Title != before.Title ||
		cs.Agent != before.Agent || cs.AccountID != before.AccountID ||
		cs.Model != before.Model || cs.Effort != before.Effort ||
		cs.InputTokens != before.InputTokens || cs.OutputTokens != before.OutputTokens ||
		cs.CacheReadTokens != before.CacheReadTokens || cs.CacheCreateTokens != before.CacheCreateTokens {
		// Every browser's chat list (not just subscribers) shows status pills, active agent/model, and token totals.
		h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
	}
	return transition
}

// runQuestionHooks records a status transition and tells delivery, delegations
// and the question queue about it, about a turn that started or ended, and about
// a question thread's or resolved elicitation's event.
func (e *chatEmit) runQuestionHooks(ctx context.Context, cs store.ChatSession, transition *store.Cause) {
	h, ev, before := e.h, e.ev, e.before
	turnStarted := !e.wasTurnActive && e.rt.turnActive
	turnEnded := e.wasTurnActive && !e.rt.turnActive
	becameIdle := false
	if transition != nil {
		// Record outside the chat lock's critical path ordering concerns: the timeline
		// write does not touch chat state.
		if cs.QuestionID == "" {
			h.recordChatTransition(ctx, cs, before.Status, *transition)
		}
		if cs.FleetTools && cs.Status.Idle() {
			// The orchestrator finished a turn: tell it what happened meanwhile.
			h.scheduleDelivery()
		}
		if question.LiveOrchestratorChat(before) && !question.LiveOrchestratorChat(cs) {
			// Detached (/clear, New chat) or released: what it was asked to decide goes to
			// the Orchestrator chat that decides now.
			id := cs.ID
			h.goBackground(func(bctx context.Context) { h.questions.RedirectDelegations(bctx, id) })
		}
		if cs.Status.Idle() && !before.Status.Idle() {
			becameIdle = true
		}
		h.questions.OnChatTransition(ctx, cs, before.Status, ev, turnStarted)
	} else if turnStarted {
		h.questions.OnChatTransition(ctx, cs, before.Status, ev, true)
	}
	if becameIdle || turnEnded {
		h.questions.OnChatIdle(cs)
	}
	if cs.QuestionID != "" {
		h.questions.OnThreadChatEvent(ctx, cs, ev)
	} else if e.o.FromMachine() && ev.Kind == protocol.EventElicitationOK && ev.Elicitation != nil {
		h.goBackground(func(bctx context.Context) { h.questions.OnElicitationResolved(bctx, cs.ID, ev.Elicitation.ID) })
	}
}

// finishTurn closes out a turn that ended or errored: it coalesces the turn's
// events, acknowledges the vetoes a normally ended turn carried, and takes the
// queued follow-ups.
func (e *chatEmit) finishTurn(ctx context.Context) {
	h, ev, rt, chatID := e.h, e.ev, e.rt, e.chatID
	if ev.TurnID != "" && (ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError) {
		if err := h.store.CoalesceChatTurn(ctx, chatID, ev.TurnID); err != nil {
			h.logger.Warn("coalesce chat turn failed", "chat_id", chatID, "err", err)
		}
		if rt.turnID == ev.TurnID {
			rt.turnID = ""
		}
	}
	if ev.Kind == protocol.EventTurnEnd && ev.TurnID != "" && ev.StopReason != protocol.StopCanceled && ev.StopReason != protocol.StopError {
		// The turn that carried a veto ended normally: the agent acknowledged it.
		h.ackVetoes(ctx, chatID, ev.TurnID)
	}
	if ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError {
		h.takeFollowUpsLocked(rt, chatID)
	}
	if e.o.FromMachine() && ev.Kind == protocol.EventError && ev.TurnID != "" && ev.Error != nil && ev.Error.Kind == protocol.ErrKindUsageLimit {
		failed := *ev.Error
		turnID := ev.TurnID
		h.goBackground(func(bctx context.Context) { h.moveChatOffUsedUpAccount(bctx, chatID, turnID, failed) })
	}
}

// applyEventToSession derives the session's status, CLI session id and last error from ev.
func applyEventToSession(cs *store.ChatSession, ev protocol.AgentChatEvent) {
	if ev.AgentSessionID != "" {
		cs.AgentSessionID = ev.AgentSessionID
	}
	switch ev.Kind {
	case protocol.EventStatus:
		if ev.Status != "" {
			cs.Status = ev.Status
		}
	case protocol.EventSessionReady:
		if ev.Status != "" {
			cs.Status = ev.Status
		}
	case protocol.EventElicitation:
		cs.Status = protocol.ChatStatusAwaitingDecision
	case protocol.EventElicitationOK:
		if cs.Status == protocol.ChatStatusAwaitingDecision {
			cs.Status = protocol.ChatStatusWorking
		}
	case protocol.EventTurnEnd:
		switch ev.StopReason {
		case protocol.StopCanceled:
			cs.Status = protocol.ChatStatusCanceled
		case protocol.StopError:
			cs.Status = protocol.ChatStatusFailed
		case protocol.StopEndTurn, protocol.StopMaxTokens, protocol.StopMaxTurns, protocol.StopRefusal, protocol.StopInferredIdle, "":
			cs.Status = protocol.ChatStatusDone
		}
	case protocol.EventTitle:
		if chatTitleAcceptsAgent(*cs) {
			if title := cleanAgentSuggestedTitle(ev.Text); title != "" && title != cs.Title {
				cs.Title = title
				cs.TitleSource = store.ChatTitleSourceAgent
			}
		}
	case protocol.EventUsage:
		if ev.Usage != nil {
			cs.InputTokens += ev.Usage.InputTokens
			cs.OutputTokens += ev.Usage.OutputTokens
			cs.CacheReadTokens += ev.Usage.CacheReadTokens
			cs.CacheCreateTokens += ev.Usage.CacheCreateTokens
		}
	case protocol.EventError:
		cs.Status = protocol.ChatStatusFailed
		if ev.Error != nil {
			if b, err := json.Marshal(ev.Error, protocol.JSONOptions); err == nil {
				cs.LastErrorJSON = string(b)
			}
		}
	case protocol.EventMessageDelta, protocol.EventMessage, protocol.EventThoughtDelta, protocol.EventToolCall,
		protocol.EventPlan, protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
		protocol.EventUserMessage, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// hubError emits a hub-generated EventError for a chat.
func (h *Hub) hubError(ctx context.Context, chatID string, e protocol.AgentChatError) {
	h.emitChatEvent(ctx, chatID, protocol.AgentChatEvent{Kind: protocol.EventError, Error: &e}, hubchat.EmitOpts{})
}

// --- worker messages --------------------------------------------------------------

// onAgentChatEvent persists and fans out one worker event for a chat this worker hosts.
func (h *Hub) onAgentChatEvent(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	ev, err := protocol.DecodePayload[protocol.AgentChatEvent](env)
	if err != nil || ev.ChatID == "" || ev.Kind == "" {
		return
	}
	if h.dispatchEphemeralChatEvent(ev) {
		return
	}
	cs, err := h.store.GetChatSession(ctx, ev.ChatID)
	if err != nil || cs.Backend != store.ChatBackendAgent || cs.WorkerID != wc.id {
		h.logger.Debug("dropping agent.chat.event for a chat this worker does not host", "chat_id", ev.ChatID, "worker_id", wc.id)
		return
	}
	if ev.Kind == protocol.EventSteerHeard {
		// A note Syre delivered into the running turn reached the agent: stall handling
		// only, never part of the transcript.
		h.stalls.OnChatEvent(cs, ev)
		return
	}
	if el := ev.Elicitation; el != nil && el.ToolCall != nil {
		// A prompt's tool call never carries detail into questions or the transcript.
		if tc, had := el.ToolCall.StripDetail(); had {
			cp := *el
			cp.ToolCall = tc
			ev.Elicitation = &cp
		}
	}
	if ev.Kind == protocol.EventElicitation && ev.Elicitation != nil && cs.QuestionID == "" {
		// The agent's own question or permission prompt: a question in the fleet queue,
		// shown through the same card.
		el := *ev.Elicitation
		el.QuestionID = h.questions.ForElicitation(ctx, cs, &el)
		ev.Elicitation = &el
	}
	if ev.Kind == protocol.EventToolCall {
		h.noteAgentCommand(wc.id, cs, ev)
	}
	h.emitChatEvent(ctx, ev.ChatID, ev, hubchat.EmitOpts{FromWorker: linkOf(wc)})
}

// onAgentCapabilities stores what a keeper read for the subscriptions it keeps and pushes
// the fleet's accounts to browsers. A report for a subscription the machine no longer
// keeps (a keeper change in flight) is dropped.
func (h *Hub) onAgentCapabilities(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	rep, err := protocol.DecodePayload[protocol.AgentCapabilitiesReport](env)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	var kept []protocol.AgentAccount
	for _, a := range rep.Accounts {
		if a.ID == "" || h.subscriptions.KeeperOf(a.ID) != wc.id {
			continue
		}
		b, err := json.Marshal(a, protocol.JSONOptions)
		if err != nil {
			continue
		}
		if err := h.store.UpsertAgentAccount(ctx, store.AgentAccountRecord{WorkerID: wc.id, AccountID: a.ID, JSON: string(b), UpdatedAt: now}); err != nil {
			h.logger.Warn("store agent account failed", "worker_id", wc.id, "account_id", a.ID, "err", err)
			continue
		}
		kept = append(kept, a)
	}
	h.syncUsageDirectives(ctx, kept)
	h.storeCapabilityQuotas(ctx, wc.id, kept)
	// The prepaid balance comes from xAI over the network: read it off this path, on the
	// hub's background group (it reads the database).
	h.goBackground(func(ctx context.Context) {
		if h.subscriptions.RefreshXAIBalances(ctx, kept) {
			h.broadcastAccounts(ctx)
		}
	})
	h.broadcastAccounts(ctx)
}

// failInterruptedChats runs when a worker (re)connects: a chat that was working on
// it lost its turn with the old connection, so it gets a "connection lost" error.
// A chat blocked only on a hub-side ask_user question is left alone; one whose turn
// survived gets the answers to its own prompts that could not reach it.
func (h *Hub) failInterruptedChats(ctx context.Context, wc *workerConn) {
	sessions, err := h.store.ListChatSessionsByWorker(ctx, wc.id)
	if err != nil {
		return
	}
	for _, cs := range sessions {
		// A starting chat has not had a turn on any daemon yet: sendAgentChat marks the
		// chat active on its connection and sets it working right after the open goes out.
		// One the scheduler is still opening (issue runs, cross-reviews) while this
		// machine replays its spool is new work, not an interrupted turn (SYR-DZBS6).
		switch cs.Status {
		case protocol.ChatStatusWorking, protocol.ChatStatusAwaitingDecision:
		case protocol.ChatStatusStarting, protocol.ChatStatusReady, protocol.ChatStatusIdle, protocol.ChatStatusDone,
			protocol.ChatStatusDormant, protocol.ChatStatusFailed, protocol.ChatStatusCanceled, protocol.ChatStatusSuspended,
			protocol.ChatStatusReleased, "":
			continue
		}
		if wc.isChatActive(cs.ID) {
			// The turn still runs on the daemon (from hello or started on this conn): an
			// answer to one of its own prompts given while the machine was away goes now.
			h.forwardUndeliveredAnswers(ctx, cs.ID)
			continue
		}
		rt := h.chatRT(cs.ID)
		rt.mu.Lock()
		hubAsk := len(rt.asks) > 0
		rt.mu.Unlock()
		if hubAsk || h.questions.HasPendingHubQuestion(ctx, cs.ID) {
			if !hubAsk {
				rt.mu.Lock()
				rt.turnActive = false
				rt.turnID = ""
				rt.mu.Unlock()
			}
			continue
		}
		// Its worker elicitations are gone with the old connection.
		h.questions.ExpireElicitationQuestions(ctx, cs.ID)
		h.hubError(ctx, cs.ID, protocol.AgentChatError{
			Kind:      protocol.ErrKindExit,
			Message:   "Lost the connection to the worker while the agent was working; the turn was interrupted. Send your message again to continue the conversation.",
			Retryable: true,
		})
	}
}

// forwardUndeliveredAnswers sends a reconnected machine the answers to a chat's own
// prompts (worker elicitations) that could not reach it while it was away.
func (h *Hub) forwardUndeliveredAnswers(ctx context.Context, chatID string) {
	qs, err := h.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, UndeliveredOnly: true, Statuses: []store.QuestionStatus{store.QuestionAnswered}, Limit: 20})
	if err != nil {
		return
	}
	for _, q := range qs {
		if q.Source == store.QuestionSourceElicitation && q.Answer != nil && !q.Answer.Correction {
			h.questions.DeliverAnswer(ctx, q)
		}
	}
}

// --- accounts ---------------------------------------------------------------------

// agentAccountViews lists the fleet's accounts: one per subscription, with the
// machine keeping it.
func (h *Hub) agentAccountViews(ctx context.Context) ([]AgentAccountView, error) {
	if _, err := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{}); err != nil {
		return nil, err
	}
	names := map[string]string{}
	if ws, err := h.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			names[w.ID] = w.Name
		}
	}
	read := map[string]store.AgentAccountRecord{}
	if recs, err := h.store.ListAgentAccounts(ctx); err == nil {
		for _, r := range recs {
			read[r.AccountID] = r
		}
	}
	accts := h.subscriptions.FleetAccounts(ctx)
	idx, idxErr := h.loadProviderIndex(ctx)
	out := make([]AgentAccountView, 0, len(accts))
	for _, a := range accts {
		keeper := h.subscriptions.KeeperOf(a.ID)
		v := AgentAccountView{
			WorkerID: keeper, WorkerName: names[keeper], WorkerOnline: keeper != "",
			AgentAccount: a, UpdatedAt: read[a.ID].UpdatedAt,
		}
		if u, ok := a.ExhaustedWindow(time.Now()); ok {
			v.Exhausted, v.ExhaustedWindow, v.ExhaustedUntil = true, u.Window, u.ResetsAt
		}
		if a.Auth.Method == protocol.AuthAPIKey {
			sp := h.subscriptions.Spend(ctx, a.ID)
			v.Spend = &sp
		}
		// The account work moves to while this one cannot take it: the hub's own rule
		// (routing.NextAccount), so what a page offers is what a send would do.
		if idxErr == nil && (idx.AccountDisabled(a.ID) || !a.LoggedIn()) {
			if next, ok := idx.NextAccount(a.Agent, a.ID, true); ok {
				v.Substitute = next.ID
			}
		}
		h.applyXAIBalance(ctx, &v)
		out = append(out, v)
	}
	return out, nil
}

// findAccount picks the account for (agent, accountID) among accts: the explicit
// accountID, else the agent's default account, else the agent's first account.
func findAccount(accts []protocol.AgentAccount, agent, accountID string) (protocol.AgentAccount, bool) {
	if accountID != "" {
		for _, a := range accts {
			if a.ID == accountID {
				return a, true
			}
		}
		return protocol.AgentAccount{}, false
	}
	if agent == "" {
		return protocol.AgentAccount{}, false
	}
	var first *protocol.AgentAccount
	for i, a := range accts {
		if !strings.EqualFold(a.Agent, agent) {
			continue
		}
		if a.IsDefault {
			return a, true
		}
		if first == nil {
			first = &accts[i]
		}
	}
	if first != nil {
		return *first, true
	}
	return protocol.AgentAccount{}, false
}

// lookupAccount returns the stored account for (worker, agent, accountID).
func (h *Hub) lookupAccount(ctx context.Context, workerID, agent, accountID string) (protocol.AgentAccount, bool) {
	return findAccount(h.subscriptions.WorkerAccounts(ctx, workerID), agent, accountID)
}

// errAccountLoggedOut is returned when work targets a logged-out account.
type errAccountLoggedOut struct {
	account protocol.AgentAccount
	worker  string
}

func (e errAccountLoggedOut) Error() string {
	label := e.account.Label
	if label == "" {
		label = e.account.ID
	}
	return fmt.Sprintf("subscription %q is signed out; sign it in again from the footer or Agents", label)
}

// checkAccountLoggedIn refuses work for an account the worker reports as logged out.
// Unknown accounts pass (the worker decides).
func (h *Hub) checkAccountLoggedIn(ctx context.Context, workerID, agent, accountID string) error {
	if agent == "shell" || workerID == "" {
		return nil
	}
	a, ok := h.lookupAccount(ctx, workerID, agent, accountID)
	if !ok || a.Auth.State != protocol.AuthLoggedOut {
		return nil
	}
	return errAccountLoggedOut{account: a, worker: workerID}
}

// bestAccount picks a worker's preferred chat account: a logged-in claude (the
// default account first), then any logged-in chat-capable account (defaults
// first), then a chat-capable account whose login state is unknown. Accounts
// with an exhausted usage window are chosen only when nothing else qualifies.
func bestAccount(accts []protocol.AgentAccount) (protocol.AgentAccount, bool) {
	var fresh []protocol.AgentAccount
	for _, a := range accts {
		if !accountExhausted(a) {
			fresh = append(fresh, a)
		}
	}
	if a, ok := bestAccountTiered(fresh); ok {
		return a, true
	}
	return bestAccountTiered(accts)
}

func bestAccountTiered(accts []protocol.AgentAccount) (protocol.AgentAccount, bool) {
	// accts are in the person's order: the first signed-in one, else the first.
	tiers := []func(protocol.AgentAccount) bool{
		protocol.AgentAccount.LoggedIn,
		func(protocol.AgentAccount) bool { return true },
	}
	for _, tier := range tiers {
		for _, a := range accts {
			if a.ChatUsable() && tier(a) {
				return a, true
			}
		}
	}
	return protocol.AgentAccount{}, false
}

// defaultAgentTarget picks the worker and account for a new chat (and the default
// orchestrator): the hub's own machine if a connected worker runs there and has a
// usable chat account; otherwise the first account in the person's order that is signed
// in on a connected worker; then any chat-capable account whose login state is unknown.
func (h *Hub) defaultAgentTarget(ctx context.Context) (string, protocol.AgentAccount, bool) {
	workers, err := h.store.ListWorkers(ctx)
	if err != nil {
		return "", protocol.AgentAccount{}, false
	}
	type cand struct {
		w     store.Worker
		accts []protocol.AgentAccount
	}
	var cands []cand
	for _, w := range workers {
		if !h.IsWorkerConnected(w.ID) {
			continue
		}
		if accts := h.subscriptions.WorkerAccounts(ctx, w.ID); len(accts) > 0 {
			cands = append(cands, cand{w, accts})
		}
	}
	host := ""
	if h.hostname != nil {
		host = h.hostname()
	}
	idx, _ := h.loadProviderIndex(ctx)
	// Disabled agents and accounts are never chosen. An exhausted window with no
	// reset time stays a last resort: the window may already have cleared.
	for _, allowExhausted := range []bool{false, true} {
		usable := func(a protocol.AgentAccount) bool {
			if idx.AccountDisabled(a.ID) || idx.AgentBlocked(a.Agent) {
				return false
			}
			return a.ChatUsable() && (allowExhausted || !accountExhausted(a))
		}
		for _, c := range cands {
			if isLocalhostWorker(c.w, host) {
				if a, ok := bestAccountTiered(filterAccounts(c.accts, usable)); ok {
					return c.w.ID, a, true
				}
			}
		}
		tiers := []func(protocol.AgentAccount) bool{
			protocol.AgentAccount.LoggedIn,
			func(protocol.AgentAccount) bool { return true },
		}
		for _, tier := range tiers {
			for _, f := range idx.Reported {
				for _, c := range cands {
					at := slices.IndexFunc(c.accts, func(a protocol.AgentAccount) bool { return a.ID == f.ID })
					if at >= 0 && usable(c.accts[at]) && tier(c.accts[at]) {
						return c.w.ID, c.accts[at], true
					}
				}
			}
		}
	}
	return "", protocol.AgentAccount{}, false
}

func filterAccounts(accts []protocol.AgentAccount, keep func(protocol.AgentAccount) bool) []protocol.AgentAccount {
	var out []protocol.AgentAccount
	for _, a := range accts {
		if keep(a) {
			out = append(out, a)
		}
	}
	return out
}

// applyAccountDefaults fills model, approval mode and effort from the account's capabilities.
func applyAccountDefaults(cs *store.ChatSession, a protocol.AgentAccount) {
	cs.Agent = a.Agent
	cs.AccountID = a.ID
	if cs.Model == "" {
		cs.Model = a.DefaultModel
		if cs.Model == "" {
			for _, m := range a.Models {
				if m.IsDefault {
					cs.Model = m.ID
					break
				}
			}
		}
	}
	if cs.ApprovalMode == "" {
		cs.ApprovalMode = a.DefaultApproval
	}
	if cs.Effort == "" {
		for _, m := range a.Models {
			if m.ID == cs.Model {
				cs.Effort = m.DefaultEffort
				break
			}
		}
	}
}

// resolveChatTarget fills an agent chat's worker, agent, account and defaults.
// An explicit worker/agent/account is kept; anything missing is chosen from the
// reported capabilities.
func (h *Hub) resolveChatTarget(ctx context.Context, cs *store.ChatSession) {
	if note, blocked := h.retargetChat(ctx, cs); blocked != "" {
		return
	} else if note != "" {
		h.noteProviderSubstitution(ctx, cs.TaskID, cs.IssueID, note)
	}
	h.applyChatStageRouting(ctx, cs)
	if cs.WorkerID == "" {
		if cs.Agent != "" || cs.AccountID != "" {
			// Prefer a worker where the named account is usable; otherwise take
			// one where it exists at all, so sending reports why it cannot run
			// (e.g. logged out, with the re-login command).
			workers, _ := h.store.ListWorkers(ctx)
			for _, strict := range []bool{true, false} {
				for _, w := range workers {
					if !h.IsWorkerConnected(w.ID) {
						continue
					}
					if a, ok := h.lookupAccount(ctx, w.ID, cs.Agent, cs.AccountID); ok && (!strict || a.ChatUsable()) {
						cs.WorkerID = w.ID
						applyAccountDefaults(cs, a)
						return
					}
				}
			}
		}
		if wid, a, ok := h.defaultAgentTarget(ctx); ok && cs.Agent == "" && cs.AccountID == "" {
			cs.WorkerID = wid
			applyAccountDefaults(cs, a)
		}
		return
	}
	all := h.subscriptions.WorkerAccounts(ctx, cs.WorkerID)
	accts := all
	idx, idxErr := h.loadProviderIndex(ctx)
	if idxErr == nil {
		accts = idx.EnabledAccounts(all)
	}
	if a, ok := findAccount(accts, cs.Agent, cs.AccountID); ok {
		applyAccountDefaults(cs, a)
		return
	}
	// An account the chat names that only Syre holds back (a used-up usage window) stays
	// the chat's here: dropping it left the chat with no agent, which sending reported as
	// the agent not being installed. Sending moves the chat to another usable account of
	// that agent when there is one (retargetChat).
	if cs.AccountID != "" && idxErr == nil {
		if a, ok := findAccount(all, cs.Agent, cs.AccountID); ok && idx.HeldBySystem(a) {
			applyAccountDefaults(cs, a)
			return
		}
	}
	if cs.Agent == "" && cs.AccountID == "" {
		if a, ok := bestAccount(accts); ok {
			applyAccountDefaults(cs, a)
		}
	}
}

// --- MCP token and open payload -------------------------------------------------

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func newChatToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ensureChatToken returns the chat's MCP bearer token, minting one (and storing
// its hash) when the hub holds none in memory, e.g. after a restart.
func (h *Hub) ensureChatToken(ctx context.Context, chatID string) (string, error) {
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.token != "" {
		return rt.token, nil
	}
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return "", err
	}
	tok, err := newChatToken()
	if err != nil {
		return "", err
	}
	cs.MCPTokenHash = hashToken(tok)
	if err := h.store.UpdateChatSession(ctx, cs); err != nil {
		return "", err
	}
	rt.token = tok
	return tok, nil
}

// verifyChatToken checks a presented bearer token against the chat's token
// (in memory, else the stored hash). Deleting the chat revokes it.
func (h *Hub) verifyChatToken(ctx context.Context, chatID, tok string) (store.ChatSession, bool) {
	if chatID == "" || tok == "" {
		return store.ChatSession{}, false
	}
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil || cs.Backend != store.ChatBackendAgent || cs.MCPTokenHash == "" {
		return store.ChatSession{}, false
	}
	if subtle.ConstantTimeCompare([]byte(hashToken(tok)), []byte(cs.MCPTokenHash)) != 1 {
		return store.ChatSession{}, false
	}
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	if rt.token == "" {
		rt.token = tok // recovered after a hub restart
	}
	rt.mu.Unlock()
	return cs, true
}

type workerLoopbackKey struct{}

// withWorkerLoopback records that the worker connection came straight from a loopback
// peer (not relayed by a reverse proxy on this host).
func withWorkerLoopback(ctx context.Context, loopback bool) context.Context {
	return context.WithValue(ctx, workerLoopbackKey{}, loopback)
}

func workerLoopbackFrom(ctx context.Context) bool {
	b, _ := ctx.Value(workerLoopbackKey{}).(bool)
	return b
}

type workerHubBaseKey struct{}

// withWorkerHubBase records the hub's URL as an outbound syred dialed it.
func withWorkerHubBase(ctx context.Context, base string) context.Context {
	return context.WithValue(ctx, workerHubBaseKey{}, base)
}

func workerHubBaseFrom(ctx context.Context) string {
	s, _ := ctx.Value(workerHubBaseKey{}).(string)
	return s
}

// buildChatOpen builds the idempotent agent.chat.open for a session.
func (h *Hub) buildChatOpen(ctx context.Context, cs store.ChatSession) (protocol.AgentChatOpen, error) {
	open := protocol.AgentChatOpen{
		ChatID:         cs.ID,
		Agent:          cs.Agent,
		AccountID:      cs.AccountID,
		Cwd:            cs.Cwd,
		Model:          cs.Model,
		Effort:         cs.Effort,
		ApprovalMode:   cs.ApprovalMode,
		AgentSessionID: cs.AgentSessionID,
		SystemPrompt:   orchestrator.AgentSystemPrompt(cs.FleetTools, cs.Agent),
		FleetTools:     cs.FleetTools,
	}
	lease, lErr := h.subscriptions.ChatLease(ctx, cs.Agent, cs.AccountID)
	if lErr != nil {
		return protocol.AgentChatOpen{}, lErr
	}
	open.CredentialLease = lease
	open.AccountID = lease.SubscriptionID
	if setup, sErr := h.subscriptions.ResolveAgentSetup(ctx, cs.IssueID, cs.ProjectID, cs.WorkerID, nil); sErr == nil && setup != nil {
		open.AgentSetup = setup
	}
	var workerPermMode protocol.PermissionMode
	if w, err := h.store.GetWorker(ctx, cs.WorkerID); err == nil {
		open.UseGitBash = w.AgentsUseGitBash
		workerPermMode = w.PermissionMode
	}
	if cs.IssueID == "" && cs.QuestionID == "" && cs.TaskID != "" {
		// An ad-hoc dispatch for a project repo starts in its own checkout of that repo.
		if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil {
			open.Bindings = h.taskRepoBindings(ctx, t, cs.WorkerID)
		}
	}
	if cs.IssueID != "" && cs.QuestionID == "" {
		open.Container = h.issueContainerSpec(ctx, cs.IssueID)
		open.IssueSID, open.Bindings = h.issueChatBindings(ctx, cs.IssueID, cs.WorkerID)
		if tk, err := h.store.GetIssue(ctx, cs.IssueID); err == nil {
			open.VerifyCmd = textutil.OneLine(tk.VerifyCmd)
		}
		open.VerifyTimeoutSeconds = int(h.verifyTimeout(ctx) / time.Second)
		if protocol.CanonicalApprovalMode(open.ApprovalMode) != protocol.ApprovalModePlan &&
			h.issueApprovalPolicy(ctx, cs.IssueID) != store.AutonomyApprovalAsk {
			var acctPtr *protocol.AgentAccount
			if a, ok := h.lookupAccount(ctx, cs.WorkerID, cs.Agent, cs.AccountID); ok {
				acctPtr = &a
			}
			if mode := issueApprovalMode(cs.Agent, workerPermMode == protocol.PermissionSandboxed, acctPtr); mode != "" {
				open.ApprovalMode = mode
			}
			open.AutoApproveWorkdir = true
		}
	} else if cs.QuestionID == "" && !cs.FleetTools {
		// Interactive / checkout sessions in Auto mode auto-approve safe operations
		// within the machine's locally resolved workspace root (SYR-QMZXW). Explicit
		// ask/plan modes — and Orchestrator chats (FleetTools=true, where local execution
		// is disabled) — keep AutoApproveWorkdir=false.
		if mode := protocol.CanonicalApprovalMode(open.ApprovalMode); mode == "" || mode == protocol.ApprovalModeAuto {
			open.AutoApproveWorkdir = true
		}
	}
	if cs.FleetTools {
		// The Orchestrator acts through Syre's tools alone: it has no approval mode to
		// choose, and syred opens it in Ask whatever it is sent (docs/design/fleet-exec.md).
		open.ApprovalMode = protocol.ApprovalModeAsk
	}
	if cs.QuestionID != "" {
		// A side-conversation answerer: read-only Syre issue/signal tools only (no ask_user
		// or fleet/write mutations), its own read-only instructions, and — for a fork — the
		// asking session to copy until it has a session of its own.
		open.SystemPrompt = question.SideConversationSystemPrompt
		if cs.ForkOf != "" {
			// Always sent (engines resume AgentSessionID once the fork has its own): the
			// worker also uses it to know the chat is a fork it may discard.
			if parent, err := h.store.GetChatSession(ctx, cs.ForkOf); err == nil {
				open.ForkFrom = parent.AgentSessionID
			}
		} else if cs.TaskID != "" {
			// Side conversation forked read-only from an observed external session without
			// adopting or touching its live CLI process.
			if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil && t.Origin == protocol.TaskOriginExternal && t.ExternalID != "" {
				open.ForkFrom = t.ExternalID
			}
		}
	} else if cs.FleetTools {
		// The orchestrator's playbooks (SYR-BPFVN), installed by syred for the agent.
		open.Skills = orchestrator.OrchestratorSkills(cs.Agent)
	}
	if cs.QuestionID == "" && cs.ForkOf != "" {
		// A chat forked from another's latest turn (docs/design/snapshots.md) starts as a
		// fork of that chat's agent session, until it has a session of its own.
		if parent, err := h.store.GetChatSession(ctx, cs.ForkOf); err == nil {
			open.ForkFrom = parent.AgentSessionID
		}
	}
	// Its checkouts are snapshotted as each turn starts and ends.
	open.Snapshots = h.chatSnapshots(ctx, cs, open.Bindings)
	// The chat's MCP tools are relayed by syred over its link (SYR-DTN92): the agent
	// never needs a network path to the hub. The bearer token only reaches this chat's
	// tools, and only through the link of the machine the chat runs on.
	tok, err := h.ensureChatToken(ctx, cs.ID)
	if err != nil {
		return open, err
	}
	open.MCPServers = []protocol.AgentMCPServer{{
		Name:               "syre",
		URL:                protocol.MCPChatPathPrefix + cs.ID,
		Relay:              true,
		Headers:            map[string]string{"Authorization": "Bearer " + tok},
		ToolTimeoutSeconds: h.mcpToolTimeoutSeconds(),
	}}
	return open, nil
}

// --- browser messages -------------------------------------------------------------

func (h *Hub) workerConnFor(workerID string) *workerConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.workers[workerID]
}

func (h *Hub) workerLabel(ctx context.Context, workerID string) string {
	if w, err := h.store.GetWorker(ctx, workerID); err == nil && w.Name != "" {
		return w.Name
	}
	if workerID == "" {
		return "(none)"
	}
	return workerID
}

// sendAgentChat runs chat.send for an agent-backend session.
func (h *Hub) sendAgentChat(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error {
	return h.sendAgentChatNote(ctx, cs, req, nil)
}

// sendAgentChatNote is sendAgentChat for a turn whose Content already carries the
// fleet-event note told (Syre's own turns): told is that note, given once the prompt
// goes out instead of the note the send would build (nil: build it).
func (h *Hub) sendAgentChatNote(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest, told *eventNote) error {
	if err := h.settleChatTarget(ctx, &cs); err != nil {
		return err
	}
	wc, held, err := h.chatSendLink(ctx, cs, req)
	if err != nil || held {
		return err
	}
	if err := h.admitChatTurn(ctx, cs, wc); err != nil {
		return err
	}
	exhausted, err := h.checkChatAccount(ctx, cs)
	if err != nil {
		return err
	}
	open, turnID, err := h.openChatTurn(ctx, cs, wc, req)
	if err != nil {
		return err
	}
	// What starts the turn: the user's message, or Syre's note for a turn of its own.
	startEv := protocol.AgentChatEvent{
		Kind:        protocol.EventUserMessage,
		TurnID:      turnID,
		Text:        req.Content,
		Attachments: req.Attachments,
		Images:      h.stagedImages.Lookup(req.Attachments),
	}
	if told != nil {
		startEv = protocol.AgentChatEvent{
			Kind:       protocol.EventSyreNote,
			TurnID:     turnID,
			Text:       req.Content,
			Pulse:      told.pulse,
			StartsTurn: true,
		}
	}
	h.emitChatEvent(ctx, cs.ID, startEv, hubchat.EmitOpts{
		Update: func(s *store.ChatSession) {
			s.Status = protocol.ChatStatusWorking
			s.LastErrorJSON = ""
			// Only a person's prompt names the chat: a turn Syre started never does.
			if told == nil && chatTitleAcceptsPrompt(*s) {
				if title := chatTitleFromPrompt(req.Content, req.Attachments); title != "" {
					s.Title = title
					s.TitleSource = store.ChatTitleSourcePrompt
				}
			}
		},
	})
	if exhausted != nil {
		exhausted.TurnID = turnID
		h.emitChatEvent(ctx, cs.ID, *exhausted, hubchat.EmitOpts{})
	}
	text, events := h.chatPromptText(ctx, cs, req, turnID, told)
	notesFrom := h.commitNote(ctx, cs.ID, turnID, *events)
	if !h.sendWorkerJSON(wc, protocol.MsgAgentChatPrompt, protocol.AgentChatPrompt{
		ChatID: cs.ID, TurnID: turnID, Text: text, Attachments: req.Attachments, TurnSeq: h.beginSnapshotTurn(ctx, cs, open),
	}) {
		h.uncommitNote(ctx, cs.ID, *events, notesFrom)
		e := protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "The worker's send queue is full; try again.", Retryable: true}
		h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turnID, Error: &e}, hubchat.EmitOpts{})
		return errors.New(e.Message)
	}
	return nil
}

// refuseChatSend shows e in the chat as the hub's error and returns it as the send's
// error.
func (h *Hub) refuseChatSend(ctx context.Context, chatID string, e protocol.AgentChatError) error {
	h.hubError(ctx, chatID, e)
	return errors.New(e.Message)
}

// settleChatTarget retargets the chat when its provider is out (or refuses the send
// when nothing can take it) and gives a chat without a machine or agent one.
func (h *Hub) settleChatTarget(ctx context.Context, cs *store.ChatSession) error {
	if note, blocked := h.retargetChat(ctx, cs); blocked != "" {
		e := protocol.AgentChatError{Kind: protocol.ErrKindUsageLimit, Message: blocked}
		h.hubError(ctx, cs.ID, e)
		return errors.New(blocked)
	} else if note != "" {
		h.noteProviderSubstitution(ctx, cs.TaskID, cs.IssueID, note)
		if err := h.store.UpdateChatSession(ctx, *cs); err != nil {
			return err
		}
		h.broadcastFleetUpdate(protocol.FleetKindChatSession, *cs)
	}
	if cs.WorkerID == "" || cs.Agent == "" {
		h.resolveChatTarget(ctx, cs)
		if cs.WorkerID == "" || cs.Agent == "" {
			return h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{
				Kind:    protocol.ErrKindNotFound,
				Message: "No connected worker has a logged-in agent that supports chat. Start syred on a machine where an agent CLI (claude, codex, grok, ...) is installed and signed in.",
			})
		}
		if err := h.store.UpdateChatSession(ctx, *cs); err != nil {
			return err
		}
	}
	return nil
}

// chatSendLink returns the link to the chat's machine, refusing a suspended,
// released or moving chat and a machine that is not connected; held is true when a
// machine updating Syre holds the prompt until it is back.
func (h *Hub) chatSendLink(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) (wc *workerConn, held bool, err error) {
	if cs.Status == protocol.ChatStatusSuspended {
		return nil, false, h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{
			Kind:      protocol.ErrKindOther,
			Message:   "This chat is suspended: its agent is frozen. Resume it to continue.",
			Retryable: true,
		})
	}
	if cs.Status == protocol.ChatStatusReleased {
		e := protocol.AgentChatError{
			Kind:      protocol.ErrKindOther,
			Message:   "This session was released from Syre so another client can open it. Re-adopt it to send messages here.",
			Retryable: false,
		}
		h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventError, Error: &e}, hubchat.EmitOpts{
			Update: func(s *store.ChatSession) { s.Status = protocol.ChatStatusReleased },
		})
		return nil, false, errors.New(e.Message)
	}
	// A chat moving to another machine takes no turn until it is there.
	if h.sessionMoves.Switching(cs.ID) {
		return nil, false, h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "This chat is moving to another machine; send again once it is there.", Retryable: true})
	}
	// A machine updating Syre takes no new turns: the prompt waits for it (internal/fleetupdate).
	if h.updates.Hold(ctx, cs, req) {
		return nil, true, nil
	}
	wc = h.workerConnFor(cs.WorkerID)
	if wc == nil {
		return nil, false, h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{
			Kind:      protocol.ErrKindOther,
			Message:   fmt.Sprintf("Worker %s is not connected. Start syred there or move this chat to another worker.", h.workerLabel(ctx, cs.WorkerID)),
			Retryable: true,
		})
	}
	return wc, false, nil
}

// admitChatTurn lets the machine policy decide a chat that isn't running on wc yet,
// since it is new work there. Not an Orchestrator chat (fleet_tools): the control
// plane is never refused for the machine's load or policy.
func (h *Hub) admitChatTurn(ctx context.Context, cs store.ChatSession, wc *workerConn) error {
	if cs.FleetTools || wc.isChatActive(cs.ID) {
		return nil
	}
	// A machine without a row has no policy to apply.
	w, err := h.store.GetWorker(ctx, cs.WorkerID)
	if err == nil {
		return h.admitChatOnMachine(ctx, cs, w)
	}
	return nil
}

// admitChatOnMachine refuses the chat's turn when machine w's policy refuses new
// work, and counts the override that let it through.
func (h *Hub) admitChatOnMachine(ctx context.Context, cs store.ChatSession, w store.Worker) error {
	work := protocol.WorkChat
	if cs.IssueID != "" {
		work = protocol.WorkIssue
	}
	// The sessions it hosts besides this chat itself (already stored, and
	// admitted by the placement gate when placement started it).
	hosted := h.slotHolders(ctx)[w.ID]
	delete(hosted, cs.TaskID)
	delete(hosted, cs.ID)
	automatic := work == protocol.WorkIssue || cause.IsAutomatic(cause.From(ctx))
	v, by := h.policyViolation(ctx, w, work, len(hosted), chatSubject(cs.ID), automatic)
	if v != nil {
		return h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: fmt.Sprintf("%s: %s", w.Name, v.Message), Retryable: true})
	}
	if by != nil && cs.IssueID == "" { // an issue run's use is counted when it is scheduled
		h.useOverride(ctx, *by)
	}
	return nil
}

// checkChatAccount refuses a send on a signed-out account or an agent without chat
// support, and returns the rate-limit warning to show when the account's usage
// window is exhausted.
func (h *Hub) checkChatAccount(ctx context.Context, cs store.ChatSession) (*protocol.AgentChatEvent, error) {
	a, ok := h.lookupAccount(ctx, cs.WorkerID, cs.Agent, cs.AccountID)
	if !ok {
		return nil, nil
	}
	if a.Auth.State == protocol.AuthLoggedOut {
		label := a.Label
		if label == "" {
			label = a.ID
		}
		return nil, h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{
			Kind:    protocol.ErrKindAuth,
			Message: fmt.Sprintf("%s is signed out: sign it in again from the footer or Agents.", label),
		})
	}
	if !a.ChatSupported {
		return nil, h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: fmt.Sprintf("%s does not support chat (no structured headless protocol).", a.Label)})
	}
	// An exhausted usage window is only a warning: the window may have reset
	// early, so the prompt is still forwarded.
	if u, ok := a.ExhaustedWindow(time.Now()); ok {
		return &protocol.AgentChatEvent{Kind: protocol.EventRateLimit, RateLimit: &u, Text: exhaustedWarning(a, u)}, nil
	}
	return nil, nil
}

// openChatTurn starts the turn: it builds and sends the chat's open message, marks
// the turn running on the chat's runtime and the chat active on wc, and begins a
// direct issue chat's turn. It returns the open message and the turn's id.
func (h *Hub) openChatTurn(ctx context.Context, cs store.ChatSession, wc *workerConn, req hubchat.SendRequest) (protocol.AgentChatOpen, string, error) {
	open, err := h.buildChatOpen(ctx, cs)
	if err != nil {
		// No usable subscription (none for the agent, disabled, signed out): say so in the chat.
		h.hubError(ctx, cs.ID, protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: err.Error(), Retryable: true})
		return open, "", err
	}
	turnID := ids.UUID()
	if id := strings.TrimSpace(req.TurnID); validClientTurnID(id) {
		turnID = id
	}
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	rt.turnID = turnID
	rt.turnActive = true
	rt.mu.Unlock()
	if !h.sendWorkerJSON(wc, protocol.MsgAgentChatOpen, open) {
		return open, "", h.refuseChatSend(ctx, cs.ID, protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "The worker's send queue is full; try again.", Retryable: true})
	}
	// Mark the chat active on wc before setting ChatStatusWorking so a concurrent
	// finishReplay -> failInterruptedChats on wc never misclassifies this new turn as
	// interrupted by a prior disconnect.
	wc.markChatActive(cs.ID)
	// A turn in a chat the user started on an issue runs its session (or a new one).
	h.beginDirectChatTurn(ctx, cs)
	return open, turnID, nil
}

// chatPromptText is the prompt the agent gets: the user's content after what it
// should hear first (what an update cut off, the fleet-event note, answers to
// questions it stopped waiting for, a fork's history), each also shown in the chat
// as a Syre note. events is the fleet-event note the prompt carries.
func (h *Hub) chatPromptText(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest, turnID string, told *eventNote) (text string, events *eventNote) {
	// pulse is the board pulse note carries (nil: a plain note).
	prepend := func(note string, pulse *protocol.BoardPulse) {
		h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: turnID, Text: note, Pulse: pulse}, hubchat.EmitOpts{})
		text = note + "\n\n" + text
	}
	// Tell the agent what the user (or Syre) did since its last turn that concerns it.
	text = req.Content
	// What an update cut off, when the chat did not resume on its own (internal/fleetupdate).
	if note := h.updates.TakeNote(ctx, cs.ID); note != "" {
		prepend(note, nil)
	}
	events = told
	if events == nil {
		n := h.prepareNote(ctx, cs.ID)
		events = &n
		if n.text != "" {
			prepend(n.text, n.pulse)
		}
	}
	// Answers to questions the agent stopped waiting for go with its next prompt.
	if cs.QuestionID == "" && !strings.HasPrefix(req.Content, hubchat.NotePrefix+" Answer to your earlier question") && !strings.HasPrefix(req.Content, hubchat.NotePrefix+" Correction to your question") {
		if note := h.questions.TakeAnswerNotes(ctx, cs.ID); note != "" {
			prepend(note, nil)
		}
	}
	// A forked chat's first prompt carries the conversation it was forked from.
	if history := h.forkPreamble(ctx, cs.ID); history != "" {
		prepend(history, nil)
	}
	return text, events
}

// handleChatSend routes chat.send by the session's backend. Agent sessions go to
// their worker; API-backend (and unknown, auto-created) sessions run the API-key
// orchestrator.
func (h *Hub) handleChatSend(ctx context.Context, c *browserClient, env protocol.Envelope) {
	p, err := protocol.DecodePayload[hubchat.SendRequest](env)
	if err != nil || p.SessionID == "" || (strings.TrimSpace(p.Content) == "" && len(p.Attachments) == 0) {
		return
	}
	h.subscribeChat(c, p.SessionID)
	if cs, err := h.store.GetChatSession(ctx, p.SessionID); err == nil && cs.Backend == store.ChatBackendAgent {
		// What the user can act on is in the chat already (hubError); the rest is logged.
		h.warnOnErr(h.sendAgentChat(audit.WithActor(ctx, c.user, audit.SourceWS), cs, p), "chat message not sent", "chat_id", cs.ID)
		return
	}
	h.mu.RLock()
	orch := h.orch
	h.mu.RUnlock()
	if orch == nil {
		h.sendBrowserJSON(c, protocol.MsgChatError, protocol.ChatErrorPayload{
			SessionID: p.SessionID,
			Error:     "orchestrator service not initialized",
		})
		return
	}
	h.startChatTurn(c, orch, protocol.ChatSendPayload{SessionID: p.SessionID, Content: p.Content})
}

// respondChat answers an elicitation: a hub ask_user question is resolved here;
// anything else is forwarded to the worker.
func (h *Hub) respondChat(ctx context.Context, req chatRespondRequest) error {
	if req.SessionID == "" || req.ElicitationID == "" {
		return errors.New("session_id and elicitation_id are required")
	}
	cs, err := h.store.GetChatSession(ctx, req.SessionID)
	if err != nil {
		return err
	}
	h.recordAudit(ctx, store.AuditEvent{
		Action:   audit.ChatRespond,
		WorkerID: cs.WorkerID,
		Message:  fmt.Sprintf("Answered an agent request in chat %s", cs.ID),
		MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID, "option_id": req.OptionID}),
	})
	// Questions (ask_user and the agent's own prompts) are answered through the question,
	// which records the answer and delivers it.
	if qid := h.questions.ForChatElicitation(ctx, cs.ID, req.ElicitationID); qid != "" {
		_, err := h.questions.Answer(ctx, qid, question.AnswerInput{OptionID: req.OptionID, Text: req.Text})
		return err
	}
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	ask := rt.asks[req.ElicitationID]
	if ask != nil {
		delete(rt.asks, req.ElicitationID)
	}
	rt.mu.Unlock()
	if ask != nil {
		ask.Answer <- question.AskAnswer{OptionID: req.OptionID, Text: req.Text}
		return nil
	}
	wc := h.workerConnFor(cs.WorkerID)
	if wc == nil {
		return fmt.Errorf("worker %s is not connected", h.workerLabel(ctx, cs.WorkerID))
	}
	if !h.sendWorkerJSON(wc, protocol.MsgAgentChatRespond, protocol.AgentChatRespond{
		ChatID: cs.ID, ElicitationID: req.ElicitationID, OptionID: req.OptionID, Text: req.Text,
	}) {
		return errors.New("worker send queue full")
	}
	return nil
}

// resolveAsks ends every pending ask_user / request_user_action call of a chat without
// an answer. With cancel (the user stopped the turn, the chat was deleted) its pending
// questions are cancelled; otherwise (the engine restarts) they stay open and their
// answers are delivered as notes.
func (h *Hub) resolveAsks(chatID, reason string, cancel bool) {
	h.mu.RLock()
	rt := h.agentChats[chatID]
	h.mu.RUnlock()
	if rt != nil {
		rt.mu.Lock()
		asks := rt.asks
		rt.asks = make(map[string]*question.PendingAsk)
		rt.mu.Unlock()
		for _, a := range asks {
			if a.QuestionID != "" && !cancel {
				a.Answer <- question.AskAnswer{Reason: question.AskAbandoned}
				continue
			}
			a.Answer <- question.AskAnswer{Reason: question.AskCanceled, Text: reason}
		}
	}
	h.questions.EndChatQuestions(context.WithoutCancel(h.ctx), chatID, cancel, reason)
}

// ChatSettingsPatch is a partial agent chat settings change (REST PATCH and chat.control).
type ChatSettingsPatch struct {
	Title        *string                `json:"title,omitzero"`
	ProjectID    *string                `json:"project_id,omitzero"`
	WorkerID     *string                `json:"worker_id,omitzero"`
	Agent        *string                `json:"agent,omitzero"`
	AccountID    *string                `json:"account_id,omitzero"`
	Model        *string                `json:"model,omitzero"`
	Effort       *string                `json:"effort,omitzero"`
	ApprovalMode *protocol.ApprovalMode `json:"approval_mode,omitzero"`
	Cwd          *string                `json:"cwd,omitzero"`
	FleetTools   *bool                  `json:"fleet_tools,omitzero"`
}

func (p ChatSettingsPatch) empty() bool {
	return p.Title == nil && p.ProjectID == nil && p.WorkerID == nil && p.Agent == nil && p.AccountID == nil && p.Model == nil &&
		p.Effort == nil && p.ApprovalMode == nil && p.Cwd == nil && p.FleetTools == nil
}

var (
	errEmptyTitle     = errors.New("title must not be empty")
	errInvalidProject = errors.New("invalid project")
)

// resolveChatProjectID resolves a chat's project_id using the precedence:
//  1. explicit project ref (UUID, SID, or case-insensitive name; error if not found)
//  2. inherited from issue_id -> task_id -> parentChatID
//  3. unambiguous repo ref or (workerID, cwd) checkout match
//  4. built-in Ad-hoc project (store.DefaultProjectID)
func (h *Hub) resolveChatProjectID(ctx context.Context, explicitRef, issueID, taskID, parentChatID, repoRef, workerID, cwd string) (string, error) {
	if ref := strings.TrimSpace(explicitRef); ref != "" {
		p, err := h.resolveProject(ctx, ref)
		if err != nil {
			return "", err
		}
		return p.ID, nil
	}
	if issueID != "" {
		if tk, err := h.store.GetIssue(ctx, issueID); err == nil && tk.ProjectID != "" {
			return tk.ProjectID, nil
		}
	}
	if taskID != "" {
		if t, err := h.store.GetTask(ctx, taskID); err == nil && t.ProjectID != "" {
			return t.ProjectID, nil
		}
	}
	if parentChatID != "" {
		if p, err := h.store.GetChatSession(ctx, parentChatID); err == nil && p.ProjectID != "" {
			return p.ProjectID, nil
		}
	}
	if ref := strings.TrimSpace(repoRef); ref != "" {
		if id, err := h.store.ResolveID(ctx, ids.Repo, ref); err == nil {
			if r, err := h.store.GetRepo(ctx, id); err == nil {
				if pid, ok := r.UnambiguousProjectID(); ok {
					return pid, nil
				}
				return store.DefaultProjectID, nil
			}
		}
		if r, err := h.store.GetRepo(ctx, ref); err == nil {
			if pid, ok := r.UnambiguousProjectID(); ok {
				return pid, nil
			}
			return store.DefaultProjectID, nil
		}
		if repos, err := h.store.ListRepos(ctx, ""); err == nil {
			matched := map[string]struct{}{}
			for _, r := range repos {
				if strings.EqualFold(r.Name, ref) {
					for _, pid := range r.NonDefaultProjectIDs() {
						matched[pid] = struct{}{}
					}
				}
			}
			if len(matched) == 1 {
				for pid := range matched {
					return pid, nil
				}
			}
		}
	}
	if workerID != "" && strings.TrimSpace(cwd) != "" && strings.TrimSpace(cwd) != "~" {
		if pid, ok := h.unambiguousProjectForPath(ctx, workerID, cwd); ok {
			return pid, nil
		}
	}
	return store.DefaultProjectID, nil
}

// updateChatSettings applies a settings patch: live settings (model, effort,
// approval mode) are pushed to the engine with agent.chat.control; changing the
// worker, agent, account, cwd or fleet tools closes the engine so the next
// message reopens it (a different account or agent cannot resume the old
// session, so its agent_session_id is cleared). Model, approval mode and
// account changes are audited.
func (h *Hub) updateChatSettings(ctx context.Context, chatID string, p ChatSettingsPatch) (store.ChatSession, error) {
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		rt.mu.Unlock()
		return cs, err
	}
	old := cs
	targetChanged, err := h.applyChatPatch(ctx, &cs, p)
	if err != nil {
		rt.mu.Unlock()
		return cs, err
	}
	restart := targetChanged || cs.Cwd != old.Cwd || cs.FleetTools != old.FleetTools
	if restart {
		cs.AgentSessionID = ""
		rt.turnActive = false
		rt.turnID = ""
		if cs.Status == protocol.ChatStatusWorking || cs.Status == protocol.ChatStatusAwaitingDecision {
			cs.Status = protocol.ChatStatusIdle
		}
		rt.mcp = nil
	}
	if cs != old {
		if err := h.store.UpdateChatSession(ctx, cs); err != nil {
			rt.mu.Unlock()
			return old, err
		}
	}
	rt.mu.Unlock()

	if cs.Backend != store.ChatBackendAgent {
		return cs, nil
	}
	h.auditChatChanges(ctx, old, cs)
	if restart {
		h.resolveAsks(cs.ID, "the chat's settings changed", false)
		if wc := h.workerConnFor(old.WorkerID); wc != nil {
			h.sendWorkerJSON(wc, protocol.MsgAgentChatClose, protocol.AgentChatClose{ChatID: cs.ID})
		}
		return cs, nil
	}
	h.pushChatControl(old, cs)
	return cs, nil
}

// applyChatPatch applies the patch's fields to cs; true when the chat's target (worker,
// agent or account) changed, in which case an agent chat takes the new target's
// defaults for what the patch leaves unnamed. The error is an empty title or an
// unknown project.
func (h *Hub) applyChatPatch(ctx context.Context, cs *store.ChatSession, p ChatSettingsPatch) (bool, error) {
	old := *cs
	trim := func(v *string) string { return strings.TrimSpace(*v) }
	if p.Title != nil {
		if trim(p.Title) == "" {
			return false, errEmptyTitle
		}
		cs.Title = trim(p.Title)
		cs.TitleSource = store.ChatTitleSourceUser
	}
	if p.ProjectID != nil {
		ref := trim(p.ProjectID)
		if ref == "" {
			cs.ProjectID = store.DefaultProjectID
		} else {
			proj, perr := h.resolveProject(ctx, ref)
			if perr != nil {
				return false, fmt.Errorf("%w: %w", errInvalidProject, perr)
			}
			cs.ProjectID = proj.ID
		}
	}
	if p.WorkerID != nil {
		cs.WorkerID = trim(p.WorkerID)
	}
	if p.Agent != nil {
		cs.Agent = trim(p.Agent)
	}
	if p.AccountID != nil {
		cs.AccountID = trim(p.AccountID)
	}
	if p.Cwd != nil {
		cs.Cwd = trim(p.Cwd)
	}
	if p.FleetTools != nil {
		cs.FleetTools = *p.FleetTools
	}
	targetChanged := cs.WorkerID != old.WorkerID || cs.Agent != old.Agent || cs.AccountID != old.AccountID
	if targetChanged && cs.Backend == store.ChatBackendAgent {
		// New target: take its defaults unless this patch names them.
		if p.Model == nil {
			cs.Model = ""
		}
		if p.Effort == nil {
			cs.Effort = ""
		}
		if p.ApprovalMode == nil {
			cs.ApprovalMode = ""
		}
		if p.Agent == nil && p.AccountID != nil {
			cs.Agent = "" // derive from the account
		}
	}
	if p.Model != nil {
		cs.Model = trim(p.Model)
	}
	if p.Effort != nil {
		cs.Effort = trim(p.Effort)
	}
	if p.ApprovalMode != nil {
		cs.ApprovalMode = protocol.CanonicalApprovalMode(*p.ApprovalMode)
	}
	if targetChanged && cs.Backend == store.ChatBackendAgent {
		h.resolveChatTarget(ctx, cs)
	}
	return targetChanged, nil
}

// pushChatControl pushes the live settings that changed (model, effort, approval mode)
// to the chat's engine with agent.chat.control.
func (h *Hub) pushChatControl(old, cs store.ChatSession) {
	ctl := protocol.AgentChatControl{ChatID: cs.ID}
	if cs.Model != old.Model {
		ctl.Model = cs.Model
	}
	if cs.Effort != old.Effort {
		ctl.Effort = cs.Effort
	}
	if cs.ApprovalMode != old.ApprovalMode {
		ctl.ApprovalMode = cs.ApprovalMode
	}
	if ctl.Model != "" || ctl.Effort != "" || ctl.ApprovalMode != "" {
		if wc := h.workerConnFor(cs.WorkerID); wc != nil {
			h.sendWorkerJSON(wc, protocol.MsgAgentChatControl, ctl)
		}
	}
}

func (h *Hub) auditChatChanges(ctx context.Context, old, cs store.ChatSession) {
	rec := func(action, what, from, to string) {
		h.recordAudit(ctx, store.AuditEvent{
			Action:   action,
			WorkerID: cs.WorkerID,
			Message:  fmt.Sprintf("Changed chat %s %s from %q to %q", cs.ID, what, from, to),
			MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID, "from": from, "to": to}),
		})
	}
	if old.ApprovalMode != cs.ApprovalMode {
		rec(audit.ChatApprovalMode, "approval mode", string(old.ApprovalMode), string(cs.ApprovalMode))
	}
	if old.Model != cs.Model {
		rec(audit.ChatModel, "model", old.Model, cs.Model)
	}
	if old.AccountID != cs.AccountID || old.WorkerID != cs.WorkerID {
		rec(audit.ChatAccount, "account", old.WorkerID+"/"+old.AccountID, cs.WorkerID+"/"+cs.AccountID)
	}
}

// controlChat runs chat.control: cancel and/or live settings.
func (h *Hub) controlChat(ctx context.Context, req chatControlRequest) error {
	cs, err := h.store.GetChatSession(ctx, req.SessionID)
	if err != nil {
		return err
	}
	if cs.Backend != store.ChatBackendAgent {
		return errors.New("chat.control applies to agent chats only")
	}
	if req.Cancel {
		causedBy := cause.From(ctx)
		if cs.Status == protocol.ChatStatusSuspended {
			// A frozen engine can't act on the interrupt: thaw it first.
			if cs, err = h.resumeChat(ctx, cs); err != nil {
				return err
			}
		}
		h.setChatPendingCause(cs.ID, protocol.ChatStatusCanceled, causedBy)
		h.resolveAsks(cs.ID, "the user cancelled the turn", true)
		if wc := h.workerConnFor(cs.WorkerID); wc != nil {
			h.sendWorkerJSON(wc, protocol.MsgAgentChatControl, protocol.AgentChatControl{ChatID: cs.ID, Cancel: true})
		}
		if cs.Status.Busy() {
			h.recordIntervention(ctx, causedBy, "stop_turn", cs.WorkerID, "", cs.ID,
				fmt.Sprintf("%s stopped the running turn of chat %s (%s)", textutil.Capitalize(cause.DescribeActor(causedBy)), cs.SID, cs.Title))
		}
	}
	var p ChatSettingsPatch
	if req.Model != "" {
		p.Model = &req.Model
	}
	if req.Effort != "" {
		p.Effort = &req.Effort
	}
	if req.ApprovalMode != "" {
		p.ApprovalMode = &req.ApprovalMode
	}
	if p.empty() {
		return nil
	}
	_, err = h.updateChatSettings(ctx, cs.ID, p)
	return err
}

// closeChat ends the chat's engine on its worker (the chat can be resumed later).
func (h *Hub) closeChat(ctx context.Context, chatID string) {
	h.resolveAsks(chatID, "the chat was closed", false)
	h.mu.RLock()
	rt := h.agentChats[chatID]
	h.mu.RUnlock()
	if rt != nil {
		rt.mu.Lock()
		rt.turnActive = false
		rt.turnID = ""
		rt.mu.Unlock()
	}
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil || cs.Backend != store.ChatBackendAgent {
		return
	}
	if wc := h.workerConnFor(cs.WorkerID); wc != nil {
		h.sendWorkerJSON(wc, protocol.MsgAgentChatClose, protocol.AgentChatClose{ChatID: chatID})
	}
}

// forgetChat revokes a deleted chat's MCP token and drops its runtime state.
func (h *Hub) forgetChat(chatID, workerID string) {
	h.resolveAsks(chatID, "the chat was deleted", true)
	h.mu.Lock()
	rt := h.agentChats[chatID]
	delete(h.agentChats, chatID)
	wc := h.workers[workerID]
	h.mu.Unlock()
	if rt != nil {
		rt.mu.Lock()
		srv := rt.mcpSrv
		rt.mcpSrv = nil
		rt.mu.Unlock()
		closeMCPServerSessions(srv)
	}
	if wc != nil {
		h.sendWorkerJSON(wc, protocol.MsgAgentChatClose, protocol.AgentChatClose{ChatID: chatID, Forget: true})
	}
}

// deleteChat deletes a chat and everything the hub holds for it: the user's session on
// an issue ends with it, its MCP token and pending ask_user go, and its engine closes.
func (h *Hub) deleteChat(ctx context.Context, cs store.ChatSession) error {
	if err := h.store.DeleteChatSession(ctx, cs.ID); err != nil {
		return err
	}
	h.endDirectChatSession(ctx, cs, protocol.TaskStatusCompleted, "chat deleted")
	h.forgetChat(cs.ID, cs.WorkerID)
	h.publishChatDeleted(ctx, cs)
	h.broadcastFleetUpdate(protocol.FleetKindChatSessionDeleted, cs.ID)
	h.forgetActivity("chat:" + cs.ID)
	if cs.FleetTools {
		h.questions.RedirectDelegations(context.WithoutCancel(ctx), cs.ID)
	}
	return nil
}

// chatUnused reports whether a chat never took a message and holds nothing the user
// made: no conversation, issue, task or title of theirs. Detaching one deletes it.
func chatUnused(cs store.ChatSession) bool {
	return cs.Status == protocol.ChatStatusReady && cs.AgentSessionID == "" && cs.IssueID == "" &&
		cs.TaskID == "" && cs.TitleSource == store.ChatTitleSourceDefault
}

// detachChat is chat.close, sent when the user starts a new session from this one (/clear,
// New chat): the chat leaves the Work Pipeline at once. One that never took a message is
// deleted, so repeated New chat clicks leave no empty chats in history. Any other closes
// its engine and turns dormant: it stays in history and the user's next message there
// revives it (sendAgentChat), but nothing Syre delivers on its own does (chatIdle).
func (h *Hub) detachChat(ctx context.Context, chatID string) error {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return err
	}
	if cs.Backend != store.ChatBackendAgent {
		return fmt.Errorf("chat %s is not an agent chat", chatID)
	}
	if chatUnused(cs) {
		return h.deleteChat(ctx, cs)
	}
	h.closeChat(ctx, chatID)
	if cs.Status == protocol.ChatStatusDormant || cs.Status == protocol.ChatStatusReleased {
		return nil // already out of the Work Pipeline
	}
	h.emitChatEvent(ctx, chatID, protocol.AgentChatEvent{
		Kind:   protocol.EventStatus,
		Status: protocol.ChatStatusDormant,
		Text:   "Detached: a new session started from it. Send a message to continue this one.",
	}, hubchat.EmitOpts{Update: func(s *store.ChatSession) {
		s.Status = protocol.ChatStatusDormant
		s.SuspendedBy, s.SuspendedPrev = "", ""
	}})
	return nil
}

// handleAgentChatBrowserMessage handles chat.respond, chat.control and chat.close.
// Failures are reported to the sender as chat.error.
func (h *Hub) handleAgentChatBrowserMessage(ctx context.Context, c *browserClient, env protocol.Envelope) {
	ctx = audit.WithActor(ctx, c.user, audit.SourceWS)
	var sid string
	var err error
	switch env.Type {
	case msgChatRespond:
		var p chatRespondRequest
		if p, err = protocol.DecodePayload[chatRespondRequest](env); err == nil {
			sid = p.SessionID
			err = h.respondChat(ctx, p)
		}
	case msgChatControl:
		var p chatControlRequest
		if p, err = protocol.DecodePayload[chatControlRequest](env); err == nil {
			sid = p.SessionID
			err = h.controlChat(ctx, p)
		}
	case msgChatClose:
		var p chatCloseRequest
		if p, err = protocol.DecodePayload[chatCloseRequest](env); err == nil {
			sid = p.SessionID
			err = h.detachChat(ctx, p.SessionID)
		}
	}
	if err != nil {
		h.sendBrowserJSON(c, protocol.MsgChatError, protocol.ChatErrorPayload{SessionID: sid, Error: err.Error()})
	}
}

// RefreshAgentCapabilities asks the keeper of accountID (or one worker, or every
// connected worker when both are "") to re-probe what it keeps. It returns the workers
// asked.
func (h *Hub) RefreshAgentCapabilities(workerID, accountID, usage string) ([]string, error) {
	if accountID != "" {
		workerID = h.subscriptions.KeeperOf(accountID)
		if workerID == "" {
			return nil, fmt.Errorf("no connected machine has the CLI for subscription %s", accountID)
		}
	}
	h.mu.RLock()
	targets := map[string]*workerConn{}
	if workerID != "" {
		if wc := h.workers[workerID]; wc != nil {
			targets[workerID] = wc
		}
	} else {
		for id, wc := range h.workers {
			targets[id] = wc
		}
	}
	h.mu.RUnlock()
	if workerID != "" && len(targets) == 0 {
		return nil, fmt.Errorf("worker %s is not connected", workerID)
	}
	ids := make([]string, 0, len(targets))
	for id, wc := range targets {
		if h.sendWorkerJSON(wc, protocol.MsgAgentCapabilitiesRefresh, agentCapabilitiesRefresh{AccountID: accountID, Usage: usage}) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// --- usage windows ----------------------------------------------------------------

func accountExhausted(a protocol.AgentAccount) bool {
	_, ok := a.ExhaustedWindow(time.Now())
	return ok
}

// exhaustedWarning describes an exhausted window for a warning message.
func exhaustedWarning(a protocol.AgentAccount, u protocol.AgentRateLimit) string {
	label := a.Label
	if label == "" {
		label = a.ID
	}
	if u.Window == protocol.RateLimitWindowCredits {
		msg := fmt.Sprintf("%s is out of API credits", label)
		if u.BillingURL != "" {
			msg += " (top up: " + u.BillingURL + ")"
		}
		return msg + "; the request may be rejected"
	}
	msg := fmt.Sprintf("%s has used up its %s usage window", label, u.Window)
	if u.ResetsAt != nil {
		msg += " until " + u.ResetsAt.UTC().Format(time.RFC3339)
	}
	return msg + "; the request may be rejected"
}

// validClientTurnID accepts a client-chosen turn id of reasonable shape (UUID-like).
func validClientTurnID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

const (
	chatPromptTitleMaxRunes = 60
	chatAgentTitleMaxRunes  = 120
)

// chatTitleAcceptsPrompt reports whether the first user prompt should replace cs.Title.
// An Orchestrator chat is titled like any other: it starts as "New session" too.
func chatTitleAcceptsPrompt(cs store.ChatSession) bool {
	if cs.IssueID != "" {
		return false
	}
	return cs.TitleSource == store.ChatTitleSourceDefault ||
		(cs.TitleSource == "" && protocol.IsPlaceholderChatTitle(cs.Title))
}

// chatTitleAcceptsAgent reports whether an agent-suggested EventTitle may update cs.Title.
func chatTitleAcceptsAgent(cs store.ChatSession) bool {
	if cs.IssueID != "" || cs.TitleSource == store.ChatTitleSourceUser {
		return false
	}
	if cs.FleetTools && (cs.TitleSource == "" || strings.EqualFold(strings.TrimSpace(cs.Title), "orchestrator")) {
		return false
	}
	switch cs.TitleSource {
	case store.ChatTitleSourceDefault, store.ChatTitleSourcePrompt, store.ChatTitleSourceAgent:
		return true
	case "":
		return protocol.IsPlaceholderChatTitle(cs.Title)
	}
	return false
}

// firstNonEmptyChatLine returns the first non-empty trimmed line of s with internal
// whitespace collapsed, capped at maxRunes (adding a trailing ellipsis when cut).
func firstNonEmptyChatLine(s string, maxRunes int) string {
	for line := range strings.SplitSeq(s, "\n") {
		clean := textutil.OneLine(line)
		if clean == "" {
			continue
		}
		if maxRunes <= 0 {
			return clean
		}
		return textutil.EllipsizeRunes(clean, maxRunes)

	}
	return ""
}

// attachmentBaseName extracts the filename from either POSIX or Windows paths.
func attachmentBaseName(p string) string {
	s := strings.TrimRight(strings.TrimSpace(p), "/\\")
	if i := strings.LastIndexAny(s, "/\\"); i >= 0 {
		s = s[i+1:]
	}
	if s == "" || s == "." || s == ".." {
		return ""
	}
	return s
}

// chatTitleFromPrompt derives an immediate title from the first user prompt (or its
// first attachment filename when text is empty). Bare /compact commands are skipped.
func chatTitleFromPrompt(content string, attachments []string) string {
	line := firstNonEmptyChatLine(content, chatPromptTitleMaxRunes)
	if line != "" {
		lower := strings.ToLower(line)
		if lower == "/compact" || strings.HasPrefix(lower, "/compact ") {
			return ""
		}
		return line
	}
	for _, a := range attachments {
		if base := attachmentBaseName(a); base != "" {
			return firstNonEmptyChatLine(base, chatPromptTitleMaxRunes)
		}
	}
	return ""
}

// cleanAgentSuggestedTitle normalizes an agent-emitted EventTitle, rejecting placeholders.
func cleanAgentSuggestedTitle(raw string) string {
	title := firstNonEmptyChatLine(raw, chatAgentTitleMaxRunes)
	if protocol.IsPlaceholderChatTitle(title) {
		return ""
	}
	return title
}
