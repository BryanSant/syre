// Package registryapi is the registry's REST handler for the web app
// (docs/design/registry.md); the OCI Distribution API itself is registryhttp:
//
//	GET    /api/projects/{id}/registry                     a project's key and repositories, each with its tags
//	DELETE /api/registry/repositories/{repo}/tags/{tag}    delete a tag ({"ok": true}; the manifest goes when nothing else names it)
//
// {id} is a project's id, sid or name; {repo} a repository's id. Every route is a
// person's: MCP credentials never pass a person's authentication.
package registryapi

import (
	"errors"
	"net/http"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/registry"
)

// Handler serves the registry's REST routes.
type Handler struct {
	svc    *registry.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc.
func New(svc *registry.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/projects/{id}/registry", h.project},
		{"DELETE /api/registry/repositories/{repo}/tags/{tag}", h.deleteTag},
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
	if errors.Is(err, registry.ErrNotFound) {
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
		return
	}
	hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
}

func (h *Handler) project(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.Project(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) deleteTag(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteTag(r.Context(), r.PathValue("repo"), r.PathValue("tag")); err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
