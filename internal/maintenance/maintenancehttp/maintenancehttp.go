// Package maintenancehttp is the maintenance domain's REST handler
// (docs/design/maintenance.md):
//
//	GET    /api/maintenance?project=&verdict=        schedules (with their latest verdicts), oldest first
//	POST   /api/maintenance                          make a schedule {project, kind, machine?, interval?, enabled?, <kind>: {…}}
//	GET    /api/maintenance/{id}                     one schedule with its recent results
//	PATCH  /api/maintenance/{id}                     change it {machine?, interval?, enabled?, <kind>?: {…}}
//	DELETE /api/maintenance/{id}                     delete it and its results (its issue stays)
//	POST   /api/maintenance/{id}/run                 run it now
//	POST   /api/maintenance/{id}/file                file its issue now, whatever the project's cap
//	GET    /api/maintenance/{id}/results?limit=      its results, newest first
//
// {id} is an id or sid (sc…). Every route is a person's: what runs on machines and where
// is decided by a person, never by the Orchestrator's MCP credential.
package maintenancehttp

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/maintenance"
)

const (
	defaultResults = 50
	maxResults     = 500
	maxBody        = 64 << 10
)

// Handler serves the maintenance routes.
type Handler struct {
	svc    *maintenance.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's schedules.
func New(svc *maintenance.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/maintenance", h.list},
		{"POST /api/maintenance", h.create},
		{"GET /api/maintenance/{id}", h.get},
		{"PATCH /api/maintenance/{id}", h.update},
		{"DELETE /api/maintenance/{id}", h.delete},
		{"POST /api/maintenance/{id}/run", h.run},
		{"POST /api/maintenance/{id}/file", h.file},
		{"GET /api/maintenance/{id}/results", h.results},
	} {
		h.mux.HandleFunc(rt.pattern, rt.fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, maintenance.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, maintenance.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, maintenance.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

// decode reads the body strictly: an unknown member (a misspelt threshold) is refused
// rather than silently dropping a check.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		err = json.Unmarshal(b, v, json.RejectUnknownMembers(true))
	}
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			hubapi.WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		hubapi.WriteError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return false
	}
	return true
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	var f maintenance.Filter
	if ref := strings.TrimSpace(q.Get("project")); ref != "" {
		p, err := h.svc.FindProject(ctx, ref)
		if err != nil {
			writeError(w, err)
			return
		}
		f.ProjectID = p.ID
	}
	for _, v := range strings.Split(q.Get("verdict"), ",") {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		if !maintenance.Verdict(v).Valid() {
			hubapi.WriteError(w, http.StatusBadRequest, "unknown verdict "+v)
			return
		}
		f.Verdicts = append(f.Verdicts, maintenance.Verdict(v))
	}
	list, err := h.svc.List(ctx, f)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]maintenance.ScheduleView, 0, len(list))
	for _, s := range list {
		out = append(out, h.svc.View(ctx, s, false))
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var req maintenance.Request
	if !decode(w, r, &req) {
		return
	}
	req.CreatedBy = hubapi.PersonName(r.Context())
	v, err := h.svc.Create(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, v)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	s, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), s, true))
}

// update changes a schedule; the kind's parameters, when present, replace the schedule's.
func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Machine            *string `json:"machine,omitempty"`
		Interval           *string `json:"interval,omitempty"`
		Enabled            *bool   `json:"enabled,omitempty"`
		maintenance.Params `json:",inline"`
	}
	if !decode(w, r, &body) {
		return
	}
	c := maintenance.Change{Machine: body.Machine, Interval: body.Interval, Enabled: body.Enabled}
	if p := body.Params; p.Disk != nil || p.TLS != nil || p.Backup != nil || p.Updates != nil || p.Drift != nil {
		c.Params = &p
	}
	v, err := h.svc.Update(r.Context(), r.PathValue("id"), c)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) run(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.RunNow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, v)
}

func (h *Handler) file(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.FileIssue(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) results(w http.ResponseWriter, r *http.Request) {
	limit := defaultResults
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, maxResults)
	}
	rs, err := h.svc.Results(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		writeError(w, err)
		return
	}
	if rs == nil {
		rs = []maintenance.Result{}
	}
	hubapi.WriteJSON(w, http.StatusOK, rs)
}
