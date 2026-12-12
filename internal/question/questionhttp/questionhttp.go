// Package questionhttp is the question queue's REST handler (PRD §5.8b):
//
//	GET  /api/questions?status=open|all&chat_id=   the fleet-wide queue (sorted)
//	GET  /api/questions/{id}                       one question with its side conversation
//	GET  /api/questions/{id}/turns                 recent preceding turns of the asking session
//	POST /api/questions/{id}/answer   {option_id?, option_ids?, text?}  option_ids for a question that takes several
//	POST /api/questions/{id}/revert   {option_id?, text?}  revert checkout to decision checkpoint & re-run
//	POST /api/questions/{id}/ask      {text}        "Discuss in a side chat" (side conversation)
//	POST /api/questions/{id}/delegate               "Let the orchestrator decide"
//	POST /api/questions/{id}/accept                 immediately commit a proposed (DelegationDecided) answer
//	POST /api/questions/{id}/hold                   pause the hub-side auto-delivery countdown
//	POST /api/questions/{id}/resume                 resume a held hub-side auto-delivery countdown
//	POST /api/questions/{id}/snooze   {minutes}     (0 = unsnooze)
//	POST /api/questions/{id}/dismiss                dismiss a prose, observed, or abandoned question ("not waiting on me")
//	POST /api/questions/{id}/adopt-reply {option_id?, option_ids?, text?, force_stop?}  adopt an observed session and send the reply
//	                                                (409 with {adopt} while its CLI is live, {error} otherwise)
//	GET  /api/questions/metrics?days=7
//	GET/PUT /api/questions/settings
//
// {id} is a question's id or sid. Live updates reach browsers as fleet.update frames of
// kind "question". The hub mounts every route behind a person's authentication.
package questionhttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Audit is the hub's audit log (the person comes from the request's context).
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Handler serves the question routes.
type Handler struct {
	svc   *question.Service
	refs  ids.Resolver
	audit Audit
	mux   *http.ServeMux
}

var routes = []hubapi.Route{
	{Pattern: "GET /api/questions", Access: hubapi.Person},
	{Pattern: "GET /api/questions/decisions", Access: hubapi.Person},
	{Pattern: "GET /api/questions/metrics", Access: hubapi.Person},
	{Pattern: "GET /api/questions/settings", Access: hubapi.Person},
	{Pattern: "PUT /api/questions/settings", Access: hubapi.Person},
	{Pattern: "GET /api/questions/{id}", Access: hubapi.Person},
	{Pattern: "GET /api/questions/{id}/turns", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/answer", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/revert", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/ask", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/delegate", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/accept", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/hold", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/resume", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/snooze", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/dismiss", Access: hubapi.Person},
	{Pattern: "POST /api/questions/{id}/adopt-reply", Access: hubapi.Person},
}

// New returns the handler of svc's questions; refs resolves a sid in a path or query to
// an id.
func New(svc *question.Service, refs ids.Resolver, a Audit) *Handler {
	h := &Handler{svc: svc, refs: refs, audit: a, mux: http.NewServeMux()}
	for i, fn := range []http.HandlerFunc{
		h.list, h.decisions, h.metrics, h.getSettings, h.putSettings,
		hubapi.ByRef(h.refs, ids.Question, h.get), hubapi.ByRef(h.refs, ids.Question, h.turns), hubapi.ByRef(h.refs, ids.Question, h.answer), hubapi.ByRef(h.refs, ids.Question, h.revert), hubapi.ByRef(h.refs, ids.Question, h.askAbout), hubapi.ByRef(h.refs, ids.Question, h.delegate),
		hubapi.ByRef(h.refs, ids.Question, h.accept), hubapi.ByRef(h.refs, ids.Question, h.hold), hubapi.ByRef(h.refs, ids.Question, h.resume), hubapi.ByRef(h.refs, ids.Question, h.snooze), hubapi.ByRef(h.refs, ids.Question, h.dismiss), hubapi.ByRef(h.refs, ids.Question, h.adoptReply),
	} {
		h.mux.HandleFunc(routes[i].Pattern, fn)
	}
	return h
}

// Routes lists the handler's routes and who may call them.
func (h *Handler) Routes() []hubapi.Route { return routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	chatID := ids.Resolve(r.Context(), h.refs, ids.Chat, strings.TrimSpace(q.Get("chat_id")))
	all := q.Get("status") == "all"
	views, err := h.svc.Queue(r.Context(), all, chatID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"questions": views})
}

func (h *Handler) decisions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days := 30
	if n, err := strconv.Atoi(q.Get("days")); err == nil && n > 0 && n <= 365 {
		days = n
	}
	chatID := ids.Resolve(r.Context(), h.refs, ids.Chat, strings.TrimSpace(q.Get("chat_id")))
	views, err := h.svc.Decisions(r.Context(), days, chatID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"questions": views})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	q, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), h.svc.NewViewContext(), q, true))
}

