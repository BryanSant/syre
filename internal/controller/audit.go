package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Audit action names recorded in the fleet-wide audit log (SYR-WP2A5).
const (
	AuditTakeControl    = "task.take_control"
	AuditReleaseControl = "task.release_control"
	AuditSteer          = "task.steer"
	AuditCancel         = "task.cancel"
	AuditGitCommit      = "git.commit"
	AuditWorkerRemove   = "worker.remove"
	AuditSettingsUpdate = "settings.update"
	AuditWakeLockFleet  = "wakelock.fleet"
	AuditWakeLockHost   = "wakelock.host"
	// Agent chat (SYR-TY1XP): settings changes and answers to agent requests.
	AuditChatModel        = "chat.model"
	AuditChatApprovalMode = "chat.approval_mode"
	AuditChatAccount      = "chat.account"
	AuditChatRespond      = "chat.respond"
	// Forge credentials (SYR-QHGWZ): tokens set/deleted and device-flow sign-ins.
	AuditForgeTokenSet    = "forge.token.set"
	AuditForgeTokenDelete = "forge.token.delete"
	AuditForgeDeviceAuth  = "forge.device.auth"
	// xAI management keys for Grok balances (SYR-WKC7A).
	AuditXAIKeySet    = "agent.xai_key.set"
	AuditXAIKeyDelete = "agent.xai_key.delete"
	// Review & delivery (SYR-H50YW).
	AuditTaskReview  = "task.review"
	AuditTaskDeliver = "task.deliver"
	// Issue lease interventions (SYR-DXMYY).
	AuditIssueRequeue = "issue.requeue"
	AuditIssueCancel  = "issue.cancel"
	// Autopilot Play/Pause (SYR-08DMH).
	AuditAutopilotPlay   = "autopilot.play"
	AuditAutopilotPause  = "autopilot.pause"
	AuditAutopilotFinish = "autopilot.finished"
)

// Audit sources: the path an action arrived through.
const (
	auditSourceREST         = "rest"
	auditSourceCLI          = "cli"
	auditSourceWS           = "ws"
	auditSourceMCP          = "mcp"
	auditSourceOrchestrator = "orchestrator"
)

// clientKindHeader optionally labels first-party API clients ("cli", "mcp") so the
// audit log can show the path an action took. It is informational only: the
// recorded user always comes from authentication, never from this header.
const clientKindHeader = "X-Syre-Client"

// auditActor identifies who performed an action and through which path.
type auditActor struct {
	User   string
	Source string
}

type auditActorKey struct{}

// withAuditActor attaches the acting identity to ctx for audit recording.
func withAuditActor(ctx context.Context, user, source string) context.Context {
	return context.WithValue(ctx, auditActorKey{}, auditActor{User: user, Source: source})
}

// withDefaultAuditActor attaches the identity only when ctx carries none yet.
func withDefaultAuditActor(ctx context.Context, user, source string) context.Context {
	if _, ok := ctx.Value(auditActorKey{}).(auditActor); ok {
		return ctx
	}
	return withAuditActor(ctx, user, source)
}

// auditActorFrom returns the identity attached to ctx, or "system" when the
// action was not initiated by an authenticated caller.
func auditActorFrom(ctx context.Context) auditActor {
	if a, ok := ctx.Value(auditActorKey{}).(auditActor); ok && a.User != "" {
		return a
	}
	return auditActor{User: "system"}
}

// restAuditSource maps the optional client-kind header to a known source label.
func restAuditSource(r *http.Request) string {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get(clientKindHeader))) {
	case auditSourceCLI:
		return auditSourceCLI
	case auditSourceMCP:
		return auditSourceMCP
	default:
		return auditSourceREST
	}
}

// recordAudit appends an audit event attributed to the actor in ctx and pushes it
// to browsers as a fleet.update of kind "audit". Failures are logged, never fatal:
// auditing must not block the control action itself.
func (h *Hub) recordAudit(ctx context.Context, e store.AuditEvent) {
	if h == nil || h.store == nil {
		return
	}
	a := auditActorFrom(ctx)
	if e.User == "" {
		e.User = a.User
	}
	if e.Source == "" {
		e.Source = a.Source
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	if e.Cause == nil {
		c := causeFrom(ctx)
		e.Cause = &c
	}
	// Record even if the request context was canceled right after the action.
	id, err := h.store.AppendAudit(context.WithoutCancel(ctx), e)
	if err != nil {
		h.logger.Warn("record audit event failed", "action", e.Action, "err", err)
		return
	}
	e.ID = id
	h.broadcastFleetUpdate(protocol.FleetKindAudit, e)
}

// auditMeta renders a small metadata object as JSON ("" on failure or when empty).
func auditMeta(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m, protocol.JSONOptions, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return string(b)
}

// --- REST ---

// AuditListResponse is the GET /api/audit response. NextCursor, when non-zero, is
// the before_id that fetches the next (older) page.
type AuditListResponse struct {
	Events     []store.AuditEvent `json:"events"`
	NextCursor int64              `json:"next_cursor,omitzero"`
}

const (
	auditDefaultLimit = 100
	auditMaxLimit     = 500
)

// parseAuditTime accepts RFC3339 timestamps or Unix seconds.
func parseAuditTime(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t.UTC(), nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Unix(n, 0).UTC(), nil
	}
	return time.Time{}, errors.New("want RFC3339 or unix seconds")
}

