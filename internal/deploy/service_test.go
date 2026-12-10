package deploy_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/deploy/deploysql"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/fleet/fleettest"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The deploy domain against fakes of everything it reaches outside itself (the legacy
// core's projects and machines, the pipeline domain's artifacts, the fleet, the secret
// key), over its own SQLite store: no hub runs.

type fakeProjects struct{ repos []deploy.Repo }

// fakeRegistries mints a pull token per reference asked. With entered set, a mint says
// it began on entered and then waits for its ctx to end (minting that hangs).
type fakeRegistries struct {
	mu      sync.Mutex
	asked   []string
	entered chan struct{}
	running int
}

func (r *fakeRegistries) PullCredential(ctx context.Context, reference string) (oci.Credential, time.Time, bool, error) {
	r.mu.Lock()
	r.asked = append(r.asked, reference)
	entered := r.entered
	if entered != nil {
		r.running++
	}
	r.mu.Unlock()
	if entered != nil {
		defer func() {
			r.mu.Lock()
			r.running--
			r.mu.Unlock()
		}()
		entered <- struct{}{}
		<-ctx.Done()
		return oci.Credential{}, time.Time{}, false, ctx.Err()
	}
	if strings.HasPrefix(reference, "docker.io/") {
		return oci.Credential{}, time.Time{}, false, nil
	}
	return oci.Credential{Token: "pull-token"}, time.Now().Add(5 * time.Minute), true, nil
}

func (p fakeProjects) Project(_ context.Context, id string) (deploy.Project, error) {
	if id != "proj-1" {
		return deploy.Project{}, fmt.Errorf("%w: project %s", deploy.ErrNotFound, id)
	}
	return deploy.Project{ID: id, Name: "Factory"}, nil
}
func (p fakeProjects) FindProject(ctx context.Context, ref string) (deploy.Project, error) {
	if ref == "Factory" {
		ref = "proj-1"
	}
	return p.Project(ctx, ref)
}
func (p fakeProjects) Repos(context.Context, string) ([]deploy.Repo, error) { return p.repos, nil }

// machines: m-dev runs agents (dedicated), m-serve and m-serve2 are serving, m-ctl is
// control-only (no deploy work).
type fakeMachines struct{}

func (fakeMachines) Machine(_ context.Context, ref string) (deploy.Machine, error) {
	switch ref {
	case "m-dev", "dev":
		return deploy.Machine{ID: "m-dev", Name: "dev", Role: protocol.MachineRoleDedicated, AllowsDeploy: true}, nil
	case "m-serve", "serve":
		return deploy.Machine{ID: "m-serve", Name: "serve", Role: protocol.MachineRoleServing, AllowsDeploy: true}, nil
	case "m-serve2", "serve2":
		return deploy.Machine{ID: "m-serve2", Name: "serve2", Role: protocol.MachineRoleServing, AllowsDeploy: true}, nil
	case "m-ctl", "ctl":
		return deploy.Machine{ID: "m-ctl", Name: "ctl", Role: protocol.MachineRoleControlOnly}, nil
	}
	return deploy.Machine{}, fmt.Errorf("%w: machine %s", deploy.ErrNotFound, ref)
}

// fakeArtifacts knows the artifacts and images of (repo, sha, name).
type fakeArtifacts map[string]any

func (a fakeArtifacts) FindArtifact(_ context.Context, repoID, sha, name string) (pipeline.Artifact, error) {
	if art, ok := a[repoID+"@"+sha+"/"+name].(pipeline.Artifact); ok {
		return art, nil
	}
	return pipeline.Artifact{}, fmt.Errorf("%w: artifact %s", pipeline.ErrNotFound, name)
}

func (a fakeArtifacts) FindImage(_ context.Context, repoID, sha, name string) (pipeline.Image, error) {
	if img, ok := a[repoID+"@"+sha+"/image:"+name].(pipeline.Image); ok {
		return img, nil
	}
	return pipeline.Image{}, fmt.Errorf("%w: image %s", pipeline.ErrNotFound, name)
}

func (a fakeArtifacts) add(repoID, sha, name, content string) pipeline.Artifact {
	art := pipeline.Artifact{RepoID: repoID, SHA: sha, Name: name, Digest: string(blob.DigestOf([]byte(content))), Size: int64(len(content))}
	a[repoID+"@"+sha+"/"+name] = art
	return art
}

// addImage records an image of (repo, sha) whose manifest is content and which reaches
// the blobs blobs.
func (a fakeArtifacts) addImage(repoID, sha, name, content string, blobs ...string) pipeline.Image {
	img := pipeline.Image{RepoID: repoID, SHA: sha, ImageFile: pipeline.ImageFile{Name: name, Digest: string(blob.DigestOf([]byte(content))),
		MediaType: "application/vnd.oci.image.manifest.v1+json", ManifestSize: int64(len(content)), Size: int64(len(content)) + 1000, Reference: "factory/" + name + ":" + sha, Blobs: blobs}}
	a[repoID+"@"+sha+"/image:"+name] = img
	return img
}

// fakeSealer seals reversibly, bound to the set.
type fakeSealer struct{}

func (fakeSealer) Seal(id, pt string) (string, error) {
	b := []byte(pt)
	for i := range b {
		b[i] ^= 0x5a
	}
	return fmt.Sprintf("sealed:%s:%x", id, b), nil
}
func (fakeSealer) Open(id, sealed string) (string, error) {
	var hexed string
	if _, err := fmt.Sscanf(sealed, "sealed:"+id+":%s", &hexed); err != nil {
		return "", fmt.Errorf("not sealed for %s", id)
	}
	var b []byte
	if _, err := fmt.Sscanf(hexed, "%x", &b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] ^= 0x5a
	}
	return string(b), nil
}

// fakeChecks is the external CI of commits (by sha); a commit it does not know has none,
// one in errs cannot be read.
type fakeChecks struct {
	mu    sync.Mutex
	state map[string]deploy.ExternalCheck
	errs  map[string]error
	calls int
}

func (c *fakeChecks) CommitChecks(_ context.Context, _, sha string) (deploy.ExternalCheck, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if err := c.errs[sha]; err != nil {
		return deploy.ExternalCheck{}, err
	}
	if st, ok := c.state[sha]; ok {
		return st, nil
	}
	return deploy.ExternalCheck{State: deploy.ExternalNone}, nil
}

func (c *fakeChecks) set(sha string, st deploy.ExternalCheck) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state[sha] = st
}

type world struct {
	svc    *deploy.Service
	bg     *group
	checks *fakeChecks
	regs   *fakeRegistries
	fleet  *fleettest.Fleet
	bus    *events.Bus
	db     *sqlite.SQLiteStore
	arts   fakeArtifacts
	// got are the events the bus delivered, by type.
	mu  sync.Mutex
	got map[string][]any
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t, nil)
}

