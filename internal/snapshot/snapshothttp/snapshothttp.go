// Package snapshothttp is the snapshot domain's REST handler (docs/design/snapshots.md).
// Every route reads or writes the hub's shadow repos, so the diffs work while the chat's
// machine is offline; fork and revert need the target machine linked.
//
//	GET  /api/chats/{chat}/snapshots                 a chat's turns and their snapshots
//	GET  /api/chats/{chat}/snapshots/diff            ?repo=&scope=merge_base|last_commit|last_turn|turn_range|commits&from_seq=&to_seq=&from=&to=
//	GET  /api/chats/{chat}/snapshots/file            the same, &path=&old_path=: a file on both sides (capped, binary detected)
//	POST /api/chats/{chat}/snapshots/fork            {seq, machine}: a new chat at the end of turn seq
//	POST /api/chats/{chat}/snapshots/revert          {seq}: the chat's checkouts back to the end of turn seq
//	GET  /api/snapshots/repos/{repo}/settings        a repo's snapshot settings
//	PUT  /api/snapshots/repos/{repo}/settings        {direct}: snapshot chats in people's own checkouts too
//
// {chat} is a chat's id or sid, {repo} a repo's id or sid. Every route is a person's.
package snapshothttp

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Handler serves the snapshot domain's REST routes.
type Handler struct {
	svc    *snapshot.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc.
func New(svc *snapshot.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/chats/{chat}/snapshots", h.list},
		{"GET /api/chats/{chat}/snapshots/diff", h.diff},
		{"GET /api/chats/{chat}/snapshots/file", h.file},
		{"POST /api/chats/{chat}/snapshots/fork", h.fork},
		{"POST /api/chats/{chat}/snapshots/revert", h.revert},
		{"GET /api/snapshots/repos/{repo}/settings", h.settings},
		{"PUT /api/snapshots/repos/{repo}/settings", h.setSettings},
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
	case errors.Is(err, snapshot.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, snapshot.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, snapshot.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.List(r.Context(), r.PathValue("chat"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

// diffRequest reads a diff's query.
func diffRequest(r *http.Request) (snapshot.DiffRequest, error) {
	q := r.URL.Query()
	req := snapshot.DiffRequest{Chat: r.PathValue("chat"), Repo: q.Get("repo"), Scope: snapshot.DiffScope(q.Get("scope")),
		From: q.Get("from"), To: q.Get("to")}
	for _, p := range []struct {
		name string
		to   *int
	}{{"from_seq", &req.FromSeq}, {"to_seq", &req.ToSeq}} {
		if v := q.Get(p.name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return req, errors.Join(snapshot.ErrInvalid, errors.New(p.name+" is a turn number"))
			}
			*p.to = n
		}
	}
	return req, nil
}

func (h *Handler) diff(w http.ResponseWriter, r *http.Request) {
	req, err := diffRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	v, err := h.svc.Diff(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) file(w http.ResponseWriter, r *http.Request) {
	req, err := diffRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	v, err := h.svc.File(r.Context(), req, r.URL.Query().Get("path"), r.URL.Query().Get("old_path"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) fork(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Seq     int    `json:"seq"`
		Machine string `json:"machine"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := h.svc.Fork(r.Context(), snapshot.ForkRequest{Chat: r.PathValue("chat"), Seq: body.Seq, Machine: body.Machine})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, res)
}

func (h *Handler) revert(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Seq int `json:"seq"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := h.svc.Revert(r.Context(), r.PathValue("chat"), body.Seq)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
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
		Direct bool `json:"direct"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	v, err := h.svc.SetRepoSettings(r.Context(), snapshot.RepoSettings{RepoID: r.PathValue("repo"), Direct: body.Direct})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}
