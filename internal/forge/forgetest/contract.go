// Package forgetest holds the cases every forge adapter is held to, each against an
// httptest server standing in for the forge: one copy of each case, run by every
// adapter's tests with what differs (its kind, its paths, its PR's JSON).
package forgetest

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/forge"
)

// Adapter is what the cases need of one adapter.
type Adapter struct {
	Kind forge.Kind
	// New is the adapter's client for repo, talking to srv.
	New func(repo forge.Repo, srv *httptest.Server) forge.Client
	// PR is the forge's JSON for open PR 1 (its head commit abc123).
	PR string
	// UpdateBase is how the forge retargets PR 7: the method, the path's suffix, and the
	// body field naming the new base.
	UpdateBase struct{ Method, PathSuffix, Field string }
}

// Run runs every case against a.
func Run(t *testing.T, a Adapter) {
	t.Run("MergeWhenChecksPassRefusesUnreadChecks", func(t *testing.T) { mergeRefusesUnreadChecks(t, a) })
	if a.UpdateBase.Method != "" {
		t.Run("UpdatePRBase", func(t *testing.T) { updatePRBase(t, a) })
	}
}

func (a Adapter) client(srv *httptest.Server) (forge.Client, forge.Repo) {
	repo := forge.Repo{Kind: a.Kind, Host: "forge.example", Owner: "org", Name: "app", APIBase: srv.URL}
	return a.New(repo, srv), repo
}

// A merge that waits for checks does not merge when the checks cannot be read (a rate
// limit, a 502 while CI runs): they may still be running.
func mergeRefusesUnreadChecks(t *testing.T, a Adapter) {
	var mu sync.Mutex
	wrote := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet:
			mu.Lock()
			wrote = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(r.URL.Path, "/1"):
			_, _ = w.Write([]byte(a.PR))
		default:
			http.Error(w, `{"message":"Bad Gateway"}`, http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	c, repo := a.client(srv)
	if _, err := c.MergePR(context.Background(), repo, 1, forge.MergeRequest{WhenChecksPass: true}); err == nil {
		t.Fatal("merged with unread checks")
	}
	mu.Lock()
	defer mu.Unlock()
	if wrote {
		t.Fatal("the merge was asked for")
	}
}

// UpdatePRBase retargets the PR the forge's way.
func updatePRBase(t *testing.T, a Adapter) {
	var method, path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c, repo := a.client(srv)
	if err := c.UpdatePRBase(context.Background(), repo, 7, "main"); err != nil {
		t.Fatal(err)
	}
	if method != a.UpdateBase.Method || !strings.HasSuffix(path, a.UpdateBase.PathSuffix) || body[a.UpdateBase.Field] != "main" {
		t.Fatalf("request %s %s %v", method, path, body)
	}
}
