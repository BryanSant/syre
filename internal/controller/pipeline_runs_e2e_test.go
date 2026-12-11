package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/pipeline/pipelinesql"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
)

// pipelineFixture is a project with one repo delivered directly, and a reviewed task of
// an issue in that repo hosted on a fake machine.
type pipelineFixture struct {
	proj  store.Project
	repo  store.Repo
	issue store.Issue
	task  store.Task
}

const pipelineTestRemote = "https://example.com/acme/api.git"

// pipeStore is the pipeline domain's store in th's database, for a test that writes
// what a machine would have reported.
func pipeStore(th *testHub) *pipelinesql.Store {
	return pipelinesql.New(th.st.DB(), eventsql.New(th.st.DB()))
}

// flushEvents delivers the events published so far (a merge's run, a failed run's
// pulse) now instead of when the bus gets to them.
func flushEvents(t *testing.T, th *testHub) {
	t.Helper()
	if err := th.h.mods.bus.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func newPipelineFixture(t *testing.T, st store.Store, hostID string) pipelineFixture {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{Name: "Factory"}); err != nil {
		t.Fatal(err)
	}
	var f pipelineFixture
	projs, _ := st.ListProjects(ctx)
	for _, p := range projs {
		if p.Name == "Factory" {
			f.proj = p
		}
	}
	if err := st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{f.proj.ID}, Name: "api", RemoteURL: pipelineTestRemote,
		DefaultBranch: "main", DeliveryMode: store.DeliveryModeDirect}); err != nil {
		t.Fatal(err)
	}
	repos, _ := st.ListRepos(ctx, f.proj.ID)
	f.repo = repos[0]
	var err error
	f.issue, err = st.CreateIssue(ctx, store.Issue{ProjectID: f.proj.ID, Kind: store.IssueKindFeature, Title: "Build the api artifact", Status: store.IssueStatusReview})
	if err != nil {
		t.Fatal(err)
	}
	f.task = store.Task{ID: "task-merge", WorkerID: hostID, ProjectID: f.proj.ID, RepoID: f.repo.ID, IssueID: f.issue.ID,
		Agent: "mock", Workdir: "/src/api", EffectiveDir: "/src/.syre/checkouts/" + f.issue.SID + "/api", Branch: "syre/" + f.issue.SID,
		Prompt: "build the artifact", Status: protocol.TaskStatusCompleted}
	if err := st.CreateTask(ctx, f.task); err != nil {
		t.Fatal(err)
	}
	return f
}

// answerMerges answers w's git.info and git.merge like syred merging into main and
// pushing; it counts the pipeline.run frames w gets.
func answerMerges(w *fakeWorker, mergeSHA string, pipelineRuns *atomic.Int32) func() {
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case env, ok := <-w.frames:
				if !ok {
					return
				}
				var reply any
				var typ string
				switch env.Type {
				case protocol.MsgGitInfo:
					typ, reply = protocol.MsgGitInfoResult, protocol.GitInfoResult{OK: true, IsGitRepo: true, Branch: "syre/x", DefaultBranch: "main", HasRemote: true, RemoteURL: pipelineTestRemote, RemoteName: "origin"}
				case protocol.MsgGitMerge:
					typ, reply = protocol.MsgGitMergeResult, protocol.GitMergeResult{OK: true, Merged: true, Pushed: true, TargetBranch: "main", MergeSHA: mergeSHA}
				case protocol.MsgPipelineRun:
					pipelineRuns.Add(1)
					continue
				default:
					continue
				}
				raw, _ := protocol.NewEnvelope(typ, env.ID, reply)
				_ = w.conn.Write(w.ctx, websocket.MessageText, raw)
			}
		}
	}()
	return func() { close(done) }
}

