package controller

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// REST for pipeline runs (docs/design/factory.md, "Pipeline runs"):
//
//	GET  /api/projects/{id}/pipeline-runs?repo=&limit=      runs, newest first
//	POST /api/projects/{id}/repos/{repoId}/pipeline-runs    run a repo's pipeline at {ref, sha}
//	GET  /api/pipeline-runs/{id}                            one run with its steps (no tails)
//	GET  /api/pipeline-runs/{id}/steps/{index}/tail         a step's output tail
//	POST /api/pipeline-runs/{id}/cancel                     stop a run

const (
	defaultPipelineRunList = 50
	maxPipelineRunList     = 500
)

func (s *Server) registerPipelineRoutes() {
	s.mux.Handle("GET /api/projects/{id}/pipeline-runs", s.requireBrowserAuth(s.byRef(ids.Project, s.handleListPipelineRuns)))
	s.mux.Handle("POST /api/projects/{id}/repos/{repoId}/pipeline-runs", s.requireBrowserAuth(s.byRef(ids.Project, s.handleRunPipeline)))
	s.mux.Handle("GET /api/pipeline-runs/{id}", s.requireBrowserAuth(s.byRef(ids.PipelineRun, s.handleGetPipelineRun)))
	s.mux.Handle("GET /api/pipeline-runs/{id}/steps/{index}/tail", s.requireBrowserAuth(s.byRef(ids.PipelineRun, s.handlePipelineStepTail)))
	s.mux.Handle("POST /api/pipeline-runs/{id}/cancel", s.requireBrowserAuth(s.byRef(ids.PipelineRun, s.handleCancelPipelineRun)))
}

// projectRepo resolves repoRef (id, sid or name) to a repo of projectID.
func (s *Server) projectRepo(r *http.Request, projectID, repoRef string) (store.Repo, error) {
	return s.service.resolveRepoInProject(r.Context(), projectID, repoRef)
}

func (s *Server) handleListPipelineRuns(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := s.store.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	f := store.PipelineRunFilter{ProjectID: proj.ID, Limit: defaultPipelineRunList}
	q := r.URL.Query()
	if ref := strings.TrimSpace(q.Get("repo")); ref != "" {
		repo, err := s.projectRepo(r, proj.ID, ref)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		f.RepoID = repo.ID
	}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		f.Limit = min(n, maxPipelineRunList)
	}
	runs, err := s.store.ListPipelineRuns(ctx, f)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	out := make([]PipelineRunView, 0, len(runs))
	for _, run := range runs {
		out = append(out, s.hub.pipelineRunView(ctx, run, false))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRunPipeline(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := s.store.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	repo, err := s.projectRepo(r, proj.ID, r.PathValue("repoId"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Ref) == "" && strings.TrimSpace(body.SHA) == "" {
		body.Ref = repo.DefaultBranch
	}
	run, err := s.hub.QueuePipelineRun(ctx, PipelineRunRequest{
		ProjectID: proj.ID, RepoID: repo.ID, Ref: body.Ref, SHA: body.SHA, Trigger: store.PipelineTriggerManual,
	})
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.hub.pipelineRunView(ctx, run, false))
}

func (s *Server) handleGetPipelineRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetPipelineRun(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.hub.pipelineRunView(r.Context(), run, false))
}

// PipelineStepTail is a step's output tail.
type PipelineStepTail struct {
	RunID string `json:"run_id"`
	Index int    `json:"index"`
	Name  string `json:"name"`
	State string `json:"state"`
	Tail  string `json:"tail"`
}

func (s *Server) handlePipelineStepTail(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "index must be a step number"})
		return
	}
	st, err := s.store.GetPipelineStep(r.Context(), r.PathValue("id"), index)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, PipelineStepTail{RunID: st.RunID, Index: st.Index, Name: st.Name, State: st.State, Tail: st.OutputTail})
}

func (s *Server) handleCancelPipelineRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.hub.CancelPipelineRun(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.hub.pipelineRunView(r.Context(), run, false))
}