// newWorldWith is newWorld with deps changed by more (gitops' manifests repos).
func newWorldWith(t *testing.T, more func(*deploy.Deps)) *world {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	bus := events.New(ob, nil)
	ff := fleettest.New()
	w := &world{fleet: ff, bus: bus, db: db, arts: fakeArtifacts{}, got: map[string][]any{},
		checks: &fakeChecks{state: map[string]deploy.ExternalCheck{}, errs: map[string]error{}}}
	w.regs = &fakeRegistries{}
	w.bg = newGroup(t)
	deps := deploy.Deps{Store: deploysql.New(db.DB(), ob), Fleet: ff, Events: bus, Checks: w.checks, Registries: w.regs, Background: w.bg,
		Projects: fakeProjects{repos: []deploy.Repo{{ID: "repo-api", Name: "api"}, {ID: "repo-web", Name: "web"}, {ID: "repo-k8s", Name: "manifests"}}},
		Machines: fakeMachines{}, Artifacts: w.arts, Secrets: fakeSealer{}}
	if more != nil {
		more(&deps)
	}
	w.svc = deploy.New(deps)
	events.On(bus, "deploy.release-passed-runs", w.svc.OnRunFinished)
	events.On(bus, "deploy.deploy-new-release", w.svc.OnReleaseCreated)
	events.On(bus, "deploy.promote-succeeded", w.svc.OnDeployFinished)
	events.On(bus, "test.requested", func(_ context.Context, _ events.Meta, ev deploy.DeployRequested) error {
		w.record(ev.EventType(), ev)
		return nil
	})
	events.On(bus, "test.finished", func(_ context.Context, _ events.Meta, ev deploy.DeployFinished) error {
		w.record(ev.EventType(), ev)
		return nil
	})
	return w
}

func (w *world) record(typ string, ev any) {
	w.mu.Lock()
	w.got[typ] = append(w.got[typ], ev)
	w.mu.Unlock()
}

func (w *world) flush(t *testing.T) {
	t.Helper()
	for range 4 { // a handler's event is delivered on the next flush
		if err := w.bus.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func (w *world) schedule() *fleettest.Placer {
	p := &fleettest.Placer{}
	w.svc.Schedule(context.Background(), p)
	return p
}

const apiDeployFile = `
[service.api]
kind = "binary"
artifact = "api-linux-amd64"
run = "{bin} serve --port 8080"
secrets = "api"

[service.api.health]
http = "http://127.0.0.1:8080/healthz"
interval = "10s"
timeout = "2s"
start_grace = "5s"

[[service.api.log]]
match = "panic:"
`

const shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func runEnded(repoID, repo, sha, state, deployFile string, at time.Time) pipeline.RunFinished {
	return pipeline.RunFinished{RunID: "run-" + sha[:4], RunSID: "pl" + sha[:5], ProjectID: "proj-1", RepoID: repoID, Repo: repo,
		Ref: "main", SHA: sha, DefaultBranch: true, State: state, DeployFile: deployFile, FinishedAt: at}
}

// setUp makes staging (on dev) and production (on serve) with the api secret set in both.
func setUp(t *testing.T, w *world) (staging, production deploy.Environment) {
	t.Helper()
	ctx := context.Background()
	name, kind := "staging", deploy.KindStaging
	staging, err := w.svc.CreateEnvironment(ctx, "Factory", deploy.EnvironmentInput{Name: &name, Kind: &kind})
	if err != nil {
		t.Fatal(err)
	}
	name, kind = "production", deploy.KindProduction
	production, err = w.svc.CreateEnvironment(ctx, "Factory", deploy.EnvironmentInput{Name: &name, Kind: &kind})
	if err != nil {
		t.Fatal(err)
	}
	if staging, err = w.svc.AddTarget(ctx, staging.SID, "dev"); err != nil {
		t.Fatal(err)
	}
	if production, err = w.svc.AddTarget(ctx, production.SID, "serve"); err != nil {
		t.Fatal(err)
	}
	for _, e := range []deploy.Environment{staging, production} {
		if _, err := w.svc.PutSecretSet(ctx, e.ID, "api", deploy.SecretSetInput{Values: map[string]string{"DB_PASSWORD": "hunter2-" + e.Name}}); err != nil {
			t.Fatal(err)
		}
	}
	return staging, production
}

// Environments and their targets: production defaults to approval and takes only serving
// machines, with a message that says why; every target must allow deploy work; a staging
// environment takes a machine that runs agents.
func TestEnvironmentsAndTargets(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	staging, production := setUp(t, w)
	if staging.RequiresApproval || !production.RequiresApproval || staging.Position != 0 || production.Position != 1 {
		t.Fatalf("defaults: staging %+v production %+v", staging, production)
	}
	_, err := w.svc.AddTarget(ctx, production.ID, "dev")
	if err == nil || !strings.Contains(err.Error(), "dev is a dedicated machine, and a production environment accepts only serving machines") ||
		!strings.Contains(err.Error(), "agent sessions") {
		t.Fatalf("a dedicated machine as a production target: %v", err)
	}
	if _, err := w.svc.AddTarget(ctx, staging.ID, "ctl"); err == nil || !strings.Contains(err.Error(), "does not allow deploy work") {
		t.Fatalf("a machine without deploy work: %v", err)
	}
	// Staging cannot become production while it targets an agent machine.
	kind := deploy.KindProduction
	if _, err := w.svc.UpdateEnvironment(ctx, staging.ID, deploy.EnvironmentInput{Kind: &kind}); err == nil || !strings.Contains(err.Error(), "accepts only serving machines") {
		t.Fatalf("staging made production with a dedicated target: %v", err)
	}
	// A production environment that opts out of approval.
	off := false
	p, err := w.svc.UpdateEnvironment(ctx, production.ID, deploy.EnvironmentInput{RequiresApproval: &off})
	if err != nil || p.RequiresApproval || p.Kind != deploy.KindProduction || !slices.Equal(p.Targets, []string{"m-serve"}) {
		t.Fatalf("opt out: %+v %v", p, err)
	}
	name := "production"
	if _, err := w.svc.CreateEnvironment(ctx, "Factory", deploy.EnvironmentInput{Name: &name, Kind: &kind}); err == nil {
		t.Fatal("a second environment called production")
	}
	if _, err := w.svc.Environment(ctx, "Factory", "production"); err != nil {
		t.Fatal(err)
	}
}

// Secret sets are write-only: the list shows names and keys, stored values are sealed,
// and an edit sets and removes keys while keeping the others.
func TestSecretSetsAreWriteOnly(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	_, production := setUp(t, w)
	if _, err := w.svc.PutSecretSet(ctx, production.ID, "api", deploy.SecretSetInput{Values: map[string]string{"API_TOKEN": "tok-s3cr3t"}}); err != nil {
		t.Fatal(err)
	}
	sets, err := w.svc.SecretSets(ctx, production.ID)
	if err != nil || len(sets) != 1 || !slices.Equal(sets[0].Keys, []string{"API_TOKEN", "DB_PASSWORD"}) {
		t.Fatalf("sets %+v %v", sets, err)
	}
	raw, _ := json.Marshal(w.svc.EnvironmentView(ctx, production))
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "tok-s3cr3t") || !strings.Contains(string(raw), "API_TOKEN") {
		t.Fatalf("environment view: %s", raw)
	}
	var sealed string
	if err := w.db.DB().QueryRow(`SELECT sealed FROM secret_sets WHERE name = 'api' AND environment_id = ?`, production.ID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "hunter2") || !strings.HasPrefix(sealed, "sealed:") {
		t.Fatalf("stored %q", sealed)
	}
	if _, err := w.svc.PutSecretSet(ctx, production.ID, "api", deploy.SecretSetInput{Remove: []string{"API_TOKEN"}}); err != nil {
		t.Fatal(err)
	}
	if sets, _ := w.svc.SecretSets(ctx, production.ID); !slices.Equal(sets[0].Keys, []string{"DB_PASSWORD"}) {
		t.Fatalf("after remove %+v", sets)
	}
	for _, bad := range []map[string]string{{"not a key": "x"}, {"K": strings.Repeat("x", 70<<10)}} {
		if _, err := w.svc.PutSecretSet(ctx, production.ID, "api", deploy.SecretSetInput{Values: bad}); err == nil {
			t.Fatalf("accepted %v", slices.Collect(func(yield func(string) bool) {
				for k := range bad {
					yield(k)
				}
			}))
		}
	}
}

// A release is built when every repo with a deploy file has a latest default-branch run
// that passed: pinned to the commit and the artifact's digest, once per content. A repo
// whose head cannot be released records why.
func TestReleasesFromPassingHeads(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	t0 := time.Now().UTC()
	art := w.arts.add("repo-api", shaA, "api-linux-amd64", "binary A")

	// The api's run failed: nothing to release.
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaA, protocol.PipelineFailed, apiDeployFile, t0)); err != nil {
		t.Fatal(err)
	}
	if rels, _ := w.svc.Releases(ctx, "proj-1", 0); len(rels) != 0 {
		t.Fatalf("released after a failed run: %+v", rels)
	}
	// It passed later: a release. web has no deploy file: not in it.
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-web", "web", shaB, protocol.PipelinePassed, "", t0.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaA, protocol.PipelinePassed, apiDeployFile, t0.Add(2*time.Second))); err != nil {
		t.Fatal(err)
	}
	rels, _ := w.svc.Releases(ctx, "proj-1", 0)
	if len(rels) != 1 {
		t.Fatalf("releases %+v", rels)
	}
	rel := rels[0]
	if len(rel.Repos) != 1 || rel.Repos[0].SHA != shaA || rel.Repos[0].RunSID != "pl"+shaA[:5] || len(rel.Services) != 1 {
		t.Fatalf("release %+v", rel)
	}
	sv := rel.Services[0]
	if sv.Name != "api" || sv.Artifact.Digest != art.Digest || sv.Artifact.Size != art.Size || sv.Run != "{bin} serve --port 8080" ||
		sv.SecretSet != "api" || sv.Secrets != nil || sv.Health == nil || sv.Health.IntervalMS != 10000 || sv.Health.StartGraceMS != 5000 ||
		!slices.Equal(sv.Logs, []string{"panic:"}) || sv.Repo != "api" || sv.SHA != shaA {
		t.Fatalf("pinned service %+v", sv)
	}
	// The same run again, or an older run arriving late, builds nothing more.
	_ = w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaA, protocol.PipelinePassed, apiDeployFile, t0.Add(2*time.Second)))
	_ = w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaB, protocol.PipelinePassed, apiDeployFile, t0))
	if rels, _ := w.svc.Releases(ctx, "proj-1", 0); len(rels) != 1 {
		t.Fatalf("releases after repeats: %d", len(rels))
	}
	// A commit whose deploy file names an artifact no run built: the head says why.
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaB, protocol.PipelinePassed, apiDeployFile, t0.Add(3*time.Second))); err != nil {
		t.Fatal(err)
	}
	heads, _ := w.svc.Heads(ctx, "proj-1")
	i := slices.IndexFunc(heads, func(h deploy.Head) bool { return h.RepoID == "repo-api" })
	if i < 0 || heads[i].SHA != shaB || !strings.Contains(heads[i].Problem, "names artifact api-linux-amd64, which no passed run of api") {
		t.Fatalf("heads %+v", heads)
	}
	// A deploy file that does not parse: the head says so.
	_ = w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaB, protocol.PipelinePassed, "[service.api]\nmachine = \"x\"\n", t0.Add(4*time.Second)))
	heads, _ = w.svc.Heads(ctx, "proj-1")
	if i := slices.IndexFunc(heads, func(h deploy.Head) bool { return h.RepoID == "repo-api" }); !strings.Contains(heads[i].Problem, "set in the hub") {
		t.Fatalf("problem %q", heads[i].Problem)
	}
}

