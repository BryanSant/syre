package controller

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestProjectsBackboneRESTAndMCP(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)

	doJSON := func(method, path, body string) (int, []byte) {
		t.Helper()
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req, err := http.NewRequest(method, cs.ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw jsontext.Value
		_ = json.UnmarshalRead(resp.Body, &raw)
		return resp.StatusCode, raw
	}

	// 1. Built-in default project is named "Ad-hoc".
	code, raw := doJSON(http.MethodGet, "/api/projects", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/projects = %d: %s", code, raw)
	}
	var listResp struct {
		Projects []store.Project `json:"projects"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Projects) != 1 || listResp.Projects[0].Name != "Ad-hoc" || listResp.Projects[0].SID != ids.DefaultProjectSID {
		t.Fatalf("unexpected default projects: %+v", listResp.Projects)
	}

	// 2. Case-insensitive unique project names return 409 Conflict on create & update.
	code, raw = doJSON(http.MethodPost, "/api/projects", `{"name":"Billing"}`)
	if code != http.StatusCreated {
		t.Fatalf("create Billing = %d: %s", code, raw)
	}
	var projBilling store.Project
	_ = json.Unmarshal(raw, &projBilling)

	code, _ = doJSON(http.MethodPost, "/api/projects", `{"name":"billing"}`)
	if code != http.StatusConflict {
		t.Fatalf("duplicate create billing = %d, want 409", code)
	}
	code, _ = doJSON(http.MethodPost, "/api/projects", `{"name":"AD-HOC"}`)
	if code != http.StatusConflict {
		t.Fatalf("duplicate create AD-HOC = %d, want 409", code)
	}

	code, raw = doJSON(http.MethodPost, "/api/projects", `{"name":"Core"}`)
	if code != http.StatusCreated {
		t.Fatalf("create Core = %d: %s", code, raw)
	}
	var projCore store.Project
	_ = json.Unmarshal(raw, &projCore)

	code, _ = doJSON(http.MethodPatch, "/api/projects/"+projCore.ID, `{"name":"BILLING"}`)
	if code != http.StatusConflict {
		t.Fatalf("rename Core -> BILLING = %d, want 409", code)
	}

	// 3. Chat project_id resolution: explicit, issue, task, unambiguous path, ambiguous path, fallback, and PATCH.
	// Register worker with checkouts for path matching.
	now := time.Now().UTC()
	factsJSON, _ := json.Marshal(protocol.MachineFacts{
		Checkouts: []protocol.ReportedCheckout{
			{Path: "/work/billing-api", RemoteURL: "https://github.com/acme/billing-api.git"},
			{Path: "/work/shared-lib", RemoteURL: "https://github.com/acme/shared-lib.git"},
		},
	})
	if err := cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w-1", Name: "box-1", HostGroup: "box-1", OS: "linux", Arch: "amd64",
		Status: store.WorkerOnline, FactsJSON: string(factsJSON), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	repoBilling := store.Repo{ID: ids.UUID(), ProjectIDs: []string{projBilling.ID}, Name: "billing-api", RemoteURL: "https://github.com/acme/billing-api.git"}
	if err := cs.st.CreateRepo(ctx, repoBilling); err != nil {
		t.Fatal(err)
	}
	// Shared repo registered in BOTH Billing and Core (ambiguous!).
	if err := cs.st.CreateRepo(ctx, store.Repo{ID: ids.UUID(), ProjectIDs: []string{projBilling.ID}, Name: "shared", RemoteURL: "https://github.com/acme/shared-lib.git"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ID: ids.UUID(), ProjectIDs: []string{projCore.ID}, Name: "shared", RemoteURL: "https://github.com/acme/shared-lib.git"}); err != nil {
		t.Fatal(err)
	}

	// 3a. Explicit project_id by case-insensitive name.
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Explicit","project_id":"billing"}`)
	if code != http.StatusCreated {
		t.Fatalf("create explicit chat = %d: %s", code, raw)
	}
	var chatExplicit store.ChatSession
	_ = json.Unmarshal(raw, &chatExplicit)
	if chatExplicit.ProjectID != projBilling.ID {
		t.Fatalf("explicit chat project_id = %q, want %q", chatExplicit.ProjectID, projBilling.ID)
	}

	// 3b. Inherited from issue_id.
	tkCore, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: projCore.ID, Kind: store.IssueKindFeature, Title: "Core feat"})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Issue chat","issue_id":"`+tkCore.SID+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create issue chat = %d: %s", code, raw)
	}
	var chatIssue store.ChatSession
	_ = json.Unmarshal(raw, &chatIssue)
	if chatIssue.ProjectID != projCore.ID {
		t.Fatalf("issue chat project_id = %q, want %q", chatIssue.ProjectID, projCore.ID)
	}

	// 3c. Inherited from task_id.
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-core", ProjectID: projCore.ID, WorkerID: "w-1", Agent: "claude", Workdir: "/tmp", Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Task chat","task_id":"t-core"}`)
	if code != http.StatusCreated {
		t.Fatalf("create task chat = %d: %s", code, raw)
	}
	var chatTask store.ChatSession
	_ = json.Unmarshal(raw, &chatTask)
	if chatTask.ProjectID != projCore.ID {
		t.Fatalf("task chat project_id = %q, want %q", chatTask.ProjectID, projCore.ID)
	}

	// 3d. Unambiguous cwd path match.
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Path chat","worker_id":"w-1","cwd":"/work/billing-api/sub"}`)
	if code != http.StatusCreated {
		t.Fatalf("create path chat = %d: %s", code, raw)
	}
	var chatPath store.ChatSession
	_ = json.Unmarshal(raw, &chatPath)
	if chatPath.ProjectID != projBilling.ID {
		t.Fatalf("unambiguous path chat project_id = %q, want %q", chatPath.ProjectID, projBilling.ID)
	}

	// 3e. Ambiguous cwd path match falls back to Ad-hoc.
	code, raw = doJSON(http.MethodPost, "/api/chats", `{"title":"Ambiguous path","worker_id":"w-1","cwd":"/work/shared-lib/pkg"}`)
	if code != http.StatusCreated {
		t.Fatalf("create ambiguous chat = %d: %s", code, raw)
	}
	var chatAmbig store.ChatSession
	_ = json.Unmarshal(raw, &chatAmbig)
	if chatAmbig.ProjectID != store.DefaultProjectID {
		t.Fatalf("ambiguous path chat project_id = %q, want Ad-hoc (%q)", chatAmbig.ProjectID, store.DefaultProjectID)
	}

	// 3f. PATCH /api/chats/{id} updates project_id (by name, SID, or "" -> Ad-hoc) and rejects unknown.
	code, raw = doJSON(http.MethodPatch, "/api/chats/"+chatAmbig.ID, `{"project_id":"CORE"}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH chat project_id = %d: %s", code, raw)
	}
	var patchedChat store.ChatSession
	_ = json.Unmarshal(raw, &patchedChat)
	if patchedChat.ProjectID != projCore.ID {
		t.Fatalf("patched chat project_id = %q, want %q", patchedChat.ProjectID, projCore.ID)
	}
	code, _ = doJSON(http.MethodPatch, "/api/chats/"+chatAmbig.ID, `{"project_id":"no-such-project"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PATCH unknown project_id = %d, want 400", code)
	}
	code, raw = doJSON(http.MethodPatch, "/api/chats/"+chatAmbig.ID, `{"project_id":""}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH empty project_id = %d: %s", code, raw)
	}
	_ = json.Unmarshal(raw, &patchedChat)
	if patchedChat.ProjectID != store.DefaultProjectID {
		t.Fatalf("cleared chat project_id = %q, want Ad-hoc", patchedChat.ProjectID)
	}

	// 4. Moving issues across projects via REST PATCH /api/issues/{id} and MCP manage_work(action=update).
	epic, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: projBilling.ID, Kind: store.IssueKindEpic, Title: "Move Epic"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: projBilling.ID, ParentID: epic.ID, Kind: store.IssueKindFeature, Title: "Move Child"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: child.ID, RepoID: repoBilling.ID}); err != nil {
		t.Fatal(err)
	}

	// REST move epic -> Core (by case-insensitive name).
	code, raw = doJSON(http.MethodPatch, "/api/issues/"+epic.ID, `{"project_id":"core"}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH issue project_id = %d: %s", code, raw)
	}
	var movedEpic store.Issue
	_ = json.Unmarshal(raw, &movedEpic)
	if movedEpic.ProjectID != projCore.ID {
		t.Fatalf("REST moved epic project_id = %q, want %q", movedEpic.ProjectID, projCore.ID)
	}
	gotChild, _ := cs.st.GetIssue(ctx, child.ID)
	if gotChild.ProjectID != projCore.ID {
		t.Fatalf("REST moved child project_id = %q, want %q", gotChild.ProjectID, projCore.ID)
	}
	if bindings, _ := cs.st.ListIssueRepoBindings(ctx, child.ID); len(bindings) != 0 {
		t.Fatalf("child still has repo bindings after REST move: %+v", bindings)
	}

	// MCP manage_work(action=update) moves epic back to Billing using project (case-insensitive).
	svc := NewFleetService(cs.st, cs.h)
	if _, err := svc.ManageWork(ctx, fleetapi.ManageWorkInput{
		Action: "update",
		Items:  []fleetapi.WorkItemInput{{ID: epic.SID, Project: "BILLING"}},
	}); err != nil {
		t.Fatalf("MCP manage_work(update, project): %v", err)
	}
	gotEpicAfterMCP, _ := cs.st.GetIssue(ctx, epic.ID)
	gotChildAfterMCP, _ := cs.st.GetIssue(ctx, child.ID)
	if gotEpicAfterMCP.ProjectID != projBilling.ID || gotChildAfterMCP.ProjectID != projBilling.ID {
		t.Fatalf("MCP move failed: epic=%s child=%s want=%s", gotEpicAfterMCP.ProjectID, gotChildAfterMCP.ProjectID, projBilling.ID)
	}
}

