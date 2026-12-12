package controller

import (
	"context"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/oneshot"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/question/questionhttp"
	"github.com/BryanSant/syre/internal/store"
)

// The adapters that bridge internal/question to the hub's other clusters.

// newQuestionService builds h's question queue.
func newQuestionService(h *Hub) *question.Service {
	return question.New(question.Deps{
		Store:         h.store,
		Links:         hubLinks{h.dispatch},
		Chats:         questionChats{h},
		Timeline:      hubTimeline{h},
		Updates:       browserUpdates{h},
		Activity:      questionActivity{h},
		Accounts:      questionAccounts{h},
		Work:          questionWork{h},
		Orchestrators: questionOrchestrators{h},
		Background:    hubBackground{h},
		Observed:      questionObserved{h},
		OneShot:       questionOneShot{h},
		Lifetime:      h.ctx,
		AskTimeout:    h.askTimeout,
		KaShow:        h.kaShow,
		GHPRView:      h.ghPRView,
		Logger:        h.logger,
	})
}

// registerQuestionRoutes mounts questionhttp (every route a person's).
func (s *Server) registerQuestionRoutes() {
	s.mountModule(questionhttp.New(s.hub.questions, s.store, questionAudit{s.hub}))
}

// questionChats is the agent chat runtime as the question queue uses it.
type questionChats struct{ h *Hub }

// Send sends cs a turn.
func (c questionChats) Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error {
	return c.h.sendAgentChat(ctx, cs, req)
}

// Emit emits ev into chatID.
func (c questionChats) Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	return c.h.emitChatEvent(ctx, chatID, ev, o)
}

// TurnIdle reports whether cs's engine turn is idle.
func (c questionChats) TurnIdle(cs store.ChatSession) bool { return c.h.chatTurnIdle(cs) }

// ResolveTarget fills the machine, agent and account a new chat runs on.
func (c questionChats) ResolveTarget(ctx context.Context, cs *store.ChatSession) {
	c.h.resolveChatTarget(ctx, cs)
}

// RecordTransition records cs's status change in the timeline.
func (c questionChats) RecordTransition(ctx context.Context, cs store.ChatSession, from protocol.ChatStatus, causedBy store.Cause) {
	c.h.recordChatTransition(ctx, cs, from, causedBy)
}

// Runtime is chatID's in-memory runtime.
func (c questionChats) Runtime(chatID string) question.Runtime {
	return questionRuntime{c.h.chatRT(chatID)}
}

// Forget drops a deleted chat's runtime and closes its MCP server's sessions.
func (c questionChats) Forget(chatID string) {
	c.h.mu.Lock()
	rt := c.h.agentChats[chatID]
	delete(c.h.agentChats, chatID)
	c.h.mu.Unlock()
	if rt != nil {
		rt.mu.Lock()
		srv := rt.mcpSrv
		rt.mcpSrv = nil
		rt.mu.Unlock()
		closeMCPServerSessions(srv)
	}
}

// questionOneShot runs the question queue's one-shot model turns (the prose-question
// classifier) as ephemeral agent chats.
type questionOneShot struct{ h *Hub }

// Run runs one turn on an account of t's agent, the preferred machine and account
// first, with the account's cheapest model at its lowest effort.
func (o questionOneShot) Run(ctx context.Context, t question.ClassifierTarget, system, user string) (oneshot.Result, error) {
	workerID, acct, ok := o.h.resolveOneShotTarget(ctx, oneShotTarget{Agent: t.Agent, WorkerID: t.WorkerID, AccountID: t.AccountID})
	if !ok {
		return oneshot.Result{}, oneshot.ErrUnavailable
	}
	return o.h.runOneShotTurn(ctx, workerID, acct, system, user)
}

// questionRuntime is one chat's runtime.
type questionRuntime struct{ rt *agentChatRT }

// Locked runs fn holding the chat's lock.
func (r questionRuntime) Locked(fn func(st question.RuntimeState)) {
	r.rt.mu.Lock()
	defer r.rt.mu.Unlock()
	fn(question.RuntimeState{Asks: r.rt.asks, Busy: r.rt.turnActive || r.rt.turnID != ""})
}

