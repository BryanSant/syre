package observedhttp

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/observed"
	"github.com/BryanSant/syre/internal/store"
)

// refs resolves "sid-1" to "t1" and finds "amb" ambiguous.
type refs struct{}

func (refs) ResolveID(_ context.Context, _ ids.Kind, ref string) (string, error) {
	switch ref {
	case "sid-1":
		return "t1", nil
	case "amb":
		return "", fmt.Errorf("%q: %w", ref, store.ErrAmbiguousRef)
	}
	return "", store.ErrNotFound
}

// An {id} is resolved to its id before the handler runs: an ambiguous ref is a 409, and
// one that matches nothing reaches the handler as given. Every route is a person's.
func TestRefsAndRoutes(t *testing.T) {
	t.Parallel()
	h := New(observed.New(observed.Deps{}), refs{})
	for _, c := range []struct {
		ref, wantID string
		wantCode    int
	}{
		{"sid-1", "t1", http.StatusOK},
		{"t-other", "t-other", http.StatusOK},
		{"amb", "", http.StatusConflict},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/tasks/"+c.ref+"/adopt", nil))
		var body struct {
			TaskID string `json:"task_id"`
		}
		if rec.Code != c.wantCode || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.TaskID != c.wantID {
			t.Errorf("DELETE %s: %d %s", c.ref, rec.Code, rec.Body)
		}
	}
	if len(h.Routes()) != 8 {
		t.Fatalf("routes: %d", len(h.Routes()))
	}
	for _, r := range h.Routes() {
		if r.Access != hubapi.Person {
			t.Errorf("%s: access %v", r.Pattern, r.Access)
		}
	}
}