// dialWorkerHello connects a fake syred that says hello as given (its pipeline runs).
func (th *testHub) dialWorkerHello(t *testing.T, hello protocol.WorkerHelloPayload) *fakeWorker {
	t.Helper()
	fw := th.dialPeer(t, "/ws/worker", false)
	if hello.Worker.Facts == nil {
		hello.Worker.Facts = testMachineFacts()
	}
	fw.send(protocol.MsgWorkerHello, hello)
	fw.send(protocol.MsgWorkerHeartbeat, testHeartbeat(hello.Worker.Facts, nil))
	waitFor(t, 5*time.Second, "worker "+hello.Worker.ID+" to connect", func() bool { return th.h.IsWorkerConnected(hello.Worker.ID) })
	return fw
}

// longFailure is the failing build step of a large Go repo: many failing tests and a
// long output, which the digest must still fit in its budget.
func longFailure(runSID, sha string) (string, *protocol.RunDigest) {
	var out strings.Builder
	var tests []string
	for i := 1; i <= 40; i++ {
		name := fmt.Sprintf("TestArtifactManifestCoversPlatform%02d", i)
		tests = append(tests, name)
		fmt.Fprintf(&out, "--- FAIL: %s (0.01s)\n    manifest_test.go:%d: dist/api-linux-amd64 missing from manifest (want sha256 for every platform)\n", name, 100+i)
	}
	out.WriteString("FAIL\texample.com/acme/api/dist\t0.42s\n")
	tail := strings.Split(strings.TrimSpace(out.String()), "\n")
	d := &protocol.RunDigest{
		Status:    protocol.DigestStatusFailed,
		Machine:   "builder",
		DurationS: 74,
		Verify:    &protocol.DigestVerify{Cmd: "make dist && go test ./dist/...", Step: "build", Exit: 2, Failed: 40},
		Summary:   fmt.Sprintf("Pipeline run %s of api at %s (main): step build failed (exit 2).", runSID, sha[:12]),
		Failure:   &protocol.DigestFailure{Category: protocol.ErrKindVerify, Tests: tests, Tail: tail[len(tail)-30:]},
	}
	return out.String(), d
}

