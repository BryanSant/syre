// Package deployhttp is the deploy domain's REST handler (docs/design/factory.md,
// "Deploys"):
//
//	GET    /api/projects/{id}/environments                 environments (targets, secret set names and keys)
//	POST   /api/projects/{id}/environments                 add one {name, kind, requires_approval?, position?}
//	PATCH  /api/environments/{id}                          change one (the same fields)
//	DELETE /api/environments/{id}                          delete one
//	POST   /api/environments/{id}/targets                  add a target {machine}
//	DELETE /api/environments/{id}/targets/{machine}        remove a target
//	PUT    /api/environments/{id}/secret-sets/{name}       set values {values: {KEY: value}, remove: [KEY]}
//	DELETE /api/environments/{id}/secret-sets/{name}       delete a secret set
//	POST   /api/environments/{id}/promote?project=         ask for a deploy of the previous environment's release
//	POST   /api/environments/{id}/rollback?project=        ask for a deploy of the release it ran before
//	GET    /api/projects/{id}/releases?limit=              releases, newest first
//	GET    /api/releases/{id}                              one release
//	GET    /api/deploys?project=&environment=&state=&limit= deploys, newest first (with what they change)
//	GET    /api/deploys/{id}                               one deploy
//	POST   /api/deploys/{id}/approve                       approve a deploy awaiting approval
//	POST   /api/deploys/{id}/deny                          turn it down {note?}
//	GET    /api/deploy-decisions?project=&days=            how people decided approvals (decision.Summary; 30 days)
//	GET    /api/projects/{id}/release-gates                the repos' release gates and heads (with their external CI)
//	PUT    /api/projects/{id}/repos/{repo}/release-gate    set a repo's gate {external_checks}
//
// {id} is an id or sid (a project's name too). Every route is a person's: the hub mounts
// them behind a person's authentication, which MCP credentials never pass, so the
// Orchestrator cannot approve a deploy. Secret values are write-only: no route returns
// one.
package deployhttp

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/decision"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

const (
	defaultList = 50
	maxList     = 500
)