// release builds a release of the api at sha with a binary of content.
func release(t *testing.T, w *world, sha, content string, at time.Time) deploy.Release {
	t.Helper()
	w.arts.add("repo-api", sha, "api-linux-amd64", content)
	if err := w.svc.OnRunFinished(context.Background(), events.Meta{}, runEnded("repo-api", "api", sha, protocol.PipelinePassed, apiDeployFile, at)); err != nil {
		t.Fatal(err)
	}
	rels, _ := w.svc.Releases(context.Background(), "proj-1", 1)
	if len(rels) == 0 || rels[0].Repos[0].SHA != sha {
		t.Fatalf("no release at %s: %+v", sha, rels)
	}
	return rels[0]
}

// apply places queued targets and returns the deploy.apply each machine got.
func (w *world) apply(t *testing.T) map[string]protocol.DeployApply {
	t.Helper()
	w.schedule()
	out := map[string]protocol.DeployApply{}
	for _, m := range w.fleet.TakeType(protocol.MsgDeployApply) {
		out[m.Machine] = m.Payload.(protocol.DeployApply)
	}
	return out
}

func (w *world) result(t *testing.T, machine string, r protocol.DeployResult) {
	t.Helper()
	w.fleet.Deliver(t, machine, protocol.MsgDeployResult, r)
}

