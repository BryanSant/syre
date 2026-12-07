package registryapi

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/registry"
)

// ExternalsHandler serves the external registries' REST routes (docs/design/registry.md,
// "External registries"), every one a person's (an MCP credential gets 403: the
// Orchestrator neither reads nor sets where images go or with what credential):
//
//	GET    /api/registries                            {registries: ExternalRegistry[]} (never a secret)
//	PUT    /api/registries/{host}/credential          set a registry's credential (CredentialInput) → ExternalRegistry
//	DELETE /api/registries/{host}/credential          forget it
//	POST   /api/registries/{host}/check               sign in with it now → ExternalRegistry (502 {error, registry} when refused)
//	GET    /api/projects/{id}/push-targets?limit=     {targets: PushTarget[], pushes: ImagePush[]} (newest pushes first)
//	POST   /api/projects/{id}/push-targets            {image, repository} → 201 PushTarget
//	DELETE /api/push-targets/{id}                     stop pushing there
//	POST   /api/pushes/{id}/retry                     queue a failed push again → ImagePush
type ExternalsHandler struct {
	ext    *registry.Externals
	mux    *http.ServeMux
	routes []hubapi.Route
}

// NewExternals returns the handler of ext.
func NewExternals(ext *registry.Externals) *ExternalsHandler {
	h := &ExternalsHandler{ext: ext, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/registries", h.list},
		{"PUT /api/registries/{host}/credential", h.setCredential},
		{"DELETE /api/registries/{host}/credential", h.deleteCredential},
		{"POST /api/registries/{host}/check", h.check},
		{"GET /api/projects/{id}/push-targets", h.targets},
		{"POST /api/projects/{id}/push-targets", h.addTarget},
		{"DELETE /api/push-targets/{id}", h.deleteTarget},
		{"POST /api/pushes/{id}/retry", h.retry},
	} {
		h.mux.HandleFunc(rt.pattern, rt.fn)
		h.routes = append(h.routes, hubapi.Route{Pattern: rt.pattern, Access: hubapi.Person})
	}
	return h
}

// Routes lists the handler's routes: every one a person's.
func (h *ExternalsHandler) Routes() []hubapi.Route { return h.routes }

func (h *ExternalsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func writeExternalError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, registry.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, registry.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

// decodeStrict reads a body, refusing unknown members (a misspelt secret field would
// otherwise be dropped silently).
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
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

func (h *ExternalsHandler) list(w http.ResponseWriter, r *http.Request) {
	list, err := h.ext.Registries(r.Context())
	if err != nil {
		writeExternalError(w, err)
		return
	}
	if list == nil {
		list = []registry.ExternalRegistry{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"registries": list})
}

func (h *ExternalsHandler) setCredential(w http.ResponseWriter, r *http.Request) {
	var in registry.CredentialInput
	if !decodeStrict(w, r, &in) {
		return
	}
	if in.Kind != "" && !in.Kind.Valid() {
		hubapi.WriteError(w, http.StatusBadRequest, "unknown registry kind "+string(in.Kind))
		return
	}
	got, err := h.ext.SetCredential(r.Context(), r.PathValue("host"), in)
	if err != nil {
		writeExternalError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, got)
}

func (h *ExternalsHandler) deleteCredential(w http.ResponseWriter, r *http.Request) {
	if err := h.ext.DeleteCredential(r.Context(), r.PathValue("host")); err != nil {
		writeExternalError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *ExternalsHandler) check(w http.ResponseWriter, r *http.Request) {
	got, err := h.ext.CheckCredential(r.Context(), r.PathValue("host"))
	switch {
	case errors.Is(err, registry.ErrNotFound) && got.Host == "":
		writeExternalError(w, err)
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "registry": got})
	default:
		hubapi.WriteJSON(w, http.StatusOK, got)
	}
}

func (h *ExternalsHandler) targets(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := h.ext.FindProject(ctx, r.PathValue("id"))
	if err != nil {
		writeExternalError(w, err)
		return
	}
	targets, err := h.ext.PushTargets(ctx, p.ID)
	if err != nil {
		writeExternalError(w, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit")) //nolint:errcheck // no number: the default
	pushes, err := h.ext.Pushes(ctx, registry.ImagePushFilter{ProjectID: p.ID, Limit: min(max(limit, 0), 500)})
	if err != nil {
		writeExternalError(w, err)
		return
	}
	if targets == nil {
		targets = []registry.PushTarget{}
	}
	if pushes == nil {
		pushes = []registry.ImagePush{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"targets": targets, "pushes": pushes})
}

func (h *ExternalsHandler) addTarget(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in struct {
		Image      string `json:"image"`
		Repository string `json:"repository"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	p, err := h.ext.FindProject(ctx, r.PathValue("id"))
	if err != nil {
		writeExternalError(w, err)
		return
	}
	t, err := h.ext.AddPushTarget(ctx, p.ID, in.Image, in.Repository, hubapi.PersonName(ctx))
	if err != nil {
		writeExternalError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, t)
}

func (h *ExternalsHandler) deleteTarget(w http.ResponseWriter, r *http.Request) {
	if err := h.ext.DeletePushTarget(r.Context(), r.PathValue("id")); err != nil {
		writeExternalError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *ExternalsHandler) retry(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := h.ext.GetPush(ctx, r.PathValue("id"))
	if err != nil {
		writeExternalError(w, err)
		return
	}
	if p, err = h.ext.RetryPush(ctx, p); err != nil {
		writeExternalError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, p)
}
