package fleetupdatehttp

import (
	"testing"

	"github.com/BryanSant/syre/internal/hubapi"
)

// Every route is a person's.
func TestRoutes(t *testing.T) {
	t.Parallel()
	h := New(nil)
	if len(h.Routes()) != 4 {
		t.Fatalf("routes: %d", len(h.Routes()))
	}
	for _, r := range h.Routes() {
		if r.Access != hubapi.Person {
			t.Errorf("%s: access %v", r.Pattern, r.Access)
		}
	}
}
