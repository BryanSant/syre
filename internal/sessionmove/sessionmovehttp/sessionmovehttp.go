// Package sessionmovehttp is the REST surface of session moves (internal/sessionmove):
//
//	POST /api/tasks/{id}/migrate          migrate a task to another machine (sessionmove.MigrateRequest)
//	POST /api/chats/{id}/switch-machine   switch an idle chat's machine (sessionmove.SwitchRequest)
//
// {id} is an id or sid. Every route is a person's.
package sessionmovehttp

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/sessionmove"
	"github.com/BryanSant/syre/internal/store"
)

// Tasks migrates tasks named by ref.
type Tasks interface {
	// MigrateTask migrates the task ref names (or the run of the issue it names); the
	// error wraps store.ErrNotFound when it names nothing, sessionmove.ErrMigrateRefused
	// when nothing was done.
	MigrateTask(ctx context.Context, ref string, req sessionmove.MigrateRequest) (sessionmove.MigrateResult, error)
}

// Handler serves the session move routes.
type Handler struct {
	svc    *sessionmove.Service
	tasks  Tasks
	refs   ids.Resolver
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's routes; tasks migrates a task, and refs resolves the
// {id} of each route to an id.
func New(svc *sessionmove.Service, tasks Tasks, refs ids.Resolver) *Handler {
	h := &Handler{svc: svc, tasks: tasks, refs: refs, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		kind    ids.Kind // the kind {id} names
		fn      http.HandlerFunc
	}{
		{"POST /api/tasks/{id}/migrate", ids.Task, h.migrate},
		{"POST /api/chats/{id}/switch-machine", ids.Chat, h.switchMachine},
	} {
		h.mux.HandleFunc(rt.pattern, h.byRef(rt.kind, rt.fn))
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: hubapi.Person})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

// ServeHTTP serves one of the routes.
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

// migrate serves POST /api/tasks/{id}/migrate.
func (h *Handler) migrate(w http.ResponseWriter, r *http.Request) {
	var req sessionmove.MigrateRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := h.tasks.MigrateTask(r.Context(), r.PathValue("id"), req)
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

// switchMachine serves POST /api/chats/{id}/switch-machine.
func (h *Handler) switchMachine(w http.ResponseWriter, r *http.Request) {
	var req sessionmove.SwitchRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := h.svc.Switch(r.Context(), r.PathValue("id"), req)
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
