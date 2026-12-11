package controller

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/observed"
	"github.com/BryanSant/syre/internal/observed/observedhttp"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// observedPart is the Hub's handle on observed sessions (internal/observed): transcripts
// being viewed, pending adoptions and the machines' listening ports.
type observedPart struct {
	observed *observed.Service
}

// adoptSettleDelay is how long an armed "Adopt when idle" session must stay idle with
// no active background jobs before stopping/adopting (overridden in tests).
var adoptSettleDelay = observed.DefaultAdoptSettle

// init builds the observed sessions' service and registers its machine messages and its
// disconnect hook: a machine's pending adoptions end with its link.
func (p *observedPart) init(h *Hub) {
	p.observed = observed.New(observed.Deps{
		Store:       h.store,
		Links:       hubLinks{h.dispatch},
		Chats:       observedChats{hubChats{h}},
		Tasks:       observedTasks{h},
		Accounts:    observedAccounts{h},
		Audit:       observedAudit{h},
		Browsers:    observedBrowsers{browserUpdates{h}},
		Background:  hubBackground{h},
		Lifetime:    h.ctx,
		AdoptSettle: func() time.Duration { return adoptSettleDelay },
		OnAdopted: func(ctx context.Context, taskID string, cs store.ChatSession) {
			if h.questions != nil {
				h.questions.TransferObservedToChat(ctx, taskID, cs)
			}
		},
	})
	h.dispatch.Handle(protocol.MsgWorkerPorts, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
		p.observed.OnPorts(ctx, linkOf(wc), env)
	}))
	h.dispatch.Handle(protocol.MsgObservedEvents, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
		p.observed.OnEvents(ctx, linkOf(wc), env)
	}))
	h.dispatch.watchAs(partObserved, "", fleet.Watcher{
		Disconnected: func(_ context.Context, machine string) {
			p.observed.CancelMachineAdopts(machine, "Machine disconnected")
		},
	})
}

// registerObservedRoutes mounts the observed session routes: adopt, release, readopt,
// transcripts and ports.
func (s *Server) registerObservedRoutes() {
	s.mountModule(observedhttp.New(s.hub.observed, s.store))
}

// observedChats is the chat runtime as observed sessions use it: hubChats' Emit and the
// hub's open, target, ask, project and notes-cursor helpers.
type observedChats struct{ hubChats }

// BuildOpen builds the agent.chat.open that starts cs's engine on its machine.
func (c observedChats) BuildOpen(ctx context.Context, cs store.ChatSession) (protocol.AgentChatOpen, error) {
	return c.h.buildChatOpen(ctx, cs)
}

// ResolveTarget fills a new chat's machine, agent, account and model defaults.
func (c observedChats) ResolveTarget(ctx context.Context, cs *store.ChatSession) {
	c.h.resolveChatTarget(ctx, cs)
}

// ResolveAsks ends the chat's pending asks for reason.
func (c observedChats) ResolveAsks(chatID, reason string, cancel bool) {
	c.h.resolveAsks(chatID, reason, cancel)
}

// ProjectOf is the project of a chat adopted from the observed task t: the task's
// issue, the task itself, its repo, or the chat's machine and directory.
func (c observedChats) ProjectOf(ctx context.Context, t store.Task, cs store.ChatSession) (string, error) {
	return c.h.resolveChatProjectID(ctx, "", t.IssueID, t.ID, "", t.RepoID, cs.WorkerID, cs.Cwd)
}

// InitNotesCursor starts a new chat's fleet-notes cursor at now.
func (c observedChats) InitNotesCursor(ctx context.Context, cs *store.ChatSession) {
	c.h.initNotesCursor(ctx, cs)
}

// observedTasks sets a task's status for observed sessions.
type observedTasks struct{ h *Hub }

// SetStatus sets task id's status with summary (no git result, no exit code).
func (t observedTasks) SetStatus(ctx context.Context, id string, status protocol.TaskStatus, summary string, causedBy store.Cause) (store.Task, error) {
	return t.h.setTaskStatus(ctx, id, status, summary, "", nil, causedBy)
}

// observedAccounts looks up a machine's agent accounts for observed sessions.
type observedAccounts struct{ h *Hub }

// Lookup finds the machine's account of agent by id or name.
func (a observedAccounts) Lookup(ctx context.Context, workerID, agent, accountID string) (protocol.AgentAccount, bool) {
	return a.h.lookupAccount(ctx, workerID, agent, accountID)
}

// observedAudit is the hub's audit log with the whole event (its machine and task), as
// observed sessions record adoptions and releases.
type observedAudit struct{ h *Hub }

// Record appends e to the audit log, attributed to the actor in ctx.
func (a observedAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }

// observedBrowsers tells the web app: browserUpdates' fleet.update, and a message of
// its own type.
type observedBrowsers struct{ browserUpdates }

// BroadcastJSON sends every browser a msgType message.
func (b observedBrowsers) BroadcastJSON(msgType string, payload any) {
	b.h.broadcastJSON(msgType, payload)
}
