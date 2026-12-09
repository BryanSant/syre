package pipeline_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/pipeline/pipelinesql"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The pipeline domain against fakes of everything it reaches outside itself (the
// legacy core's repos, the fleet), over its own SQLite store: no hub runs.

// fakeFleet is a fleet.Dispatcher that records what the domain sends and lets the test
// deliver machine messages and link events.
type fakeFleet struct {
	mu       sync.Mutex
	queues   []fleet.Queue
	handlers map[string]fleet.Handler
	watchers map[string]fleet.Watcher
	sent     []sentMsg
	busy     bool
	kicks    int
}

type sentMsg struct {
	machine, msgType string
	payload          any
}

func newFakeFleet() *fakeFleet {
	return &fakeFleet{handlers: map[string]fleet.Handler{}, watchers: map[string]fleet.Watcher{}}
}

func (f *fakeFleet) AddQueue(q fleet.Queue) { f.queues = append(f.queues, q) }
func (f *fakeFleet) Kick()                  { f.mu.Lock(); f.kicks++; f.mu.Unlock() }
func (f *fakeFleet) Send(machine, msgType string, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busy {
		return fleet.ErrBusy
	}
	f.sent = append(f.sent, sentMsg{machine, msgType, payload})
	return nil
}
func (f *fakeFleet) Reply(context.Context, fleet.Link, string, any) error { return nil }
func (f *fakeFleet) ReplyFrame(context.Context, fleet.Link, []byte) error { return nil }
func (f *fakeFleet) Handle(msgType string, h fleet.Handler)               { f.handlers[msgType] = h }
func (f *fakeFleet) HandleFrame(byte, fleet.FrameHandler)                 {}
func (f *fakeFleet) Watch(kind string, w fleet.Watcher)                   { f.watchers[kind] = w }
func (f *fakeFleet) Machine(_ context.Context, id string) (fleet.Machine, bool) {
	return fleet.Machine{ID: id, Name: "box-" + id}, true
}

// deliver hands the domain a message machine sent.
func (f *fakeFleet) deliver(t *testing.T, machine, msgType string, payload any) {
	t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	f.handlers[msgType](context.Background(), fleet.Link{Machine: machine, Seq: 1}, env)
}

func (f *fakeFleet) lastSent() sentMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[len(f.sent)-1]
}

// placer places every ask on machine.
type placer struct {
	machine string
	asks    []fleet.Ask
}

func (p *placer) Place(_ context.Context, ask fleet.Ask, start func(fleet.Placement) bool) bool {
	p.asks = append(p.asks, ask)
	return start(fleet.Placement{Machine: fleet.Machine{ID: p.machine, Name: "box-" + p.machine}, CheckoutPath: "/src/api",
		RemoteURL: "http://hub.example:8420/git/Factory/api.git"})
}

// fakeRepos is one project with one repo whose default branch is main.
type fakeRepos struct{ repo pipeline.Repo }

func (r fakeRepos) Repo(_ context.Context, id string) (pipeline.Repo, error) {
	if id != r.repo.ID {
		return pipeline.Repo{}, fmt.Errorf("%w: repo %s", pipeline.ErrNotFound, id)
	}
	return r.repo, nil
}
func (r fakeRepos) Project(_ context.Context, id string) (pipeline.Project, error) {
	return pipeline.Project{ID: id, Name: "Factory"}, nil
}
func (r fakeRepos) FindProject(ctx context.Context, ref string) (pipeline.Project, error) {
	return r.Project(ctx, ref)
}
func (r fakeRepos) FindRepo(ctx context.Context, _, ref string) (pipeline.Repo, error) {
	return r.Repo(ctx, ref)
}

type world struct {
	svc   *pipeline.Service
	fleet *fakeFleet
	bus   *events.Bus
	ob    *eventsql.Outbox
	store *pipelinesql.Store
	repo  pipeline.Repo
}

