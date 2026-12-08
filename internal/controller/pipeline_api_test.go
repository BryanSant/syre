package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/pipeline/pipelinehttp"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The REST surface of pipeline runs: a person runs a repo's pipeline at a ref or commit,
// lists a project's runs (all or one repo's), reads one run and a step's output tail.
func TestPipelineRunREST(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	if err := cs.st.UpsertWorker(ctx, store.Worker{ID: "w-off", Name: "off", Status: "offline", LastSeenAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f := newPipelineFixture(t, cs.st, "w-off")
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{f.proj.ID}, Name: "web", RemoteURL: "https://example.com/acme/web.git", DefaultBranch: "trunk"}); err != nil {
		t.Fatal(err)
	}
	base := "/api/projects/" + f.proj.SID

	// Refused: an option for a ref, a non-hex commit, an unknown repo.
	for _, tc := range []struct {
		path string
		body map[string]any
		want int
	}{
		{base + "/repos/api/pipeline-runs", map[string]any{"ref": "--upload-pack=x"}, http.StatusBadRequest},
		{base + "/repos/api/pipeline-runs", map[string]any{"sha": "main"}, http.StatusBadRequest},
		{base + "/repos/nope/pipeline-runs", map[string]any{"ref": "main"}, http.StatusNotFound},
	} {
		if code, raw := cs.api(t, http.MethodPost, tc.path, tc.body); code != tc.want {
			t.Fatalf("POST %s %v: %d %s, want %d", tc.path, tc.body, code, raw, tc.want)
		}
	}

	// A run at a commit, and one at the repo's default branch (no ref or commit given).
	code, raw := cs.api(t, http.MethodPost, base+"/repos/api/pipeline-runs", map[string]any{"sha": "1a2b3c4d"})
	if code != http.StatusCreated {
		t.Fatalf("run api: %d %s", code, raw)
	}
	var apiRun pipeline.RunView
	if err := json.Unmarshal(raw, &apiRun); err != nil || apiRun.SHA != "1a2b3c4d" || apiRun.Repo != "api" ||
		apiRun.State != protocol.PipelineQueued || apiRun.Trigger != pipeline.TriggerManual {
		t.Fatalf("api run %s %v", raw, err)
	}
	code, raw = cs.api(t, http.MethodPost, base+"/repos/web/pipeline-runs", map[string]any{})
	var webRun pipeline.RunView
	if code != http.StatusCreated || json.Unmarshal(raw, &webRun) != nil || webRun.Ref != "trunk" || webRun.Repo != "web" {
		t.Fatalf("run web: %d %s", code, raw)
	}

	var all []pipeline.RunView
	code, raw = cs.api(t, http.MethodGet, base+"/pipeline-runs", nil)
	if code != http.StatusOK || json.Unmarshal(raw, &all) != nil || len(all) != 2 || all[0].ID != webRun.ID {
		t.Fatalf("list: %d %s", code, raw)
	}
	var apiOnly []pipeline.RunView
	code, raw = cs.api(t, http.MethodGet, base+"/pipeline-runs?repo=api&limit=5", nil)
	if code != http.StatusOK || json.Unmarshal(raw, &apiOnly) != nil || len(apiOnly) != 1 || apiOnly[0].ID != apiRun.ID {
		t.Fatalf("list api: %d %s", code, raw)
	}

	// A step with a tail: the run detail omits it, the tail endpoint serves it.
	if err := pipeStore(cs.testHub).UpsertStep(ctx, pipeline.Step{RunID: apiRun.ID, Index: 0, Name: "test", State: protocol.StepFailed, Exit: 1, OutputTail: "--- FAIL: TestX\n"}); err != nil {
		t.Fatal(err)
	}
	var detail pipeline.RunView
	code, raw = cs.api(t, http.MethodGet, "/api/pipeline-runs/"+apiRun.SID, nil)
	if code != http.StatusOK || json.Unmarshal(raw, &detail) != nil || len(detail.Steps) != 1 || detail.Steps[0].OutputTail != "" || detail.Steps[0].State != protocol.StepFailed {
		t.Fatalf("detail: %d %s", code, raw)
	}
	var tail pipelinehttp.StepTail
	code, raw = cs.api(t, http.MethodGet, "/api/pipeline-runs/"+apiRun.SID+"/steps/0/tail", nil)
	if code != http.StatusOK || json.Unmarshal(raw, &tail) != nil || tail.Tail != "--- FAIL: TestX\n" || tail.Name != "test" {
		t.Fatalf("tail: %d %s", code, raw)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/pipeline-runs/"+apiRun.SID+"/steps/4/tail", nil); code != http.StatusNotFound {
		t.Fatalf("missing step: %d", code)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/pipeline-runs/pl00000", nil); code != http.StatusNotFound {
		t.Fatalf("missing run: %d", code)
	}
}

