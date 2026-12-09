package bitbucket

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/forge"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The test's client reads it; a failed write fails the test there.
	_ = json.MarshalWrite(w, v)
}

var repo = forge.Repo{Kind: forge.Bitbucket, Host: "bitbucket.org", Owner: "acme", Name: "api"}

// fakeBitbucket serves the recorded fixtures and records what it was asked.
type fakeBitbucket struct {
	srv *httptest.Server
	mu  sync.Mutex
	// requests are "METHOD path?query" in order; bodies the JSON bodies by path.
	requests []string
	bodies   map[string]map[string]any
	// merge answers the merge request.
	merge func(w http.ResponseWriter, body map[string]any)
	// prStatuses are the PR's statuses (state per key).
	prStatuses []map[string]any
}

func newFake(t *testing.T) *fakeBitbucket {
	f := &fakeBitbucket{bodies: map[string]map[string]any{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"type": "error", "error": map[string]string{"message": "Unauthorized"}})
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		if r.Body != nil {
			if b, _ := io.ReadAll(r.Body); len(b) > 0 {
				var m map[string]any
				if json.Unmarshal(b, &m) == nil {
					f.bodies[r.Method+" "+r.URL.Path] = m
				}
			}
		}
		f.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/repositories/acme/api" && r.Method == http.MethodGet:
			writeJSON(w, 200, map[string]any{"slug": "api", "full_name": "acme/api", "mainbranch": map[string]string{"name": "main"},
				"workspace": map[string]string{"slug": "acme"}})
		case p == "/user/permissions/repositories":
			writeJSON(w, 200, map[string]any{"values": []map[string]string{{"permission": "read"}}})
		case p == "/user":
			writeJSON(w, 200, map[string]string{"uuid": "{u-1}"})
		case p == "/repositories/acme/api/forks":
			writeJSON(w, 200, map[string]any{"values": []map[string]any{{"slug": "api", "full_name": "maria/api", "workspace": map[string]string{"slug": "maria"}}}})
		case p == "/repositories/acme/api/pullrequests" && r.Method == http.MethodPost:
			pr := map[string]any{}
			_ = json.Unmarshal(fixture(t, "pullrequest.json"), &pr) // a valid fixture
			pr["state"], pr["merge_commit"] = "OPEN", nil
			writeJSON(w, 201, pr)
		case p == "/repositories/acme/api/pullrequests" && r.Method == http.MethodGet:
			var pr map[string]any
			_ = json.Unmarshal(fixture(t, "pullrequest.json"), &pr) // a valid fixture
			pr["state"] = "OPEN"
			writeJSON(w, 200, map[string]any{"values": []any{pr}})
		case p == "/repositories/acme/api/pullrequests/7" && r.Method == http.MethodGet:
			w.Write(fixture(t, "pullrequest.json"))
		case p == "/repositories/acme/api/pullrequests/7" && r.Method == http.MethodPut:
			writeJSON(w, 200, map[string]any{"id": 7})
		case p == "/repositories/acme/api/pullrequests/7/statuses":
			f.mu.Lock()
			ps := f.prStatuses
			f.mu.Unlock()
			writeJSON(w, 200, map[string]any{"values": ps})
		case p == "/repositories/acme/api/pullrequests/7/merge":
			f.mu.Lock()
			body, merge := f.bodies["POST "+p], f.merge
			f.mu.Unlock()
			merge(w, body)
		case p == "/repositories/acme/api/pullrequests/7/comments":
			writeJSON(w, 200, map[string]any{"values": []map[string]any{
				{"id": 11, "content": map[string]string{"raw": "Please add a test."}, "user": map[string]string{"display_name": "Sam Ortiz"},
					"inline": map[string]any{"path": "auth/refresh.go", "to": 42}, "created_on": "2026-12-05T11:16:00.000000+00:00"},
				{"id": 12, "content": map[string]string{"raw": "old"}, "user": map[string]string{"display_name": "Sam Ortiz"},
					"created_on": "2026-12-01T08:00:00.000000+00:00"},
				{"id": 13, "content": map[string]string{"raw": "gone"}, "deleted": true, "created_on": "2026-12-05T11:20:00.000000+00:00"},
			}})
		case p == "/repositories/acme/api/commit/4f2a9c1d0e7b/statuses" && r.URL.Query().Get("page") == "2":
			w.Write(fixture(t, "statuses_2.json"))
		case p == "/repositories/acme/api/commit/4f2a9c1d0e7b/statuses":
			w.Write([]byte(strings.Replace(string(fixture(t, "statuses.json")), "NEXT_PAGE", f.srv.URL+p+"?pagelen=100&page=2", 1)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBitbucket) body(key string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[key]
}

// request is the n-th request from the end (-1: the last).
func (f *fakeBitbucket) request(n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)+n]
}

func (f *fakeBitbucket) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeBitbucket) client() *Client {
	r := repo
	r.APIBase = f.srv.URL
	return New(r, "tok", nil)
}

func TestDetectAndAPIBase(t *testing.T) {
	got, err := (&forge.Detector{}).Detect(context.Background(), "git@bitbucket.org:acme/api.git")
	if err != nil || got.Kind != forge.Bitbucket || got.APIBase != APIBase || got.FullName() != "acme/api" {
		t.Fatalf("detect = %+v, %v", got, err)
	}
}

