package brokerhttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/transfer/broker"
)

// Both routes are a person's, and each reads its JSON body before the broker.
func TestRoutes(t *testing.T) {
	t.Parallel()
	h := New(&broker.Service{})
	want := []string{"POST /api/transfers", "POST /api/transfers/probe"}
	if len(h.Routes()) != len(want) {
		t.Fatalf("routes: %+v", h.Routes())
	}
	for i, r := range h.Routes() {
		if r.Pattern != want[i] || r.Access != hubapi.Person {
			t.Errorf("route %d: %+v", i, r)
		}
		method, path, _ := strings.Cut(r.Pattern, " ")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{")))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s with a bad body: %d %s", r.Pattern, rec.Code, rec.Body)
		}
	}
}