// The exit criterion of F1 (docs/design/factory.md, "Pipeline runs"): approving an
// issue's review merges it into the default branch, which queues a pipeline run at the
// merged commit; the run is placed on the eligible machine (not on the serving machine,
// nor on the one whose policy does not allow pipeline work, though that one has the
// checkout); its steps are reported and stored; the failed run is a pulse trigger and
// inspect shows its failing step's digest within the digest budget.
func TestPipelineRunAfterMergeEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// dev hosts the issue's checkout and runs agents, but its policy leaves pipeline runs
	// out; serve is a production machine; build is a plain dedicated machine.
	devInfo := testWorkerInfo("w-dev", "dev")
	devInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		Checkouts: []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: "example.com/acme/api"}}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	serve := cs.connectWorker(t, testWorkerInfo("w-serve", "serve"), nil, "w-serve")
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	if err := cs.st.SetWorkerPolicy(ctx, "w-dev", `{"role":"interactive","allowed_work":["chat","task","issue"]}`); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.SetWorkerPolicy(ctx, "w-serve", `{"role":"serving"}`); err != nil {
		t.Fatal(err)
	}

	f := newPipelineFixture(t, cs.st, "w-dev")
	const mergeSHA = "4f2a9c1d7e3b5a6c8d9e0f1a2b3c4d5e6f7a8b9c"
	var devRuns atomic.Int32
	stop := answerMerges(dev, mergeSHA, &devRuns)
	defer stop()

	// Review → Approve: the direct merge into main is the delivery event.
	code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.task.ID+"/review", map[string]any{"decision": "approved"})
	if code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, raw)
	}
	var run pipeline.Run
	waitFor(t, 5*time.Second, "a pipeline run queued at the merged commit", func() bool {
		runs, _ := cs.h.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: f.repo.ID})
		if len(runs) == 1 {
			run = runs[0]
			return true
		}
		return false
	})
	if run.SHA != mergeSHA || run.Ref != "main" || run.Trigger != pipeline.TriggerMerge || run.TaskID != f.task.ID || run.ProjectID != f.proj.ID {
		t.Fatalf("queued run %+v", run)
	}

	// Placed on build, and sent there.
	env := build.expect(protocol.MsgPipelineRun, 5*time.Second)
	sent, err := protocol.DecodePayload[protocol.PipelineRun](env)
	if err != nil {
		t.Fatal(err)
	}
	if sent.RunID != run.ID || sent.RunSID != run.SID || sent.SHA != mergeSHA || sent.Ref != "main" || sent.RepoName != "api" ||
		sent.RemoteURL != pipelineTestRemote || sent.Project != "Factory" {
		t.Fatalf("pipeline.run %+v", sent)
	}
	run, _ = cs.h.mods.pipelines.Get(ctx, run.ID)
	if run.State != protocol.PipelineRunning || run.WorkerID != "w-build" {
		t.Fatalf("placed run %+v", run)
	}
	if n := devRuns.Load(); n != 0 {
		t.Fatalf("the machine whose policy leaves out pipeline work got %d runs", n)
	}
	if got := serve.drain(protocol.MsgPipelineRun, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("the serving machine got a pipeline run: %+v", got)
	}
	log, err := cs.st.ListPlacementLog(ctx, store.PlacementLogFilter{Subject: pipeline.Subject(run.ID)})
	if err != nil || len(log) == 0 || log[0].WorkerID != "w-build" ||
		!strings.Contains(log[0].DetailJSON, "w-dev") || !strings.Contains(log[0].DetailJSON, "serving") {
		t.Fatalf("placement log %+v %v", log, err)
	}
	// The run holds one of build's slots while it runs.
	if n := cs.h.slotUse(ctx)["w-build"]; n != 1 {
		t.Fatalf("build's slot use = %d", n)
	}

	// The machine reports the steps, then the failure.
	output, dig := longFailure(run.SID, mergeSHA)
	start := time.Now().UTC()
	step := func(i int, name, state string, exit int, tail string) protocol.PipelineStepReport {
		return protocol.PipelineStepReport{RunID: run.ID, SHA: mergeSHA, Index: i, Name: name, Run: "make " + name, State: state, Exit: exit, Tail: tail,
			StartedAt: start, FinishedAt: start.Add(time.Duration(i+1) * time.Second), DurationMS: int64(i+1) * 1000}
	}
	for i, name := range []string{"test", "build", "ship"} {
		build.send(protocol.MsgPipelineStep, step(i, name, protocol.StepPending, 0, ""))
	}
	build.send(protocol.MsgPipelineStep, step(0, "test", protocol.StepPassed, 0, "ok  \texample.com/acme/api\t1.2s\n"))
	build.send(protocol.MsgPipelineStep, step(1, "build", protocol.StepRunning, 0, ""))
	waitFor(t, 5*time.Second, "steps stored", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
		return len(r.Steps) == 3 && r.Steps[0].State == protocol.StepPassed && r.Steps[1].State == protocol.StepRunning
	})
	tail := output[len(output)-protocol.PipelineTailMax:]
	build.send(protocol.MsgPipelineResult, protocol.PipelineResult{
		RunID: run.ID, SHA: mergeSHA, State: protocol.PipelineFailed,
		Steps: []protocol.PipelineStepReport{
			step(0, "test", protocol.StepPassed, 0, "ok  \texample.com/acme/api\t1.2s\n"),
			step(1, "build", protocol.StepFailed, 2, tail),
			{RunID: run.ID, Index: 2, Name: "ship", Run: "make ship", Release: true, State: protocol.StepSkipped},
		},
		Digest:    dig,
		StartedAt: start, FinishedAt: start.Add(74 * time.Second),
	})
	waitFor(t, 5*time.Second, "run failed", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
		return r.State == protocol.PipelineFailed
	})
	run, _ = cs.h.mods.pipelines.Get(ctx, run.ID)
	if run.Steps[1].State != protocol.StepFailed || run.Steps[1].Exit != 2 || run.Steps[1].OutputTail != tail || run.Steps[2].State != protocol.StepSkipped ||
		run.FinishedAt == nil || run.DigestJSON == "" {
		t.Fatalf("finished run %+v", run)
	}
	if n := cs.h.slotUse(ctx)["w-build"]; n != 0 {
		t.Fatalf("an ended run still holds a slot: %d", n)
	}

	// A pulse trigger for the failed run on the default branch.
	var pulse store.FleetEvent
	waitFor(t, 5*time.Second, "pipeline_failed pulse trigger", func() bool {
		evs, _ := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Limit: 200})
		for _, e := range evs {
			if e.Kind == store.EventKindPulse && e.Action == string(protocol.PulseTriggerPipelineFailed) {
				pulse = e
				return true
			}
		}
		return false
	})
	m, _ := parsePulseMeta(pulse)
	if !m.ProjectLevel || m.ProjectID != f.proj.ID || m.Summary != "api@"+mergeSHA[:12]+" build ("+run.SID+")" {
		t.Fatalf("pulse meta %+v", m)
	}
	pulseText := cs.h.buildBoardPulse(ctx, []store.FleetEvent{pulse}).Text()
	if !strings.Contains(pulseText, "Trigger: pipeline failed: api@"+mergeSHA[:12]+" build ("+run.SID+")") {
		t.Fatalf("pulse:\n%s", pulseText)
	}
	tokenbudgettest.Assert(t, "pulse_with_pipeline_failed", pulseText, tokenbudget.Pulse)

	// inspect kind=pipeline: the run with its steps and the failing step's digest, within
	// the digest budget; the project's run list names it.
	res, err := cs.srv.service.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindPipeline, Target: run.SID})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"run: " + run.SID + " api main@" + mergeSHA[:12] + " (merge of", "state: failed on builder",
		"steps: test passed 1s; build failed exit 2 2s; ship skipped", "digest:", "step build failed (exit 2)", "TestArtifactManifestCoversPlatform01"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("inspect run lacks %q:\n%s", want, res.Text)
		}
	}
	_, digestText, _ := strings.Cut(res.Text, "digest:\n")
	tokenbudgettest.Assert(t, "failing_pipeline_step_digest", digestText, tokenbudget.Digest)

	list, err := cs.srv.service.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindPipeline, Target: f.proj.Name, Repo: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(list.Text, run.SID+" api main@"+mergeSHA[:12]+" failed (build) on builder") {
		t.Fatalf("inspect list:\n%s", list.Text)
	}

	// The issue's own merge does not run twice: approving again finds the live run gone
	// (ended) and a re-sent result changes nothing.
	build.send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: run.ID, SHA: mergeSHA, State: protocol.PipelinePassed})
	waitWorkerHandled(t, cs.h, build, "w-build")
	if r, _ := cs.h.mods.pipelines.Get(ctx, run.ID); r.State != protocol.PipelineFailed {
		t.Fatalf("a late result changed an ended run: %s", r.State)
	}
}