// Handler serves the deploy routes.
type Handler struct {
	svc    *deploy.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc's environments, releases and deploys.
func New(svc *deploy.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/projects/{id}/environments", h.listEnvironments},
		{"POST /api/projects/{id}/environments", h.createEnvironment},
		{"PATCH /api/environments/{id}", h.updateEnvironment},
		{"DELETE /api/environments/{id}", h.deleteEnvironment},
		{"POST /api/environments/{id}/targets", h.addTarget},
		{"DELETE /api/environments/{id}/targets/{machine}", h.removeTarget},
		{"PUT /api/environments/{id}/secret-sets/{name}", h.putSecretSet},
		{"DELETE /api/environments/{id}/secret-sets/{name}", h.deleteSecretSet},
		{"POST /api/environments/{id}/promote", h.promote},
		{"POST /api/environments/{id}/rollback", h.rollback},
		{"GET /api/projects/{id}/releases", h.listReleases},
		{"GET /api/releases/{id}", h.getRelease},
		{"GET /api/deploys", h.listDeploys},
		{"GET /api/deploys/{id}", h.getDeploy},
		{"POST /api/deploys/{id}/approve", h.approve},
		{"POST /api/deploys/{id}/deny", h.deny},
		{"GET /api/deploy-decisions", h.decisions},
		{"GET /api/projects/{id}/release-gates", h.releaseGates},
		{"PUT /api/projects/{id}/repos/{repo}/release-gate", h.setReleaseGate},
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
	case errors.Is(err, deploy.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, deploy.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, deploy.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func limitOf(r *http.Request) int {
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		return min(n, maxList)
	}
	return defaultList
}

func (h *Handler) envView(w http.ResponseWriter, r *http.Request, e deploy.Environment, err error, status int) {
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, status, h.svc.EnvironmentView(r.Context(), e))
}

func (h *Handler) listEnvironments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := h.svc.FindProject(ctx, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	envs, err := h.svc.Environments(ctx, proj.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]deploy.EnvironmentView, 0, len(envs))
	for _, e := range envs {
		out = append(out, h.svc.EnvironmentView(ctx, e))
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) createEnvironment(w http.ResponseWriter, r *http.Request) {
	var in deploy.EnvironmentInput
	if !hubapi.DecodeJSON(w, r, &in) {
		return
	}
	e, err := h.svc.CreateEnvironment(r.Context(), r.PathValue("id"), in)
	h.envView(w, r, e, err, http.StatusCreated)
}

func (h *Handler) updateEnvironment(w http.ResponseWriter, r *http.Request) {
	var in deploy.EnvironmentInput
	if !hubapi.DecodeJSON(w, r, &in) {
		return
	}
	e, err := h.svc.UpdateEnvironment(r.Context(), r.PathValue("id"), in)
	h.envView(w, r, e, err, http.StatusOK)
}

func (h *Handler) deleteEnvironment(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteEnvironment(r.Context(), r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) addTarget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Machine string `json:"machine"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Machine) == "" {
		hubapi.WriteError(w, http.StatusBadRequest, "machine is required")
		return
	}
	e, err := h.svc.AddTarget(r.Context(), r.PathValue("id"), body.Machine)
	h.envView(w, r, e, err, http.StatusOK)
}

func (h *Handler) removeTarget(w http.ResponseWriter, r *http.Request) {
	e, err := h.svc.RemoveTarget(r.Context(), r.PathValue("id"), r.PathValue("machine"))
	h.envView(w, r, e, err, http.StatusOK)
}

func (h *Handler) putSecretSet(w http.ResponseWriter, r *http.Request) {
	var in deploy.SecretSetInput
	if !hubapi.DecodeJSON(w, r, &in) {
		return
	}
	set, err := h.svc.PutSecretSet(r.Context(), r.PathValue("id"), r.PathValue("name"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, set)
}

func (h *Handler) deleteSecretSet(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteSecretSet(r.Context(), r.PathValue("id"), r.PathValue("name")); err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) deployView(w http.ResponseWriter, r *http.Request, d deploy.Deploy, err error, status int) {
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, status, h.svc.View(r.Context(), d))
}

func (h *Handler) promote(w http.ResponseWriter, r *http.Request) {
	d, err := h.svc.Promote(r.Context(), r.URL.Query().Get("project"), r.PathValue("id"), hubapi.PersonName(r.Context()))
	h.deployView(w, r, d, err, http.StatusCreated)
}

func (h *Handler) rollback(w http.ResponseWriter, r *http.Request) {
	d, err := h.svc.Rollback(r.Context(), r.URL.Query().Get("project"), r.PathValue("id"), hubapi.PersonName(r.Context()))
	h.deployView(w, r, d, err, http.StatusCreated)
}

func (h *Handler) listReleases(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := h.svc.FindProject(ctx, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	rels, err := h.svc.Releases(ctx, proj.ID, limitOf(r))
	if err != nil {
		writeError(w, err)
		return
	}
	if rels == nil {
		rels = []deploy.Release{}
	}
	hubapi.WriteJSON(w, http.StatusOK, rels)
}

func (h *Handler) getRelease(w http.ResponseWriter, r *http.Request) {
	rel, err := h.svc.Release(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, rel)
}

func (h *Handler) listDeploys(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	f := deploy.DeployFilter{Limit: limitOf(r)}
	if ref := strings.TrimSpace(q.Get("project")); ref != "" {
		proj, err := h.svc.FindProject(ctx, ref)
		if err != nil {
			writeError(w, err)
			return
		}
		f.ProjectID = proj.ID
	}
	if ref := strings.TrimSpace(q.Get("environment")); ref != "" {
		e, err := h.svc.Environment(ctx, q.Get("project"), ref)
		if err != nil {
			writeError(w, err)
			return
		}
		f.EnvironmentID = e.ID
	}
	for _, st := range strings.Split(q.Get("state"), ",") {
		if st = strings.TrimSpace(st); st != "" {
			state := protocol.DeployState(st)
			if !state.Valid() {
				hubapi.WriteError(w, http.StatusBadRequest, "unknown deploy state "+st)
				return
			}
			f.States = append(f.States, state)
		}
	}
	ds, err := h.svc.Deploys(ctx, f)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]deploy.DeployView, 0, len(ds))
	for _, d := range ds {
		full, err := h.svc.Deploy(ctx, d.ID)
		if err != nil {
			continue
		}
		out = append(out, h.svc.View(ctx, full))
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) getDeploy(w http.ResponseWriter, r *http.Request) {
	d, err := h.svc.Deploy(r.Context(), r.PathValue("id"))
	h.deployView(w, r, d, err, http.StatusOK)
}

func (h *Handler) approve(w http.ResponseWriter, r *http.Request) {
	d, err := h.svc.Approve(r.Context(), r.PathValue("id"), hubapi.PersonName(r.Context()))
	h.deployView(w, r, d, err, http.StatusOK)
}

func (h *Handler) deny(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Note string `json:"note"`
	}
	if r.ContentLength != 0 && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	d, err := h.svc.Deny(r.Context(), r.PathValue("id"), hubapi.PersonName(r.Context()), body.Note)
	h.deployView(w, r, d, err, http.StatusOK)
}

func (h *Handler) decisions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := ""
	if ref := strings.TrimSpace(r.URL.Query().Get("project")); ref != "" {
		proj, err := h.svc.FindProject(ctx, ref)
		if err != nil {
			writeError(w, err)
			return
		}
		projectID = proj.ID
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days")) // absent or not a number: the default window
	sum, err := h.svc.DecisionSummary(ctx, projectID, decision.Window(days))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, sum)
}

// releaseGates answers a project's release gates and its repos' heads: what each head's
// external CI said, and why one is held.
func (h *Handler) releaseGates(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := h.svc.FindProject(ctx, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	gates, err := h.svc.ReleaseGates(ctx, proj.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	heads, err := h.svc.Heads(ctx, proj.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if gates == nil {
		gates = []deploy.ReleaseGate{}
	}
	if heads == nil {
		heads = []deploy.Head{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"gates": gates, "heads": heads})
}

func (h *Handler) setReleaseGate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExternalChecks *bool `json:"external_checks"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if body.ExternalChecks == nil {
		hubapi.WriteError(w, http.StatusBadRequest, "external_checks is required")
		return
	}
	g, err := h.svc.SetReleaseGate(r.Context(), r.PathValue("id"), r.PathValue("repo"), *body.ExternalChecks, hubapi.PersonName(r.Context()))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, g)
}
