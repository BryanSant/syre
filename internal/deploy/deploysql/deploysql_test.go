package deploysql_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/deploy/deploysql"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

func open(t *testing.T) (*deploysql.Store, *sqlite.SQLiteStore) {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return deploysql.New(db.DB(), eventsql.New(db.DB())), db
}

func count(t *testing.T, db *sqlite.SQLiteStore, table string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(`SELECT COUNT(1) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A release and a deploy are created once per key, a deploy ends once (with its event in
// the same transaction, and its unfinished targets canceled), and deleting an environment
// or a project takes what belongs to it.
func TestStoreOnceAndCascades(t *testing.T) {
	st, db := open(t)
	ctx := context.Background()
	e, err := st.CreateEnvironment(ctx, deploy.Environment{ProjectID: "p1", Name: "production", Kind: deploy.KindProduction, RequiresApproval: true})
	if err != nil || e.SID == "" {
		t.Fatalf("env %+v %v", e, err)
	}
	if _, err := st.CreateEnvironment(ctx, deploy.Environment{ProjectID: "p1", Name: "production", Kind: deploy.KindStaging}); !errors.Is(err, deploy.ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	if err := st.AddTarget(ctx, e.ID, "m1"); err != nil {
		t.Fatal(err)
	}
	_ = st.AddTarget(ctx, e.ID, "m1")
	if id, err := st.ResolveEnvironment(ctx, "p1", "production"); err != nil || id != e.ID {
		t.Fatalf("resolve by name %q %v", id, err)
	}
	if _, err := st.ResolveEnvironment(ctx, "p2", e.SID); !errors.Is(err, deploy.ErrNotFound) {
		t.Fatalf("resolved in another project: %v", err)
	}
	rel := deploy.Release{ProjectID: "p1", Key: "k1", Repos: []deploy.ReleaseRepo{{RepoID: "r1", Repo: "api", SHA: "abc"}},
		Services: []protocol.DeployService{{Name: "api", Kind: protocol.ServiceBinary, Secrets: protocol.SecretValues{"K": "never stored"}}}}
	mk := func(r deploy.Release) []deploy.Event { return []deploy.Event{deploy.ReleaseCreated{ReleaseID: r.ID}} }
	r1, created, err := st.CreateRelease(ctx, rel, mk)
	if err != nil || !created {
		t.Fatalf("release %v %v", created, err)
	}
	if got, _ := st.GetRelease(ctx, r1.ID); got.Services[0].Secrets != nil {
		t.Fatal("a release pinned secret values")
	}
	if again, created, _ := st.CreateRelease(ctx, rel, mk); created || again.ID != r1.ID {
		t.Fatal("the same release content was created twice")
	}
	d, created, err := st.CreateDeploy(ctx, deploy.Deploy{ProjectID: "p1", ReleaseID: r1.ID, EnvironmentID: e.ID, State: protocol.DeployQueued,
		Trigger: deploy.TriggerRelease, Key: "release:" + r1.ID}, []string{"m1"}, nil)
	if err != nil || !created || d.SID == "" {
		t.Fatalf("deploy %+v %v", d, err)
	}
	if _, created, _ := st.CreateDeploy(ctx, deploy.Deploy{ProjectID: "p1", ReleaseID: r1.ID, EnvironmentID: e.ID, Key: "release:" + r1.ID}, nil, nil); created {
		t.Fatal("a deploy was created twice for one key")
	}
	outbox := count(t, db, "event_outbox")
	ok, err := st.FinishDeploy(ctx, d.ID, protocol.DeployCanceled, "superseded", time.Now(), deploy.DeployFinished{DeployID: d.ID})
	if err != nil || !ok {
		t.Fatalf("finish %v %v", ok, err)
	}
	if ok, _ := st.FinishDeploy(ctx, d.ID, protocol.DeploySucceeded, "", time.Now(), deploy.DeployFinished{DeployID: d.ID}); ok {
		t.Fatal("a deploy ended twice")
	}
	if n := count(t, db, "event_outbox"); n != outbox+1 {
		t.Fatalf("events %d, want %d", n, outbox+1)
	}
	got, _ := st.GetDeploy(ctx, d.ID)
	if got.State != protocol.DeployCanceled || got.Targets[0].State != protocol.DeployCanceled {
		t.Fatalf("ended deploy %+v", got)
	}
	if err := st.PutSecretSet(ctx, deploy.SecretSet{ID: "s1", EnvironmentID: e.ID, Name: "api", Keys: []string{"K"}, Sealed: "x", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteEnvironment(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"environment_targets", "secret_sets", "deploys", "deploy_targets"} {
		if n := count(t, db, table); n != 0 {
			t.Errorf("%s: %d rows left", table, n)
		}
	}
	if err := st.DeleteProject(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "releases"); n != 0 {
		t.Errorf("releases left: %d", n)
	}
}

// A head is replaced only by a run that finished later (or the same run again).
func TestHeadsKeepTheLatestRun(t *testing.T) {
	st, _ := open(t)
	ctx := context.Background()
	t0 := time.Now().UTC()
	put := func(run, state string, at time.Time) bool {
		passed := state == protocol.PipelinePassed
		ok, err := st.PutHead(ctx, deploy.Head{ProjectID: "p1", RepoID: "r1", Repo: "api", RunID: run, RunSID: run, SHA: run, Passed: passed, FinishedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !put("run2", protocol.PipelinePassed, t0.Add(time.Minute)) || put("run1", protocol.PipelineFailed, t0) || !put("run2", protocol.PipelinePassed, t0.Add(time.Minute)) {
		t.Fatal("put order")
	}
	_ = st.SetHeadProblem(ctx, "p1", "r1", "broken")
	heads, _ := st.ListHeads(ctx, "p1")
	if len(heads) != 1 || heads[0].RunID != "run2" || heads[0].Problem != "broken" {
		t.Fatalf("heads %+v", heads)
	}
	put("run3", protocol.PipelinePassed, t0.Add(2*time.Minute))
	if heads, _ := st.ListHeads(ctx, "p1"); heads[0].Problem != "" {
		t.Fatal("a newer run kept the old problem")
	}
}
