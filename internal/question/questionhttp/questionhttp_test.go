package questionhttp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

// refs finds every ref ambiguous.
type refs struct{}

func (refs) ResolveID(_ context.Context, _ ids.Kind, ref string) (string, error) {
	return "", fmt.Errorf("%q: %w", ref, store.ErrAmbiguousRef)
}

// Every route is a person's, and an ambiguous {id} is a 409 before the queue is asked.
func TestRoutes(t *testing.T) {
	t.Parallel()
	h := New(question.New(question.Deps{}), refs{}, nil)
	if len(h.Routes()) != 15 {
		t.Fatalf("routes: %d", len(h.Routes()))
	}
	for _, r := range h.Routes() {
		if r.Access != hubapi.Person {
			t.Errorf("%s: access %v", r.Pattern, r.Access)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/questions/amb", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("ambiguous ref: %d %s", rec.Code, rec.Body)
	}
}
