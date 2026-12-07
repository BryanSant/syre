// Package alerthttp is the alert domain's REST handler (docs/design/alerts.md):
//
//	GET    /api/alert-sources?project=          {sources: AlertSource[]} (credentials never shown)
//	POST   /api/alert-sources                   make one (alert.SourceInput with project) → 201 AlertSource
//	GET    /api/alert-sources/{id}              {source: AlertSource, firing: Firing[]}
//	PATCH  /api/alert-sources/{id}              change it (alert.SourceInput) → AlertSource
//	DELETE /api/alert-sources/{id}              delete it (what it had firing is reported stopped)
//	POST   /api/alert-sources/{id}/poll         poll it now → {source, firing} (502 {error, source} when it fails)
//
// {id} is an id or sid (al…). Every route is a person's: an MCP credential gets 403 (the
// Orchestrator neither reads a source's address nor sets what files issues).
package alerthttp

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/alert"
	"github.com/BryanSant/syre/internal/hubapi"
)

// Handler serves the alert routes.
type Handler struct {
	svc    *alert.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc.
func New(svc *alert.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/alert-sources", h.list},
		{"POST /api/alert-sources", h.create},
		{"GET /api/alert-sources/{id}", h.get},
		{"PATCH /api/alert-sources/{id}", h.update},
		{"DELETE /api/alert-sources/{id}", h.delete},
		{"POST /api/alert-sources/{id}/poll", h.poll},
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
	case errors.Is(err, alert.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, alert.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

// decode reads the body strictly: a misspelt key would otherwise be dropped silently.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err == nil {
		err = json.Unmarshal(b, v, json.RejectUnknownMembers(true))
	}
	if err != nil {
		hubapi.WriteError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return false
	}
	return true
}

// view is a source with what it has firing.
type view struct {
	Source alert.AlertSource `json:"source"`
	Firing []alert.Firing    `json:"firing"`
}

func (h *Handler) view(r *http.Request, src alert.AlertSource) view {
	fs, err := h.svc.FiringOf(r.Context(), src.ID)
	if err != nil || fs == nil {
		fs = []alert.Firing{}
	}
	return view{Source: src, Firing: fs}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	var f alert.Filter
	if ref := strings.TrimSpace(r.URL.Query().Get("project")); ref != "" {
		id, err := h.svc.FindProject(r.Context(), ref)
		if err != nil {
			writeError(w, err)
			return
		}
		f.ProjectID = id
	}
	srcs, err := h.svc.Sources(r.Context(), f)
	if err != nil {
		writeError(w, err)
		return
	}
	if srcs == nil {
		srcs = []alert.AlertSource{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"sources": srcs})
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var in alert.SourceInput
	if !decode(w, r, &in) {
		return
	}
	src, err := h.svc.CreateSource(r.Context(), in, hubapi.PersonName(r.Context()))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, src)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	src, err := h.svc.Source(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.view(r, src))
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	var in alert.SourceInput
	if !decode(w, r, &in) {
		return
	}
	if in.Project != "" {
		hubapi.WriteError(w, http.StatusBadRequest, "a source stays in its project")
		return
	}
	src, err := h.svc.UpdateSource(r.Context(), r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, src)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteSource(r.Context(), r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) poll(w http.ResponseWriter, r *http.Request) {
	src, err := h.svc.Poll(r.Context(), r.PathValue("id"))
	switch {
	case src.ID == "" && err != nil:
		writeError(w, err)
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "source": src})
	default:
		hubapi.WriteJSON(w, http.StatusOK, h.view(r, src))
	}
}
