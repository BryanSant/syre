// Package pipelinehttp is the pipeline domain's REST handler (docs/design/factory.md,
// "Pipeline runs"):
//
//	GET  /api/projects/{id}/pipeline-runs?repo=&limit=      runs, newest first
//	POST /api/projects/{id}/repos/{repoId}/pipeline-runs    run a repo's pipeline at {ref, sha}
//	GET  /api/pipeline-runs/{id}                            one run with its steps (no tails)
//	GET  /api/pipeline-runs/{id}/steps/{index}/tail         a step's output tail
//	POST /api/pipeline-runs/{id}/cancel                     stop a run
//
// {id} is an id or sid (a project's name too). The hub mounts every route behind a
// person's authentication.
package pipelinehttp

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/pipeline"
)

const (
	defaultList = 50
	maxList     = 500
)

// Handler serves the pipeline routes.
type Handler struct {
	svc *pipeline.Service
	mux *http.ServeMux
}

var routes = []hubapi.Route{
	{Pattern: "GET /api/projects/{id}/pipeline-runs"},
	{Pattern: "POST /api/projects/{id}/repos/{repoId}/pipeline-runs"},
	{Pattern: "GET /api/pipeline-runs/{id}"},
	{Pattern: "GET /api/pipeline-runs/{id}/steps/{index}/tail"},
	{Pattern: "POST /api/pipeline-runs/{id}/cancel"},
}

// New returns the handler of svc's runs.
func New(svc *pipeline.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for i, fn := range []http.HandlerFunc{h.list, h.run, h.get, h.tail, h.cancel} {
		h.mux.HandleFunc(routes[i].Pattern, fn)
	}
	return h
}

// Routes lists the handler's routes and who may call them.
func (h *Handler) Routes() []hubapi.Route { return routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// writeError answers err with the status its kind calls for.
func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, pipeline.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, pipeline.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := h.svc.FindProject(ctx, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	f := pipeline.RunFilter{ProjectID: proj.ID, Limit: defaultList}
	q := r.URL.Query()
	if ref := strings.TrimSpace(q.Get("repo")); ref != "" {
		repo, err := h.svc.FindRepo(ctx, proj.ID, ref)
		if err != nil {
			writeError(w, err)
			return
		}
		f.RepoID = repo.ID
	}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		f.Limit = min(n, maxList)
	}
	runs, err := h.svc.List(ctx, f)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]pipeline.RunView, 0, len(runs))
	for _, run := range runs {
		out = append(out, h.svc.View(ctx, run, false))
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) run(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := h.svc.FindProject(ctx, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	repo, err := h.svc.FindRepo(ctx, proj.ID, r.PathValue("repoId"))
	if err != nil {
		writeError(w, err)
		return
	}
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Ref) == "" && strings.TrimSpace(body.SHA) == "" {
		body.Ref = repo.DefaultBranch
	}
	run, err := h.svc.Queue(ctx, pipeline.Request{
		ProjectID: proj.ID, RepoID: repo.ID, Ref: body.Ref, SHA: body.SHA, Trigger: pipeline.TriggerManual,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, h.svc.View(ctx, run, false))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	run, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), run, false))
}

// StepTail is a step's output tail.
type StepTail struct {
	RunID string `json:"run_id"`
	Index int    `json:"index"`
	Name  string `json:"name"`
	State string `json:"state"`
	Tail  string `json:"tail"`
}

func (h *Handler) tail(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		hubapi.WriteError(w, http.StatusBadRequest, "index must be a step number")
		return
	}
	st, err := h.svc.StepTail(r.Context(), r.PathValue("id"), index)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, StepTail{RunID: st.RunID, Index: st.Index, Name: st.Name, State: st.State, Tail: st.OutputTail})
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	run, err := h.svc.Cancel(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, h.svc.View(r.Context(), run, false))
}
