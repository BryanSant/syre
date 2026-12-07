package deploy_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/deploy/gitops"
	"github.com/BryanSant/syre/internal/protocol"
)

// A gitops environment against a real bare git repo standing in for the manifests repo,
// and a fake Argo CD that reads the repo's branch: no hub runs.

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// bareManifests is deploy.ManifestRepos over a local bare repo.
type bareManifests struct {
	t    *testing.T
	bare string
	mu   sync.Mutex
	// conflictOnce makes the first push meet a branch that moved on (someone else's
	// commit lands first).
	conflictOnce bool
	pushes       []string
}

const kustomization = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - deployment.yaml
images:
  - name: shop
    newTag: latest
`

const deploymentYAML = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: shop
spec:
  template:
    spec:
      containers:
        - name: shop
          image: ghcr.io/acme/shop:latest # pinned by Syre
`

func newBareManifests(t *testing.T) *bareManifests {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "manifests.git")
	runGit(t, root, "init", "--quiet", "--bare", "--initial-branch=main", bare)
	work := filepath.Join(root, "seed")
	runGit(t, root, "clone", "--quiet", bare, work)
	_ = os.MkdirAll(filepath.Join(work, "prod"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "prod", "kustomization.yaml"), []byte(kustomization), 0o644)
	_ = os.WriteFile(filepath.Join(work, "prod", "deployment.yaml"), []byte(deploymentYAML), 0o644)
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "--quiet", "-m", "the manifests")
	runGit(t, work, "push", "--quiet", "origin", "HEAD:main")
	return &bareManifests{t: t, bare: bare}
}