func (h *Handler) turns(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit"))); err == nil && n > 0 {
		limit = n
	}
	res, err := h.svc.EarlierTurns(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// writeError answers a failed question action: 404 for an unknown question, 409 for one
// that no longer takes the action, 400 otherwise.
func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "question not found"})
	case errors.Is(err, question.ErrClosed), errors.Is(err, question.ErrThreadBusy), errors.Is(err, question.ErrReverted), errors.Is(err, question.ErrObservedNeedsAdopt):
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
}

// respond answers a question action with the question as it is now (q when it cannot be
// read again), or the action's error.
func (h *Handler) respond(w http.ResponseWriter, r *http.Request, q store.Question, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	cur, gerr := h.svc.Get(r.Context(), q.ID)
	if gerr != nil {
		cur = q
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), h.svc.NewViewContext(), cur, true))
}

func (h *Handler) answer(w http.ResponseWriter, r *http.Request) {
	var body question.AnswerInput
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	q, err := h.svc.Answer(r.Context(), r.PathValue("id"), body)
	if err == nil {
		h.audit.Record(r.Context(), store.AuditEvent{Action: "question.answer", WorkerID: q.WorkerID,
			Message:  fmt.Sprintf("Answered question %s", q.SID),
			MetaJSON: audit.Meta(map[string]any{"question_id": q.ID, "option_id": body.OptionID})})
	}
	h.respond(w, r, q, err)
}

func (h *Handler) revert(w http.ResponseWriter, r *http.Request) {
	var body question.AnswerInput
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	q, err := h.svc.Revert(r.Context(), r.PathValue("id"), body)
	if err == nil {
		h.audit.Record(r.Context(), store.AuditEvent{Action: "question.revert", WorkerID: q.WorkerID,
			Message:  fmt.Sprintf("Reverted checkout to checkpoint %s and re-ran question %s", q.CheckpointRef, q.SID),
			MetaJSON: audit.Meta(map[string]any{"question_id": q.ID, "option_id": body.OptionID, "checkpoint_ref": q.CheckpointRef, "checkpoint_sha": q.CheckpointSHA})})
	}
	h.respond(w, r, q, err)
}

func (h *Handler) askAbout(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	q, err := h.svc.AskAbout(r.Context(), r.PathValue("id"), body.Text)
	h.respond(w, r, q, err)
}

func (h *Handler) delegate(w http.ResponseWriter, r *http.Request) {
	q, err := h.svc.Delegate(r.Context(), r.PathValue("id"), false)
	if err == nil {
		h.audit.Record(r.Context(), store.AuditEvent{Action: "question.delegate", WorkerID: q.WorkerID,
			Message: fmt.Sprintf("Delegated question %s to the orchestrator", q.SID), MetaJSON: audit.Meta(map[string]any{"question_id": q.ID})})
	}
	h.respond(w, r, q, err)
}

func (h *Handler) accept(w http.ResponseWriter, r *http.Request) {
	q, err := h.svc.AcceptDelegation(r.Context(), r.PathValue("id"))
	if err == nil {
		var optID, src string
		if q.Answer != nil {
			optID = q.Answer.OptionID
		}
		if q.Delegation != nil {
			src = q.Delegation.Source
		}
		h.audit.Record(r.Context(), store.AuditEvent{Action: "question.accept", WorkerID: q.WorkerID,
			Message:  fmt.Sprintf("Accepted proposed answer for question %s", q.SID),
			MetaJSON: audit.Meta(map[string]any{"question_id": q.ID, "option_id": optID, "source": src})})
	}
	h.respond(w, r, q, err)
}

func (h *Handler) hold(w http.ResponseWriter, r *http.Request) {
	q, err := h.svc.Hold(r.Context(), r.PathValue("id"))
	if err == nil {
		h.audit.Record(r.Context(), store.AuditEvent{Action: "question.hold", WorkerID: q.WorkerID,
			Message: fmt.Sprintf("Held countdown for question %s", q.SID), MetaJSON: audit.Meta(map[string]any{"question_id": q.ID})})
	}
	h.respond(w, r, q, err)
}

func (h *Handler) resume(w http.ResponseWriter, r *http.Request) {
	q, err := h.svc.Resume(r.Context(), r.PathValue("id"))
	if err == nil {
		h.audit.Record(r.Context(), store.AuditEvent{Action: "question.resume", WorkerID: q.WorkerID,
			Message: fmt.Sprintf("Resumed countdown for question %s", q.SID), MetaJSON: audit.Meta(map[string]any{"question_id": q.ID})})
	}
	h.respond(w, r, q, err)
}

