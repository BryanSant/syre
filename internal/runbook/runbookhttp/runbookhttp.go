// Package runbookhttp is the runbook domain's REST handler (docs/design/runbooks.md):
//
//	GET  /api/projects/{id}/runbooks                         the project's runbooks (each repo's latest revision, its proofs, each environment's latest application)
//	POST /api/projects/{id}/runbooks/{repo}/apply            ask for the repo's latest runbook in an environment {environment}
//	GET  /api/runbook-applications?project=&environment=&state=&limit=   applications, newest first
//	GET  /api/runbook-applications/{id}                      one application (targets with their steps, proofs)
//	GET  /api/runbook-applications/{id}/card                 its approval card (why, proofs, the scripts' diff or whole text)
//	POST /api/runbook-applications/{id}/approve              approve one awaiting a person (grants the environment its digest)
//	POST /api/runbook-applications/{id}/deny                 turn it down {note?}
//	GET  /api/runbook-proofs/{id}                            one proof with both passes' steps
//
// {id} is an id or sid (a project's name too). Every route is a person's: the hub mounts
// them behind a person's authentication, which MCP credentials never pass, so the
// Orchestrator cannot approve a runbook.
package runbookhttp

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/runbook"
)

const (
	defaultList = 50
	maxList     = 500
)

// Handler serves the runbook routes.
type Handler struct {
	svc    *runbook.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's runbooks, applications and proofs.
func New(svc *runbook.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/projects/{id}/runbooks", h.list},
		{"POST /api/projects/{id}/runbooks/{repo}/apply", h.apply},
		{"GET /api/runbook-applications", h.applications},
		{"GET /api/runbook-applications/{id}", h.application},
		{"GET /api/runbook-applications/{id}/card", h.card},
		{"POST /api/runbook-applications/{id}/approve", h.approve},
		{"POST /api/runbook-applications/{id}/deny", h.deny},
		{"GET /api/runbook-proofs/{id}", h.proof},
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
	case errors.Is(err, runbook.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, runbook.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, runbook.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) view(w http.ResponseWriter, r *http.Request, a runbook.Application, err error, status int) {
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, status, h.svc.View(r.Context(), a))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Runbooks(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) apply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Environment string `json:"environment"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	a, err := h.svc.Apply(r.Context(), runbook.Request{Project: r.PathValue("id"), Repo: r.PathValue("repo"),
		Environment: body.Environment, Requester: hubapi.PersonName(r.Context())})
	h.view(w, r, a, err, http.StatusCreated)
}

func (h *Handler) applications(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	f := runbook.ApplicationFilter{Limit: defaultList}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		f.Limit = min(n, maxList)
	}
	if ref := strings.TrimSpace(q.Get("project")); ref != "" {
		proj, err := h.svc.FindProject(ctx, ref)
		if err != nil {
			writeError(w, err)
			return
		}
		f.ProjectID = proj.ID
	}
	f.EnvironmentID = strings.TrimSpace(q.Get("environment"))
	for _, st := range strings.Split(q.Get("state"), ",") {
		if st = strings.TrimSpace(st); st == "" {
			continue
		}
		if !runbook.State(st).Valid() {
			hubapi.WriteError(w, http.StatusBadRequest, "unknown state "+st)
			return
		}
		f.States = append(f.States, runbook.State(st))
	}
	apps, err := h.svc.Applications(ctx, f)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]runbook.ApplicationView, 0, len(apps))
	for _, a := range apps {
		full, err := h.svc.Application(ctx, a.ID)
		if err != nil {
			continue
		}
		out = append(out, h.svc.View(ctx, full))
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) application(w http.ResponseWriter, r *http.Request) {
	a, err := h.svc.Application(r.Context(), r.PathValue("id"))
	h.view(w, r, a, err, http.StatusOK)
}

func (h *Handler) card(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.Card(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, c)
}

func (h *Handler) approve(w http.ResponseWriter, r *http.Request) {
	a, err := h.svc.Approve(r.Context(), r.PathValue("id"), hubapi.PersonName(r.Context()))
	h.view(w, r, a, err, http.StatusOK)
}

func (h *Handler) deny(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Note string `json:"note"`
	}
	if r.ContentLength != 0 && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	a, err := h.svc.Deny(r.Context(), r.PathValue("id"), hubapi.PersonName(r.Context()), body.Note)
	h.view(w, r, a, err, http.StatusOK)
}

func (h *Handler) proof(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.Proof(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, p)
}
