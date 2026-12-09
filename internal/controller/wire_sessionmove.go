package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/sessionmove"
	"github.com/BryanSant/syre/internal/store"
)

// Session moves (internal/sessionmove): task migrations and chat machine switches, wired
// to the hub.

// sessionMovePart is the Hub's handle on session moves.
type sessionMovePart struct {
	sessionMoves *sessionmove.Service
}

// migrateStopSlack is how long past its grace period a stopping task may take to
// report that it ended (a variable for tests).
var migrateStopSlack = sessionmove.DefaultStopSlack

// init builds the session moves' service. It runs after the subscription part, whose
// Service it takes.
func (p *sessionMovePart) init(h *Hub) {
	p.sessionMoves = sessionmove.New(sessionmove.Deps{
		Store: h.store,
		Snapshots: func() sessionmove.Snapshots {
			if h.mods.snapshots == nil {
				return nil
			}
			return h.mods.snapshots
		},
		Links:         hubLinks{h.dispatch},
		Machines:      sessionMoveMachines{h},
		Accounts:      sessionMoveAccounts{h},
		Subscriptions: h.subscriptions,
		Chats:         sessionMoveChats{h},
		Tasks:         sessionMoveTasks{h},
		Work:          sessionMoveWork{h},
		Updates:       browserUpdates{h},
		Timeline:      hubTimeline{h},
		Audit:         sessionMoveAudit{h},
		Lifetime:      h.ctx,
		StopSlack:     func() time.Duration { return migrateStopSlack },
		Logger:        h.logger,
	})
}

// MigrateTask moves a task (or an issue's latest task) to req.To and starts it there
// (sessionmove.Service.Migrate). The error is sessionmove.ErrMigrateRefused (wrapped)
// when nothing was done.
func (s *FleetService) MigrateTask(ctx context.Context, taskRef string, req sessionmove.MigrateRequest) (sessionmove.MigrateResult, error) {
	t, err := s.migrationTask(ctx, strings.TrimSpace(taskRef))
	if err != nil {
		return sessionmove.MigrateResult{}, fmt.Errorf("task %s: %w", taskRef, err)
	}
	return s.hub.sessionMoves.Migrate(ctx, t, req)
}

// handleMigrateTask is POST /api/tasks/{id}/migrate.
func (s *Server) handleMigrateTask(w http.ResponseWriter, r *http.Request) {
	var req sessionmove.MigrateRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := s.service.MigrateTask(r.Context(), r.PathValue("id"), req)
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
	case errors.Is(err, sessionmove.ErrMigrateRefused):
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "result": res})
	default:
		hubapi.WriteJSON(w, http.StatusOK, res)
	}
}

// handleSwitchChatMachine is POST /api/chats/{id}/switch-machine.
func (s *Server) handleSwitchChatMachine(w http.ResponseWriter, r *http.Request) {
	var req sessionmove.SwitchRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := s.hub.sessionMoves.Switch(r.Context(), r.PathValue("id"), req)
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
	case errors.Is(err, sessionmove.ErrSwitchRefused):
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	case errors.Is(err, sessionmove.ErrSwitchConflict):
		hubapi.WriteJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusOK, res)
	}
}

// registerSessionMoveRoutes registers the session move routes: task migration and chat machine switches.
func (s *Server) registerSessionMoveRoutes() {
	s.mux.Handle("POST /api/tasks/{id}/migrate", s.requireBrowserAuth(s.byRef(ids.Task, s.handleMigrateTask)))
	s.mux.Handle("POST /api/chats/{id}/switch-machine", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleSwitchChatMachine)))
}

// sessionMoveMachines resolves a machine ref for session moves.
type sessionMoveMachines struct{ h *Hub }

// Resolve is the id of the machine ref names ("" none).
func (m sessionMoveMachines) Resolve(ctx context.Context, ref string) string {
	return m.h.resolveMachine(ctx, ref)
}

// sessionMoveAccounts looks up a machine's agent accounts for session moves.
type sessionMoveAccounts struct{ h *Hub }

// Lookup finds the machine's account of agent by id or name.
func (a sessionMoveAccounts) Lookup(ctx context.Context, workerID, agent, accountID string) (protocol.AgentAccount, bool) {
	return a.h.lookupAccount(ctx, workerID, agent, accountID)
}

// sessionMoveChats is the agent chat runtime as session moves use it.
type sessionMoveChats struct{ h *Hub }

// Send sends cs a turn.
func (c sessionMoveChats) Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error {
	return c.h.sendAgentChat(ctx, cs, req)
}

// Emit emits ev into chatID.
func (c sessionMoveChats) Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	return c.h.emitChatEvent(ctx, chatID, ev, o)
}

// Close closes the chat's engine on its machine.
func (c sessionMoveChats) Close(ctx context.Context, chatID string) { c.h.closeChat(ctx, chatID) }

// TurnIdle reports whether the chat's turn has ended.
func (c sessionMoveChats) TurnIdle(cs store.ChatSession) bool { return c.h.chatTurnIdle(cs) }

// Stop cancels the chat's turn with a grace period and closes its engine.
func (c sessionMoveChats) Stop(ctx context.Context, cs store.ChatSession, graceS int, recordEvent bool) (store.ChatSession, error) {
	return c.h.stopChatWithGrace(ctx, cs, graceS, recordEvent)
}