func (b *bareManifests) Clone(_ context.Context, _ string, g deploy.GitOps, dir string) error {
	cmd := exec.Command("git", "clone", "--quiet", "--branch", g.Branch, b.bare, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func (b *bareManifests) Push(_ context.Context, _ string, g deploy.GitOps, dir, by string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conflictOnce {
		b.conflictOnce = false
		other := filepath.Join(b.t.TempDir(), "other")
		runGit(b.t, filepath.Dir(other), "clone", "--quiet", "--branch", g.Branch, b.bare, other)
		_ = os.WriteFile(filepath.Join(other, "README.md"), []byte("someone else\n"), 0o644)
		runGit(b.t, other, "add", "-A")
		runGit(b.t, other, "commit", "--quiet", "-m", "someone else's commit")
		runGit(b.t, other, "push", "--quiet", "origin", "HEAD:"+g.Branch)
	}
	cmd := exec.Command("git", "-C", dir, "push", "--quiet", b.bare, "HEAD:refs/heads/"+g.Branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "rejected") {
			return fmt.Errorf("%w: %s", deploy.ErrConflict, out)
		}
		return fmt.Errorf("%w: %s", err, out)
	}
	b.pushes = append(b.pushes, by)
	return nil
}

func (b *bareManifests) file(name string) string {
	return runGit(b.t, b.bare, "show", "main:"+name)
}

func (b *bareManifests) head() string { return runGit(b.t, b.bare, "rev-parse", "main") }

// fakeArgo reports the manifests repo's head as synced, with the health the test sets.
type fakeArgo struct {
	*httptest.Server
	mu        sync.Mutex
	health    gitops.Health
	refreshes int
}

func newFakeArgo(t *testing.T, m *bareManifests) *fakeArgo {
	a := &fakeArgo{health: gitops.HealthHealthy}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer argo-secret-token" || r.URL.Path != "/api/v1/applications/shop-prod" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		a.mu.Lock()
		h := a.health
		if r.URL.Query().Get("refresh") != "" {
			a.refreshes++
		}
		a.mu.Unlock()
		fmt.Fprintf(w, `{"status":{"sync":{"status":"Synced","revision":%q},"health":{"status":%q,"message":"pods crash"}}}`, m.head(), h)
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *fakeArgo) set(h gitops.Health) {
	a.mu.Lock()
	a.health = h
	a.mu.Unlock()
}

const (
	digest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digest2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func imageDeployFile(digest string) string {
	return "[service.shop]\nkind = \"image\"\nimage = \"ghcr.io/acme/shop@" + digest + "\"\n"
}

// The gitops loop on the domain: a release's image digest is committed to the manifests
// repo (kustomize and yaml rules) once a person approved; Argo CD's healthy application
// at that commit ends the deploy succeeded; a degraded one rolls it back with a commit of
// the previous release's digest; a rollback asked for commits the release before.
func TestGitOpsDeploys(t *testing.T) {
	ctx := context.Background()
	m := newBareManifests(t)
	argo := newFakeArgo(t, m)
	w := newWorldWith(t, func(d *deploy.Deps) {
		d.Manifests, d.WorkDir, d.HTTP = m, filepath.Join(t.TempDir(), "gitops"), argo.Client()
	})
	name, kind, gitopsDeployer := "production", deploy.KindProduction, deploy.DeployerGitOps
	edits := []deploy.GitOpsEdit{
		{Rule: gitops.KindKustomize, Service: "shop", Name: "shop"},
		{Rule: gitops.KindYAML, Service: "shop", File: "deployment.yaml", Key: "spec.template.spec.containers[name=shop].image"},
	}
	cfg := &deploy.GitOps{Repo: "manifests", Branch: "main", Path: "prod", Edits: edits,
		ArgoCD: &deploy.ArgoCD{URL: argo.URL, Application: "shop-prod", SecretSet: "argocd"}}

	// Refusals: no edits; a target machine; a gitops config on a syred environment.
	bad := *cfg
	bad.Edits = nil
	if _, err := w.svc.CreateEnvironment(ctx, "Factory", deploy.EnvironmentInput{Name: &name, Kind: &kind, Deployer: &gitopsDeployer, GitOps: &bad}); !errors.Is(err, deploy.ErrInvalid) {
		t.Fatalf("no edits: %v", err)
	}
	syred := deploy.DeployerSyred
	if _, err := w.svc.CreateEnvironment(ctx, "Factory", deploy.EnvironmentInput{Name: &name, Kind: &kind, Deployer: &syred, GitOps: cfg}); !errors.Is(err, deploy.ErrInvalid) {
		t.Fatalf("gitops on syred: %v", err)
	}
	env, err := w.svc.CreateEnvironment(ctx, "Factory", deploy.EnvironmentInput{Name: &name, Kind: &kind, Deployer: &gitopsDeployer, GitOps: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if env.GitOps.RepoID != "repo-k8s" || env.GitOps.Edits[0].File != gitops.DefaultKustomization || !env.RequiresApproval {
		t.Fatalf("environment %+v %+v", env, env.GitOps)
	}
	if _, err := w.svc.AddTarget(ctx, env.SID, "serve"); err == nil || !strings.Contains(err.Error(), "gitops environment") {
		t.Fatalf("a target on a gitops environment: %v", err)
	}
	if _, err := w.svc.PutSecretSet(ctx, env.ID, "argocd", deploy.SecretSetInput{Values: map[string]string{deploy.ArgoTokenKey: "argo-secret-token"}}); err != nil {
		t.Fatal(err)
	}

	release := func(sha, digest string) deploy.Deploy {
		t.Helper()
		if err := w.bus.Publish(ctx, runEnded("repo-web", "web", sha, string(protocol.PipelinePassed), imageDeployFile(digest), time.Now().UTC())); err != nil {
			t.Fatal(err)
		}
		w.flush(t)
		ds, err := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: env.ID, Limit: 1})
		if err != nil || len(ds) != 1 || ds[0].State != protocol.DeployAwaitingApproval {
			t.Fatalf("deploys %+v %v", ds, err)
		}
		return ds[0]
	}
	step := func(id string, want protocol.DeployState) deploy.Deploy {
		t.Helper()
		var d deploy.Deploy
		for range 5 {
			w.svc.StepGitOps(ctx)
			if d, err = w.svc.Deploy(ctx, id); err != nil {
				t.Fatal(err)
			}
			if d.State == want {
				return d
			}
		}
		t.Fatalf("deploy %s is %s (%s), want %s; gitops %+v", d.SID, d.State, d.Error, want, d.GitOps)
		return d
	}

	// Release 1: approved by alice; the first push meets someone else's commit and is made
	// again on a fresh clone.
	m.conflictOnce = true
	d1 := release(strings.Repeat("1", 40), digest1)
	if _, err := w.svc.Approve(ctx, d1.SID, "alice"); err != nil {
		t.Fatal(err)
	}
	d1 = step(d1.ID, protocol.DeploySucceeded)
	if d1.GitOps == nil || d1.GitOps.Commit != m.head() || len(d1.GitOps.Files) != 2 || d1.GitOps.Argo == nil || d1.GitOps.Argo.Health != gitops.HealthHealthy {
		t.Fatalf("deploy 1 gitops %+v", d1.GitOps)
	}
	if !strings.Contains(m.file("prod/kustomization.yaml"), "digest: "+digest1) ||
		!strings.Contains(m.file("prod/deployment.yaml"), "image: ghcr.io/acme/shop@"+digest1+" # pinned by Syre") {
		t.Fatalf("manifests after release 1:\n%s\n%s", m.file("prod/kustomization.yaml"), m.file("prod/deployment.yaml"))
	}
	if m.file("README.md") != "someone else" {
		t.Fatal("the other commit was lost")
	}
	msg := runGit(t, m.bare, "log", "-1", "--format=%B", "main")
	rel1, _ := w.svc.Release(ctx, d1.ReleaseID)
	for _, want := range []string{"Deploy release " + rel1.SID + " of Factory to production", "Approved by alice.",
		"web " + strings.Repeat("1", 40), "ghcr.io/acme/shop@" + digest1, "Syre-Deploy: " + d1.SID} {
		if !strings.Contains(msg, want) {
			t.Fatalf("commit message lacks %q:\n%s", want, msg)
		}
	}
	if len(m.pushes) != 1 || m.pushes[0] != "alice" {
		t.Fatalf("pushes %v", m.pushes)
	}

	// Release 2 succeeds too.
	d2 := release(strings.Repeat("2", 40), digest2)
	if _, err := w.svc.Approve(ctx, d2.SID, "bob"); err != nil {
		t.Fatal(err)
	}
	d2 = step(d2.ID, protocol.DeploySucceeded)
	if !strings.Contains(m.file("prod/deployment.yaml"), digest2) {
		t.Fatal("release 2 not in the manifests")
	}

	// Release 3 is degraded in the cluster: rolled back to release 2's digest by a commit.
	argo.set(gitops.HealthDegraded)
	const digest3 = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	d3 := release(strings.Repeat("3", 40), digest3)
	if _, err := w.svc.Approve(ctx, d3.SID, "bob"); err != nil {
		t.Fatal(err)
	}
	d3 = step(d3.ID, protocol.DeployRolledBack)
	if d3.GitOps.RollbackCommit == "" || d3.GitOps.RollbackCommit != m.head() || !strings.Contains(d3.Error, "degraded") {
		t.Fatalf("deploy 3 %+v %+v", d3, d3.GitOps)
	}
	if f := m.file("prod/deployment.yaml"); !strings.Contains(f, digest2) || strings.Contains(f, digest3) {
		t.Fatalf("after the rollback:\n%s", f)
	}
	if msg := runGit(t, m.bare, "log", "-1", "--format=%B", "main"); !strings.Contains(msg, "Syre-Rollback: "+d3.SID) {
		t.Fatalf("rollback message:\n%s", msg)
	}

	// A rollback asked for: the release before release 2 (release 1) is committed again.
	argo.set(gitops.HealthHealthy)
	rb, err := w.svc.Rollback(ctx, "", env.SID, "carol")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Approve(ctx, rb.SID, "dave"); err != nil {
		t.Fatal(err)
	}
	rb = step(rb.ID, protocol.DeploySucceeded)
	if rb.ReleaseID != d1.ReleaseID || rb.Trigger != deploy.TriggerRollback || !strings.Contains(m.file("prod/deployment.yaml"), digest1) {
		t.Fatalf("rollback %+v", rb)
	}
	if cur, _ := w.svc.CurrentRelease(ctx, env.ID); cur != d1.ReleaseID {
		t.Fatalf("current release %s, want %s", cur, d1.ReleaseID)
	}
}

// A syred environment refuses a release of image services, and a gitops one a release of
// binary services, before anyone is asked to approve.
func TestDeployersRefuseOtherKinds(t *testing.T) {
	ctx := context.Background()
	w := newWorldWith(t, func(d *deploy.Deps) { d.Manifests = newBareManifests(t) })
	staging, _ := setUp(t, w)
	if err := w.bus.Publish(ctx, runEnded("repo-web", "web", shaA, string(protocol.PipelinePassed), imageDeployFile(digest1), time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	w.flush(t)
	ds, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: staging.ID, Limit: 1})
	if len(ds) != 1 || ds[0].State != protocol.DeployFailed || !strings.Contains(ds[0].Error, "image service") {
		t.Fatalf("staging deploys %+v", ds)
	}
}