func newWorld(t *testing.T) world {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	bus := events.New(ob, nil)
	repo := pipeline.Repo{ID: "repo-1", Name: "api", RemoteURL: "https://example.com/acme/api.git", DefaultBranch: "main", ProjectIDs: []string{"proj-1"}}
	ff := newFakeFleet()
	st := pipelinesql.New(db.DB(), ob)
	svc := pipeline.New(pipeline.Deps{Store: st, Repos: fakeRepos{repo}, Fleet: ff, Events: bus})
	return world{svc: svc, fleet: ff, bus: bus, ob: ob, store: st, repo: repo}
}

// Only a merge into the repo's default branch triggers a run; a branch under syre/
// never does.
func TestTriggerBranch(t *testing.T) {
	for _, tc := range []struct {
		repoDefault, branch, deliveryDefault string
		want                                 bool
	}{
		{"main", "main", "", true},
		{"main", "develop", "", false},
		{"main", "syre/i7qk3m", "", false},
		{"main", "", "", false},
		{"main", "main", "trunk", true},
		{"", "trunk", "trunk", true},
		{"", "trunk", "", false},
		{"syre/x", "syre/x", "", false},
	} {
		if got := pipeline.TriggerBranch(tc.repoDefault, tc.branch, tc.deliveryDefault); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

// A merge event queues one run at the merged commit, however often it is delivered; a
// merge into another branch queues nothing.
func TestMergeLandedQueuesOneRun(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	ev := events.MergeLanded{ProjectID: "proj-1", RepoID: "repo-1", TaskID: "task-1", Branch: "main", SHA: "4f2a9c1d"}
	for range 2 {
		if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 41}, ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 42}, events.MergeLanded{RepoID: "repo-1", Branch: "develop"}); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 43}, events.MergeLanded{RepoID: "gone", Branch: "main"}); err != nil {
		t.Fatalf("a merge of a deleted repo: %v", err)
	}
	runs, _ := w.svc.List(ctx, pipeline.RunFilter{})
	if len(runs) != 1 || runs[0].SHA != "4f2a9c1d" || runs[0].Trigger != pipeline.TriggerMerge || runs[0].TaskID != "task-1" {
		t.Fatalf("runs %+v", runs)
	}
}

// The scheduler's placement claims the run and sends pipeline.run with the machine's
// checkout; a busy link puts the run back in the queue.
func TestScheduleSendsTheRun(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	run, err := w.svc.Queue(ctx, pipeline.Request{RepoID: "repo-1", Ref: "main"})
	if err != nil || run.ProjectID != "proj-1" {
		t.Fatalf("queue %+v %v", run, err)
	}
	w.fleet.busy = true
	p := &placer{machine: "m1"}
	w.svc.Schedule(ctx, p)
	if r, _ := w.svc.Get(ctx, run.SID); r.State != protocol.PipelineQueued || r.Error == "" {
		t.Fatalf("after a busy link: %+v", r)
	}
	w.fleet.busy = false
	w.svc.Schedule(ctx, p)
	if a := p.asks[0]; a.Work != protocol.WorkPipeline || a.Subject != pipeline.Subject(run.ID) || a.Checkout == nil || a.Hold != "api pipeline" {
		t.Fatalf("ask %+v", a)
	}
	sent := w.fleet.lastSent()
	pr, ok := sent.payload.(protocol.PipelineRun)
	if sent.machine != "m1" || sent.msgType != protocol.MsgPipelineRun || !ok || pr.RunID != run.ID || pr.CheckoutPath != "/src/api" || pr.RepoName != "api" ||
		pr.RemoteURL != "http://hub.example:8420/git/Factory/api.git" {
		t.Fatalf("sent %+v", sent)
	}
	if r, _ := w.svc.Get(ctx, run.ID); r.State != protocol.PipelineRunning || r.WorkerID != "m1" {
		t.Fatalf("placed %+v", r)
	}
	slots, _ := w.svc.Running(ctx)
	if len(slots) != 1 || slots[0].Machine != "m1" {
		t.Fatalf("slots %+v", slots)
	}
}

// refusingPlacer records what it is asked and places nothing.
type refusingPlacer struct{ asks []fleet.Ask }

