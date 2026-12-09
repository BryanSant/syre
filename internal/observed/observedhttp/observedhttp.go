// Package observedhttp is the REST surface of observed sessions (internal/observed):
//
//	GET    /api/workers/{id}/ports           a machine's listening ports (fresh, or its last list)
//	GET    /api/tasks/{id}/transcript        an observed session's transcript
//	POST   /api/tasks/{id}/adopt             adopt an observed session {mode?: auto | interrupt | when_idle}
//	DELETE /api/tasks/{id}/adopt             cancel an armed "Adopt when idle"
//	GET    /api/observed/adopts              the tasks armed with "Adopt when idle"
//	POST   /api/chats/{id}/release           release a managed chat {force?}
//	GET    /api/chats/{id}/release-hint      a chat's session details and CLI resume hint
//	POST   /api/chats/{id}/readopt           take a released chat back {mode?: auto | interrupt}
//
// {id} is an id or sid. Every route is a person's.
package observedhttp

import (
	"errors"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/observed"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// AdoptObservedRequest asks to adopt an observed task.
type AdoptObservedRequest struct {
	// Mode:
	//   "" / "auto": adopt immediately if exited; otherwise return 409 Conflict with live state.
	//   "interrupt": terminate a live standalone CLI PID immediately and adopt.
	//   "when_idle": arm a background watch until idle+settled (or exited), then adopt.
	Mode string `json:"mode,omitempty"`
}

// ReleaseChatRequest asks to release a managed Agent Chat.
type ReleaseChatRequest struct {
	// Force stops an in-flight turn before releasing. When false, releasing a busy chat
	// returns 409 Conflict so the UI can ask for inline confirmation.
	Force bool `json:"force,omitzero"`
}

// Handler serves the observed session routes.
type Handler struct {
	svc    *observed.Service
	refs   ids.Resolver
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's routes; refs resolves the {id} of each to an id.
func New(svc *observed.Service, refs ids.Resolver) *Handler {
	h := &Handler{svc: svc, refs: refs, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		kind    ids.Kind // the kind {id} names ("": no {id})
		fn      http.HandlerFunc
	}{
		{"GET /api/workers/{id}/ports", ids.Machine, h.getPorts},
		{"GET /api/tasks/{id}/transcript", ids.Task, h.transcript},
		{"POST /api/tasks/{id}/adopt", ids.Task, h.adopt},
		{"DELETE /api/tasks/{id}/adopt", ids.Task, h.cancelPendingAdopt},
		{"GET /api/observed/adopts", "", h.listPendingAdopts},
		{"POST /api/chats/{id}/release", ids.Chat, h.release},
		{"GET /api/chats/{id}/release-hint", ids.Chat, h.releaseHint},
		{"POST /api/chats/{id}/readopt", ids.Chat, h.readopt},
	} {
		fn := rt.fn
		if rt.kind != "" {
			fn = h.byRef(rt.kind, fn)
		}
		h.mux.HandleFunc(rt.pattern, fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: hubapi.Person})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// byRef resolves the {id} path value (an id or sid) of kind to its id before next: an
// ambiguous ref is a 409, and a ref that matches nothing is left for next's own lookup
// to report.
func (h *Handler) byRef(kind ids.Kind, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ref := strings.TrimSpace(r.PathValue("id")); ref != "" {
			id, err := h.refs.ResolveID(r.Context(), kind, ref)
			switch {
			case err == nil:
				r.SetPathValue("id", id)
			case errors.Is(err, store.ErrAmbiguousRef):
				hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			default:
				r.SetPathValue("id", ref) // the handler's own lookup reports it
			}
		}
		next(w, r)
	}
}

// getPorts serves GET /api/workers/{id}/ports.
func (h *Handler) getPorts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, fresh, err := h.svc.Ports(r.Context(), id)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	if p.Ports == nil {
		p.Ports = []protocol.ListeningPort{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{
		"worker_id":    id,
		"ports":        p.Ports,
		"collected_at": p.CollectedAt,
		"fresh":        fresh,
	})
}

// transcript serves GET /api/tasks/{id}/transcript.
func (h *Handler) transcript(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.Transcript(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusOK, res)
	}
}

// adopt serves POST /api/tasks/{id}/adopt.
func (h *Handler) adopt(w http.ResponseWriter, r *http.Request) {
	var body AdoptObservedRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, code, err := h.svc.Adopt(r.Context(), r.PathValue("id"), body.Mode)
	if err != nil {
		if code == 0 {
			code = http.StatusBadRequest
		}
		hubapi.WriteJSON(w, code, map[string]any{"error": err.Error(), "state": res.State})
		return
	}
	hubapi.WriteJSON(w, code, res)
}

// cancelPendingAdopt serves DELETE /api/tasks/{id}/adopt.
func (h *Handler) cancelPendingAdopt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	canceled := h.svc.CancelPendingAdopt(id)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "task_id": id, "canceled": canceled})
}

// listPendingAdopts serves GET /api/observed/adopts.
func (h *Handler) listPendingAdopts(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"task_ids": h.svc.PendingAdopts()})
}

// release serves POST /api/chats/{id}/release.
func (h *Handler) release(w http.ResponseWriter, r *http.Request) {
	var body ReleaseChatRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, code, err := h.svc.Release(r.Context(), r.PathValue("id"), body.Force)
	if err != nil {
		if code == 0 {
			code = http.StatusBadRequest
		}
		hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, code, res)
}

// releaseHint serves GET /api/chats/{id}/release-hint.
func (h *Handler) releaseHint(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.ReleaseHint(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "chat not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// readopt serves POST /api/chats/{id}/readopt.
func (h *Handler) readopt(w http.ResponseWriter, r *http.Request) {
	var body AdoptObservedRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, code, err := h.svc.Readopt(r.Context(), r.PathValue("id"), body.Mode)
	if err != nil {
		if code == 0 {
			code = http.StatusBadRequest
		}
		hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, code, res)
}