// The loop: a new release goes to staging by itself (with the secret values of staging's
// set, decrypted for the apply), succeeds there, and goes on to production, which waits
// for a person; once approved it applies there, with the release it replaces to return
// to. A failed health gate rolls production back.
func TestReleaseToStagingThenApprovedProduction(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	staging, production := setUp(t, w)
	t0 := time.Now().UTC()
	rel1 := release(t, w, shaA, "binary A", t0)
	w.flush(t)

	ds, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: staging.ID})
	if len(ds) != 1 || ds[0].State != protocol.DeployQueued || ds[0].Trigger != deploy.TriggerRelease || ds[0].Requester != deploy.RequesterSyre {
		t.Fatalf("staging deploys %+v", ds)
	}
	applies := w.apply(t)
	a, ok := applies["m-dev"]
	if !ok || a.ReleaseSID != rel1.SID || a.ReleaseDir != rel1.SID || a.Environment != "staging" || a.Project != "Factory" || a.Previous != nil ||
		len(a.Services) != 1 || a.Services[0].Secrets["DB_PASSWORD"] != "hunter2-staging" || a.Services[0].Artifact.Digest != rel1.Services[0].Artifact.Digest {
		t.Fatalf("deploy.apply %+v", a)
	}
	if got := fmt.Sprintf("%v %+v", a, a); strings.Contains(got, "hunter2") {
		t.Fatalf("a printed deploy.apply shows a secret value: %s", got)
	}
	d, _ := w.svc.Deploy(ctx, a.DeployID)
	if d.State != protocol.DeployApplying || d.Targets[0].State != protocol.DeployApplying {
		t.Fatalf("applying %+v", d)
	}
	// Only the deploy's own blobs are served to that machine.
	if !w.svc.AcceptsDownload(ctx, "m-dev", d.ID, blob.Digest(a.Services[0].Artifact.Digest)) ||
		w.svc.AcceptsDownload(ctx, "m-serve", d.ID, blob.Digest(a.Services[0].Artifact.Digest)) ||
		w.svc.AcceptsDownload(ctx, "m-dev", d.ID, blob.DigestOf([]byte("other"))) {
		t.Fatal("download scope")
	}
	w.fleet.Deliver(t, "m-dev", protocol.MsgDeployStatus, protocol.DeployStatus{DeployID: d.ID, State: protocol.DeployHealthCheck, Note: "waiting for api's health (hunter2-staging)"})
	if d, _ = w.svc.Deploy(ctx, d.ID); d.State != protocol.DeployHealthCheck || strings.Contains(d.Targets[0].Note, "hunter2") {
		t.Fatalf("health check %+v", d)
	}
	w.result(t, "m-dev", protocol.DeployResult{DeployID: d.ID, State: protocol.DeploySucceeded, Health: protocol.HealthPassed})
	if d, _ = w.svc.Deploy(ctx, d.ID); d.State != protocol.DeploySucceeded {
		t.Fatalf("staging deploy %+v", d)
	}
	w.flush(t)

	// Production waits for a person.
	prod, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID})
	if len(prod) != 1 || prod[0].State != protocol.DeployAwaitingApproval || prod[0].Trigger != deploy.TriggerPromote {
		t.Fatalf("production deploys %+v", prod)
	}
	if len(w.apply(t)) != 0 {
		t.Fatal("a deploy awaiting approval was applied")
	}
	w.mu.Lock()
	req := w.got[deploy.DeployRequested{}.EventType()]
	w.mu.Unlock()
	if len(req) != 2 || !req[1].(deploy.DeployRequested).AwaitsApproval() || req[1].(deploy.DeployRequested).DeploySID != prod[0].SID {
		t.Fatalf("requested events %+v", req)
	}
	v := w.svc.View(ctx, prod[0])
	if v.Environment != "production" || v.ReleaseSID != rel1.SID || v.FromReleaseSID != "" || len(v.Commits) != 1 || v.Commits[0].To != shaA ||
		v.Commits[0].From != "" || len(v.Services) != 1 || v.Services[0].Change != deploy.ChangeAdded {
		t.Fatalf("approval view %+v", v)
	}
	if _, err := w.svc.Approve(ctx, prod[0].SID, ""); err == nil {
		t.Fatal("approved with no person")
	}
	if d, err := w.svc.Approve(ctx, prod[0].SID, "bryan"); err != nil || d.State != protocol.DeployQueued || d.Approver != "bryan" || len(d.Targets) != 1 {
		t.Fatalf("approve %+v %v", d, err)
	}
	if _, err := w.svc.Approve(ctx, prod[0].SID, "bryan"); err == nil {
		t.Fatal("approved twice")
	}
	a = w.apply(t)["m-serve"]
	if a.Services[0].Secrets["DB_PASSWORD"] != "hunter2-production" {
		t.Fatalf("production apply %+v", a)
	}
	w.result(t, "m-serve", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded, Health: protocol.HealthPassed})
	if cur, _ := w.svc.CurrentRelease(ctx, production.ID); cur != rel1.ID {
		t.Fatalf("production runs %q", cur)
	}

	// A second release: staging, then production, which fails its health gate.
	rel2 := release(t, w, shaB, "binary B", t0.Add(time.Minute))
	w.flush(t)
	a = w.apply(t)["m-dev"]
	if a.Previous == nil || a.Previous.ReleaseSID != rel1.SID {
		t.Fatalf("staging apply of rel2 %+v", a)
	}
	w.result(t, "m-dev", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
	w.flush(t)
	prod, _ = w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID, States: []protocol.DeployState{protocol.DeployAwaitingApproval}})
	if len(prod) != 1 {
		t.Fatalf("production awaiting %+v", prod)
	}
	v = w.svc.View(ctx, prod[0])
	if v.FromReleaseSID != rel1.SID || v.Commits[0].From != shaA || v.Commits[0].To != shaB || v.Services[0].Change != deploy.ChangeChanged {
		t.Fatalf("approval view of rel2 %+v", v)
	}
	if _, err := w.svc.Approve(ctx, prod[0].ID, "bryan"); err != nil {
		t.Fatal(err)
	}
	a = w.apply(t)["m-serve"]
	if a.ReleaseSID != rel2.SID || a.Previous == nil || a.Previous.ReleaseDir != rel1.SID {
		t.Fatalf("production apply of rel2 %+v", a)
	}
	w.result(t, "m-serve", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeployRolledBack, Health: protocol.HealthFailed, RolledBack: true,
		Error: "api failed its health check: GET /healthz: 500", LogTail: "panic: connecting with password hunter2-production\n"})
	d, _ = w.svc.Deploy(ctx, a.DeployID)
	if d.State != protocol.DeployRolledBack || !d.Targets[0].RolledBack || d.Targets[0].Health != protocol.HealthFailed ||
		strings.Contains(d.Targets[0].LogTail, "hunter2") || !strings.Contains(d.Targets[0].LogTail, deploy.Redacted) {
		t.Fatalf("rolled back %+v", d)
	}
	if cur, _ := w.svc.CurrentRelease(ctx, production.ID); cur != rel1.ID {
		t.Fatalf("production runs %q after the rollback", cur)
	}
	w.flush(t)
	w.mu.Lock()
	fin := w.got[deploy.DeployFinished{}.EventType()]
	w.mu.Unlock()
	last := fin[len(fin)-1].(deploy.DeployFinished)
	if last.State != protocol.DeployRolledBack || last.Environment != "production" || last.ReleaseSID != rel2.SID {
		t.Fatalf("finished %+v", last)
	}
	// Live releases keep their blobs: production's current (rel1) and rel2.
	ds2, err := w.svc.ReferencedDigests(ctx)
	if err != nil || !slices.Contains(ds2, blob.Digest(rel1.Services[0].Artifact.Digest)) || !slices.Contains(ds2, blob.Digest(rel2.Services[0].Artifact.Digest)) {
		t.Fatalf("referenced %v %v", ds2, err)
	}
}

