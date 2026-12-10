package controller

import (
	"net/http"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
)

// Every entity has a UUIDv7 id (used internally and by the worker protocol) and a short sid
// (shown to users). API paths, query parameters, request bodies and MCP tool arguments
// accept either; they are resolved to the id here, once, at the boundary.

// byRef is hubapi.ByRef over the hub's store.
func (s *Server) byRef(kind ids.Kind, next http.HandlerFunc) http.HandlerFunc {
	return hubapi.ByRef(s.store, kind, next)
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