// questionActivity is the chats' activity.
type questionActivity struct{ h *Hub }

// Set records what a chat is doing and tells browsers.
func (a questionActivity) Set(act protocol.SessionActivity) { a.h.setActivity(act) }

// questionAccounts are the fleet's agent accounts.
type questionAccounts struct{ h *Hub }

// Lookup is the account of agent on workerID.
func (a questionAccounts) Lookup(ctx context.Context, workerID, agent, accountID string) (protocol.AgentAccount, bool) {
	return a.h.lookupAccount(ctx, workerID, agent, accountID)
}

// Fleet lists every account the fleet keeps.
func (a questionAccounts) Fleet(ctx context.Context) []protocol.AgentAccount {
	return a.h.subscriptions.FleetAccounts(ctx)
}

// questionWork is the work core and the Orchestrator's delivery.
type questionWork struct{ h *Hub }

// ChatIssueID is the issue cs works.
func (w questionWork) ChatIssueID(ctx context.Context, cs store.ChatSession) string {
	return w.h.chatIssueID(ctx, cs)
}

// InitNotesCursor starts a new chat's event notes at now.
func (w questionWork) InitNotesCursor(ctx context.Context, cs *store.ChatSession) {
	w.h.initNotesCursor(ctx, cs)
}

// FlushDecompositionChecks runs the decomposition checks deferred while chatID was busy.
func (w questionWork) FlushDecompositionChecks(ctx context.Context, chatID string) {
	w.h.flushDeferredDecompositionChecks(ctx, chatID)
}

// questionOrchestrators are the Orchestrator chats.
type questionOrchestrators struct{ h *Hub }

// Current is the current Orchestrator chat.
func (o questionOrchestrators) Current(ctx context.Context) (store.ChatSession, bool) {
	return o.h.orchestratorChat(ctx)
}

// All lists the Orchestrator chats, most recently active first.
func (o questionOrchestrators) All(ctx context.Context) []store.ChatSession {
	return o.h.orchestratorChats(ctx)
}

// Start creates an Orchestrator chat through the Server (none attached: it cannot).
func (o questionOrchestrators) Start(ctx context.Context) (store.ChatSession, error) {
	if o.h.startOrchestratorChat == nil {
		return store.ChatSession{}, question.ErrNoOrchestratorStarter
	}
	return o.h.startOrchestratorChat(ctx)
}

// questionObserved connects observed-session questions to the hub's task status and
// observed-session adoption service.
type questionObserved struct{ h *Hub }

func (o questionObserved) SetStatus(ctx context.Context, taskID string, status protocol.TaskStatus, summary string, causedBy store.Cause) (store.Task, error) {
	return o.h.setTaskStatus(ctx, taskID, status, summary, "", nil, causedBy)
}

func (o questionObserved) AdoptForReply(ctx context.Context, taskID string, forceStop bool) (question.ObservedAdoptResult, int, error) {
	res, code, err := o.h.observed.AdoptForReply(ctx, taskID, forceStop)
	return question.ObservedAdoptResult{
		OK:         res.OK,
		State:      question.ObservedAdoptState(res.State), // the same wire values
		TaskID:     res.TaskID,
		ChatID:     res.ChatID,
		ChatSID:    res.ChatSID,
		Live:       res.Live,
		PID:        res.PID,
		Status:     res.Status,
		ActiveJobs: res.ActiveJobs,
		LockHeld:   res.LockHeld,
		CanStop:    res.CanStop,
		StoppedPID: res.StoppedPID,
		Reason:     res.Reason,
	}, code, err
}

func (o questionObserved) Transcript(ctx context.Context, taskID string) (protocol.ObservedTranscript, error) {
	return o.h.observed.Transcript(ctx, taskID)
}

// questionAudit is the audit log of the question routes (the worker named per event).
type questionAudit struct{ h *Hub }

// Record appends e attributed to the actor in ctx.
func (a questionAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }
