// Package githostapi is the git host's REST handler (docs/design/githost.md); git's own
// protocol is served by githosthttp (smart HTTP) and githostssh (SSH):
//
//	GET    /api/git/ssh                    the hub's SSH server: address, port, host key and its fingerprint
//	GET    /api/git/ssh-keys               the people's SSH keys
//	POST   /api/git/ssh-keys               add one {name, public_key} (an authorized_keys line)
//	DELETE /api/git/ssh-keys/{id}          remove one
//	GET    /api/git/repos/{repo}/mirror    a hosted repo's mirror ({"mirror": null} for none)
//	PUT    /api/git/repos/{repo}/mirror    mirror it to a machine {machine: id, sid or name; "" stops}
//
// {repo} is the repo's id. Every route is a person's: MCP credentials never pass a
// person's authentication, and a key added here is a person's way into git.
package githostapi

import (
	"errors"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/hubapi"
)

// Handler serves the git host's REST routes.
type Handler struct {
	svc    *githost.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc.
func New(svc *githost.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/git/ssh", h.ssh},
		{"GET /api/git/ssh-keys", h.listKeys},
		{"POST /api/git/ssh-keys", h.addKey},
		{"DELETE /api/git/ssh-keys/{id}", h.deleteKey},
		{"GET /api/git/repos/{repo}/mirror", h.mirror},
		{"PUT /api/git/repos/{repo}/mirror", h.setMirror},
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
	case errors.Is(err, githost.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, githost.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

// SSHView is GET /api/git/ssh: Enabled is false until [git] ssh_listen is set.
type SSHView struct {
	Enabled         bool `json:"enabled"`
	githost.SSHInfo `json:",inline"`
}

func (h *Handler) ssh(w http.ResponseWriter, _ *http.Request) {
	info := h.svc.SSH()
	hubapi.WriteJSON(w, http.StatusOK, SSHView{Enabled: info.Port > 0, SSHInfo: info})
}

func (h *Handler) listKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := h.svc.ListSSHKeys(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (h *Handler) addKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		PublicKey string `json:"public_key"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	k, err := h.svc.AddSSHKey(r.Context(), body.Name, body.PublicKey, hubapi.PersonName(r.Context()))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, k)
}

func (h *Handler) deleteKey(w http.ResponseWriter, r *http.Request) {
	k, err := h.svc.DeleteSSHKey(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": k.ID})
}

func (h *Handler) mirror(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("repo")
	if _, err := h.svc.Get(r.Context(), repo); err != nil {
		writeError(w, err)
		return
	}
	v, ok, err := h.svc.Mirror(r.Context(), repo)
	if err != nil {
		writeError(w, err)
		return
	}
	writeMirror(w, v, ok)
}

func (h *Handler) setMirror(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Machine string `json:"machine"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	v, ok, err := h.svc.SetMirror(r.Context(), r.PathValue("repo"), strings.TrimSpace(body.Machine))
	if err != nil {
		writeError(w, err)
		return
	}
	writeMirror(w, v, ok)
}

func writeMirror(w http.ResponseWriter, v githost.MirrorView, ok bool) {
	if !ok {
		hubapi.WriteJSON(w, http.StatusOK, map[string]any{"mirror": nil})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"mirror": v})
}