// When one target of a deploy fails, the targets that succeeded are asked to roll back,
// and the deploy ends once they did.
func TestOneFailedTargetRollsBackTheOthers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	staging, production := setUp(t, w)
	if _, err := w.svc.RemoveTarget(ctx, staging.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	off := false
	if _, err := w.svc.UpdateEnvironment(ctx, production.ID, deploy.EnvironmentInput{RequiresApproval: &off}); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.DeleteEnvironment(ctx, staging.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.AddTarget(ctx, production.ID, "serve2"); err != nil {
		t.Fatal(err)
	}
	release(t, w, shaA, "binary A", time.Now())
	w.flush(t)
	applies := w.apply(t)
	if len(applies) != 2 {
		t.Fatalf("applies %v", applies)
	}
	id := applies["m-serve"].DeployID
	w.result(t, "m-serve", protocol.DeployResult{DeployID: id, State: protocol.DeploySucceeded, Health: protocol.HealthPassed})
	w.result(t, "m-serve2", protocol.DeployResult{DeployID: id, State: protocol.DeployFailed, Error: "fetching api-linux-amd64 failed"})
	rb := w.fleet.TakeType(protocol.MsgDeployRollback)
	if len(rb) != 1 || rb[0].Machine != "m-serve" || rb[0].Payload.(protocol.DeployRollback).DeployID != id {
		t.Fatalf("rollbacks %+v", rb)
	}
	if d, _ := w.svc.Deploy(ctx, id); d.State.Final() {
		t.Fatalf("ended before the rollback: %+v", d)
	}
	w.result(t, "m-serve", protocol.DeployResult{DeployID: id, State: protocol.DeployRolledBack, RolledBack: true})
	d, _ := w.svc.Deploy(ctx, id)
	if d.State != protocol.DeployFailed || !strings.Contains(d.Error, "box-m-serve2: fetching api-linux-amd64 failed") {
		t.Fatalf("deploy %+v", d)
	}
}

// A newer release supersedes a deploy still waiting for approval; promote and rollback
// ask for deploys (they never approve); a machine that lost a deploy fails it.
func TestSupersedePromoteRollbackAndLost(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	staging, production := setUp(t, w)
	t0 := time.Now()
	for i, sha := range []string{shaA, shaB} {
		release(t, w, sha, "binary "+sha[:1], t0.Add(time.Duration(i)*time.Minute))
		w.flush(t)
		a := w.apply(t)["m-dev"]
		w.result(t, "m-dev", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
		w.flush(t)
	}
	waiting, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID})
	if len(waiting) != 2 || waiting[0].State != protocol.DeployAwaitingApproval || waiting[1].State != protocol.DeployCanceled ||
		!strings.Contains(waiting[1].Error, "superseded by release") {
		t.Fatalf("production %+v", waiting)
	}
	if _, err := w.svc.Deny(ctx, waiting[0].SID, "bryan", "not today"); err != nil {
		t.Fatal(err)
	}
	// Promote production from staging again: awaiting approval, requested by the Orchestrator.
	d, err := w.svc.Promote(ctx, "Factory", "production", deploy.RequesterOrchestrator)
	if err != nil || d.State != protocol.DeployAwaitingApproval || d.Requester != deploy.RequesterOrchestrator {
		t.Fatalf("promote %+v %v", d, err)
	}
	if _, err := w.svc.Promote(ctx, "Factory", "staging", deploy.RequesterOrchestrator); err == nil {
		t.Fatal("promoted into the first environment")
	}
	// Roll staging back: to the release before (no approval in staging).
	rb, err := w.svc.Rollback(ctx, "", staging.SID, deploy.RequesterOrchestrator)
	if err != nil || rb.Trigger != deploy.TriggerRollback || rb.State != protocol.DeployQueued {
		t.Fatalf("rollback %+v %v", rb, err)
	}
	rels, _ := w.svc.Releases(ctx, "proj-1", 0)
	if rb.ReleaseID != rels[1].ID {
		t.Fatalf("rolled back to %s, want %s", rb.ReleaseID, rels[1].SID)
	}
	a := w.apply(t)["m-dev"]
	// syred restarted without the deploy: once its spool replayed, the deploy is lost.
	w.fleet.Link("m-dev")
	if d, _ := w.svc.Deploy(ctx, a.DeployID); d.State != protocol.DeployFailed || !strings.Contains(d.Error, "lost the deploy") {
		t.Fatalf("lost %+v", d)
	}
}

// An incident in a deploy's watch window rolls it back: a deploy of the release before
// it, needing no approval even where the environment requires it, asked for once per
// key; the promotion of the bad release from there that waits is canceled. A deploy that
// is not what its environment runs, or had nothing before it, is not rolled back.
func TestRollbackDeploy(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	staging, production := setUp(t, w)
	t0 := time.Now()
	var ds []deploy.Deploy
	for i, sha := range []string{shaA, shaB} {
		release(t, w, sha, "binary "+sha[:1], t0.Add(time.Duration(i)*time.Minute))
		w.flush(t)
		a := w.apply(t)["m-dev"]
		w.result(t, "m-dev", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
		w.flush(t)
		d, _ := w.svc.Deploy(ctx, a.DeployID)
		ds = append(ds, d)
	}
	if _, err := w.svc.RollbackDeploy(ctx, ds[0].ID, "incident nc1", "incident:1:1"); !errors.Is(err, deploy.ErrConflict) {
		t.Fatalf("rolled back a deploy staging no longer runs: %v", err)
	}
	// Staging now requires approval: the incident's rollback still needs none.
	yes := true
	if _, err := w.svc.UpdateEnvironment(ctx, staging.SID, deploy.EnvironmentInput{RequiresApproval: &yes}); err != nil {
		t.Fatal(err)
	}
	rb, err := w.svc.RollbackDeploy(ctx, ds[1].SID, "incident nc1", "incident:1:1")
	if err != nil || rb.State != protocol.DeployQueued || rb.Trigger != deploy.TriggerRollback || rb.ReleaseID != ds[0].ReleaseID ||
		rb.Requester != "incident nc1" || rb.EnvironmentID != staging.ID {
		t.Fatalf("rollback %+v %v", rb, err)
	}
	if again, err := w.svc.RollbackDeploy(ctx, ds[1].SID, "incident nc1", "incident:1:1"); err != nil || again.ID != rb.ID {
		t.Fatalf("asked twice: %+v %v", again, err)
	}
	prod, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID, ReleaseID: ds[1].ReleaseID})
	if len(prod) != 1 || prod[0].State != protocol.DeployCanceled || !strings.Contains(prod[0].Error, "was rolled back in staging") {
		t.Fatalf("the bad release's promotion %+v", prod)
	}
	a := w.apply(t)["m-dev"]
	if a.DeployID != rb.ID || a.ReleaseID != ds[0].ReleaseID {
		t.Fatalf("rollback apply %+v", a)
	}
	w.result(t, "m-dev", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
	if cur, _ := w.svc.CurrentRelease(ctx, staging.ID); cur != ds[0].ReleaseID {
		t.Fatalf("staging runs %s", cur)
	}
	w.flush(t)
	if after, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID, ReleaseID: ds[0].ReleaseID,
		States: []protocol.DeployState{protocol.DeployAwaitingApproval}}); len(after) != 0 {
		t.Fatalf("a rollback was promoted: %+v", after)
	}
	// The first release here had nothing before it.
	w2 := newWorld(t)
	setUp(t, w2)
	release(t, w2, shaA, "binary A", t0)
	w2.flush(t)
	a = w2.apply(t)["m-dev"]
	w2.result(t, "m-dev", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
	if _, err := w2.svc.RollbackDeploy(ctx, a.DeployID, "incident nc2", "incident:2:1"); !errors.Is(err, deploy.ErrInvalid) {
		t.Fatalf("rolled back the first release: %v", err)
	}
}

