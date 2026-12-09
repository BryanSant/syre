package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

func TestWorkModelRESTEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "work-rest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	req := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var r *http.Request
		if body != "" {
			r, _ = http.NewRequest(method, ts.URL+path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r, _ = http.NewRequest(method, ts.URL+path, nil)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.UnmarshalRead(resp.Body, &out)
		return resp.StatusCode, out
	}

	// Create & update project with autonomy defaults.
	code, proj := req(http.MethodPost, "/api/projects", `{"name":"Billing","autonomy":{"retry_limit":2,"cross_review":true}}`)
	if _, has := proj["verify_cmd"]; code != http.StatusCreated || has {
		t.Fatalf("POST /api/projects = %d %v", code, proj)
	}
	projID := proj["id"].(string)

	// Register repo under /api/projects/{id}/repos, with a hub-stored pipeline.
	const pipelineJSON = `"[[step]]\nname = \"test\"\nrun = \"go test ./pkg/...\"\n"`
	code, repo := req(http.MethodPost, "/api/projects/"+projID+"/repos", `{"name":"api","remote_url":"https://github.com/acme/api.git","default_branch":"main","pipeline":`+pipelineJSON+`}`)
	if code != http.StatusCreated || repo["remote_url"] != "https://github.com/acme/api.git" || repo["pipeline"] != "[[step]]\nname = \"test\"\nrun = \"go test ./pkg/...\"\n" {
		t.Fatalf("POST repo = %d %v", code, repo)
	}
	repoID := repo["id"].(string)

	// The hub-stored pipeline goes through the pipeline parser: a bad one is refused
	// with the parser's error, and "" clears it.
	code, bad := req(http.MethodPatch, "/api/projects/"+projID+"/repos/"+repoID, `{"pipeline":"[[step]]\nname = \"test\"\nrun = \"\"\n"}`)
	if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(bad["error"]), `step "test" has an empty run`) {
		t.Fatalf("PATCH bad pipeline = %d %v", code, bad)
	}
	code, cleared := req(http.MethodPatch, "/api/projects/"+projID+"/repos/"+repoID, `{"pipeline":""}`)
	if _, has := cleared["pipeline"]; code != http.StatusOK || has {
		t.Fatalf("PATCH clear pipeline = %d %v", code, cleared)
	}

	// Duplicate remote_url returns 409 Conflict.
	code, _ = req(http.MethodPost, "/api/projects/"+projID+"/repos", `{"name":"api2","remote_url":"https://github.com/acme/api.git"}`)
	if code != http.StatusConflict {
		t.Fatalf("duplicate repo = %d, want 409", code)
	}

	// Create initiative -> epic -> two features.
	code, initT := req(http.MethodPost, "/api/issues", `{"project_id":"`+projID+`","kind":"initiative","title":"Autopilot"}`)
	if code != http.StatusCreated {
		t.Fatalf("create initiative = %d %v", code, initT)
	}
	initID := initT["id"].(string)

	code, epicT := req(http.MethodPost, "/api/issues", `{"project_id":"`+projID+`","parent_id":"`+initID+`","kind":"epic","title":"Work model"}`)
	if code != http.StatusCreated {
		t.Fatalf("create epic = %d %v", code, epicT)
	}
	epicID := epicT["id"].(string)

	code, f1 := req(http.MethodPost, "/api/issues", `{"project_id":"`+projID+`","parent_id":"`+epicID+`","kind":"feature","title":"Schema","status":"done"}`)
	if code != http.StatusCreated {
		t.Fatalf("create f1 = %d %v", code, f1)
	}
	f1ID := f1["id"].(string)

	code, f2 := req(http.MethodPost, "/api/issues", `{"project_id":"`+projID+`","parent_id":"`+epicID+`","kind":"feature","title":"Store","status":"ready"}`)
	if code != http.StatusCreated {
		t.Fatalf("create f2 = %d %v", code, f2)
	}
	f2ID := f2["id"].(string)

	// Invalid hierarchy returns 400.
	code, _ = req(http.MethodPost, "/api/issues", `{"project_id":"`+projID+`","parent_id":"`+epicID+`","kind":"initiative","title":"Bad"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid hierarchy = %d, want 400", code)
	}

	// Edges + cycle rejection (409).
	code, _ = req(http.MethodPost, "/api/issues/"+f2ID+"/edges", `{"blocked_by_id":"`+f1ID+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("add edge = %d", code)
	}
	code, _ = req(http.MethodPost, "/api/issues/"+f1ID+"/edges", `{"blocked_by_id":"`+f2ID+`"}`)
	if code != http.StatusConflict {
		t.Fatalf("cycle edge = %d, want 409", code)
	}

	// Repo bindings & external refs.
	code, _ = req(http.MethodPut, "/api/issues/"+f2ID+"/repos/"+repoID, `{"base_branch":"main","target_branch":"feat/store"}`)
	if code != http.StatusOK {
		t.Fatalf("put repo binding = %d", code)
	}
	code, _ = req(http.MethodPost, "/api/issues/"+f2ID+"/refs", `{"tracker":"ka","external_id":"SYR-Y03N8","version":"1"}`)
	if code != http.StatusOK {
		t.Fatalf("put external ref = %d", code)
	}

	// GET /api/issues/{id} for initiative includes computed rollup.
	code, gotInit := req(http.MethodGet, "/api/issues/"+initID, "")
	if code != http.StatusOK {
		t.Fatalf("GET initiative = %d %v", code, gotInit)
	}
	rollup, ok := gotInit["rollup"].(map[string]any)
	if !ok || int(rollup["total"].(float64)) != 2 || int(rollup["done"].(float64)) != 1 {
		t.Fatalf("unexpected initiative rollup: %+v", gotInit["rollup"])
	}

	// List issues filtered by project/parent/status.
	code, listOut := req(http.MethodGet, "/api/issues?project_id="+projID+"&parent_id="+epicID+"&status=ready", "")
	if code != http.StatusOK {
		t.Fatalf("list issues = %d %v", code, listOut)
	}
	issues, _ := listOut["issues"].([]any)
	if len(issues) != 1 {
		t.Fatalf("expected 1 filtered issue, got %d", len(issues))
	}

	// PATCH issue status.
	code, patched := req(http.MethodPatch, "/api/issues/"+f2ID, `{"status":"running"}`)
	if code != http.StatusOK || patched["status"] != string(store.IssueStatusRunning) {
		t.Fatalf("PATCH issue = %d %v", code, patched)
	}

	// Board list carries blocked_by edges and the latest digest line.
	if err := st.CreateTask(ctx, store.Task{
		Agent:      "claude",
		Workdir:    t.TempDir(),
		Prompt:     "land the schema",
		Status:     "completed",
		IssueID:    f2ID,
		DigestJSON: `{"summary":"landed the schema","agent":"claude","machine":"desk","attempt":2,"status":"completed"}`,
	}); err != nil {
		t.Fatal(err)
	}
	code, board := req(http.MethodGet, "/api/issues?project_id="+projID, "")
	if code != http.StatusOK {
		t.Fatalf("board list = %d %v", code, board)
	}
	edges, _ := board["edges"].([]any)
	var sawEdge bool
	for _, raw := range edges {
		e, _ := raw.(map[string]any)
		if e["issue_id"] == f2ID && e["blocked_by_id"] == f1ID {
			sawEdge = true
		}
	}
	if !sawEdge {
		t.Fatalf("board edges missing f2 blocked_by f1: %v", board["edges"])
	}
	digests, _ := board["digests"].([]any)
	var sawDigest bool
	for _, raw := range digests {
		d, _ := raw.(map[string]any)
		if d["issue_id"] == f2ID && d["summary"] == "landed the schema" && d["machine"] == "desk" && d["agent"] == "claude" {
			sawDigest = true
		}
	}
	if !sawDigest {
		t.Fatalf("board digests = %v", board["digests"])
	}

	code, got := req(http.MethodGet, "/api/issues/"+f2ID, "")
	if code != http.StatusOK {
		t.Fatalf("GET issue = %d %v", code, got)
	}
	dig, _ := got["digest"].(map[string]any)
	if dig["summary"] != "landed the schema" {
		t.Fatalf("issue digest = %v", got["digest"])
	}

	code, cmt := req(http.MethodPost, "/api/issues/"+f2ID+"/comments", `{"body":"shipped the schema"}`)
	if code != http.StatusCreated || cmt["body"] != "shipped the schema" || cmt["author"] == "" {
		t.Fatalf("POST comment = %d %v", code, cmt)
	}
	code, comments := req(http.MethodGet, "/api/issues/"+f2ID+"/comments", "")
	if code != http.StatusOK {
		t.Fatalf("GET comments = %d %v", code, comments)
	}
	list, _ := comments["comments"].([]any)
	if len(list) != 1 {
		t.Fatalf("comments = %v", comments)
	}
}

// manage_work cancel on a ref that names a task, not an issue, cancels the task.
func TestManageWorkCancelsATaskRef(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	createQueuedTask(t, th.st, "t-cancel", fleetapi.WorkerSelector{}, false)
	if _, err := th.svc.ManageWork(ctx, fleetapi.ManageWorkInput{
		Action: fleetapi.WorkActionCancel, Items: []fleetapi.WorkItemInput{{ID: "t-cancel"}},
	}); err != nil {
		t.Fatalf("cancel task ref: %v", err)
	}
	got, err := th.st.GetTask(ctx, "t-cancel")
	if err != nil || got.Status != protocol.TaskStatusCanceled {
		t.Fatalf("task = %+v %v, want canceled", got, err)
	}
}
