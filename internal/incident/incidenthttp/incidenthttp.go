// Package incidenthttp is the incident domain's REST handler (docs/design/factory.md,
// "Checks and incidents"):
//
//	GET  /api/incidents?project=&environment=&state=&limit=  incidents, newest opened first
//	GET  /api/incidents/{id}                                  one incident: its machines, timeline and fixes
//	POST /api/incidents/{id}/file                             file its issue now, whatever the project's cap
//	POST /api/incidents/{id}/resolve                          resolve it by hand
//
// {id} is an id or sid; project an id, sid or name, environment an id or sid (or a name
// with project). Every route is a person's: the hub mounts them behind a person's
// authentication, which MCP credentials never pass (the Orchestrator reads incidents with
// inspect kind=incident).
package incidenthttp

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/incident"
)

const (
	defaultList = 50
	maxList     = 500
)

// Handler serves the incident routes.
type Handler struct {
	svc    *incident.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's incidents.
func New(svc *incident.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/incidents", h.list},
		{"GET /api/incidents/{id}", h.get},
		{"POST /api/incidents/{id}/file", h.file},
		{"POST /api/incidents/{id}/resolve", h.resolve},
	} {
		h.mux.HandleFunc(rt.pattern, rt.fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// writeError answers err with the status its kind calls for.
func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, incident.ErrNotFound), errors.Is(err, deploy.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, incident.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, incident.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	f := incident.Filter{Limit: defaultList}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		f.Limit = min(n, maxList)
	}
	project := strings.TrimSpace(q.Get("project"))
	if project != "" {
		p, err := h.svc.FindProject(ctx, project)
		if err != nil {
			writeError(w, err)
			return
		}
		f.ProjectID = p.ID
	}
	if env := strings.TrimSpace(q.Get("environment")); env != "" {
		e, err := h.svc.Environment(ctx, project, env)
		if err != nil {
			writeError(w, err)
			return
		}
		f.EnvironmentID = e.ID
	}
	for st := range strings.SplitSeq(q.Get("state"), ",") {
		if st = strings.TrimSpace(st); st == "" {
			continue
		}
		if !incident.State(st).Valid() {
			hubapi.WriteError(w, http.StatusBadRequest, "state "+st+" is not open or resolved")
			return
		}
		f.States = append(f.States, incident.State(st))
	}
	incs, err := h.svc.List(ctx, f)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]incident.IncidentView, 0, len(incs))
	for _, inc := range incs {
		out = append(out, h.svc.View(ctx, inc, false))
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	inc, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), inc, true))
}

func (h *Handler) file(w http.ResponseWriter, r *http.Request) {
	inc, err := h.svc.FileIssue(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), inc, true))
}

func (h *Handler) resolve(w http.ResponseWriter, r *http.Request) {
	inc, err := h.svc.ResolveByPerson(r.Context(), r.PathValue("id"), hubapi.PersonName(r.Context()))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), inc, true))
}