// Every decision on a deploy that waited for approval is kept for the decision timing
// (approved or denied, by whom, how long it waited), and the summary counts them; a
// deploy superseded before anyone decided is not a decision.
func TestApprovalDecisionsAreRecorded(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	_, production := setUp(t, w)
	t0 := time.Now().UTC()
	for i, sha := range []string{shaA, shaB} {
		release(t, w, sha, "binary "+sha[:1], t0.Add(time.Duration(i)*time.Minute))
		w.flush(t)
		a := w.apply(t)["m-dev"]
		w.result(t, "m-dev", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
		w.flush(t)
	}
	waiting, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID, States: []protocol.DeployState{protocol.DeployAwaitingApproval}})
	if len(waiting) != 1 {
		t.Fatalf("waiting %+v", waiting)
	}
	if _, err := w.svc.Deny(ctx, waiting[0].SID, "", "no"); err == nil {
		t.Fatal("denied without a person")
	}
	if _, err := w.svc.Deny(ctx, waiting[0].SID, "bryan", "not today"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Deny(ctx, waiting[0].SID, "bryan", "again"); err == nil {
		t.Fatal("denied twice")
	}
	d, err := w.svc.Promote(ctx, "Factory", "production", "bryan")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Approve(ctx, d.SID, "ana"); err != nil {
		t.Fatal(err)
	}
	ds, err := w.svc.Decisions(ctx, deploy.DecisionFilter{})
	if err != nil || len(ds) != 2 {
		t.Fatalf("decisions %+v %v", ds, err)
	}
	approved, denied := ds[0], ds[1]
	if approved.DeployID != d.ID || approved.Verdict != deploy.VerdictApproved || approved.Person != "ana" ||
		approved.EnvironmentKind != deploy.KindProduction || approved.ProjectID != "proj-1" || approved.AvailableAt.After(approved.DecidedAt) {
		t.Fatalf("approved %+v", approved)
	}
	if denied.DeployID != waiting[0].ID || denied.Verdict != deploy.VerdictDenied || denied.Person != "bryan" {
		t.Fatalf("denied %+v", denied)
	}
	if got, _ := w.svc.Deploy(ctx, waiting[0].ID); got.State != protocol.DeployCanceled || got.Error != "denied by bryan: not today" {
		t.Fatalf("the denied deploy %+v", got)
	}
	sum, err := w.svc.DecisionSummary(ctx, "proj-1", 24*time.Hour)
	if err != nil || sum.Decisions != 2 || sum.Approved != 1 || sum.Rejected != 1 || sum.FirstLooks != 2 || sum.ApprovedFirstLook != 1 {
		t.Fatalf("summary %+v %v", sum, err)
	}
	if other, _ := w.svc.DecisionSummary(ctx, "proj-2", 24*time.Hour); other.Decisions != 0 {
		t.Fatalf("another project's summary %+v", other)
	}
}

// Retention keeps what is live (each environment's current and previous release and the
// deploys that say so, deploys that have not ended, the project's latest release) and the
// last N of each, and deletes the rest: a release with its deploys.
func TestRetentionKeepsWhatIsLive(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	staging, production := setUp(t, w)
	t0 := time.Now().UTC().Add(-time.Hour)
	var rels []deploy.Release
	for i := range 6 {
		sha := strings.Repeat(string(rune('a'+i)), 40)
		rels = append(rels, release(t, w, sha, "binary "+sha[:1], t0.Add(time.Duration(i)*time.Minute)))
		w.flush(t)
		a := w.apply(t)["m-dev"]
		w.result(t, "m-dev", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
		w.flush(t)
		if i == 1 {
			// Production runs the second release, and nothing after it.
			waiting, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID, States: []protocol.DeployState{protocol.DeployAwaitingApproval}})
			if _, err := w.svc.Approve(ctx, waiting[0].SID, "bryan"); err != nil {
				t.Fatal(err)
			}
			a := w.apply(t)["m-serve"]
			w.result(t, "m-serve", protocol.DeployResult{DeployID: a.DeployID, State: protocol.DeploySucceeded})
			w.flush(t)
		}
	}
	res, err := w.svc.Compact(ctx, deploy.Retention{Releases: 1, Deploys: 1}, 100)
	if err != nil || !res.Done || res.Items == 0 {
		t.Fatalf("compact %+v %v", res, err)
	}
	left, _ := w.svc.Releases(ctx, "proj-1", 0)
	var sids []string
	for _, r := range left {
		sids = append(sids, r.SID)
	}
	// Kept: the latest (6th, staging's current), staging's previous (5th), production's
	// current (2nd); and production's waiting promotion of the 6th.
	want := []string{rels[5].SID, rels[4].SID, rels[1].SID}
	if !slices.Equal(sids, want) {
		t.Fatalf("releases left %v, want %v", sids, want)
	}
	if cur, _ := w.svc.CurrentRelease(ctx, staging.ID); cur != rels[5].ID {
		t.Fatalf("staging runs %s", cur)
	}
	if cur, _ := w.svc.CurrentRelease(ctx, production.ID); cur != rels[1].ID {
		t.Fatalf("production runs %s", cur)
	}
	sd, _ := w.svc.Deploys(ctx, deploy.DeployFilter{EnvironmentID: staging.ID})
	if len(sd) != 2 || sd[0].ReleaseID != rels[5].ID || sd[1].ReleaseID != rels[4].ID {
		t.Fatalf("staging deploys %+v", sd)
	}
	if again, err := w.svc.Compact(ctx, deploy.Retention{Releases: 1, Deploys: 1}, 100); err != nil || again.Items != 0 || !again.Done {
		t.Fatalf("again %+v %v", again, err)
	}
}

const shopDeployFile = `
[service.shop]
kind = "compose"
compose = "deploy/compose.yaml"
images = { web = "web" }

[service.shop.health]
http = "http://127.0.0.1:8081/healthz"
`

const shopCompose = `# the shop
services:
  web:
    build: .
    image: web:dev # replaced by the release
    ports: ["8081:8080"]
  cache:
    image: docker.io/library/redis:7
`

// A compose service is pinned like a binary one: each image it maps, built by a passed
// run of the commit, by digest, and its compose file as it will run (the mapped service's
// image: its local name and digest; the rest as written). Live releases keep every blob of
// their images, and a target applying the release may fetch them. A commit whose compose
// file is missing, lacks a mapped service, or whose image no run built cannot be released,
// and the head says why.
func TestComposeReleasePinsImages(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	t0 := time.Now().UTC()
	img := w.arts.addImage("repo-web", shaA, "web", "manifest A", string(blob.DigestOf([]byte("config A"))), string(blob.DigestOf([]byte("layer A"))))
	ev := runEnded("repo-web", "web", shaA, protocol.PipelinePassed, shopDeployFile, t0)
	ev.ComposeFiles = map[string]string{"deploy/compose.yaml": shopCompose}
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, ev); err != nil {
		t.Fatal(err)
	}
	rels, _ := w.svc.Releases(ctx, "proj-1", 0)
	if len(rels) != 1 || len(rels[0].Services) != 1 {
		t.Fatalf("releases %+v", rels)
	}
	sv := rels[0].Services[0]
	pinned := "localhost/factory/web@" + img.Digest
	if sv.Kind != protocol.ServiceCompose || sv.Artifact.Digest != "" || len(sv.Images) != 1 || sv.Health == nil ||
		!strings.Contains(sv.Compose, "image: "+pinned) || !strings.Contains(sv.Compose, "image: docker.io/library/redis:7") ||
		!strings.Contains(sv.Compose, "# the shop") || strings.Contains(sv.Compose, "web:dev") {
		t.Fatalf("pinned service %+v\n%s", sv, sv.Compose)
	}
	if im := sv.Images[0]; im.Service != "web" || im.Name != "web" || im.Ref != "localhost/factory/web" || im.Digest != img.Digest ||
		len(im.Blobs) != 2 || im.Reference != "factory/web:"+shaA {
		t.Fatalf("image %+v", im)
	}
	if !strings.HasPrefix(sv.Pin(), "sha256:") || sv.Pin() == img.Digest {
		t.Fatalf("pin %q", sv.Pin())
	}
	// The release keeps the image's manifest, config and layer.
	ds, err := w.svc.ReferencedDigests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range img.Digests() {
		if !slices.Contains(ds, blob.Digest(d)) {
			t.Fatalf("%s not kept: %v", d, ds)
		}
	}

	// A compose file without the mapped service, then none at all, then an image no run
	// built: no release, and the head says why.
	for i, tc := range []struct {
		files map[string]string
		sha   string
		want  string
	}{
		{map[string]string{"deploy/compose.yaml": "services:\n  api:\n    image: x\n"}, shaA, `has no service "web"`},
		{nil, shaA, "its compose file deploy/compose.yaml is not at"},
		{map[string]string{"deploy/compose.yaml": shopCompose}, shaB, "runs image web (compose service web), which no passed run of web"},
	} {
		ev := runEnded("repo-web", "web", tc.sha, protocol.PipelinePassed, shopDeployFile, t0.Add(time.Duration(i+1)*time.Second))
		ev.RunID, ev.ComposeFiles = fmt.Sprintf("run-%d", i), tc.files
		if err := w.svc.OnRunFinished(ctx, events.Meta{}, ev); err != nil {
			t.Fatal(err)
		}
		heads, _ := w.svc.Heads(ctx, "proj-1")
		j := slices.IndexFunc(heads, func(h deploy.Head) bool { return h.RepoID == "repo-web" })
		if j < 0 || !strings.Contains(heads[j].Problem, tc.want) {
			t.Fatalf("case %d: heads %+v", i, heads)
		}
	}
	if rels, _ := w.svc.Releases(ctx, "proj-1", 0); len(rels) != 1 {
		t.Fatalf("%d releases", len(rels))
	}
}

// A repo whose release gate requires external CI is released only once its commit's
// checks passed, alongside its passed pipeline run: running, missing, failed and
// unreadable checks hold the head (saying why) and are asked again; turning the gate off
// releases nothing new for the same content.
func TestReleaseGateOnExternalChecks(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	t0 := time.Now().UTC()
	w.arts.add("repo-api", shaA, "api-linux-amd64", "binary A")
	if _, err := w.svc.SetReleaseGate(ctx, "Factory", "nope", true, "maria"); !errors.Is(err, deploy.ErrNotFound) {
		t.Fatalf("a gate on an unknown repo: %v", err)
	}
	if g, err := w.svc.SetReleaseGate(ctx, "Factory", "api", true, "maria"); err != nil || !g.ExternalChecks || g.RepoID != "repo-api" {
		t.Fatalf("set gate: %+v %v", g, err)
	}
	head := func() deploy.Head {
		t.Helper()
		heads, err := w.svc.Heads(ctx, "proj-1")
		if err != nil || len(heads) != 1 {
			t.Fatalf("heads %+v %v", heads, err)
		}
		return heads[0]
	}
	releases := func() int {
		rels, err := w.svc.Releases(ctx, "proj-1", 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(rels)
	}

	// The run passed, but no CI has reported yet.
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaA, protocol.PipelinePassed, apiDeployFile, t0)); err != nil {
		t.Fatal(err)
	}
	if h := head(); releases() != 0 || h.External.State != deploy.ExternalNone || !strings.Contains(h.Problem, "waiting for external CI to report on aaaaaaaaaaaa") {
		t.Fatalf("no CI yet: %d releases, head %+v", releases(), h)
	}
	// A check runs.
	w.checks.set(shaA, deploy.ExternalCheck{State: deploy.ExternalPending, Summary: "1 of 2 checks running: build"})
	if err := w.svc.RecheckExternal(ctx); err != nil {
		t.Fatal(err)
	}
	if h := head(); releases() != 0 || h.External.State != deploy.ExternalPending || h.Problem != "waiting for external checks on aaaaaaaaaaaa: 1 of 2 checks running: build" {
		t.Fatalf("running: head %+v", h)
	}
	// It fails, with a digest of the failed job.
	w.checks.set(shaA, deploy.ExternalCheck{State: deploy.ExternalFailed, Summary: "failed: test", URL: "https://ci.example/1", Digest: "status: failed; summary: GitHub Actions job test failed"})
	if err := w.svc.RecheckExternal(ctx); err != nil {
		t.Fatal(err)
	}
	if h := head(); releases() != 0 || h.External.State != deploy.ExternalFailed || !strings.Contains(h.External.Digest, "job test failed") ||
		!strings.HasPrefix(h.Problem, "external checks failed on aaaaaaaaaaaa") {
		t.Fatalf("failed: head %+v", h)
	}
	// A re-run passes: the gate asks again and releases.
	w.checks.set(shaA, deploy.ExternalCheck{State: deploy.ExternalPassed, Summary: "2 checks passed"})
	if err := w.svc.RecheckExternal(ctx); err != nil {
		t.Fatal(err)
	}
	rels, _ := w.svc.Releases(ctx, "proj-1", 0)
	if len(rels) != 1 || rels[0].Repos[0].External != deploy.ExternalPassed {
		t.Fatalf("after the checks passed: %+v", rels)
	}
	if h := head(); h.Problem != "" || h.External.State != deploy.ExternalPassed {
		t.Fatalf("released head %+v", h)
	}
	calls := w.checks.calls
	if err := w.svc.RecheckExternal(ctx); err != nil || w.checks.calls != calls {
		t.Fatalf("a released head is asked again (%d calls): %v", w.checks.calls-calls, err)
	}
	// Turning the gate off builds no new release of the same content.
	if _, err := w.svc.SetReleaseGate(ctx, "Factory", "repo-api", false, "maria"); err != nil {
		t.Fatal(err)
	}
	if releases() != 1 || head().External.State != deploy.ExternalNotRequired {
		t.Fatalf("gate off: %d releases, head %+v", releases(), head())
	}
	gates, err := w.svc.ReleaseGates(ctx, "Factory")
	if err != nil || len(gates) != 1 || gates[0].Repo != "api" || gates[0].ExternalChecks || gates[0].UpdatedBy != "maria" {
		t.Fatalf("gates %+v %v", gates, err)
	}

	// The gate on again and a new commit whose checks cannot be read: held, saying why.
	if _, err := w.svc.SetReleaseGate(ctx, "Factory", "api", true, "maria"); err != nil {
		t.Fatal(err)
	}
	w.arts.add("repo-api", shaB, "api-linux-amd64", "binary B")
	w.checks.errs[shaB] = errors.New("forge: no credential for this host: github.com")
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, runEnded("repo-api", "api", shaB, protocol.PipelinePassed, apiDeployFile, t0.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if h := head(); releases() != 1 || h.External.State != deploy.ExternalUnknown || !strings.Contains(h.Problem, "cannot read the external checks of bbbbbbbbbbbb: forge: no credential") {
		t.Fatalf("unreadable: head %+v", h)
	}
}