func TestProjectReposM2MRESTMCPAndDisambiguation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)

	doJSON := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, cs.ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw jsontext.Value
		_ = json.UnmarshalRead(resp.Body, &raw)
		return resp.StatusCode, raw
	}

	mkProj := func(name string) store.Project {
		code, raw := doJSON(http.MethodPost, "/api/projects", `{"name":"`+name+`"}`)
		if code != http.StatusCreated {
			t.Fatalf("create %s = %d: %s", name, code, raw)
		}
		var p store.Project
		_ = json.Unmarshal(raw, &p)
		return p
	}
	pA := mkProj("Alpha")
	pB := mkProj("Beta")
	pC := mkProj("Gamma")

	// Register a repo in Alpha.
	code, raw := doJSON(http.MethodPost, "/api/projects/"+pA.ID+"/repos", `{"name":"shared","remote_url":"https://github.com/acme/shared.git","default_branch":"main"}`)
	if code != http.StatusCreated {
		t.Fatalf("create repo = %d: %s", code, raw)
	}
	var repo store.Repo
	_ = json.Unmarshal(raw, &repo)
	if len(repo.ProjectIDs) != 1 || repo.ProjectIDs[0] != pA.ID {
		t.Fatalf("created repo ProjectIDs = %v, want [%s]", repo.ProjectIDs, pA.ID)
	}

	// Attach existing repo to Beta via repo_id (using SID).
	code, raw = doJSON(http.MethodPost, "/api/projects/"+pB.ID+"/repos", `{"repo_id":"`+repo.SID+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("attach repo via repo_id = %d: %s", code, raw)
	}
	var attached store.Repo
	_ = json.Unmarshal(raw, &attached)
	if attached.ID != repo.ID || len(attached.ProjectIDs) != 2 || !attached.HasProject(pA.ID) || !attached.HasProject(pB.ID) {
		t.Fatalf("attached repo = %+v, want id=%s with [pA pB]", attached, repo.ID)
	}

	// Attach same repo to Gamma via normalized remote_url (SSH variant) -> links instead of duplicating.
	code, raw = doJSON(http.MethodPost, "/api/projects/"+pC.ID+"/repos", `{"remote_url":"git@github.com:acme/shared.git"}`)
	if code != http.StatusCreated {
		t.Fatalf("link repo via remote_url = %d: %s", code, raw)
	}
	var linked store.Repo
	_ = json.Unmarshal(raw, &linked)
	if linked.ID != repo.ID || len(linked.ProjectIDs) != 3 {
		t.Fatalf("linked repo = %+v, want id=%s with 3 projects", linked, repo.ID)
	}

	// GET /api/repos lists fleet-wide repos with project_ids.
	code, raw = doJSON(http.MethodGet, "/api/repos", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/repos = %d: %s", code, raw)
	}
	var reposResp struct {
		Repos []store.Repo `json:"repos"`
	}
	_ = json.Unmarshal(raw, &reposResp)
	if len(reposResp.Repos) != 1 || len(reposResp.Repos[0].ProjectIDs) != 3 {
		t.Fatalf("GET /api/repos = %+v, want 1 repo with 3 project_ids", reposResp.Repos)
	}

	// GET /api/fleet includes project_ids on repos.
	code, raw = doJSON(http.MethodGet, "/api/fleet", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/fleet = %d: %s", code, raw)
	}
	var fleetResp struct {
		Repos []store.Repo `json:"repos"`
	}
	_ = json.Unmarshal(raw, &fleetResp)
	if len(fleetResp.Repos) != 1 || len(fleetResp.Repos[0].ProjectIDs) != 3 {
		t.Fatalf("GET /api/fleet repos = %+v, want 1 repo with 3 project_ids", fleetResp.Repos)
	}

	// Detach from Gamma -> repo survives with Alpha and Beta.
	code, raw = doJSON(http.MethodDelete, "/api/projects/"+pC.ID+"/repos/"+repo.ID, "")
	if code != http.StatusOK {
		t.Fatalf("detach from Gamma = %d: %s", code, raw)
	}
	var detachResp struct {
		OK      bool       `json:"ok"`
		Deleted bool       `json:"deleted"`
		Repo    store.Repo `json:"repo"`
	}
	_ = json.Unmarshal(raw, &detachResp)
	if detachResp.Deleted || len(detachResp.Repo.ProjectIDs) != 2 {
		t.Fatalf("detach response = %+v, want deleted=false and 2 project_ids", detachResp)
	}

	// MCP manage_work(action=add_repo) with existing remote_url links instead of failing or duplicating.
	svc := NewFleetService(cs.st, cs.h)
	mcpRes, err := svc.ManageWork(ctx, fleetapi.ManageWorkInput{
		Action: "add_repo",
		Items: []fleetapi.WorkItemInput{
			{Project: pC.Name, RemoteURL: "https://github.com/acme/shared.git"},
		},
	})
	if err != nil {
		t.Fatalf("mcp add_repo existing remote: %v", err)
	}
	if len(mcpRes.Results) != 1 {
		t.Fatalf("mcp add_repo results = %+v, want 1", mcpRes.Results)
	}
	allAfterMCP, _ := cs.st.ListRepos(ctx, "")
	if len(allAfterMCP) != 1 || len(allAfterMCP[0].ProjectIDs) != 3 {
		t.Fatalf("repos after mcp add_repo = %+v, want 1 repo linked to 3 projects", allAfterMCP)
	}

	// Shared-repo disambiguation:
	// Worker has checkouts for shared (3 non-default projects) and solo (1 non-default + Ad-hoc).
	soloRepo := store.Repo{ID: ids.UUID(), ProjectIDs: []string{pA.ID}, Name: "solo", RemoteURL: "https://github.com/acme/solo.git"}
	if err := cs.st.CreateRepo(ctx, soloRepo); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.LinkRepoToProject(ctx, store.DefaultProjectID, soloRepo.ID); err != nil {
		t.Fatal(err)
	}

	factsJSON, _ := json.Marshal(protocol.MachineFacts{
		Checkouts: []protocol.ReportedCheckout{
			{Path: "/work/shared", RemoteURL: "https://github.com/acme/shared.git"},
			{Path: "/work/solo", RemoteURL: "https://github.com/acme/solo.git"},
		},
	})
	if err := cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w-m2m", Name: "box-m2m", HostGroup: "box-m2m", OS: "linux", Arch: "amd64",
		Status: store.WorkerOnline, FactsJSON: string(factsJSON), LastSeenAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Solo repo (1 non-default + Ad-hoc) -> deterministic match to Alpha.
	pid, err := cs.h.resolveChatProjectID(ctx, "", "", "", "", "", "w-m2m", "/work/solo/sub")
	if err != nil || pid != pA.ID {
		t.Fatalf("solo path project = (%q, %v), want %q", pid, err, pA.ID)
	}

	// Shared repo (>1 non-default) started cold -> defaults to Ad-hoc, never guesses.
	pid, err = cs.h.resolveChatProjectID(ctx, "", "", "", "", "", "w-m2m", "/work/shared/pkg")
	if err != nil || pid != store.DefaultProjectID {
		t.Fatalf("shared path cold project = (%q, %v), want Ad-hoc (%q)", pid, err, store.DefaultProjectID)
	}
	pid, err = cs.h.resolveChatProjectID(ctx, "", "", "", "", repo.ID, "", "")
	if err != nil || pid != store.DefaultProjectID {
		t.Fatalf("shared repo_id cold project = (%q, %v), want Ad-hoc (%q)", pid, err, store.DefaultProjectID)
	}

	// Shared repo with explicit project -> inherits that project.
	pid, err = cs.h.resolveChatProjectID(ctx, pB.ID, "", "", "", repo.ID, "w-m2m", "/work/shared")
	if err != nil || pid != pB.ID {
		t.Fatalf("shared repo explicit project = (%q, %v), want %q", pid, err, pB.ID)
	}

	// Unlinking remaining projects deletes the repo row on the final unlink.
	_, _ = doJSON(http.MethodDelete, "/api/projects/"+pC.ID+"/repos/"+repo.ID, "")
	_, _ = doJSON(http.MethodDelete, "/api/projects/"+pB.ID+"/repos/"+repo.ID, "")
	code, raw = doJSON(http.MethodDelete, "/api/projects/"+pA.ID+"/repos/"+repo.ID, "")
	if code != http.StatusOK {
		t.Fatalf("final detach = %d: %s", code, raw)
	}
	var finalResp struct {
		Deleted bool `json:"deleted"`
	}
	_ = json.Unmarshal(raw, &finalResp)
	if !finalResp.Deleted {
		t.Fatalf("final detach deleted = false, want true")
	}
}