// ResolveTarget fills a new chat's machine, agent, account and model defaults.
func (c sessionMoveChats) ResolveTarget(ctx context.Context, cs *store.ChatSession) {
	c.h.resolveChatTarget(ctx, cs)
}

// InitNotesCursor starts a new chat's fleet-notes cursor at now.
func (c sessionMoveChats) InitNotesCursor(ctx context.Context, cs *store.ChatSession) {
	c.h.initNotesCursor(ctx, cs)
}

// sessionMoveTasks is the task lifecycle as session moves use it.
type sessionMoveTasks struct{ h *Hub }

// SetStatus sets task id's status with summary (no git result, no exit code).
func (t sessionMoveTasks) SetStatus(ctx context.Context, id string, status protocol.TaskStatus, summary string, causedBy store.Cause) (store.Task, error) {
	return t.h.setTaskStatus(ctx, id, status, summary, "", nil, causedBy)
}

// SetPendingCause records the cause of the status the task's machine reports next.
func (t sessionMoveTasks) SetPendingCause(taskID string, status protocol.TaskStatus, c store.Cause) {
	t.h.setPendingCause(taskID, status, c)
}

// CancelWithGrace asks the task's machine to stop it within graceS seconds.
func (t sessionMoveTasks) CancelWithGrace(taskID string, graceS int) bool {
	return t.h.SendCancelWithGrace(taskID, graceS)
}

// Wait delivers the task once it ends; the func stops waiting.
func (t sessionMoveTasks) Wait(taskID string) (<-chan store.Task, func()) {
	return t.h.WaitForTask(taskID)
}

// RecordTransition notes a task's status change on its timeline.
func (t sessionMoveTasks) RecordTransition(ctx context.Context, task store.Task, from protocol.TaskStatus, causedBy store.Cause, detail string) {
	t.h.recordTaskTransition(ctx, task, from, causedBy, detail)
}

// Dispatch dispatches req through the fleet service (which holds nothing but the hub
// and its store), running onCreated once the task row exists.
func (t sessionMoveTasks) Dispatch(ctx context.Context, req fleetapi.DispatchRequest, onCreated func(context.Context, store.Task)) (fleetapi.DispatchResult, error) {
	return NewFleetService(t.h.store, t.h).dispatchTask(ctx, req, onCreated)
}

// sessionMoveWork is the work core as session moves use it.
type sessionMoveWork struct{ h *Hub }

// TaskIsIssue reports whether issueID is a Syre issue.
func (w sessionMoveWork) TaskIsIssue(ctx context.Context, issueID string) bool {
	return w.h.taskIsSyreIssue(ctx, issueID)
}

// IssueBranch is the branch an issue's work goes on.
func (w sessionMoveWork) IssueBranch(ctx context.Context, tk store.Issue) string {
	return w.h.issueBranch(ctx, tk)
}

// LeaseTTL is how long an issue lease lasts without a renewal.
func (w sessionMoveWork) LeaseTTL(ctx context.Context) time.Duration { return w.h.issueLeaseTTL(ctx) }

// AttemptEnded runs what follows an attempt's end.
func (w sessionMoveWork) AttemptEnded(ctx context.Context, issueID, taskID string, n int) {
	w.h.attemptEnded(ctx, issueID, taskID, n)
}

// ApprovalPolicy is the issue's approval policy.
func (w sessionMoveWork) ApprovalPolicy(ctx context.Context, issueID string) string {
	return w.h.issueApprovalPolicy(ctx, issueID)
}

// ApprovalMode is the approval mode an issue chat of agent runs with.
func (sessionMoveWork) ApprovalMode(agent string, sandboxed bool, acct *protocol.AgentAccount) protocol.ApprovalMode {
	return issueApprovalMode(agent, sandboxed, acct)
}

// DirectIssueSession reports whether t is a session started directly on its issue.
func (sessionMoveWork) DirectIssueSession(t store.Task) bool { return isDirectIssueSession(t) }

// StartDirectIssue moves the issue of a direct session to running.
func (w sessionMoveWork) StartDirectIssue(ctx context.Context, taskID, issueID string) error {
	_, err := w.h.startDirectIssue(ctx, taskID, issueID)
	return err
}

// RepoForPath is the repo whose checkout holds path on workerID.
func (w sessionMoveWork) RepoForPath(ctx context.Context, workerID, path string) (store.Repo, bool) {
	return w.h.repoForPath(ctx, workerID, path)
}

// CheckoutPath is workerID's checkout of repo.
func (w sessionMoveWork) CheckoutPath(ctx context.Context, workerID string, repo store.Repo) (string, bool) {
	return w.h.repoCheckoutPath(ctx, workerID, repo)
}

// Hold refuses an automatic migration a hold blocks (migrationHold).
func (w sessionMoveWork) Hold(ctx context.Context, t store.Task, to string) error {
	return w.h.migrationHold(ctx, t, to)
}

// sessionMoveAudit is the hub's audit log with whole rows, as session moves record.
type sessionMoveAudit struct{ h *Hub }

// Record appends e, attributed to the actor in ctx.
func (a sessionMoveAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }
