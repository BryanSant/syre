package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A gitops environment backed by a repo the hub hosts (docs/design/gitops.md): a
// release's image digest reaches production as a commit to the manifests repo, made by
// the hub after a person's approval and pushed through the git host (so the push is
// recorded like any other); the commit names the release, its commit and the approver;
// a rollback asked for commits the release before. No machine is involved.
func TestGitOpsDeployEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	rest := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var proj store.Project
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects", map[string]any{"name": "Shop"}, http.StatusCreated), &proj)
	type created struct {
		store.Repo
		CloneURL string `json:"clone_url"`
	}
	var app, manifests created
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "app"}, http.StatusCreated), &app)
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "manifests"}, http.StatusCreated), &manifests)

	// The manifests: a kustomization and a deployment, pushed by a person.
	work := filepath.Join(t.TempDir(), "work")
	gittest.Run(t, t.TempDir(), "clone", "-q", manifests.CloneURL, work)
	if err := os.MkdirAll(filepath.Join(work, "k8s"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"k8s/kustomization.yaml": "resources:\n  - deployment.yaml\nimages:\n  - name: shop\n    newTag: latest\n",
		"k8s/deployment.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: shop\nspec:\n  template:\n    spec:\n      containers:\n" +
			"        - name: shop\n          image: ghcr.io/acme/shop:latest\n",
	} {
		if err := os.WriteFile(filepath.Join(work, filepath.FromSlash(name)), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, work, "add", "-A")
	gittest.Run(t, work, "commit", "-q", "-m", "manifests")
	gittest.Run(t, work, "push", "-q", "origin", "main")

	// Production deploys by gitops; it takes no machine.
	var prod deploy.EnvironmentView
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/environments", map[string]any{
		"name": "production", "kind": "production", "deployer": "gitops",
		"gitops": map[string]any{"repo": "manifests", "branch": "main", "path": "k8s", "edits": []map[string]any{
			{"rule": "kustomize", "service": "shop", "name": "shop"},
			{"rule": "yaml", "service": "shop", "file": "deployment.yaml", "key": "spec.template.spec.containers[name=shop].image"},
		}},
	}, http.StatusCreated), &prod)
	if prod.Deployer != deploy.DeployerGitOps || prod.GitOps == nil || prod.GitOps.Repo != "manifests" || !prod.RequiresApproval {
		t.Fatalf("environment %+v", prod.Environment)
	}
	rest(http.MethodPost, "/api/environments/"+prod.SID+"/targets", map[string]any{"machine": "anything"}, http.StatusBadRequest)

	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	release := func(sha, dg string) deploy.Deploy {
		t.Helper()
		if err := cs.h.mods.bus.Publish(ctx, pipeline.RunFinished{RunID: "run-" + sha[:4], RunSID: "pl" + sha[:5], ProjectID: proj.ID, RepoID: app.ID,
			Repo: "app", Ref: "main", SHA: sha, DefaultBranch: true, State: protocol.PipelinePassed,
			DeployFile: "[service.shop]\nkind = \"image\"\nimage = \"ghcr.io/acme/shop@" + dg + "\"\n", FinishedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		return waitDeploy(t, cs, prod.ID, protocol.DeployAwaitingApproval)
	}
	pull := func() {
		t.Helper()
		gittest.Run(t, work, "pull", "-q", "--ff-only", "origin", "main")
	}
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Release 1: approved over REST; the hub commits and pushes; the deploy succeeds.
	shaA := strings.Repeat("a", 40)
	d1 := release(shaA, digest("1"))
	rest(http.MethodPost, "/api/deploys/"+d1.SID+"/approve", map[string]any{}, http.StatusOK)
	d1 = waitDeployWithin(t, cs, prod.ID, protocol.DeploySucceeded, 20*time.Second)
	pull()
	if k := read("k8s/kustomization.yaml"); !strings.Contains(k, "digest: "+digest("1")) || !strings.Contains(k, "newName: ghcr.io/acme/shop") || strings.Contains(k, "newTag") {
		t.Fatalf("kustomization:\n%s", k)
	}
	if dep := read("k8s/deployment.yaml"); !strings.Contains(dep, "image: ghcr.io/acme/shop@"+digest("1")) {
		t.Fatalf("deployment:\n%s", dep)
	}
	msg := gittest.Run(t, work, "log", "-1", "--format=%B")
	rel1, err := cs.h.mods.deploys.Release(ctx, d1.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Deploy release " + rel1.SID + " of Shop to production", "app " + shaA, "Approved by " + d1.Approver + ".",
		"Syre-Deploy: " + d1.SID} {
		if !strings.Contains(msg, want) {
			t.Fatalf("commit message lacks %q:\n%s", want, msg)
		}
	}
	if d1.Approver == "" || d1.GitOps == nil || d1.GitOps.Commit != gittest.Run(t, work, "rev-parse", "HEAD") {
		t.Fatalf("deploy 1 %+v %+v", d1, d1.GitOps)
	}
	// The push went through the git host: its refs are recorded.
	hosted, err := cs.h.mods.githost.Get(ctx, manifests.ID)
	if err != nil {
		t.Fatal(err)
	}
	if refs, err := cs.h.mods.githost.Snapshot(ctx, cs.h.mods.githost.Path(hosted)); err != nil || refs["refs/heads/main"] != d1.GitOps.Commit {
		t.Fatalf("hosted refs %v %v", refs, err)
	}

	// Release 2.
	d2 := release(strings.Repeat("b", 40), digest("2"))
	rest(http.MethodPost, "/api/deploys/"+d2.SID+"/approve", map[string]any{}, http.StatusOK)
	waitDeployWithin(t, cs, prod.ID, protocol.DeploySucceeded, 20*time.Second)
	pull()
	if !strings.Contains(read("k8s/deployment.yaml"), digest("2")) {
		t.Fatal("release 2 is not in the manifests")
	}

	// A rollback asked for: release 1's digest is committed again, after an approval.
	var rb deploy.Deploy
	_ = json.Unmarshal(rest(http.MethodPost, "/api/environments/"+prod.SID+"/rollback", nil, http.StatusCreated), &rb)
	rb = waitDeploy(t, cs, prod.ID, protocol.DeployAwaitingApproval)
	rest(http.MethodPost, "/api/deploys/"+rb.SID+"/approve", map[string]any{}, http.StatusOK)
	rb = waitDeployWithin(t, cs, prod.ID, protocol.DeploySucceeded, 20*time.Second)
	if rb.Trigger != deploy.TriggerRollback || rb.ReleaseID != d1.ReleaseID {
		t.Fatalf("rollback %+v", rb)
	}
	pull()
	if dep := read("k8s/deployment.yaml"); !strings.Contains(dep, digest("1")) || strings.Contains(dep, digest("2")) {
		t.Fatalf("deployment after the rollback:\n%s", dep)
	}
	if msg := gittest.Run(t, work, "log", "-1", "--format=%B"); !strings.Contains(msg, "(rollback)") || !strings.Contains(msg, "Syre-Deploy: "+rb.SID) {
		t.Fatalf("rollback commit message:\n%s", msg)
	}
}
