package forgejo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/forge"
)

// A recorded combined status: Forgejo Actions passed, an external CI still runs.
func TestCommitChecks(t *testing.T) {
	const sha = "4f2a9c1d0e7b6a5f4e3d2c1b0a9d8c7b6a5f4e3d"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/acme/api/commits/"+sha+"/status" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{
			"state": "pending",
			"sha": "` + sha + `",
			"total_count": 2,
			"statuses": [
				{"id": 901, "status": "success", "target_url": "https://codeberg.org/acme/api/actions/runs/55/jobs/0", "description": "Successful in 1m2s",
				 "context": "ci / test (push)", "creator": {"login": "acme-bot"}, "created_at": "2026-12-05T12:31:00Z", "updated_at": "2026-12-05T12:32:02Z"},
				{"id": 902, "status": "pending", "target_url": "https://woodpecker.acme.dev/repos/4/pipeline/31", "description": "Pipeline is running",
				 "context": "ci/woodpecker/push/build", "created_at": "2026-12-05T12:31:01Z", "updated_at": "2026-12-05T12:31:01Z"}
			]
		}`))
	}))
	defer srv.Close()
	c := New(forge.Repo{Kind: forge.Forgejo, Host: "codeberg.org", APIBase: srv.URL + "/api/v1"}, "tok", srv.Client())
	st, err := c.CommitChecks(context.Background(), forge.Repo{Owner: "acme", Name: "api"}, sha)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != forge.ChecksPending || len(st.Checks) != 2 || st.Checks[0].State != forge.ChecksPassed || st.Failure != nil {
		t.Fatalf("checks = %+v", st)
	}
}
