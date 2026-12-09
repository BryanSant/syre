package github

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

// A commit's checks from recorded answers: a Jenkins status that passed, a failed Actions
// job, a passing lint job and a running Codecov check. The failed job's log (behind
// GitHub's redirect to its storage) becomes a digest within the budget.
func TestCommitChecks(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	const sha = "4f2a9c1d0e7b6a5f4e3d2c1b0a9d8c7b6a5f4e3d"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/api/commits/" + sha + "/status":
			w.Write(read("combined_status.json"))
		case "/repos/acme/api/commits/" + sha + "/check-runs":
			w.Write(read("check_runs.json"))
		case "/repos/acme/api/actions/jobs/31415926535/logs":
			if r.Header.Get("Authorization") != "Bearer tok" {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, srv.URL+"/storage/job-logs/31415926535.txt?sig=abc", http.StatusFound)
		case "/storage/job-logs/31415926535.txt":
			if r.Header.Get("Authorization") != "" {
				http.Error(w, "the storage takes no token", http.StatusBadRequest)
				return
			}
			w.Write(read("job_log.txt"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(forge.Repo{Kind: forge.GitHub, Host: "github.com", Owner: "acme", Name: "api", APIBase: srv.URL}, "tok", srv.Client())
	st, err := c.CommitChecks(context.Background(), forge.Repo{Owner: "acme", Name: "api"}, sha)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != forge.ChecksFailed || len(st.Checks) != 4 {
		t.Fatalf("state %s, checks %+v", st.State, st.Checks)
	}
	want := map[string]forge.ChecksState{"jenkins/api": forge.ChecksPassed, "test (ubuntu-latest)": forge.ChecksFailed,
		"lint": forge.ChecksPassed, "codecov/patch": forge.ChecksPending}
	for _, ch := range st.Checks {
		if want[ch.Name] != ch.State {
			t.Errorf("check %s = %s, want %s", ch.Name, ch.State, want[ch.Name])
		}
	}
	f := st.Failure
	if f == nil || f.Job != "test (ubuntu-latest)" || f.URL != "https://github.com/acme/api/actions/runs/1200/job/31415926535" {
		t.Fatalf("failure = %+v", f)
	}
	text := f.Digest.Text()
	if n := protocol.EstimateTokens(text); n > protocol.DigestMaxTokens {
		t.Fatalf("digest is %d tokens:\n%s", n, text)
	}
	if !strings.Contains(text, "TestRefreshKeepsSession") || !strings.Contains(text, "GitHub Actions job test (ubuntu-latest) failed on 4f2a9c1d0e7b") ||
		strings.Contains(text, "2026-12-05T12:33") {
		t.Fatalf("digest:\n%s", text)
	}

	// The PR view's checks are the same combined state.
	if got, err := c.checksForSHA(context.Background(), forge.Repo{Owner: "acme", Name: "api"}, sha); err != nil || got != forge.ChecksFailed {
		t.Fatalf("checksForSHA = %s", got)
	}
}