func (h *Handler) snooze(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Minutes int `json:"minutes"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if body.Minutes < 0 || body.Minutes > 7*24*60 {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "minutes must be between 0 and 10080"})
		return
	}
	q, err := h.svc.Snooze(r.Context(), r.PathValue("id"), time.Duration(body.Minutes)*time.Minute)
	h.respond(w, r, q, err)
}

func (h *Handler) dismiss(w http.ResponseWriter, r *http.Request) {
	q, err := h.svc.Dismiss(r.Context(), r.PathValue("id"))
	if err == nil {
		msg := fmt.Sprintf("Dismissed prose question %s", q.SID)
		switch {
		case q.Source == store.QuestionSourceObserved:
			msg = fmt.Sprintf("Dismissed observed prompt %s", q.SID)
		case q.Source != store.QuestionSourceProse:
			msg = fmt.Sprintf("Dismissed abandoned question %s", q.SID)
		}
		h.audit.Record(r.Context(), store.AuditEvent{
			Action:   "question.dismiss",
			WorkerID: q.WorkerID,
			Message:  msg,
			MetaJSON: audit.Meta(map[string]any{"question_id": q.ID, "source": q.Source, "abandoned": q.Abandoned, "category": q.Category, "prompt": textutil.Clip(q.Prompt, 240)}),
		})
	}
	h.respond(w, r, q, err)
}

func (h *Handler) adoptReply(w http.ResponseWriter, r *http.Request) {
	var body question.AdoptReplyInput
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, code, err := h.svc.AdoptAndReply(r.Context(), r.PathValue("id"), body)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, err)
		return
	case err != nil:
		hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
		return
	case res.Question == nil:
		// The session is live: the adoption's conflict, for the card to offer stopping it.
		hubapi.WriteJSON(w, code, res)
		return
	}
	h.audit.Record(r.Context(), store.AuditEvent{
		Action:   "question.adopt_reply",
		WorkerID: res.Question.WorkerID,
		Message:  fmt.Sprintf("Adopted observed session into %s and answered %s", res.Adopt.ChatSID, res.Question.SID),
		MetaJSON: audit.Meta(map[string]any{"question_id": res.Question.ID, "chat_sid": res.Adopt.ChatSID}),
	})
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, h.svc.Settings(r.Context()))
}

// settingsPutRequest is PUT /api/questions/settings: a field left out keeps its value.
type settingsPutRequest struct {
	AutonomyLevel                string            `json:"autonomy_level"`
	AnswerSource                 string            `json:"answer_source"`
	CategoryRoutes               map[string]string `json:"category_routes"`
	AutoDelegate                 []string          `json:"auto_delegate"`
	DelegationGraceSeconds       *int              `json:"delegation_grace_seconds"`
	AutoPermissionTimeoutSeconds *int              `json:"auto_permission_timeout_seconds"`
	// NotReversibleTimeout is one of unlimited, 1h, 30m, 15m, 10m, 5m, 1m; AutopilotLoopCap
	// is 1 to 50.
	NotReversibleTimeout question.NotReversibleTimeout `json:"not_reversible_timeout"`
	AutopilotLoopCap     *int                          `json:"autopilot_loop_cap"`
	// ProseClassifier left out keeps the classifier's agent as it is; given, it is saved
	// with ProseClassifierAgent (the agent of named_agent, empty otherwise).
	ProseClassifier      question.ProseClassifierMode `json:"prose_classifier"`
	ProseClassifierAgent string                       `json:"prose_classifier_agent"`
}

func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	var raw settingsPutRequest
	if !hubapi.DecodeJSON(w, r, &raw) {
		return
	}
	cur := h.svc.Settings(r.Context())
	body := question.Settings{
		AutonomyLevel:        raw.AutonomyLevel,
		AnswerSource:         raw.AnswerSource,
		CategoryRoutes:       raw.CategoryRoutes,
		AutoDelegate:         raw.AutoDelegate,
		NotReversibleTimeout: raw.NotReversibleTimeout,

		ProseClassifier:      raw.ProseClassifier,
		ProseClassifierAgent: raw.ProseClassifierAgent,
	}
	if raw.AutopilotLoopCap != nil {
		// Checked here: to SaveSettings a zero is a field left out.
		if !question.ValidAutopilotLoopCap(*raw.AutopilotLoopCap) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("autopilot_loop_cap must be between %d and %d", question.MinAutopilotLoopCap, question.MaxAutopilotLoopCap)})
			return
		}
		body.AutopilotLoopCap = *raw.AutopilotLoopCap
	}
	if raw.DelegationGraceSeconds != nil {
		body.DelegationGraceSeconds = *raw.DelegationGraceSeconds
	} else {
		body.DelegationGraceSeconds = cur.DelegationGraceSeconds
	}
	if raw.AutoPermissionTimeoutSeconds != nil {
		body.AutoPermissionTimeoutSeconds = *raw.AutoPermissionTimeoutSeconds
	} else {
		body.AutoPermissionTimeoutSeconds = cur.AutoPermissionTimeoutSeconds
	}
	out, err := h.svc.SaveSettings(r.Context(), body)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) metrics(w http.ResponseWriter, r *http.Request) {
	days := 7
	if n, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && n > 0 && n <= 365 {
		days = n
	}
	m, err := h.svc.Metrics(r.Context(), days)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, m)
}