// A machine that reads requires from the commit it does not meet refuses the run; the
// run goes back to the queue placed by them, stays queued while no machine meets them,
// and starts when one appears. Its requires are what the repo's next runs are placed by.
func TestPipelineRunRefusedIsPlacedByTheFilesRequires(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	amd := cs.connectWorker(t, testWorkerInfo("w-amd", "amd"), nil, "w-amd")
	f := newPipelineFixture(t, cs.st, "w-amd")

	run, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, Ref: "main"})
	if err != nil {
		t.Fatal(err)
	}
	amd.expect(protocol.MsgPipelineRun, 5*time.Second)
	amd.send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: run.ID, SHA: "abcdef1234", State: protocol.PipelineRefused,
		Error: "this machine does not have arch arm64", Requires: &protocol.PipelineRequires{OS: "linux", Arch: "arm64"}})
	waitFor(t, 5*time.Second, "refused run back in the queue", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
		return r.State == protocol.PipelineQueued && r.Requires.Arch == "arm64"
	})
	r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
	if r.Refusals != 1 || r.SHA != "abcdef1234" || r.WorkerID != "" || !strings.Contains(r.Error, "amd refused it") {
		t.Fatalf("requeued %+v", r)
	}
	cs.h.SchedulePending(ctx)
	if got := amd.drain(protocol.MsgPipelineRun, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("placed again on the machine that refused it: %+v", got)
	}

	armInfo := testWorkerInfo("w-arm", "arm")
	armInfo.Arch = "arm64"
	arm := cs.connectWorker(t, armInfo, nil, "w-arm")
	env := arm.expect(protocol.MsgPipelineRun, 5*time.Second)
	if p, _ := protocol.DecodePayload[protocol.PipelineRun](env); p.RunID != run.ID || p.SHA != "abcdef1234" {
		t.Fatalf("placed %+v", p)
	}
	arm.send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: run.ID, SHA: "abcdef1234", State: protocol.PipelinePassed,
		Requires: &protocol.PipelineRequires{OS: "linux", Arch: "arm64"}})
	waitFor(t, 5*time.Second, "run passed", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
		return r.State == protocol.PipelinePassed
	})
	if next, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, Ref: "main"}); err != nil || next.Requires.Arch != "arm64" {
		t.Fatalf("the repo's next runs are placed by %+v (%v)", next.Requires, err)
	}
	// A passed run is not a pulse trigger.
	evs, _ := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Limit: 200})
	for _, e := range evs {
		if e.Action == string(protocol.PulseTriggerPipelineFailed) {
			t.Fatalf("pulse for a passing run: %+v", e)
		}
	}
}

