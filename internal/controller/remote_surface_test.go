package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/store"
)

// The remote client (syre mcp, syred mcp) takes every input the shared schema advertises:
// it used to drop acceptance, blocked_by, repos and hints on create, and report success.
func TestRemoteFleetClientManageWorkKeepsEveryInput(t *testing.T) {
	e := newAuditEnv(t)
	ctx := context.Background()
	st := e.th.st
	if err := st.CreateRepo(ctx, store.Repo{ID: "repo-remote", ProjectIDs: []string{store.DefaultProjectID}, Name: "remote", RemoteURL: "https://example.com/remote.git"}); err != nil {
		t.Fatal(err)
	}
	blocker, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Blocker", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	cli := fleetapi.NewRemoteFleetClient(e.api.URL, auditAdminTok)
	res, err := cli.ManageWork(ctx, fleetapi.ManageWorkInput{Action: "create", Items: []fleetapi.WorkItemInput{{
		Title: "Remote", Kind: string(store.IssueKindFeature), Status: store.IssueStatusBacklog,
		Acceptance: []string{"it works"}, BlockedBy: []string{blocker.ID}, Repos: []string{"remote"}, Agent: "claude",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) != 1 {
		t.Fatalf("results = %+v", res.Results)
	}
	raw, _ := json.Marshal(res.Results[0])
	var row struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatalf("result %s: %v", raw, err)
	}
	tk, err := st.GetIssue(ctx, row.ID)
	if err != nil {
		t.Fatalf("created issue %v: %v", row, err)
	}
	if len(tk.Acceptance) != 1 || tk.Hints.Agent != "claude" {
		t.Fatalf("acceptance=%+v hints=%+v", tk.Acceptance, tk.Hints)
	}
	if edges, _ := st.ListIssueEdges(ctx, tk.ID); len(edges) != 1 || edges[0].BlockedByID != blocker.ID {
		t.Fatalf("edges = %+v", edges)
	}
	if b, _ := st.ListIssueRepoBindings(ctx, tk.ID); len(b) != 1 || b[0].RepoID != "repo-remote" {
		t.Fatalf("repo bindings = %+v", b)
	}

	// Undoing what the user did needs the user's confirmation, which a remote client
	// cannot give.
	_, err = cli.Control(ctx, fleetapi.ControlInput{Scope: "fleet", Action: "resume"}, nil)
	var apiErr *fleetapi.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("remote fleet resume: err = %v, want 403", err)
	}
}