// A compose service may pin an external image by digest: the release names it by its
// local name tagged with its digest, nothing of it is in the blob store, and the target
// applying that release (only it) gets a pull credential for it on asking.
func TestExternalImageInAComposeService(t *testing.T) {
	w := newWorld(t)
	deployID, dbRef, dbDigest := applyExternalImage(t, w)
	ask := func(machine, deployID, ref string) protocol.DeployCredential {
		t.Helper()
		w.fleet.Deliver(t, machine, protocol.MsgDeployCredential, protocol.DeployCredentialRequest{ID: "q1", DeployID: deployID, Reference: ref})
		return w.credentialAnswer(t, machine)
	}
	if c := ask("m-dev", deployID, dbRef); c.ID != "q1" || c.Token != "pull-token" || c.Error != "" || c.ExpiresAt.IsZero() {
		t.Fatalf("credential %v", c)
	}
	if c := ask("m-serve", deployID, dbRef); c.Error == "" || c.Token != "" {
		t.Fatalf("another machine got %v", c)
	}
	if c := ask("m-dev", deployID, "ghcr.io/acme/other@"+dbDigest); !strings.Contains(c.Error, "pins no external image") {
		t.Fatalf("an image the release does not pin: %v", c)
	}
	if got := fmt.Sprintf("%v %+v %#v", protocol.DeployCredential{Token: "pull-token"}, protocol.DeployCredential{Password: "pw"}, protocol.DeployCredential{Token: "pull-token"}); strings.Contains(got, "pull-token") || strings.Contains(got, "pw") {
		t.Fatalf("a printed credential shows its secret: %s", got)
	}
}

// credentialAnswer waits for the one deploy.credential answer sent, to machine.
func (w *world) credentialAnswer(t *testing.T, machine string) protocol.DeployCredential {
	t.Helper()
	var got []fleettest.Sent
	deadline := time.Now().Add(5 * time.Second)
	for len(got) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		got = w.fleet.TakeType(protocol.MsgDeployCredentialResult)
	}
	if len(got) != 1 || got[0].Machine != machine {
		t.Fatalf("answers %+v", got)
	}
	return got[0].Payload.(protocol.DeployCredential)
}

// The hub's shutdown cancels a credential still being minted for a target and waits for
// it, before the hub closes the database; a target asking during the shutdown is told so.
func TestShutdownWaitsForACredentialsMinting(t *testing.T) {
	w := newWorld(t)
	deployID, dbRef, _ := applyExternalImage(t, w)
	w.regs.mu.Lock()
	w.regs.entered = make(chan struct{}, 2)
	w.regs.mu.Unlock()
	w.fleet.Deliver(t, "m-dev", protocol.MsgDeployCredential, protocol.DeployCredentialRequest{ID: "q1", DeployID: deployID, Reference: dbRef})
	select {
	case <-w.regs.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the minting never started")
	}
	w.bg.close()
	w.regs.mu.Lock()
	running := w.regs.running
	w.regs.mu.Unlock()
	if running != 0 {
		t.Fatalf("%d mintings still run after the shutdown", running)
	}
	w.fleet.TakeType(protocol.MsgDeployCredentialResult) // the canceled minting's answer, if the link took it

	w.fleet.Deliver(t, "m-dev", protocol.MsgDeployCredential, protocol.DeployCredentialRequest{ID: "q2", DeployID: deployID, Reference: dbRef})
	if c := w.credentialAnswer(t, "m-dev"); c.ID != "q2" || !strings.Contains(c.Error, "shutting down") {
		t.Fatalf("a request during the shutdown was answered %v", c)
	}
	select {
	case <-w.regs.entered:
		t.Fatal("a request during the shutdown was minted")
	default:
	}
}

// applyExternalImage makes a release whose compose service pins an external image and
// sends it to m-dev: the deploy's id, the image's reference and its digest.
func applyExternalImage(t *testing.T, w *world) (deployID, ref, digest string) {
	t.Helper()
	ctx := context.Background()
	setUp(t, w)
	t0 := time.Now().UTC()
	const dbDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const dbRef = "ghcr.io/acme/db@" + dbDigest
	w.arts.addImage("repo-web", shaA, "web", "manifest A", string(blob.DigestOf([]byte("config A"))))
	file := strings.Replace(shopDeployFile, `images = { web = "web" }`, `images = { web = "web", cache = "`+dbRef+`" }`, 1)
	ev := runEnded("repo-web", "web", shaA, protocol.PipelinePassed, file, t0)
	ev.ComposeFiles = map[string]string{"deploy/compose.yaml": shopCompose}
	if err := w.svc.OnRunFinished(ctx, events.Meta{}, ev); err != nil {
		t.Fatal(err)
	}
	rels, _ := w.svc.Releases(ctx, "proj-1", 0)
	if len(rels) != 1 {
		heads, _ := w.svc.Heads(ctx, "proj-1")
		t.Fatalf("releases %+v heads %+v", rels, heads)
	}
	sv := rels[0].Services[0]
	i := slices.IndexFunc(sv.Images, func(im protocol.DeployImage) bool { return im.External })
	if i < 0 {
		t.Fatalf("images %+v", sv.Images)
	}
	ext := sv.Images[i]
	if ext.Service != "cache" || ext.Ref != "localhost/ghcr.io/acme/db" || ext.Reference != dbRef || ext.Digest != dbDigest ||
		ext.Pinned() != "localhost/ghcr.io/acme/db:sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("external image %+v", ext)
	}
	if !strings.Contains(sv.Compose, "image: "+ext.Pinned()) || strings.Contains(sv.Compose, "redis:7") {
		t.Fatalf("compose:\n%s", sv.Compose)
	}
	if slices.Contains(sv.Digests(), dbDigest) {
		t.Fatalf("an external image is not the blob store's: %v", sv.Digests())
	}

	w.flush(t)
	a, ok := w.apply(t)["m-dev"]
	if !ok {
		t.Fatal("no deploy.apply")
	}
	return a.DeployID, dbRef, dbDigest
}

// group is the hub's background group in small: Go runs fn on a goroutine with the
// group's context; close (the test's cleanup, before the database closes) cancels that
// context and waits for every fn, and Go refuses from then on.
type group struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

func newGroup(t *testing.T) *group {
	ctx, cancel := context.WithCancel(context.Background())
	g := &group{ctx: ctx, cancel: cancel}
	t.Cleanup(g.close)
	return g
}

func (g *group) Go(fn func(ctx context.Context)) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		fn(g.ctx)
	}()
	return true
}

func (g *group) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.cancel()
	g.wg.Wait()
}