func (p *refusingPlacer) Place(_ context.Context, ask fleet.Ask, _ func(fleet.Placement) bool) bool {
	p.asks = append(p.asks, ask)
	return false
}

// With more runs queued than one pass looks at, the oldest are placed first, not starved.
func TestScheduleAsksForTheOldestRunsFirst(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	var first pipeline.Run
	for i := range 201 {
		run, err := w.svc.Queue(ctx, pipeline.Request{RepoID: "repo-1", Ref: fmt.Sprintf("feature-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = run
		}
	}
	p := &refusingPlacer{}
	w.svc.Schedule(ctx, p)
	if len(p.asks) == 0 || p.asks[0].Subject != pipeline.Subject(first.ID) {
		t.Fatalf("%d asks, the first for %v; want %s", len(p.asks), p.asks[0].Subject, pipeline.Subject(first.ID))
	}
}

// A failed result ends the run once and publishes RunFinished with the failing step in
// the same transaction; a result from another machine is ignored.
func TestResultFinishesTheRunWithItsEvent(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	var got []pipeline.RunFinished
	events.On(w.bus, "test", func(_ context.Context, _ events.Meta, ev pipeline.RunFinished) error {
		got = append(got, ev)
		return nil
	})
	run, _ := w.svc.Queue(ctx, pipeline.Request{RepoID: "repo-1", Ref: "main", SHA: "abcdef12"})
	w.svc.Schedule(ctx, &placer{machine: "m1"})
	result := protocol.PipelineResult{RunID: run.ID, SHA: "abcdef12", State: protocol.PipelineFailed, Steps: []protocol.PipelineStepReport{
		{RunID: run.ID, Index: 0, Name: "test", State: protocol.StepFailed, Exit: 1},
	}, FinishedAt: time.Now()}
	w.fleet.deliver(t, "m2", protocol.MsgPipelineResult, result)
	if r, _ := w.svc.Get(ctx, run.ID); r.State != protocol.PipelineRunning {
		t.Fatalf("another machine's result ended the run: %s", r.State)
	}
	w.fleet.deliver(t, "m1", protocol.MsgPipelineResult, result)
	w.fleet.deliver(t, "m1", protocol.MsgPipelineResult, result)
	if err := w.bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("events %+v", got)
	}
	ev := got[0]
	if ev.State != protocol.PipelineFailed || ev.FailedStep != "test" || !ev.DefaultBranch || ev.Repo != "api" || ev.RunSID != run.SID || ev.MachineID != "m1" || ev.Passed() {
		t.Fatalf("event %+v", ev)
	}
}

// Once a machine is current, the runs placed on it that it no longer runs (not in its
// hello, not sent since) end in error.
func TestLostRunsEndWhenTheMachineIsCurrent(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	lost, _ := w.svc.Queue(ctx, pipeline.Request{RepoID: "repo-1", SHA: "1111111111"})
	kept, _ := w.svc.Queue(ctx, pipeline.Request{RepoID: "repo-1", SHA: "2222222222"})
	w.svc.Schedule(ctx, &placer{machine: "m1"})
	watch := w.fleet.watchers[pipeline.ActiveKind]
	link := fleet.Link{Machine: "m1", Seq: 2}
	watch.Linked(ctx, link, []string{kept.ID})
	watch.Current(ctx, link)
	if r, _ := w.svc.Get(ctx, lost.ID); r.State != protocol.PipelineError {
		t.Fatalf("lost run %s", r.State)
	}
	if r, _ := w.svc.Get(ctx, kept.ID); r.State != protocol.PipelineRunning {
		t.Fatalf("kept run %s", r.State)
	}
}

// A deleted repo's runs go with it.
func TestRepoDeletedForgetsItsRuns(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if _, err := w.svc.Queue(ctx, pipeline.Request{RepoID: "repo-1", Ref: "main"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.svc.OnRepoDeleted(ctx, events.Meta{ID: 9}, events.RepoDeleted{RepoID: "repo-1"}); err != nil {
			t.Fatal(err)
		}
	}
	if runs, _ := w.svc.List(ctx, pipeline.RunFilter{}); len(runs) != 0 {
		t.Fatalf("runs %+v", runs)
	}
}

// A hosted repo's runs start from the git host's ref changes: a push that moves the
// default branch queues one run at the new head (once, however often the event is
// delivered); another branch, a branch under syre/, a tag or a deleted branch queue
// nothing; and its merges (whose push the git host sees) queue nothing themselves.
func TestPushToAHostedRepoQueuesOneRun(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	hosted := pipeline.Repo{ID: "repo-h", Name: "svc", Hosted: true, DefaultBranch: "main", ProjectIDs: []string{"proj-1"}}
	svc := pipeline.New(pipeline.Deps{Store: w.store, Repos: fakeRepos{hosted}, Fleet: newFakeFleet(), Events: w.bus})

	if err := svc.OnMergeLanded(ctx, events.Meta{ID: 1}, events.MergeLanded{RepoID: "repo-h", Branch: "main", SHA: "aaaa1111"}); err != nil {
		t.Fatal(err)
	}
	ev := githost.RefsUpdated{RepoID: "repo-h", ProjectID: "proj-1", DefaultBranch: "main", Changes: []githost.RefChange{
		{Ref: "refs/heads/main", Old: "aaaa1111", New: "bbbb2222"},
		{Ref: "refs/heads/feature", New: "cccc3333"},
		{Ref: "refs/heads/syre/i7qk3m", New: "dddd4444"},
		{Ref: "refs/tags/v1", New: "bbbb2222"},
	}}
	for range 2 {
		if err := svc.OnRefsUpdated(ctx, events.Meta{ID: 7}, ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.OnRefsUpdated(ctx, events.Meta{ID: 8}, githost.RefsUpdated{RepoID: "repo-h", Changes: []githost.RefChange{
		{Ref: "refs/heads/main", Old: "bbbb2222"}}}); err != nil {
		t.Fatal(err)
	}
	runs, _ := svc.List(ctx, pipeline.RunFilter{})
	if len(runs) != 1 || runs[0].SHA != "bbbb2222" || runs[0].Ref != "main" || runs[0].Trigger != pipeline.TriggerPush {
		t.Fatalf("runs %+v", runs)
	}
}

// A polled push (a repo with an external remote) runs its commit once: a commit a merge's
// run already built (or builds), or that a run queued by ref will build when it starts,
// is not run again; a new commit is, even when an older run of it ended.
func TestPolledPushRunsACommitOnce(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	polled := func(id int64, old, sha string) {
		t.Helper()
		err := w.svc.OnRefsUpdated(ctx, events.Meta{ID: id}, githost.RefsUpdated{RepoID: "repo-1", ProjectID: "proj-1", DefaultBranch: "main",
			Polled: true, Changes: []githost.RefChange{{Ref: "refs/heads/main", Old: old, New: sha}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	const merged, pushed = "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111", "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"
	// Syre's merge queued a run; the poll then saw the merge on the remote.
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 1}, events.MergeLanded{ProjectID: "proj-1", RepoID: "repo-1", Branch: "main", SHA: merged}); err != nil {
		t.Fatal(err)
	}
	polled(2, "", merged)
	// A person pushes outside Syre: one run.
	polled(3, merged, pushed)
	polled(4, merged, pushed) // a poll after a lost record sees it again
	runs, _ := w.svc.List(ctx, pipeline.RunFilter{})
	if len(runs) != 2 || runs[0].SHA != pushed || runs[0].Trigger != pipeline.TriggerPush || runs[1].SHA != merged || runs[1].Trigger != pipeline.TriggerMerge {
		t.Fatalf("runs %+v", runs)
	}
	// A merge whose commit the forge did not name queues a run by ref: a poll of the
	// commit it will build adds none.
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 5}, events.MergeLanded{ProjectID: "proj-1", RepoID: "repo-1", Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	polled(6, pushed, "cccc3333cccc3333cccc3333cccc3333cccc3333")
	if runs, _ := w.svc.List(ctx, pipeline.RunFilter{}); len(runs) != 3 {
		t.Fatalf("runs after a merge by ref and its poll: %+v", runs)
	}
}
