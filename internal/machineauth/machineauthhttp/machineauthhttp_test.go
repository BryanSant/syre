package machineauthhttp

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

const machineID = "0196a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a01"

// refs resolves "m-1" to machineID and finds "amb" ambiguous.
type refs struct{}

func (refs) ResolveID(_ context.Context, _ ids.Kind, ref string) (string, error) {
	switch ref {
	case "m-1":
		return machineID, nil
	case "amb":
		return "", fmt.Errorf("%q: %w", ref, store.ErrAmbiguousRef)
	}
	return "", store.ErrNotFound
}

type hub struct{ public, listen string }

func (h *hub) PublicURL() string  { return h.public }
func (h *hub) ListenAddr() string { return h.listen }

type nopAudit struct{}

func (nopAudit) Record(context.Context, store.AuditEvent) {}

type nopLinks struct{}

func (nopLinks) Linked(string) bool                 { return false }
func (nopLinks) DisconnectWith(string, int, string) {}

type nopHub struct{}

func (nopHub) NoAuth() bool                              { return false }
func (nopHub) MachineSID(context.Context, string) string { return "" }
func (nopHub) BroadcastMachine(context.Context, string)  {}
func (nopHub) MarkSetupCompleted(context.Context)        {}

func newHandler(t *testing.T) (*Handler, *hub) {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.EnsureWorker(context.Background(), store.Worker{ID: machineID, Name: "box", Launch: store.LaunchManual}); err != nil {
		t.Fatal(err)
	}
	svc := machineauth.New(machineauth.Deps{
		Store: st, Links: nopLinks{}, Audit: nopAudit{}, Hub: nopHub{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	hb := &hub{}
	return New(svc, refs{}, hb), hb
}

func serve(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// The join is public (its code authenticates it); every other route is a person's.
func TestRoutes(t *testing.T) {
	t.Parallel()
	h, _ := newHandler(t)
	want := map[string]hubapi.Access{
		"POST /api/machines/join":                  hubapi.Public,
		"POST /api/machines/join-codes":            hubapi.Person,
		"GET /api/machines/join-codes/{id}":        hubapi.Person,
		"POST /api/machines/credentials/rotate":    hubapi.Person,
		"GET /api/workers/{id}/credential":         hubapi.Person,
		"POST /api/workers/{id}/credential/revoke": hubapi.Person,
	}
	if len(h.Routes()) != len(want) {
		t.Fatalf("routes: %+v", h.Routes())
	}
	for _, r := range h.Routes() {
		if a, ok := want[r.Pattern]; !ok || a != r.Access {
			t.Errorf("%s: access %v", r.Pattern, r.Access)
		}
	}
}

// A machine {id} is resolved before the handler: an ambiguous ref is a 409, one that
// matches nothing reaches the handler as given (its 404).
func TestMachineRefs(t *testing.T) {
	t.Parallel()
	h, _ := newHandler(t)
	rec := serve(h, http.MethodGet, "/api/workers/m-1/credential", "")
	var info machineauth.MachineCredentialInfo
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &info) != nil || info.WorkerID != machineID {
		t.Errorf("m-1: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(h, http.MethodGet, "/api/workers/amb/credential", ""); rec.Code != http.StatusConflict {
		t.Errorf("amb: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(h, http.MethodPost, "/api/workers/nope/credential/revoke", ""); rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"worker not found"}` {
		t.Errorf("nope: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(h, http.MethodPost, "/api/machines/credentials/rotate", `{"machine":"nope"}`); rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"machine nope not found"}` {
		t.Errorf("rotate nope: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(h, http.MethodGet, "/api/machines/join-codes/nope", ""); rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"join code not found"}` {
		t.Errorf("join code nope: %d %s", rec.Code, rec.Body)
	}
}

// A join answers each refusal with its own status.
func TestJoinRefusals(t *testing.T) {
	t.Parallel()
	h, _ := newHandler(t)
	for _, c := range []struct {
		body string
		code int
		msg  string
	}{
		{`{"code":"x","worker_id":"` + machineID + `"}`, http.StatusUnauthorized, "invalid or expired join code"},
		{`{"code":"ABCD-EFGH","worker_id":"m-1"}`, http.StatusBadRequest, "worker_id must be syred's UUID identity"},
		{`{"code":"ABCD-EFGH","worker_id":"` + machineID + `"}`, http.StatusUnauthorized, "invalid or expired join code"},
	} {
		rec := serve(h, http.MethodPost, "/api/machines/join", c.body)
		var e struct {
			Error string `json:"error"`
		}
		if rec.Code != c.code || json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Error != c.msg {
			t.Errorf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
}

func TestJoinHubURL(t *testing.T) {
	t.Parallel()
	h, hb := newHandler(t)
	hb.listen = "0.0.0.0:8420"
	req := httptest.NewRequest(http.MethodPost, "/api/machines/join-codes", nil)
	req.Host = "desk.lan:8420"
	if got := h.joinHubURL(req); got != "http://desk.lan:8420" {
		t.Fatalf("browser host: %q", got)
	}
	req.Host = "127.0.0.1:8420"
	if got := h.joinHubURL(req); strings.Contains(got, "127.0.0.1") || !strings.HasSuffix(got, ":8420") {
		t.Fatalf("loopback must become this host's name: %q", got)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "desk.example.ts.net"
	if got := h.joinHubURL(req); got != "https://desk.example.ts.net" {
		t.Fatalf("https proxy: %q", got)
	}
	hb.public = "https://syre.example.ts.net/"
	if got := h.joinHubURL(req); got != "https://syre.example.ts.net" {
		t.Fatalf("public url: %q", got)
	}
}
