// Package provenancehttp is the provenance domain's REST handler
// (docs/design/provenance.md). Every route reads the hub's records and shadow repos, so
// blame works while the machines sleep.
//
//	GET /api/provenance/repos/{repo}/blame         ?path=&line=&commit=&chat=&text=&before=&after=: who wrote a line
//	GET /api/provenance/repos/{repo}/blame-file    ?path=&commit=: a file's lines in ranges, for a gutter
//	GET /api/provenance/merges/{merge}             ?path=: a recorded merge and its hunks
//	GET /api/provenance/repos/{repo}/settings      a repo's provenance settings
//	PUT /api/provenance/repos/{repo}/settings      {trailers}: Syre-Issue / Syre-Chat trailers on Syre's commits
//
// {repo} is a repo's id or sid. before and after repeat (up to three each: the lines
// above and below the line, nearest last and first). Every route is a person's.
package provenancehttp

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/provenance"
)

// Handler serves the provenance domain's REST routes.
type Handler struct {
	svc    *provenance.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc.
func New(svc *provenance.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/provenance/repos/{repo}/blame", h.blame},
		{"GET /api/provenance/repos/{repo}/blame-file", h.blameFile},
		{"GET /api/provenance/merges/{merge}", h.merge},
		{"GET /api/provenance/repos/{repo}/settings", h.settings},
		{"PUT /api/provenance/repos/{repo}/settings", h.setSettings},
	} {
		h.mux.HandleFunc(rt.pattern, rt.fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: hubapi.Person})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *Handler) Routes() []hubapi.Route { return h.routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// writeError answers err with the status its kind calls for.
func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, provenance.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, provenance.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, provenance.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) blame(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	line, err := strconv.Atoi(q.Get("line"))
	if err != nil || line < 1 {
		writeError(w, errors.Join(provenance.ErrInvalid, errors.New("line is a line number from 1")))
		return
	}
	before, after := q["before"], q["after"]
	if len(before) > 3 || len(after) > 3 {
		writeError(w, errors.Join(provenance.ErrInvalid, errors.New("at most three lines before and after")))
		return
	}
	res, err := h.svc.BlameLine(r.Context(), provenance.LineQuery{Repo: r.PathValue("repo"), Path: q.Get("path"), Line: line,
		Commit: q.Get("commit"), Chat: q.Get("chat"), Text: q.Get("text"), Before: before, After: after})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (h *Handler) blameFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := h.svc.BlameFile(r.Context(), r.PathValue("repo"), q.Get("path"), q.Get("commit"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (h *Handler) merge(w http.ResponseWriter, r *http.Request) {
	m, hunks, err := h.svc.Merge(r.Context(), r.PathValue("merge"), r.URL.Query().Get("path"))
	if err != nil {
		writeError(w, err)
		return
	}
	if hunks == nil {
		hunks = []provenance.Hunk{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"merge": m, "hunks": hunks})
}

func (h *Handler) settings(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.RepoSettings(r.Context(), r.PathValue("repo"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) setSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Trailers bool `json:"trailers"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	v, err := h.svc.SetRepoSettings(r.Context(), provenance.RepoSettings{RepoID: r.PathValue("repo"), Trailers: body.Trailers})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}
