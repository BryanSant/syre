package controller

import (
	"errors"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// Every entity has a UUIDv7 id (used internally and by the worker protocol) and a short sid
// (shown to users). API paths, query parameters, request bodies and MCP tool arguments
// accept either; they are resolved to the id here, once, at the boundary.

// byRef resolves the {id} path value of a route naming a kind before calling next. A
// ref that names more than one record (an external ID used in two projects) is a 409
// that says so, never a guess or a 404.
func (s *Server) byRef(kind ids.Kind, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ref := strings.TrimSpace(r.PathValue("id")); ref != "" {
			id, err := s.store.ResolveID(r.Context(), kind, ref)
			switch {
			case err == nil:
				r.SetPathValue("id", id)
			case errors.Is(err, store.ErrAmbiguousRef):
				hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			default:
				r.SetPathValue("id", ref) // the handler's own lookup reports it
			}
		}
		next(w, r)
	}
}

// queryRefKinds are the query parameters that name an entity.
var queryRefKinds = map[string]ids.Kind{
	"worker_id":  ids.Machine,
	"task_id":    ids.Task,
	"chat_id":    ids.Chat,
	"session_id": ids.Chat,
	"project_id": ids.Project,
	"repo_id":    ids.Repo,
	"issue_id":   ids.Issue,
	"parent_id":  ids.Issue,
}

// withQueryRefs resolves entity-naming query parameters (worker_id=m…) to ids.
func (s *Server) withQueryRefs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			q := r.URL.Query()
			changed := false
			for key, kind := range queryRefKinds {
				if v := q.Get(key); v != "" {
					if id := ids.Resolve(r.Context(), s.store, kind, v); id != v {
						q.Set(key, id)
						changed = true
					}
				}
			}
			if changed {
				r.URL.RawQuery = q.Encode()
			}
		}
		next.ServeHTTP(w, r)
	})
}