// auditFilterFromQuery parses GET /api/audit query parameters.
func auditFilterFromQuery(q map[string][]string) (store.AuditFilter, error) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
		return ""
	}
	f := store.AuditFilter{
		WorkerID: get("worker_id"),
		TaskID:   get("task_id"),
		User:     get("user"),
		Action:   get("action"),
		Limit:    auditDefaultLimit,
	}
	var err error
	if f.Since, err = parseAuditTime(get("since")); err != nil {
		return f, errors.New("invalid since: " + err.Error())
	}
	if f.Until, err = parseAuditTime(get("until")); err != nil {
		return f, errors.New("invalid until: " + err.Error())
	}
	parseID := func(name string) (int64, error) {
		v := get(name)
		if v == "" {
			return 0, nil
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return 0, errors.New("invalid " + name)
		}
		return n, nil
	}
	// before_id takes the next_cursor of a previous page.
	if f.BeforeID, err = parseID("before_id"); err != nil {
		return f, err
	}
	if f.AfterID, err = parseID("after_id"); err != nil {
		return f, err
	}
	if v := get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return f, errors.New("invalid limit")
		}
		f.Limit = min(n, auditMaxLimit)
	}
	return f, nil
}

// listAudit runs a filtered query and computes the next-page cursor.
func listAudit(ctx context.Context, st store.Store, f store.AuditFilter) (AuditListResponse, error) {
	events, err := st.ListAudit(ctx, f)
	if err != nil {
		return AuditListResponse{}, err
	}
	if events == nil {
		events = []store.AuditEvent{}
	}
	resp := AuditListResponse{Events: events}
	if f.Limit > 0 && len(events) == f.Limit {
		resp.NextCursor = events[len(events)-1].ID
	}
	return resp, nil
}

// handleListAudit serves GET /api/audit.
func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	f, err := auditFilterFromQuery(r.URL.Query())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	resp, err := listAudit(r.Context(), s.store, f)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, resp)
}

// handleTaskControl serves POST /api/tasks/{id}/control {"enabled": bool}: the
// PWA's Take Control (Interactive) toggle. The hub does not gate PTY input on it;
// it is the audit signal that an operator took or released interactive control.
func (s *Server) handleTaskControl(w http.ResponseWriter, r *http.Request) {
	enabled, ok := decodeControl(w, r)
	if !ok {
		return
	}
	t, err := s.store.GetTask(r.Context(), r.PathValue("id"))
	if err != nil {
		writeLookupError(w, err, "task not found")
		return
	}
	s.setControl(w, r, controlTarget{noun: "task", sid: t.SID, agent: t.Agent, workerID: t.WorkerID, taskID: t.ID, parentChatID: t.ParentChatID},
		enabled, map[string]any{"ok": true, "task_id": t.ID, "enabled": enabled})
}

// handleChatControl serves POST /api/chats/{id}/control {"enabled": bool}: the
// PWA's Take Control / Hand back toggle for managed agent chats (SYR-2HEVD).
func (s *Server) handleChatControl(w http.ResponseWriter, r *http.Request) {
	enabled, ok := decodeControl(w, r)
	if !ok {
		return
	}
	cs, err := s.store.GetChatSession(r.Context(), r.PathValue("id"))
	if err != nil {
		writeLookupError(w, err, "chat not found")
		return
	}
	s.setControl(w, r, controlTarget{noun: "chat", sid: cs.SID, agent: cs.Agent, workerID: cs.WorkerID, taskID: cs.TaskID, chatID: cs.ID},
		enabled, map[string]any{"ok": true, "chat_id": cs.ID, "enabled": enabled})
}

// decodeControl reads {"enabled": bool}, which is required.
func decodeControl(w http.ResponseWriter, r *http.Request) (enabled, ok bool) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return false, false
	}
	if body.Enabled == nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "enabled is required"})
		return false, false
	}
	return *body.Enabled, true
}

func writeLookupError(w http.ResponseWriter, err error, notFound string) {
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": notFound})
		return
	}
	hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// controlTarget is the session Take Control / Hand back acts on: a task (chatID "")
// or a managed agent chat.
type controlTarget struct {
	noun, sid, agent         string
	workerID, taskID, chatID string
	// parentChatID: the chat that started a task, told of the intervention.
	parentChatID string
}

