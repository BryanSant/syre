package controller

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// API paths, query parameters and bodies accept an entity's id or its sid, and responses
// carry both.
func TestAPIAcceptsIDOrSID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "refs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Hub().Close()

	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rd)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}

	wid := ids.UUID()
	if err := st.UpsertWorker(ctx, store.Worker{ID: wid, Name: "box", HostGroup: "box", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	w, _ := st.GetWorker(ctx, wid)
	if err := st.CreateTask(ctx, store.Task{WorkerID: wid, Agent: "mock", Workdir: "/r", Prompt: "p"}); err != nil {
		t.Fatal(err)
	}
	tasks, _ := st.ListTasks(ctx, "", "", 1)
	task := tasks[0]

	// GET /api/tasks/{id} and /api/tasks/{sid} return the same task with both identifiers.
	for _, ref := range []string{task.ID, task.SID} {
		code, body := call(http.MethodGet, "/api/tasks/"+ref, "")
		if code != http.StatusOK || body["task_id"] != task.ID || body["task_sid"] != task.SID {
			t.Fatalf("GET /api/tasks/%s = %d %v", ref, code, body)
		}
	}
	if code, _ := call(http.MethodGet, "/api/tasks/tzzzzz", ""); code != http.StatusNotFound {
		t.Fatalf("GET unknown task sid = %d, want 404", code)
	}

	// ?worker_id= accepts the worker's sid; list items carry both task and worker sids.
	code, body := call(http.MethodGet, "/api/tasks?worker_id="+w.SID, "")
	items, _ := body["tasks"].([]any)
	if code != http.StatusOK || len(items) != 1 {
		t.Fatalf("GET /api/tasks?worker_id=%s = %d %v", w.SID, code, body)
	}
	item := items[0].(map[string]any)
	if item["task_id"] != task.ID || item["task_sid"] != task.SID || item["worker_id"] != wid || item["worker_sid"] != w.SID {
		t.Fatalf("task list item = %v", item)
	}

	// Chats: POST returns both; GET by id and by sid.
	code, chat := call(http.MethodPost, "/api/chats", `{"backend":"api","title":"x"}`)
	chatID, _ := chat["id"].(string)
	chatSID, _ := chat["sid"].(string)
	if code != http.StatusCreated || !ids.IsUUIDv7(chatID) || !ids.Valid(ids.Chat, chatSID) {
		t.Fatalf("POST /api/chats = %d %v", code, chat)
	}
	for _, ref := range []string{chatID, chatSID} {
		code, body := call(http.MethodGet, "/api/chats/"+ref, "")
		if code != http.StatusOK || body["id"] != chatID || body["sid"] != chatSID {
			t.Fatalf("GET /api/chats/%s = %d %v", ref, code, body)
		}
	}

	// Bodies & nested paths: project and repo created and deleted by sid.
	code, proj := call(http.MethodPost, "/api/projects", `{"name":"app"}`)
	projID, _ := proj["id"].(string)
	projSID, _ := proj["sid"].(string)
	if code != http.StatusCreated || !ids.IsUUIDv7(projID) || !ids.Valid(ids.Project, projSID) {
		t.Fatalf("POST /api/projects = %d %v", code, proj)
	}
	code, repo := call(http.MethodPost, "/api/projects/"+projSID+"/repos", `{"name":"api","remote_url":"https://github.com/org/api.git"}`)
	repoSID, _ := repo["sid"].(string)
	repoProjects, _ := repo["project_ids"].([]any)
	if code != http.StatusCreated || len(repoProjects) != 1 || repoProjects[0] != projID || !ids.Valid(ids.Repo, repoSID) {
		t.Fatalf("POST /api/projects/%s/repos = %d %v", projSID, code, repo)
	}
	code, tk := call(http.MethodPost, "/api/issues", `{"project_id":"`+projSID+`","kind":"feature","title":"Ship"}`)
	tkSID, _ := tk["sid"].(string)
	if code != http.StatusCreated || tk["project_id"] != projID || !ids.Valid(ids.Issue, tkSID) {
		t.Fatalf("POST /api/issues with project sid = %d %v", code, tk)
	}

	// DELETE by sid.
	if code, _ := call(http.MethodDelete, "/api/issues/"+tkSID, ""); code != http.StatusOK {
		t.Fatalf("DELETE issue by sid = %d", code)
	}
	if code, _ := call(http.MethodDelete, "/api/projects/"+projSID+"/repos/"+repoSID, ""); code != http.StatusOK {
		t.Fatalf("DELETE repo by sid = %d", code)
	}
	if code, _ := call(http.MethodDelete, "/api/projects/"+projSID, ""); code != http.StatusOK {
		t.Fatalf("DELETE project by sid = %d", code)
	}
}

// An external ID used by issues in two projects names neither: REST lookups by it are a
// 409 that says so (the Syre ID still works), never a 404 or an arbitrary pick.
func TestIssueLookupByAmbiguousExternalIDIsConflict(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	var issues []store.Issue
	for _, name := range []string{"Platform", "Ops"} {
		if err := cs.st.CreateProject(ctx, store.Project{Name: name}); err != nil {
			t.Fatal(err)
		}
		projs, _ := cs.st.ListProjects(ctx)
		tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: projs[len(projs)-1].ID, Kind: store.IssueKindFeature, Title: "Fix compiler warnings", ExternalID: "PLAT-1043"})
		if err != nil {
			t.Fatal(err)
		}
		issues = append(issues, tk)
	}
	for _, path := range []string{"/api/issues/PLAT-1043", "/api/issues/plat-1043-fix-compiler-warnings", "/api/issues/PLAT-1043/comments"} {
		code, raw := cs.api(t, http.MethodGet, path, nil)
		if code != http.StatusConflict || !strings.Contains(string(raw), "names more than one issue") {
			t.Fatalf("GET %s: %d %s, want 409 naming the ambiguity", path, code, raw)
		}
	}
	if code, raw := cs.api(t, http.MethodGet, "/api/issues/"+strings.ToUpper(issues[0].SID)+"-"+issues[0].Slug, nil); code != http.StatusOK {
		t.Fatalf("by Syre reference: %d %s", code, raw)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/issues/NOPE-1", nil); code != http.StatusNotFound {
		t.Fatalf("unknown ref: %d, want 404", code)
	}
}
