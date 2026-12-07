// Package epichttp is the epic consolidator's REST handler
// (docs/design/epic-consolidator.md). Every route reads the hub's records.
//
//	GET  /api/epics/{epic}/integration        an epic's integration: branches, fan-ins, final gate
//	POST /api/epics/{epic}/integration/gate   run a failed final gate again
//
// {epic} is an epic's id, sid or reference. Every route is a person's.
package epichttp

import (
	"errors"
	"net/http"

	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/hubapi"
)

// Handler serves the domain's REST routes.
type Handler struct {
	svc    *epic.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc.
func New(svc *epic.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/epics/{epic}/integration", h.get},
		{"POST /api/epics/{epic}/integration/gate", h.retry},
	} {
		h.mux.HandleFunc(rt.pattern, rt.fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: hubapi.Person})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, epic.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, epic.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, epic.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.Get(r.Context(), r.PathValue("epic"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) retry(w http.ResponseWriter, r *http.Request) {
	f, err := h.svc.RetryGate(r.Context(), r.PathValue("epic"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, f)
}
