package gitlab

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/protocol"
)

// A commit with two pipelines on main (the newer failed) and one for its merge request
// (running): the newest of each ref counts. The failed job that may not fail is read.
func TestCommitChecks(t *testing.T) {
	const sha = "4f2a9c1d0e7b6a5f4e3d2c1b0a9d8c7b6a5f4e3d"
	trace, err := os.ReadFile("testdata/job_trace.txt")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/acme%2Fapi/pipelines":
			if r.URL.Query().Get("sha") != sha {
				w.Write([]byte(`[]`))
				return
			}
			w.Write([]byte(`[
				{"id": 1205, "iid": 88, "project_id": 4211, "sha": "` + sha + `", "ref": "main", "status": "failed", "source": "push",
				 "created_at": "2026-12-05T12:31:00.000Z", "updated_at": "2026-12-05T12:40:00.000Z", "web_url": "https://gitlab.com/acme/api/-/pipelines/1205"},
				{"id": 1204, "iid": 87, "project_id": 4211, "sha": "` + sha + `", "ref": "refs/merge-requests/12/head", "status": "running", "source": "merge_request_event",
				 "web_url": "https://gitlab.com/acme/api/-/pipelines/1204"},
				{"id": 1201, "iid": 86, "project_id": 4211, "sha": "` + sha + `", "ref": "main", "status": "success", "source": "push",
				 "web_url": "https://gitlab.com/acme/api/-/pipelines/1201"}
			]`))
		case "/api/v4/projects/acme%2Fapi/pipelines/1205/jobs":
			w.Write([]byte(`[
				{"id": 77001, "status": "failed", "stage": "lint", "name": "eslint", "allow_failure": true, "web_url": "https://gitlab.com/acme/api/-/jobs/77001"},
				{"id": 77002, "status": "failed", "stage": "test", "name": "unit", "allow_failure": false, "web_url": "https://gitlab.com/acme/api/-/jobs/77002",
				 "pipeline": {"id": 1205, "ref": "main", "sha": "` + sha + `", "status": "failed"}}
			]`))
		case "/api/v4/projects/acme%2Fapi/jobs/77002/trace":
			w.Write(trace)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(forge.Repo{Kind: forge.GitLab, Host: "gitlab.com", APIBase: srv.URL + "/api/v4"}, "tok", srv.Client())
	st, err := c.CommitChecks(context.Background(), forge.Repo{Owner: "acme", Name: "api"}, sha)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != forge.ChecksFailed || len(st.Checks) != 2 || st.Checks[1].State != forge.ChecksPending {
		t.Fatalf("checks = %+v", st)
	}
	f := st.Failure
	if f == nil || f.Job != "unit" || f.URL != "https://gitlab.com/acme/api/-/jobs/77002" {
		t.Fatalf("failure = %+v", f)
	}
	text := f.Digest.Text()
	if n := protocol.EstimateTokens(text); n > protocol.DigestMaxTokens {
		t.Fatalf("digest is %d tokens:\n%s", n, text)
	}
	if !strings.Contains(text, "expected 401 to be 200") || strings.Contains(text, "section_start") || strings.Contains(text, "\x1b") {
		t.Fatalf("digest:\n%s", text)
	}

	// No pipeline for a commit: none.
	st, err = c.CommitChecks(context.Background(), forge.Repo{Owner: "acme", Name: "api"}, "0000000000000000000000000000000000000000")
	if err != nil || st.State != forge.ChecksNone {
		t.Fatalf("no pipelines: %+v %v", st, err)
	}
}

func TestPipelineStatusChecks(t *testing.T) {
	for s, want := range map[string]forge.ChecksState{"": forge.ChecksNone, "success": forge.ChecksPassed, "skipped": forge.ChecksPassed,
		"failed": forge.ChecksFailed, "canceled": forge.ChecksFailed, "manual": forge.ChecksPending, "running": forge.ChecksPending, "something_new": forge.ChecksPending} {
		if got := mapPipelineStatus(s); got != want {
			t.Errorf("%q -> %s, want %s", s, got, want)
		}
	}
}
