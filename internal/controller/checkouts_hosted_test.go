package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A checkout of a hub-hosted repo (remote = the hub's URL) resolves to its repo and
// project, so per-project settings such as the shell policy apply to it.
func TestPathOfHostedRepoCheckoutResolvesProject(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	code, raw := cs.api(t, http.MethodPost, "/api/projects", map[string]any{"name": "Hosted"})
	var proj store.Project
	if code != http.StatusCreated || json.Unmarshal(raw, &proj) != nil {
		t.Fatalf("create project: %d %s", code, raw)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "api"})
	var created struct {
		store.Repo
		CloneURL string `json:"clone_url"`
	}
	if code != http.StatusCreated || json.Unmarshal(raw, &created) != nil {
		t.Fatalf("create hosted repo: %d %s", code, raw)
	}
	cs.h.setWorkerCheckouts("w-1", []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: created.CloneURL}})

	if r, ok := cs.h.repoForPath(ctx, "w-1", "/src/api/cmd"); !ok || r.ID != created.ID {
		t.Fatalf("repoForPath = %+v, %v", r, ok)
	}
	if pid, ok := cs.h.unambiguousProjectForPath(ctx, "w-1", "/src/api/cmd"); !ok || pid != proj.ID {
		t.Fatalf("unambiguousProjectForPath = %q, %v; want %s", pid, ok, proj.ID)
	}
	if _, ok := cs.h.unambiguousProjectForPath(ctx, "w-1", "/elsewhere"); ok {
		t.Fatal("a path outside every checkout resolved to a project")
	}
}
