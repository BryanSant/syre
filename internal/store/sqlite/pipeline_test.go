package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func pipelineTestRepo(t *testing.T, st *SQLiteStore) (store.Project, store.Repo) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{Name: "Factory"}); err != nil {
		t.Fatal(err)
	}
	projs, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var proj store.Project
	for _, p := range projs {
		if p.Name == "Factory" {
			proj = p
		}
	}
	if err := st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: "https://example.com/acme/api.git", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, err := st.ListRepos(ctx, proj.ID)
	if err != nil || len(repos) != 1 {
		t.Fatalf("repos %v %v", repos, err)
	}
	return proj, repos[0]
}

func TestPipelineRunLifecycle(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := pipelineTestRepo(t, st)

	if _, err := st.CreatePipelineRun(ctx, store.PipelineRun{ProjectID: proj.ID}); err == nil {
		t.Fatal("a run without a repo was created")
	}
	run, err := st.CreatePipelineRun(ctx, store.PipelineRun{
		ProjectID: proj.ID, RepoID: repo.ID, Ref: "main", SHA: "1a2b3c", Trigger: store.PipelineTriggerMerge, TaskID: "task-1",
		Requires: store.IssueHints{OS: "linux"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ids.IsUUIDv7(run.ID) || !ids.Valid(ids.PipelineRun, run.SID) || run.State != protocol.PipelineQueued {
		t.Fatalf("created %+v", run)
	}
	if id, err := st.ResolveID(ctx, ids.PipelineRun, run.SID); err != nil || id != run.ID {
		t.Fatalf("ResolveID(%s) = %q, %v", run.SID, id, err)
	}

	// Claim once: queued -> running on the machine.
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	if ok, err := st.ClaimPipelineRun(ctx, run.ID, "w1", at); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, _ := st.ClaimPipelineRun(ctx, run.ID, "w2", at); ok {
		t.Fatal("a running run was claimed again")
	}
	got, err := st.GetPipelineRun(ctx, run.ID)
	if err != nil || got.State != protocol.PipelineRunning || got.WorkerID != "w1" || got.StartedAt == nil || !got.StartedAt.Equal(at) {
		t.Fatalf("claimed run %+v %v", got, err)
	}
	if got.Requires.OS != "linux" || got.Trigger != store.PipelineTriggerMerge || got.TaskID != "task-1" {
		t.Fatalf("stored fields %+v", got)
	}

	// Steps upsert by index.
	for i, name := range []string{"test", "build"} {
		if err := st.UpsertPipelineStep(ctx, store.PipelineStep{RunID: run.ID, Index: i, Name: name, Run: "make " + name, State: protocol.StepPending}); err != nil {
			t.Fatal(err)
		}
	}
	fin := at.Add(time.Minute)
	if err := st.UpsertPipelineStep(ctx, store.PipelineStep{RunID: run.ID, Index: 1, Name: "build", Run: "make build", Release: true,
		State: protocol.StepFailed, Exit: 2, DurationMS: 1500, StartedAt: &at, FinishedAt: &fin, OutputTail: "boom\n"}); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetPipelineRun(ctx, run.ID)
	if len(got.Steps) != 2 || got.Steps[0].Name != "test" || got.Steps[1].State != protocol.StepFailed || got.Steps[1].Exit != 2 ||
		!got.Steps[1].Release || got.Steps[1].OutputTail != "boom\n" || got.Steps[1].FinishedAt == nil {
		t.Fatalf("steps %+v", got.Steps)
	}
	step, err := st.GetPipelineStep(ctx, run.ID, 1)
	if err != nil || step.OutputTail != "boom\n" {
		t.Fatalf("step %+v %v", step, err)
	}
	if _, err := st.GetPipelineStep(ctx, run.ID, 7); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing step err = %v", err)
	}

	// A refusal puts it back in the queue with the requires the machine read, and drops
	// the steps it reported.
	if ok, err := st.RequeuePipelineRun(ctx, run.ID, store.IssueHints{OS: "linux", Arch: "arm64"}, "w1 is amd64", 1); err != nil || !ok {
		t.Fatalf("requeue: %v %v", ok, err)
	}
	got, _ = st.GetPipelineRun(ctx, run.ID)
	if got.State != protocol.PipelineQueued || got.WorkerID != "" || got.StartedAt != nil || got.Refusals != 1 ||
		got.Requires.Arch != "arm64" || got.Error != "w1 is amd64" || len(got.Steps) != 0 {
		t.Fatalf("requeued %+v", got)
	}
	if ok, _ := st.RequeuePipelineRun(ctx, run.ID, store.IssueHints{}, "", 0); ok {
		t.Fatal("a queued run was requeued")
	}

	// Finish: only once, and only from queued or running.
	if _, err := st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: run.ID, State: protocol.PipelineRunning, At: fin}); err == nil {
		t.Fatal("finished in a non-final state")
	}
	if ok, _ := st.ClaimPipelineRun(ctx, run.ID, "w3", at); !ok {
		t.Fatal("requeued run not claimable")
	}
	if ok, err := st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: run.ID, State: protocol.PipelineFailed, DigestJSON: `{"status":"failed"}`, At: fin}); err != nil || !ok {
		t.Fatalf("finish: %v %v", ok, err)
	}
	if ok, _ := st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: run.ID, State: protocol.PipelinePassed, At: fin}); ok {
		t.Fatal("a finished run was finished again")
	}
	got, _ = st.GetPipelineRun(ctx, run.ID)
	if got.State != protocol.PipelineFailed || got.SHA != "1a2b3c" || got.DigestJSON != `{"status":"failed"}` || got.FinishedAt == nil {
		t.Fatalf("finished %+v", got)
	}
}