// A pipeline run a person starts is placed as a terminal they open would be: on a
// machine whose measured headroom holds automatic work, a merge's run waits and a run
// started by hand starts.
func TestPipelineRunByHandIsNotHeldByAdmission(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	w := cs.connectWorker(t, testWorkerInfo("w-box", "box"), nil, "w-box")
	hb := testHeartbeat(testMachineFacts(), nil)
	hb.Metrics.MemUsedMB = hb.Metrics.MemTotalMB - 1024 // RAM headroom below a launch reserve
	w.send(protocol.MsgWorkerHeartbeat, hb)
	waitFor(t, 5*time.Second, "tight headroom", func() bool {
		m := cs.h.WorkerMetrics("w-box")
		return m != nil && m.MemUsedMB == hb.Metrics.MemUsedMB
	})
	f := newPipelineFixture(t, cs.st, "w-box")

	merged, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, SHA: "1a2b3c4d", Trigger: pipeline.TriggerMerge})
	if err != nil {
		t.Fatal(err)
	}
	cs.h.SchedulePending(ctx)
	if got := w.drain(protocol.MsgPipelineRun, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("a merge's run started on a machine admission holds: %d pipeline.run", len(got))
	}

	code, raw := cs.api(t, http.MethodPost, "/api/projects/"+f.proj.SID+"/repos/api/pipeline-runs", map[string]any{"sha": "5e6f7a8b"})
	if code != http.StatusCreated {
		t.Fatalf("run by hand: %d %s", code, raw)
	}
	var byHand pipeline.RunView
	if err := json.Unmarshal(raw, &byHand); err != nil {
		t.Fatal(err)
	}
	cs.h.SchedulePending(ctx)
	p, err := protocol.DecodePayload[protocol.PipelineRun](w.expect(protocol.MsgPipelineRun, 5*time.Second))
	if err != nil || p.RunID != byHand.ID {
		t.Fatalf("placed %+v (%v), want the run started by hand %s", p, err, byHand.ID)
	}
	if r, _ := cs.h.mods.pipelines.Get(ctx, merged.ID); r.State != protocol.PipelineQueued {
		t.Fatalf("the merge's run is %s, want queued", r.State)
	}
}

