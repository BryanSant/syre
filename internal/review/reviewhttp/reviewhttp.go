// Package reviewhttp is the review domain's REST handler (docs/design/review.md). Every
// diff, file and quote is read from the hub's shadow repos, so a review works while the
// work's machine is offline. Every route is a person's: MCP credentials never pass a
// person's authentication, so an agent cannot give a verdict.
//
//	GET    /api/tasks/{task}/review                  the review: rounds, latest guide, heads, comment counts
//	POST   /api/tasks/{task}/review                  {decision: approved|changes_requested, note}: a verdict
//	GET    /api/tasks/{task}/review/diff             ?scope=merge_base|last_commit|last_turn|turn_range|since_verdict&repo=&from_seq=&to_seq=
//	GET    /api/tasks/{task}/review/file             the same, &path=&old_path=&since_seen=true: one file, its comments
//	PUT    /api/tasks/{task}/review/seen             {repo, path, blob, commit, seen}
//	POST   /api/tasks/{task}/review/seen/all         {scope, repo, from_seq, to_seq}: every file of that diff seen
//	GET    /api/tasks/{task}/review/comments         ?status=open|sent|resolved|outdated
//	POST   /api/tasks/{task}/review/comments         {repo, path, side, line_start, line_end, commit, to, body}
//	PATCH  /api/review-comments/{comment}            {body} (open only) or {status: open|resolved}
//	DELETE /api/review-comments/{comment}
//	POST   /api/tasks/{task}/review/guide            write a Change Guide now (cross-review or not)
//	GET    /api/tasks/{task}/review/ci               the heads' pipeline run and external CI
//
// {task} is a task's id or sid (its issue's review when it has one); {comment} a
// comment's id or sid.
package reviewhttp

import (
	"cmp"
	"errors"
	"net/http"
	"strconv"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/review"
)

// Handler serves the review domain's REST routes.
type Handler struct {
	svc    *review.Service
	mux    *http.ServeMux
	routes []hubapi.Route
}

// New returns the handler of svc.
func New(svc *review.Service) *Handler {
	h := &Handler{svc: svc, mux: http.NewServeMux()}
	for _, rt := range []struct {
		pattern string
		fn      http.HandlerFunc
	}{
		{"GET /api/tasks/{task}/review", h.get},
		{"POST /api/tasks/{task}/review", h.decide},
		{"GET /api/tasks/{task}/review/diff", h.diff},
		{"GET /api/tasks/{task}/review/file", h.file},
		{"PUT /api/tasks/{task}/review/seen", h.seen},
		{"POST /api/tasks/{task}/review/seen/all", h.seenAll},
		{"GET /api/tasks/{task}/review/comments", h.comments},
		{"POST /api/tasks/{task}/review/comments", h.addComment},
		{"PATCH /api/review-comments/{comment}", h.updateComment},
		{"DELETE /api/review-comments/{comment}", h.deleteComment},
		{"POST /api/tasks/{task}/review/guide", h.guide},
		{"GET /api/tasks/{task}/review/ci", h.ci},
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
	case errors.Is(err, review.ErrNotFound):
		hubapi.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, review.ErrInvalid):
		hubapi.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, review.ErrConflict):
		hubapi.WriteError(w, http.StatusConflict, err.Error())
	case errors.Is(err, review.ErrUnavailable):
		hubapi.WriteError(w, http.StatusServiceUnavailable, err.Error())
	default:
		hubapi.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

// person is who the request is from ("person" on a hub without sign-in).
func person(r *http.Request) string { return cmp.Or(hubapi.PersonName(r.Context()), "person") }

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.Get(r.Context(), r.PathValue("task"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) decide(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Decision review.Verdict `json:"decision"`
		Note     string         `json:"note"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	v, err := h.svc.Decide(r.Context(), review.DecideRequest{Task: r.PathValue("task"), Person: hubapi.PersonName(r.Context()), Verdict: body.Decision,
		Note: body.Note})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

// query reads a diff's query.
func query(r *http.Request) (review.DiffQuery, error) {
	q := r.URL.Query()
	out := review.DiffQuery{Task: r.PathValue("task"), Repo: q.Get("repo"), Scope: review.Scope(q.Get("scope")), Reviewer: person(r)}
	for _, p := range []struct {
		name string
		to   *int
	}{{"from_seq", &out.FromSeq}, {"to_seq", &out.ToSeq}} {
		if v := q.Get(p.name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return out, errors.Join(review.ErrInvalid, errors.New(p.name+" is a turn number"))
			}
			*p.to = n
		}
	}
	return out, nil
}

func (h *Handler) diff(w http.ResponseWriter, r *http.Request) {
	q, err := query(r)
	if err != nil {
		writeError(w, err)
		return
	}
	v, err := h.svc.Diff(r.Context(), q)
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) file(w http.ResponseWriter, r *http.Request) {
	q, err := query(r)
	if err != nil {
		writeError(w, err)
		return
	}
	since, _ := strconv.ParseBool(r.URL.Query().Get("since_seen")) //nolint:errcheck // absent or not a bool: false
	v, err := h.svc.File(r.Context(), review.FileQuery{DiffQuery: q, Path: r.URL.Query().Get("path"), OldPath: r.URL.Query().Get("old_path"),
		SinceSeen: since})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) seen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo   string `json:"repo"`
		Path   string `json:"path"`
		Blob   string `json:"blob"`
		Commit string `json:"commit"`
		Seen   bool   `json:"seen"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	v, err := h.svc.SetSeen(r.Context(), review.SeenRequest{Task: r.PathValue("task"), Reviewer: person(r), Repo: body.Repo, Path: body.Path,
		Blob: body.Blob, Commit: body.Commit, Seen: body.Seen})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) seenAll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope   review.Scope `json:"scope"`
		Repo    string       `json:"repo"`
		FromSeq int          `json:"from_seq"`
		ToSeq   int          `json:"to_seq"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	n, err := h.svc.MarkAllSeen(r.Context(), review.DiffQuery{Task: r.PathValue("task"), Repo: body.Repo, Scope: body.Scope, FromSeq: body.FromSeq,
		ToSeq: body.ToSeq, Reviewer: person(r)})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]int{"marked": n})
}

func (h *Handler) comments(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.Comments(r.Context(), r.PathValue("task"), review.CommentStatus(r.URL.Query().Get("status")))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"comments": v})
}

func (h *Handler) addComment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo      string      `json:"repo"`
		Path      string      `json:"path"`
		Side      review.Side `json:"side"`
		LineStart int         `json:"line_start"`
		LineEnd   int         `json:"line_end"`
		Commit    string      `json:"commit"`
		To        string      `json:"to"`
		Body      string      `json:"body"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	c, err := h.svc.AddComment(r.Context(), review.NewComment{Task: r.PathValue("task"), Author: person(r), Repo: body.Repo, Path: body.Path,
		Side: body.Side, LineStart: body.LineStart, LineEnd: body.LineEnd, Commit: body.Commit, To: body.To, Body: body.Body})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, c)
}

func (h *Handler) updateComment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Body   *string               `json:"body"`
		Status *review.CommentStatus `json:"status"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	c, err := h.svc.UpdateComment(r.Context(), r.PathValue("comment"), review.CommentPatch{Body: body.Body, Status: body.Status})
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, c)
}

func (h *Handler) deleteComment(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteComment(r.Context(), r.PathValue("comment")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) guide(w http.ResponseWriter, r *http.Request) {
	g, err := h.svc.Generate(r.Context(), r.PathValue("task"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, g)
}

func (h *Handler) ci(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.CI(r.Context(), r.PathValue("task"))
	if err != nil {
		writeError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, v)
}
