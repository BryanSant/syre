package sessionmovehttp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/sessionmove"
	"github.com/BryanSant/syre/internal/store"
)

// refs resolves "t-1" to "task-1" and finds "amb" ambiguous.
type refs struct{}

func (refs) ResolveID(_ context.Context, _ ids.Kind, ref string) (string, error) {
	switch ref {
	case "t-1":
		return "task-1", nil
	case "amb":
		return "", fmt.Errorf("%q: %w", ref, store.ErrAmbiguousRef)
	}
	return "", store.ErrNotFound
}

// tasks records the ref it was asked to migrate and refuses it.
type tasks struct{ got string }

func (t *tasks) MigrateTask(_ context.Context, ref string, _ sessionmove.MigrateRequest) (sessionmove.MigrateResult, error) {
	t.got = ref
	return sessionmove.MigrateResult{}, fmt.Errorf("%w: no", sessionmove.ErrMigrateRefused)
}

// Both routes are a person's; a task {id} is resolved before the migration (an
// ambiguous one is a 409), and a refused migration is a 400.
func TestRoutesAndRefs(t *testing.T) {
	t.Parallel()
	tk := &tasks{}
	h := New(nil, tk, refs{})
	want := []string{"POST /api/tasks/{id}/migrate", "POST /api/chats/{id}/switch-machine"}
	if len(h.Routes()) != len(want) {
		t.Fatalf("routes: %+v", h.Routes())
	}
	for i, r := range h.Routes() {
		if r.Pattern != want[i] || r.Access != hubapi.Person {
			t.Errorf("route %d: %+v", i, r)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/t-1/migrate", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest || tk.got != "task-1" {
		t.Errorf("t-1: %d %s, migrated %q", rec.Code, rec.Body, tk.got)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chats/amb/switch-machine", strings.NewReader(`{}`)))
	if rec.Code != http.StatusConflict {
		t.Errorf("amb: %d %s", rec.Code, rec.Body)
	}
}