// Runs a machine lost (syred restarted) end in error once its replay is in; a run the
// machine still runs is kept. Cancel ends a queued run at once and asks the machine to
// stop a running one.
func TestPipelineRunLostAndCanceled(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	w := cs.connectWorker(t, testWorkerInfo("w-1", "box"), nil, "w-1")
	f := newPipelineFixture(t, cs.st, "w-1")

	lost, _ := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, SHA: "1111111111"})
	w.expect(protocol.MsgPipelineRun, 5*time.Second)
	kept, _ := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, SHA: "2222222222"})
	w.expect(protocol.MsgPipelineRun, 5*time.Second)
	// The same commit again is the live run, not a second one.
	if again, _ := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, SHA: "2222222222"}); again.ID != kept.ID {
		t.Fatalf("a second run of a running commit: %+v", again)
	}

	// syred restarts: its hello lists only the kept run.
	w.close()
	waitFor(t, 5*time.Second, "w-1 gone", func() bool { return !cs.h.IsWorkerConnected("w-1") })
	info := testWorkerInfo("w-1", "box")
	w = cs.dialWorkerHello(t, protocol.WorkerHelloPayload{Worker: info, Active: map[string][]string{pipeline.ActiveKind: {kept.ID}}})
	waitFor(t, 5*time.Second, "lost run ended", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, lost.ID)
		return r.State == protocol.PipelineError
	})
	if r, _ := cs.h.mods.pipelines.Get(ctx, kept.ID); r.State != protocol.PipelineRunning {
		t.Fatalf("the run still running was ended: %+v", r)
	}
	if r, _ := cs.h.mods.pipelines.Get(ctx, lost.ID); !strings.Contains(r.Error, "lost the run") {
		t.Fatalf("lost run %+v", r)
	}

	// Cancel the running one: the machine is told and its report ends it.
	code, raw := cs.api(t, http.MethodPost, "/api/pipeline-runs/"+kept.SID+"/cancel", nil)
	if code != http.StatusOK {
		t.Fatalf("cancel: %d %s", code, raw)
	}
	env := w.expect(protocol.MsgPipelineCancel, 5*time.Second)
	if p, _ := protocol.DecodePayload[protocol.PipelineCancel](env); p.RunID != kept.ID {
		t.Fatalf("cancel %+v", p)
	}
	w.send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: kept.ID, State: protocol.PipelineCanceled})
	waitFor(t, 5*time.Second, "canceled", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, kept.ID)
		return r.State == protocol.PipelineCanceled
	})

	// A queued run (no machine takes it: the fleet is paused) is canceled at once.
	if _, err := cs.h.PauseEverything(ctx); err != nil {
		t.Fatal(err)
	}
	queued, _ := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, Ref: "main"})
	if got, err := cs.h.mods.pipelines.Cancel(ctx, queued.ID); err != nil || got.State != protocol.PipelineCanceled {
		t.Fatalf("cancel queued: %+v %v", got, err)
	}
	if _, err := cs.h.mods.pipelines.Cancel(ctx, queued.ID); err == nil {
		t.Fatal("canceled an ended run")
	}
	var view pipeline.RunView
	code, raw = cs.api(t, http.MethodGet, "/api/pipeline-runs/"+queued.SID, nil)
	if code != http.StatusOK || json.Unmarshal(raw, &view) != nil || view.State != protocol.PipelineCanceled || view.Repo != "api" {
		t.Fatalf("detail: %d %s", code, raw)
	}
}

// waitWorkerHandled waits until the hub has handled every message fw sent before it. The
// hub handles a machine's messages one at a time, in order: once a marker ports list sent
// after them is stored, they have been handled.
func waitWorkerHandled(t *testing.T, h *Hub, fw *fakeWorker, workerID string) {
	t.Helper()
	marker := time.Now().UTC()
	fw.send(protocol.MsgWorkerPorts, protocol.WorkerPortsPayload{CollectedAt: marker})
	waitFor(t, 20*time.Second, "machine "+workerID+"'s messages handled", func() bool {
		p, ok := h.observed.CachedPorts(workerID)
		return ok && p.CollectedAt.Equal(marker)
	})
}