// A PR the delivery poll sees merged into the default branch is a delivery event: a run
// at its merge commit. One merged into a stacked syre/ branch is not.
func TestPipelineRunAfterPRSeenMerged(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	if err := th.st.UpsertWorker(ctx, store.Worker{ID: "w-off", Name: "off", Status: "offline", LastSeenAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f := newPipelineFixture(t, th.st, "w-off")
	ff := &fakeForge{
		repo: forge.Repo{Kind: forge.GitHub, Host: "example.com", Owner: "acme", Name: "api"},
		pr:   &forge.PR{Number: 7, State: forge.PRMerged, Base: "main", MergeSHA: "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432"},
	}
	th.h.SetForge(ff)
	if _, err := th.st.SaveReview(ctx, store.Review{TaskID: f.task.ID, Decision: store.ReviewApproved, DeliveryMode: store.DeliveryModePRMerge,
		DeliveryStatus: store.DeliveryStatusAutoMerge, PRNumber: 7, PRState: string(forge.PROpen), PRRemoteURL: pipelineTestRemote, PRBase: "main"}); err != nil {
		t.Fatal(err)
	}
	th.h.PollOpenPRs(ctx)
	flushEvents(t, th)
	runs, _ := th.h.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: f.repo.ID})
	if len(runs) != 1 || runs[0].SHA != ff.pr.MergeSHA || runs[0].Ref != "main" || runs[0].Trigger != pipeline.TriggerMerge || runs[0].TaskID != f.task.ID {
		t.Fatalf("runs after the merge %+v", runs)
	}
	// Polling again (the PR is merged now) starts nothing more.
	th.h.PollOpenPRs(ctx)
	flushEvents(t, th)
	if again, _ := th.h.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: f.repo.ID}); len(again) != 1 {
		t.Fatalf("a second poll queued another run: %+v", again)
	}

	// A stacked PR merged into its blocker's syre/ branch.
	stacked := store.Task{ID: "task-stacked", WorkerID: "w-off", ProjectID: f.proj.ID, RepoID: f.repo.ID, Agent: "mock", Workdir: "/src/api",
		Branch: "syre/i2", Prompt: "stacked", Status: protocol.TaskStatusCompleted}
	if err := th.st.CreateTask(ctx, stacked); err != nil {
		t.Fatal(err)
	}
	ff.mu.Lock()
	ff.pr = &forge.PR{Number: 8, State: forge.PRMerged, Base: "syre/i1", MergeSHA: "1234567890abcdef1234567890abcdef12345678"}
	ff.mu.Unlock()
	if _, err := th.st.SaveReview(ctx, store.Review{TaskID: stacked.ID, Decision: store.ReviewApproved, DeliveryMode: store.DeliveryModePRMerge,
		DeliveryStatus: store.DeliveryStatusPROpen, PRNumber: 8, PRState: string(forge.PROpen), PRRemoteURL: pipelineTestRemote, PRBase: "syre/i1"}); err != nil {
		t.Fatal(err)
	}
	th.h.PollOpenPRs(ctx)
	flushEvents(t, th)
	if after, _ := th.h.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: f.repo.ID}); len(after) != 1 {
		t.Fatalf("a merge into a syre/ branch queued a run: %+v", after)
	}
}