func TestAuthHeader(t *testing.T) {
	auth := func(token string) string {
		req, _ := http.NewRequest(http.MethodGet, APIBase, nil)
		New(repo, token, nil).api.Authorize(req)
		return req.Header.Get("Authorization")
	}
	if got := auth("maria:app-password"); !strings.HasPrefix(got, "Basic ") {
		t.Fatalf("user:secret -> %q", got)
	}
	if got := auth("ATCTT3xFfGN0"); got != "Bearer ATCTT3xFfGN0" {
		t.Fatalf("access token -> %q", got)
	}
}

func TestRepoInfoFindsTheUsersFork(t *testing.T) {
	f := newFake(t)
	info, err := f.client().RepoInfo(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if info.DefaultBranch != "main" || info.CanPush || info.Fork == nil || info.Fork.FullName() != "maria/api" {
		t.Fatalf("repo info = %+v fork %+v", info, info.Fork)
	}
}

func TestPullRequestLifecycle(t *testing.T) {
	f := newFake(t)
	c := f.client()
	ctx := context.Background()

	pr, err := c.OpenPR(ctx, repo, forge.OpenPRRequest{Head: "syre/i7qk3m-fix-refresh", HeadOwner: "maria", Base: "main", Title: "Fix refresh rotation", Body: "summary"})
	if err != nil || pr.Number != 7 || pr.State != forge.PROpen || pr.URL != "https://bitbucket.org/acme/api/pull-requests/7" {
		t.Fatalf("open = %+v, %v", pr, err)
	}
	sent := f.body("POST /repositories/acme/api/pullrequests")
	if src := sent["source"].(map[string]any); src["repository"].(map[string]any)["full_name"] != "maria/api" {
		t.Fatalf("a fork's PR names its repository: %v", sent)
	}

	f.set(func() { f.prStatuses = []map[string]any{{"key": "ci", "state": "INPROGRESS"}} })
	found, err := c.FindPR(ctx, repo, "maria:syre/i7qk3m-fix-refresh", "main")
	if err != nil || found.Number != 7 || found.Checks != forge.ChecksPending {
		t.Fatalf("find = %+v, %v", found, err)
	}
	if q := f.request(-2); !strings.Contains(q, "source.branch.name") || !strings.Contains(q, "destination.branch.name") {
		t.Fatalf("find query = %s", q)
	}

	got, err := c.GetPR(ctx, repo, 7)
	if err != nil || got.State != forge.PRMerged || got.MergeSHA != "9d8c7b6a5f4e3d2c1b0a9d8c7b6a5f4e3d2c1b0a" || got.MergedAt == nil {
		t.Fatalf("get = %+v, %v", got, err)
	}

	// Pending checks: Bitbucket cannot merge when they pass.
	if _, err := c.MergePR(ctx, repo, 7, forge.MergeRequest{Method: forge.Squash, WhenChecksPass: true}); !errors.Is(err, forge.ErrNotMergeable) {
		t.Fatalf("merge with pending checks: %v", err)
	}
	f.set(func() {
		f.prStatuses = []map[string]any{{"key": "ci", "state": "SUCCESSFUL"}}
		f.merge = func(w http.ResponseWriter, body map[string]any) {
			if body["merge_strategy"] == "rebase_fast_forward" {
				writeJSON(w, 400, map[string]any{"type": "error", "error": map[string]string{"message": "rebase_fast_forward is not an allowed merge strategy"}})
				return
			}
			writeJSON(w, 200, map[string]any{"id": 7, "state": "MERGED", "merge_commit": map[string]string{"hash": "9d8c7b6a5f4e"}})
		}
	})
	if _, err := c.MergePR(ctx, repo, 7, forge.MergeRequest{Method: forge.Rebase, WhenChecksPass: true}); !errors.Is(err, forge.ErrMethodNotAllowed) {
		t.Fatalf("a strategy the repository refuses: %v", err)
	}
	res, err := c.MergePR(ctx, repo, 7, forge.MergeRequest{Method: forge.Merge, CommitTitle: "Fix refresh", WhenChecksPass: true})
	if err != nil || !res.Merged || res.SHA != "9d8c7b6a5f4e" {
		t.Fatalf("merge = %+v, %v", res, err)
	}
	if b := f.body("POST /repositories/acme/api/pullrequests/7/merge"); b["merge_strategy"] != "merge_commit" || b["message"] != "Fix refresh" {
		t.Fatalf("merge body = %v", b)
	}

	if err := c.UpdatePRBase(ctx, repo, 7, "release"); err != nil {
		t.Fatal(err)
	}
	if b := f.body("PUT /repositories/acme/api/pullrequests/7"); b["title"] != "Fix refresh rotation" ||
		b["destination"].(map[string]any)["branch"].(map[string]any)["name"] != "release" {
		t.Fatalf("update base body = %v", b)
	}

	comments, err := c.ReviewComments(ctx, repo, 7, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 2 || !comments[0].ChangesRequested || comments[0].Author != "Sam Ortiz" ||
		comments[1].Path != "auth/refresh.go" || comments[1].Line != 42 || comments[1].ChangesRequested {
		t.Fatalf("comments = %+v", comments)
	}
}

// Commit statuses across pages: one failed (Sonar), one running, one passed.
func TestCommitChecks(t *testing.T) {
	f := newFake(t)
	st, err := f.client().CommitChecks(context.Background(), repo, "4f2a9c1d0e7b")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != forge.ChecksFailed || len(st.Checks) != 3 || st.Checks[2].Name != "sonar" || st.Checks[1].State != forge.ChecksPending || st.Failure != nil {
		t.Fatalf("checks = %+v", st)
	}
}
