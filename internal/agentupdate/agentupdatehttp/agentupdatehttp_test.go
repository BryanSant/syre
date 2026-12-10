package agentupdatehttp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/agentupdate"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// refs finds "amb" ambiguous and nothing else.
type refs struct{}

func (refs) ResolveID(_ context.Context, _ ids.Kind, ref string) (string, error) {
	if ref == "amb" {
		return "", fmt.Errorf("%q: %w", ref, store.ErrAmbiguousRef)
	}
	return "", store.ErrNotFound
}

// Every route is a person's; an install names a machine by ref (an ambiguous one is a
// 409) and an agent Syre installs (any other is a 400).
func TestRoutes(t *testing.T) {
	t.Parallel()
	h := New(agentupdate.New(agentupdate.Deps{}), refs{}, nil)
	want := []string{"GET /api/agent-updates", "PUT /api/agent-updates/settings", "POST /api/workers/{id}/agents/{agent}/install"}
	if len(h.Routes()) != len(want) {
		t.Fatalf("routes: %+v", h.Routes())
	}
	for i, r := range h.Routes() {
		if r.Pattern != want[i] || r.Access != hubapi.Person {
			t.Errorf("route %d: %+v", i, r)
		}
	}
	for path, code := range map[string]int{
		"/api/workers/amb/agents/claude/install": http.StatusConflict,
		"/api/workers/m-1/agents/vim/install":    http.StatusBadRequest,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != code {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}