func TestPipelineRunListFiltersAndSHA(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := pipelineTestRepo(t, st)

	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	var made []store.PipelineRun
	for i, ref := range []string{"main", "main", "release"} {
		r, err := st.CreatePipelineRun(ctx, store.PipelineRun{ProjectID: proj.ID, RepoID: repo.ID, Ref: ref, CreatedAt: base.Add(time.Duration(i) * time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, r)
	}
	if err := st.SetPipelineRunSHA(ctx, made[0].ID, "abc"); err != nil {
		t.Fatal(err)
	}
	// A resolved commit is never replaced.
	if err := st.SetPipelineRunSHA(ctx, made[0].ID, "def"); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.GetPipelineRun(ctx, made[0].ID); r.SHA != "abc" {
		t.Fatalf("sha %q", r.SHA)
	}
	if ok, _ := st.ClaimPipelineRun(ctx, made[1].ID, "w1", base); !ok {
		t.Fatal("claim")
	}

	all, err := st.ListPipelineRuns(ctx, store.PipelineRunFilter{ProjectID: proj.ID})
	if err != nil || len(all) != 3 || all[0].ID != made[2].ID || all[2].ID != made[0].ID {
		t.Fatalf("newest first: %+v %v", all, err)
	}
	if main, _ := st.ListPipelineRuns(ctx, store.PipelineRunFilter{RepoID: repo.ID, Ref: "main", Limit: 1}); len(main) != 1 || main[0].ID != made[1].ID {
		t.Fatalf("ref+limit: %+v", main)
	}
	if running, _ := st.ListPipelineRuns(ctx, store.PipelineRunFilter{States: []string{protocol.PipelineRunning}, WorkerID: "w1"}); len(running) != 1 || running[0].ID != made[1].ID {
		t.Fatalf("running on w1: %+v", running)
	}
	queued, _ := st.ListPipelineRuns(ctx, store.PipelineRunFilter{States: []string{protocol.PipelineQueued}})
	if len(queued) != 2 {
		t.Fatalf("queued: %+v", queued)
	}

	// Deleting the repo deletes its runs and their steps.
	if err := st.UpsertPipelineStep(ctx, store.PipelineStep{RunID: made[0].ID, Name: "test", State: protocol.StepPending}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRepo(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := st.ListPipelineRuns(ctx, store.PipelineRunFilter{}); len(left) != 0 {
		t.Fatalf("runs outlived their repo: %+v", left)
	}
	var steps int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pipeline_steps`).Scan(&steps); err != nil || steps != 0 {
		t.Fatalf("steps outlived their run: %d %v", steps, err)
	}
}

// passedRun makes a run of repo at sha that passed at the given time with artifacts.
func passedRun(t *testing.T, st *SQLiteStore, proj store.Project, repo store.Repo, sha string, at time.Time, arts ...store.Artifact) store.PipelineRun {
	t.Helper()
	ctx := context.Background()
	r, err := st.CreatePipelineRun(ctx, store.PipelineRun{ProjectID: proj.ID, RepoID: repo.ID, Ref: "main", SHA: sha, CreatedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimPipelineRun(ctx, r.ID, "w1", at); !ok || err != nil {
		t.Fatalf("claim %v %v", ok, err)
	}
	if ok, err := st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: r.ID, State: protocol.PipelinePassed, At: at.Add(time.Minute), Artifacts: arts}); !ok || err != nil {
		t.Fatalf("finish %v %v", ok, err)
	}
	got, _ := st.GetPipelineRun(ctx, r.ID)
	return got
}

func digestOf(c byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return "sha256:" + string(b)
}

// A passed run's artifacts are recorded with its end, found by (repo, commit, name), and
// go with their run; only a passed run has artifacts.
func TestArtifactsRecordedWithTheRunsEnd(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := pipelineTestRepo(t, st)
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	api := store.Artifact{Step: "build", Name: "api-linux-amd64", Path: "dist/api-linux-amd64", Digest: digestOf('a'), Size: 4096}
	docs := store.Artifact{Step: "docs", Name: "api.pdf", Path: "docs/api.pdf", Digest: digestOf('d'), Size: 10}
	first := passedRun(t, st, proj, repo, "1111", at, api, docs)
	rebuilt := api
	rebuilt.Digest = digestOf('b')
	again := passedRun(t, st, proj, repo, "1111", at.Add(time.Hour), rebuilt)

	arts, err := st.ListArtifacts(ctx, store.ArtifactFilter{RunID: first.ID})
	if err != nil || len(arts) != 2 || arts[0].Name != "api-linux-amd64" || arts[1].Name != "api.pdf" {
		t.Fatalf("run's artifacts %+v %v", arts, err)
	}
	a := arts[0]
	if a.RunID != first.ID || a.ProjectID != proj.ID || a.RepoID != repo.ID || a.SHA != "1111" || a.Step != "build" ||
		a.Path != "dist/api-linux-amd64" || a.Size != 4096 || a.ID == "" || a.CreatedAt.IsZero() {
		t.Fatalf("artifact %+v", a)
	}
	// The newest run at the commit wins.
	if got, err := st.FindArtifact(ctx, repo.ID, "1111", "api-linux-amd64"); err != nil || got.RunID != again.ID || got.Digest != digestOf('b') {
		t.Fatalf("FindArtifact = %+v %v", got, err)
	}
	if got, err := st.FindArtifact(ctx, repo.ID, "1111", "api.pdf"); err != nil || got.RunID != first.ID {
		t.Fatalf("FindArtifact docs = %+v %v", got, err)
	}
	if _, err := st.FindArtifact(ctx, repo.ID, "2222", "api-linux-amd64"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("FindArtifact at another commit = %v", err)
	}
	if digests, _ := st.ArtifactDigests(ctx); len(digests) != 3 {
		t.Fatalf("digests %v", digests)
	}
	if byDigest, _ := st.ListArtifacts(ctx, store.ArtifactFilter{Digest: digestOf('d')}); len(byDigest) != 1 {
		t.Fatalf("by digest %+v", byDigest)
	}

	// A failed run cannot carry artifacts, and an ended run records none.
	r, _ := st.CreatePipelineRun(ctx, store.PipelineRun{ProjectID: proj.ID, RepoID: repo.ID, SHA: "3333"})
	if _, err := st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: r.ID, State: protocol.PipelineFailed, At: at, Artifacts: []store.Artifact{api}}); err == nil {
		t.Fatal("a failed run recorded artifacts")
	}
	if ok, _ := st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: first.ID, State: protocol.PipelinePassed, At: at, Artifacts: []store.Artifact{docs}}); ok {
		t.Fatal("an ended run was finished again")
	}
	if n, _ := st.ListArtifacts(ctx, store.ArtifactFilter{RunID: first.ID}); len(n) != 2 {
		t.Fatalf("a refused finish added artifacts: %+v", n)
	}

	if err := st.DeleteRepo(ctx, repo.ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := st.ListArtifacts(ctx, store.ArtifactFilter{}); len(left) != 0 {
		t.Fatalf("artifacts outlived their repo: %+v", left)
	}
}

// Retention keeps each repo's last N passed runs with their artifacts, and artifacts a
// live release references; it drops the other artifacts, then old ended runs. Running
// runs are never touched.
func TestCompactPipeline(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := pipelineTestRepo(t, st)
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	old := now.Add(-200 * 24 * time.Hour)
	var passed []store.PipelineRun
	for i := range 4 {
		c := byte('a' + i)
		passed = append(passed, passedRun(t, st, proj, repo, string(c), old.Add(time.Duration(i)*time.Hour),
			store.Artifact{Step: "build", Name: "api", Path: "dist/api", Digest: digestOf(c), Size: 1}))
	}
	failed, _ := st.CreatePipelineRun(ctx, store.PipelineRun{ProjectID: proj.ID, RepoID: repo.ID, SHA: "f", CreatedAt: old})
	_, _ = st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: failed.ID, State: protocol.PipelineFailed, At: old})
	recentFail, _ := st.CreatePipelineRun(ctx, store.PipelineRun{ProjectID: proj.ID, RepoID: repo.ID, SHA: "g", CreatedAt: now})
	_, _ = st.FinishPipelineRun(ctx, store.PipelineRunEnd{ID: recentFail.ID, State: protocol.PipelineFailed, At: now})
	running, _ := st.CreatePipelineRun(ctx, store.PipelineRun{ProjectID: proj.ID, RepoID: repo.ID, SHA: "h", CreatedAt: old})
	_, _ = st.ClaimPipelineRun(ctx, running.ID, "w1", old)

	p := store.DefaultRetention
	p.ArtifactRuns = 2
	p.KeepDigests = []string{digestOf('a')} // a live release pins the oldest build
	total := int64(0)
	for range 10 {
		res, err := st.CompactHistory(ctx, store.CompactPipeline, now, p, 1)
		if err != nil {
			t.Fatal(err)
		}
		total += res.Rows
		if res.Done {
			break
		}
	}
	// Dropped: run b's artifact (not among the last two passed, not pinned), then runs b
	// (no artifacts left) and the old failed run.
	if total != 3 {
		t.Fatalf("rows dropped = %d", total)
	}
	left := map[string]bool{}
	runs, _ := st.ListPipelineRuns(ctx, store.PipelineRunFilter{})
	for _, r := range runs {
		left[r.SHA] = true
	}
	for sha, want := range map[string]bool{"a": true, "b": false, "c": true, "d": true, "f": false, "g": true, "h": true} {
		if left[sha] != want {
			t.Errorf("run at %s kept = %v, want %v", sha, left[sha], want)
		}
	}
	digests, _ := st.ArtifactDigests(ctx)
	if len(digests) != 3 {
		t.Fatalf("artifact digests left %v", digests)
	}
	if res, _ := st.CompactHistory(ctx, store.CompactPipeline, now, p, 500); res.Rows != 0 || !res.Done {
		t.Fatalf("a second pass dropped %+v", res)
	}
	_ = passed
}
