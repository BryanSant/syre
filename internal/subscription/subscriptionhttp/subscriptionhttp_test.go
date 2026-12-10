package subscriptionhttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/BryanSant/syre/internal/subscription"
)

// Every route is a person's, and each failure keeps its status and message: a missing
// record names what is missing (a PATCH before its body is read), a refused request is
// a 400 saying why.
func TestRoutesAndErrors(t *testing.T) {
	t.Parallel()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(subscription.New(subscription.Deps{Store: st}))
	if len(h.Routes()) != 20 {
		t.Fatalf("routes: %d", len(h.Routes()))
	}
	for _, r := range h.Routes() {
		if r.Access != hubapi.Person {
			t.Errorf("%s: access %v", r.Pattern, r.Access)
		}
	}
	for _, c := range []struct {
		method, path, body string
		code               int
		want               string
	}{
		{http.MethodGet, "/api/subscriptions/nope", "", http.StatusNotFound, `{"error":"subscription not found"}`},
		{http.MethodPatch, "/api/subscriptions/nope", "{", http.StatusNotFound, `{"error":"subscription not found"}`},
		{http.MethodDelete, "/api/subscriptions/nope", "", http.StatusNotFound, `{"error":"subscription not found"}`},
		{http.MethodPost, "/api/subscriptions", "{", http.StatusBadRequest, `{"error":"invalid json: `},
		{http.MethodPost, "/api/subscriptions", `{"name":" "}`, http.StatusBadRequest, `{"error":"name is required"}`},
		{http.MethodPost, "/api/subscriptions/import-from-machine", `{"provider":"vim","name":"x"}`, http.StatusBadRequest, `{"error":"unsupported provider: vim"}`},
		{http.MethodPut, "/api/agents/accounts/xai-management-key", `{"account_id":"nope"}`, http.StatusNotFound, `{"error":"no such Grok account"}`},
		{http.MethodDelete, "/api/agents/accounts/xai-management-key", "", http.StatusBadRequest, `{"error":"account_id is required"}`},
		{http.MethodGet, "/api/agent-profiles/nope", "", http.StatusNotFound, `{"error":"agent profile not found"}`},
		{http.MethodPatch, "/api/agent-profiles/nope", "{", http.StatusNotFound, `{"error":"agent profile not found"}`},
		{http.MethodPost, "/api/agent-profiles", `{}`, http.StatusBadRequest, `{"error":"name is required"}`},
		{http.MethodPut, "/api/agent-setup", `{"scope_type":"planet"}`, http.StatusBadRequest, `{"error":"invalid scope_type: planet"}`},
		{http.MethodDelete, "/api/agent-setup/planet/x", "", http.StatusBadRequest, `{"error":"valid scope and id required"}`},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
		if rec.Code != c.code || !strings.HasPrefix(rec.Body.String(), c.want) {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
}