// setControl audits taking or handing back control of tgt. Taking it holds the session
// (nothing automatic steers, cancels or closes it while the user drives); handing it
// back releases the hold and the agents are told.
func (s *Server) setControl(w http.ResponseWriter, r *http.Request, tgt controlTarget, enabled bool, resp map[string]any) {
	ctx := r.Context()
	action, msg := AuditReleaseControl, "Released interactive control"
	if enabled {
		action, msg = AuditTakeControl, "Took interactive control"
	}
	ev := store.AuditEvent{Action: action, WorkerID: tgt.workerID, TaskID: tgt.taskID, Message: msg}
	if tgt.chatID != "" {
		ev.MetaJSON = auditMeta(map[string]any{"chat_id": tgt.chatID, "chat_sid": tgt.sid})
	}
	s.hub.recordAudit(ctx, ev)
	cause := causeFrom(ctx)
	where := s.hub.workerLabel(ctx, tgt.workerID)
	told := cmp.Or(tgt.chatID, tgt.parentChatID)
	if enabled {
		defer s.hub.beginDeliveryBatch()()
		s.hub.recordIntervention(ctx, cause, "take_control", tgt.workerID, tgt.taskID, told,
			fmt.Sprintf("%s took control of %s %s (%s) on %s", textutil.Capitalize(describeActor(cause)), tgt.noun, tgt.sid, tgt.agent, where))
		if hd, ok := s.hub.holdAfterIntervention(ctx, cause, holdSpec{scope: store.HoldScopeSession, workerID: tgt.workerID,
			taskID: tgt.taskID, chatID: tgt.chatID, summary: fmt.Sprintf("The user took control of %s %s on %s", tgt.noun, tgt.sid, where)}); ok {
			resp["hold_id"] = hd.ID
			resp["hold_sid"] = hd.SID
		}
	} else {
		s.hub.recordIntervention(ctx, cause, "release_control", tgt.workerID, tgt.taskID, told,
			fmt.Sprintf("%s handed %s %s (%s) on %s back", textutil.Capitalize(describeActor(cause)), tgt.noun, tgt.sid, tgt.agent, where))
		if tgt.chatID != "" {
			s.hub.releaseSessionHolds(ctx, "", tgt.chatID, "handed back by the user")
		}
		if tgt.taskID != "" {
			s.hub.releaseSessionHolds(ctx, tgt.taskID, "", "handed back by the user")
		}
	}
	hubapi.WriteJSON(w, http.StatusOK, resp)
}

// --- MCP ---

// AuditBackend is implemented by MCP backends that can read the audit log.
type AuditBackend interface {
	ListAudit(ctx context.Context, in ListAuditInput) (AuditListResponse, error)
}

// ListAuditInput is the read-only MCP list_audit tool input.
type ListAuditInput struct {
	WorkerID string `json:"worker_id,omitempty" jsonschema:"only events on this worker/host ID"`
	TaskID   string `json:"task_id,omitempty" jsonschema:"only events for this task ID"`
	User     string `json:"user,omitempty" jsonschema:"only events by this user"`
	Action   string `json:"action,omitempty" jsonschema:"only this action, e.g. task.steer, task.cancel, git.commit"`
	Since    string `json:"since,omitempty" jsonschema:"RFC3339 lower time bound"`
	Until    string `json:"until,omitempty" jsonschema:"RFC3339 upper time bound"`
	BeforeID int64  `json:"before_id,omitzero" jsonschema:"page cursor: next_cursor of the previous call"`
	Limit    int    `json:"limit,omitzero" jsonschema:"max events (default 100, max 500)"`
}

func (in ListAuditInput) query() map[string][]string {
	q := map[string][]string{}
	set := func(k, v string) {
		if v != "" {
			q[k] = []string{v}
		}
	}
	set("worker_id", in.WorkerID)
	set("task_id", in.TaskID)
	set("user", in.User)
	set("action", in.Action)
	set("since", in.Since)
	set("until", in.Until)
	if in.BeforeID > 0 {
		set("before_id", strconv.FormatInt(in.BeforeID, 10))
	}
	if in.Limit > 0 {
		set("limit", strconv.Itoa(in.Limit))
	}
	return q
}

// ListAudit implements AuditBackend on the local FleetService.
func (s *FleetService) ListAudit(ctx context.Context, in ListAuditInput) (AuditListResponse, error) {
	in.WorkerID = resolveRef(ctx, s.store, ids.Machine, in.WorkerID)
	in.TaskID = resolveRef(ctx, s.store, ids.Task, in.TaskID)
	f, err := auditFilterFromQuery(in.query())
	if err != nil {
		return AuditListResponse{}, err
	}
	return listAudit(ctx, s.store, f)
}

// registerAuditRoutes registers the audited control routes and the audit log.
func (s *Server) registerAuditRoutes() {
	s.mux.Handle("POST /api/tasks/{id}/control", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskControl)))
	s.mux.Handle("POST /api/chats/{id}/control", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatControl)))
	s.mux.Handle("GET /api/audit", s.requireBrowserAuth(s.handleListAudit))
}
