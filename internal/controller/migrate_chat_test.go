package controller

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// chatMigrateRig is a hub with shadow repos and two syreds with the mock chat engine,
// "small" (A, 8 GB) and "big" (B, 64 GB), each with its own workdir root, and an autopilot
// project whose repos have local origins. Issue chats run there as the lease path opens
// them (SYR-RWCFE).
type chatMigrateRig struct {
	*chatServer
	a, b           string
	stateA, stateB string
	rootA, rootB   string
	proj           store.Project
	repos          []store.Repo
	// stopDaemon stops each syred (by id).
	stopDaemon map[string]func()
}

func newChatMigrateRig(t *testing.T, repoNames ...string) *chatMigrateRig {
	t.Helper()
	return newChatMigrateRigWith(t, nil, repoNames...)
}

// newChatMigrateRigWith is newChatMigrateRig with the hub's configuration changed by mut.
func newChatMigrateRigWith(t *testing.T, mut func(*config.ControllerConfig), repoNames ...string) *chatMigrateRig {
	t.Helper()
	evalDir := func() string {
		d, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	r := &chatMigrateRig{chatServer: newChatServerWith(t, filepath.Join(t.TempDir(), "hub.db"), mut), a: ids.UUID(), b: ids.UUID(), stateA: t.TempDir(), stateB: t.TempDir(),
		rootA: evalDir(), rootB: evalDir(), stopDaemon: map[string]func(){}}
	// The machines' sizes: small is 8 GB, big 64 GB (classes .../8g and .../64g). Each
	// syred reports its own, in worker.hello and in the worker.facts that follows, so a
	// later report cannot undo them.
	start := func(id, name, state, root string, ramMB uint64) {
		cfg := config.DefaultWorkerConfig()
		cfg.ControllerURL = r.wsURL("/ws/worker")
		cfg.WorkerID, cfg.Name, cfg.StateDir = id, name, state
		cfg.AllowedRoots = []string{root}
		cfg.EnableMockDriver = true
		d := newTestDaemon(t, cfg, drivers.DefaultRegistry, nil)
		d.Prober = worker.StaticProber(protocol.MachineFacts{OSName: runtime.GOOS, CPUCores: runtime.NumCPU(), RAMTotalMB: ramMB})
		d.HeartbeatInterval, d.FactsInterval = time.Hour, time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = d.Run(ctx) }()
		var once sync.Once
		r.stopDaemon[id] = func() { once.Do(func() { cancel(); <-done }) }
		t.Cleanup(r.stopDaemon[id])
	}
	start(r.a, "small", r.stateA, r.rootA, 8192)
	start(r.b, "big", r.stateB, r.rootB, 65536)
	ctx := context.Background()
	for _, w := range []struct{ id, state string }{{r.a, r.stateA}, {r.b, r.stateB}} {
		waitFor(t, 15*time.Second, "daemon connected with the mock chat account", func() bool {
			views, _ := r.h.agentAccountViews(ctx)
			chat := false
			for _, v := range views {
				chat = chat || (v.Agent == "mock" && v.ChatSupported)
			}
			return r.h.IsWorkerConnected(w.id) && chat
		})
		wk, err := r.st.GetWorker(ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		// The class is the RAM tier alone, also when the test itself runs in a
		// container (a fleet box), where syred reports isolation "container".
		wk.Isolation = ""
		if err := r.st.UpsertWorker(ctx, wk); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.h.machineClassFor(ctx, r.b); !strings.HasSuffix(got, "/64g") {
		t.Fatalf("big's class %q", got)
	}

	if err := r.st.CreateProject(ctx, store.Project{Name: "MigrateChats", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := r.st.ListProjects(ctx)
	r.proj = projs[len(projs)-1]
	for _, name := range repoNames {
		origin := filepath.Join(t.TempDir(), name+"-origin")
		initTestGitRepo(t, origin, "main")
		if err := r.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{r.proj.ID}, Name: name, RemoteURL: origin, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	repos, _ := r.st.ListRepos(ctx, r.proj.ID)
	r.repos = repos
	return r
}

// runIssue creates an issue bound to every repo, pinned to small, lets the scheduler
// open its chat there, and turns autopilot off so nothing restarts it on its own.
// It returns the issue and its task once the chat's checkouts are set up on A.
func (r *chatMigrateRig) runIssue(t *testing.T, title string) (store.Issue, store.Task) {
	t.Helper()
	ctx := context.Background()
	tk, err := r.st.CreateIssue(ctx, store.Issue{ProjectID: r.proj.ID, Kind: store.IssueKindFeature, Title: title,
		Body: "Do the work.", Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock", Machine: "small"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range r.repos {
		if err := r.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID, BaseBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	r.h.SchedulePending(ctx)
	var task store.Task
	waitForState(t, 20*time.Second, "the issue's chat set up on small", func() bool {
		tasks, _ := r.st.ListTasksByIssue(ctx, tk.ID)
		if len(tasks) != 1 {
			return false
		}
		task = tasks[0]
		return task.WorkerID == r.a && len(task.Checkouts) == len(r.repos)
	}, func() string { return task.Status })
	r.proj.Autopilot = false
	if err := r.st.UpdateProject(ctx, r.proj); err != nil {
		t.Fatal(err)
	}
	tk, _ = r.st.GetIssue(ctx, tk.ID)
	return tk, task
}

// work leaves an agent's work in a checkout on A: a commit and an uncommitted file.
func work(t *testing.T, wt, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt, name+".go"), []byte("package "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, wt, "add", ".")
	gittest.Run(t, wt, "commit", "-q", "-m", "work on "+name)
	if err := os.WriteFile(filepath.Join(wt, name+"-notes.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *chatMigrateRig) migrate(t *testing.T, ref string, req MigrateRequest) (MigrateResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(audit.WithActor(context.Background(), "tester", audit.SourceREST), 2*time.Minute)
	defer cancel()
	if req.To == "" {
		req.To = "big"
	}
	return r.svc.MigrateTask(ctx, ref, req)
}

// checkMovedChat checks the chat carrying on on B: the moved checkouts in the issue
// layout, a new chat and task of the issue holding its lease, and the attempt linked
// to the old one.
func (r *chatMigrateRig) checkMovedChat(t *testing.T, tk store.Issue, old store.Task, res MigrateResult, prev store.Attempt) store.Task {
	t.Helper()
	ctx := context.Background()
	issueDir := gitutil.CheckoutWorkdir(r.rootB, tk.SID)
	if res.Workdir != issueDir || len(res.Repos) != len(r.repos) {
		t.Fatalf("workdir %q (want %q), repos %+v", res.Workdir, issueDir, res.Repos)
	}
	for _, rr := range res.Repos {
		wt := filepath.Join(issueDir, rr.Repo)
		if rr.Checkout != wt {
			t.Fatalf("%s's checkout at %q, want %q", rr.Repo, rr.Checkout, wt)
		}
		if got := gittest.Run(t, wt, "symbolic-ref", "--short", "HEAD"); got != "syre/"+tk.SID {
			t.Fatalf("%s on B on %q", rr.Repo, got)
		}
		if got := readFile(t, filepath.Join(wt, rr.Repo+".go")); got != "package "+rr.Repo+"\n" {
			t.Fatalf("%s's commit on B: %q", rr.Repo, got)
		}
		if got := readFile(t, filepath.Join(wt, rr.Repo+"-notes.txt")); got != "wip\n" {
			t.Fatalf("%s's uncommitted file on B: %q", rr.Repo, got)
		}
	}
	nt, err := r.st.GetTask(ctx, res.NewTaskID)
	if err != nil || nt.WorkerID != r.b || nt.IssueID != tk.ID || nt.SessionKind != "chat" || nt.WorkKey != old.WorkKey {
		t.Fatalf("new task %+v %v", nt, err)
	}
	oldCS, _ := r.st.GetChatSessionByTaskID(ctx, old.ID)
	cs, err := r.st.GetChatSessionByTaskID(ctx, nt.ID)
	// The new chat opens a fresh session on B (not resuming oldCS); under load B's
	// worker may already have emitted its own new AgentSessionID before we read it.
	if err != nil || cs.ID != res.NewChatID || cs.WorkerID != r.b || cs.IssueID != tk.ID ||
		(cs.AgentSessionID != "" && cs.AgentSessionID == oldCS.AgentSessionID) {
		t.Fatalf("new chat %+v (old %q) %v", cs, oldCS.AgentSessionID, err)
	}
	if !strings.Contains(res.ResumeNote, "new session") {
		t.Fatalf("resume note %q", res.ResumeNote)
	}
	// The handoff note is the new chat's first message.
	evs, _ := r.st.ListChatEvents(ctx, cs.ID, 0, 100)
	first := ""
	for _, e := range evs {
		var ev protocol.AgentChatEvent
		if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) == nil && ev.Kind == protocol.EventUserMessage {
			first = ev.Text
			break
		}
	}
	if !strings.Contains(first, "moved from machine small to big") || !strings.Contains(first, "branch syre/"+tk.SID) {
		t.Fatalf("first message of the new chat:\n%s", first)
	}
	cur, _ := r.st.GetIssue(ctx, tk.ID)
	if cur.Lease != nil && cur.Lease.TaskID != nt.ID {
		t.Fatalf("lease %+v, want the new task %s", cur.Lease, nt.ID)
	}
	if o, _ := r.st.GetTask(ctx, old.ID); !protocol.IsTerminalTaskStatus(o.Status) {
		t.Fatalf("old task %s", o.Status)
	}
	rows, _ := r.st.ListAttempts(ctx, tk.ID, "")
	last := rows[len(rows)-1]
	if last.TaskID != nt.ID || last.ChatID != cs.ID || last.Cause != store.AttemptCauseMigration || last.PrevAttemptID != prev.ID ||
		last.Attempt != prev.Attempt+1 || last.WorkerID != r.b || res.AttemptID != last.ID {
		t.Fatalf("migrated attempt %+v (prev %+v)", last, prev)
	}
	return nt
}

func issueAttempt(t *testing.T, st store.Store, issueID string, n int) store.Attempt {
	t.Helper()
	rows, _ := st.ListAttempts(context.Background(), issueID, "")
	for _, a := range rows {
		if a.Attempt == n {
			return a
		}
	}
	t.Fatalf("issue has no attempt %d: %+v", n, rows)
	return store.Attempt{}
}

// The epic's scenario (SYR-03M8W) on issue chats: an issue run fails with OOM on
// small, is migrated (by its issue ref, to big by name) and succeeds there; the hub
// learns "prefer <os>/<arch>/64g+" for the work key, and the next dispatch of the
// work key goes to big.
func TestMigrateIssueChatAfterOOMTeachesTheLargerClass(t *testing.T) {
	t.Parallel()
	r := newChatMigrateRig(t, "app")
	ctx := context.Background()
	tk, task := r.runIssue(t, "Train the model (mock_oom_until_moved)")
	var failed store.Attempt
	waitForState(t, 20*time.Second, "the run on small failing with oom", func() bool {
		rows, _ := r.st.ListAttempts(ctx, tk.ID, "")
		if len(rows) == 1 {
			failed = rows[0]
		}
		return failed.Status == store.AttemptFailed
	}, func() string { return failed.Status + "/" + string(failed.FailureCategory) })
	if failed.FailureCategory != protocol.ErrKindOOM || failed.WorkerID != r.a {
		t.Fatalf("failed attempt %+v", failed)
	}
	task, _ = r.st.GetTask(ctx, task.ID)
	work(t, task.Checkouts[0].Path, "app")

	res, err := r.migrate(t, tk.SID, MigrateRequest{})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if res.TaskID != task.ID || !strings.Contains(res.HandoffNote, "Failure category of the last run: oom") {
		t.Fatalf("result %+v", res)
	}
	nt := r.checkMovedChat(t, tk, task, res, failed)

	// The chat on big finishes the work: the issue goes to review, the attempt closes.
	waitForState(t, 20*time.Second, "the issue in review after the run on big", func() bool {
		tk, _ = r.st.GetIssue(ctx, tk.ID)
		return tk.Status == store.IssueStatusReview
	}, func() string { return tk.Status })
	done := issueAttempt(t, r.st, tk.ID, 2)
	if done.Status != store.AttemptReview || done.TaskID != nt.ID {
		t.Fatalf("migrated attempt %+v", done)
	}

	// The learned rule, with its evidence.
	rules, _ := r.st.ListPlacementRules(ctx, r.h.directiveClock())
	var rule *store.PlacementRule
	for i := range rules {
		if rules[i].Provenance == store.RuleProvenanceLearned {
			rule = &rules[i]
		}
	}
	if rule == nil || rule.ScopeValue != nt.WorkKey || rule.TargetKind != store.RuleTargetClass || !strings.HasSuffix(rule.Target, "/64g+") {
		t.Fatalf("learned rule %+v (work key %s)", rule, nt.WorkKey)
	}
	ev, ok := learnedEvidence(*rule)
	if !ok || ev.FailedAttemptID != failed.ID || ev.SucceededAttemptID != done.ID || ev.SourceMachine != r.a || ev.TargetMachine != r.b {
		t.Fatalf("evidence %+v", ev)
	}

	// The next dispatch of the work key goes to the larger class.
	code, raw := r.api(t, "POST", "/api/placement/explain", map[string]any{"agent": "mock", "repo_path": "~", "prompt": "again", "work_key": nt.WorkKey})
	var ex fleetapi.DispatchResult
	if code != 200 || json.Unmarshal(raw, &ex) != nil || ex.Placement == nil {
		t.Fatalf("explain: %d %s", code, raw)
	}
	if ex.Placement.WorkerID != r.b || len(ex.Placement.Detail.Rules) != 1 || ex.Placement.Detail.Rules[0].ID != rule.ID {
		t.Fatalf("explain: on %s, rules %+v", ex.Placement.WorkerID, ex.Placement.Detail.Rules)
	}
	next, err := r.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{Agent: "mock", RepoPath: "~", Prompt: "WAIT_INPUT", WorkKey: nt.WorkKey})
	if err != nil || next.WorkerID != r.b {
		t.Fatalf("next dispatch: %+v %v", next, err)
	}
	_, _ = r.svc.CancelTask(ctx, next.TaskID)
	if a := migrateAudits(t, r.st, AuditTaskMigrate); len(a) != 1 || a[0]["new_chat_id"] != res.NewChatID {
		t.Fatalf("audits %v", a)
	}
}

// A chat migrated while its turn is running: the issue stays running (the old chat's
// cancelled turn does not cancel it), its lease goes to the new task, and the stopped
// attempt records the request's failure category, so the success on big teaches a
// rule.
func TestMigrateRunningIssueChatKeepsTheIssueRunning(t *testing.T) {
	t.Parallel()
	r := newChatMigrateRig(t, "app")
	ctx := context.Background()
	tk, task := r.runIssue(t, "Long job (mock_slow_until_moved)")
	waitFor(t, 10*time.Second, "the chat working on small", func() bool {
		cs, err := r.st.GetChatSessionByTaskID(ctx, task.ID)
		return err == nil && cs.Status == protocol.ChatStatusWorking
	})
	work(t, task.Checkouts[0].Path, "app")
	res, err := r.migrate(t, task.SID, MigrateRequest{Reason: "it is about to run out of memory", FailureCategory: protocol.ErrKindOOM, GraceS: 1})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	stopped := issueAttempt(t, r.st, tk.ID, 1)
	if stopped.Status != store.AttemptFailed || stopped.FailureCategory != protocol.ErrKindOOM || stopped.EndedAt == nil || stopped.TaskID != task.ID {
		t.Fatalf("stopped attempt %+v", stopped)
	}
	cur, _ := r.st.GetIssue(ctx, tk.ID)
	if cur.Status != store.IssueStatusRunning || cur.Lease == nil || cur.Lease.WorkerID != r.b {
		t.Fatalf("issue after the move: %s %+v", cur.Status, cur.Lease)
	}
	if o, _ := r.st.GetTask(ctx, task.ID); o.Status != protocol.TaskStatusCanceled {
		t.Fatalf("old task %s", o.Status)
	}
	r.checkMovedChat(t, tk, task, res, stopped)
	waitForState(t, 20*time.Second, "the issue in review after the run on big", func() bool {
		cur, _ = r.st.GetIssue(ctx, tk.ID)
		return cur.Status == store.IssueStatusReview
	}, func() string { return cur.Status })
	rules, _ := r.st.ListPlacementRules(ctx, r.h.directiveClock())
	learned := 0
	for _, rl := range rules {
		if rl.Provenance == store.RuleProvenanceLearned && strings.HasSuffix(rl.Target, "/64g+") {
			learned++
		}
	}
	if learned != 1 {
		t.Fatalf("learned rules %+v", rules)
	}
}

// An issue chat with two repos: each repo's state moves and gets its checkout in the
// issue's directory on big. When the second repo fails on big, the first one's checkout
// there is rolled back, the issue is given back, and a retry moves both.
func TestMigrateMultiRepoIssueChatRollsBackEveryRepo(t *testing.T) {
	t.Parallel()
	r := newChatMigrateRig(t, "app", "lib")
	ctx := context.Background()
	tk, task := r.runIssue(t, "Change both (mock_oom_until_moved)")
	waitFor(t, 20*time.Second, "the run on small failing", func() bool {
		tk, _ = r.st.GetIssue(ctx, tk.ID)
		return tk.Lease == nil && tk.Status != store.IssueStatusRunning
	})
	// Pinned to small, the run that ran out of memory has no larger machine it may run
	// on: it waits for a decision.
	if tk.Status != store.IssueStatusAwaitingDecision {
		t.Fatalf("issue after the oom on small: %s", tk.Status)
	}
	task, _ = r.st.GetTask(ctx, task.ID)
	for _, wt := range task.Checkouts {
		work(t, wt.Path, wt.RepoName)
	}
	// Big has a folder that is not Syre's checkout where lib's would go: never removed.
	blocker := gitutil.CheckoutPath(r.rootB, tk.SID, "lib")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocker, "mine.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := r.migrate(t, tk.SID, MigrateRequest{})
	if err == nil || res.Stage != string(migrateStageRestore) || !strings.Contains(res.Error, "lib: ") || !strings.Contains(res.Error, "is not a checkout") {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if _, err := os.Stat(gitutil.CheckoutPath(r.rootB, tk.SID, "app")); !os.IsNotExist(err) {
		t.Fatalf("app's checkout is still on big: %v", err)
	}
	var appID string
	for _, repo := range r.repos {
		if repo.Name == "app" {
			appID = repo.ID
		}
	}
	appB := gitutil.CloneDir(r.rootB, appID)
	if out := gittest.Run(t, appB, "branch", "--list", "syre/"+tk.SID); out != "" {
		t.Fatalf("big's clone of app got the branch: %q", out)
	}
	if b, err := os.ReadFile(filepath.Join(blocker, "mine.txt")); err != nil || string(b) != "mine\n" {
		t.Fatalf("the folder in the way: %q %v", b, err)
	}
	cur, _ := r.st.GetIssue(ctx, tk.ID)
	// Given back released: an issue that was awaiting a decision is failed (giveBackLease).
	if cur.Lease != nil || cur.Status != store.IssueStatusFailed {
		t.Fatalf("issue after the failure: %s %+v", cur.Status, cur.Lease)
	}
	failedMove := issueAttempt(t, r.st, tk.ID, 2)
	if failedMove.Status != store.AttemptFailed || failedMove.FailureCategory != protocol.ErrKindMigration ||
		failedMove.TaskID != task.ID || !strings.Contains(failedMove.Detail, "failed at restore") || !strings.Contains(failedMove.Detail, "lib: ") {
		t.Fatalf("failed migration attempt %+v", failedMove)
	}
	if chats, _ := r.st.ListChatSessionsByIssue(ctx, tk.ID); len(chats) != 1 {
		t.Fatalf("chats %d", len(chats))
	}

	// The folder goes; the retry moves both repos.
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	// The retry goes through the orchestrator's manage_work action=migrate, by issue.
	mctx, cancel := context.WithTimeout(audit.WithActor(ctx, "orchestrator", audit.SourceOrchestrator), 2*time.Minute)
	defer cancel()
	out, err := r.svc.ManageWork(mctx, fleetapi.ManageWorkInput{Action: "migrate", Items: []fleetapi.WorkItemInput{{ID: tk.SID, Machine: "big", Note: "small is out of memory"}}})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	sum, ok := out.Results[0].(MigrateSummary)
	if !ok || sum.Repos != 2 || sum.Attempt != 3 || sum.NewChatSID == "" || sum.To != "big" || sum.FromOffline {
		t.Fatalf("retry summary %+v", out.Results[0])
	}
	audits := migrateAudits(t, r.st, AuditTaskMigrate)
	if len(audits) != 1 || audits[0]["reason"] != "small is out of memory" {
		t.Fatalf("audits %v", audits)
	}
	// The full result, as the audit and the new task record it.
	nt0, _ := r.st.GetTask(ctx, sum.NewTaskID)
	res = MigrateResult{NewTaskID: sum.NewTaskID, NewChatID: audits[0]["new_chat_id"].(string), AttemptID: audits[0]["attempt_id"].(string),
		Workdir: audits[0]["workdir"].(string), HandoffNote: nt0.Prompt, ResumeNote: "a new session"}
	for _, wt := range nt0.Checkouts {
		res.Repos = append(res.Repos, MigrateRepoResult{Repo: wt.RepoName, Checkout: wt.Path})
	}
	nt := r.checkMovedChat(t, tk, task, res, failedMove)
	if len(nt.Checkouts) != 2 || !strings.Contains(res.HandoffNote, "Your work is in 2 repos") {
		t.Fatalf("new task checkouts %+v, note:\n%s", nt.Checkouts, res.HandoffNote)
	}
	waitForState(t, 20*time.Second, "the issue in review", func() bool {
		cur, _ = r.st.GetIssue(ctx, tk.ID)
		return cur.Status == store.IssueStatusReview
	}, func() string { return cur.Status })
}

// A still-running PTY session migrated with a failure category: the attempt its stop
// closed records the category, so the success on B teaches a rule (SYR-KX2YR's gap).
func TestMigrateRunningTaskRecordsTheFailureCategory(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, false)
	ctx := context.Background()
	res, err := r.migrate(t, MigrateRequest{Reason: "the disk is full", FailureCategory: protocol.ErrKindDiskFull})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	prev, _ := r.st.ListAttempts(ctx, "", r.task.ID)
	if len(prev) != 1 || prev[0].Status != store.AttemptFailed || prev[0].FailureCategory != protocol.ErrKindDiskFull || prev[0].ID != res.PrevAttemptID {
		t.Fatalf("stopped attempt %+v", prev)
	}
	nt, _ := r.st.GetTask(ctx, res.NewTaskID)
	zero := 0
	r.h.recordAdHocAttempt(ctx, nt, r.b, protocol.RunDigest{Agent: "mock", Status: store.AttemptCompleted}, protocol.TaskStatusCompleted, &zero)
	rules, _ := r.st.ListPlacementRules(ctx, r.h.directiveClock())
	var got []store.PlacementRule
	for _, rl := range rules {
		if rl.Provenance == store.RuleProvenanceLearned {
			got = append(got, rl)
		}
	}
	if len(got) != 1 || got[0].TargetKind != store.RuleTargetMachine || got[0].Target != r.b {
		t.Fatalf("learned rules %+v", got)
	}
	_, _ = r.svc.CancelTask(ctx, nt.ID)
}

// TestMigrateWhyUsesTheFailedAttemptBeforeTheTaskCatchesUp: the attempt records an oom
// as the run ends; the task's own status trails it. A move in that window still tells
// the agent on the new machine why the run failed.
func TestMigrateWhyUsesTheFailedAttemptBeforeTheTaskCatchesUp(t *testing.T) {
	t.Parallel()
	m := &migration{fromName: "small", prev: store.Attempt{Status: store.AttemptFailed, FailureCategory: protocol.ErrKindOOM}}
	reason, category := m.why(store.Task{Status: protocol.TaskStatusRunning})
	if category != protocol.ErrKindOOM || reason != "the run on small failed with oom" {
		t.Fatalf("reason %q, category %q", reason, category)
	}
	// A run that did not fail says nothing about failure.
	m.prev = store.Attempt{} // still open
	if _, category := m.why(store.Task{Status: protocol.TaskStatusRunning}); category != "" {
		t.Fatalf("category %q for a running attempt", category)
	}
}

// The D4 exit criterion for migration (docs/design/snapshots.md, "Captures"): an issue
// chat on small has a commit and uncommitted work (an edit, an untracked file, a deleted
// file) when its turn ends; the turn's snapshot reaches the hub; small goes offline. The migration
// to big restores exactly that state there from the hub's shadow repo (the committed
// HEAD and the uncommitted work), with nothing from small, and the chat carries on.
func TestMigrateIssueChatFromAnOfflineMachine(t *testing.T) {
	t.Parallel()
	r := newChatMigrateRig(t, "app")
	ctx := context.Background()
	tk, err := r.st.CreateIssue(ctx, store.Issue{ProjectID: r.proj.ID, Kind: store.IssueKindFeature, Title: "Offline work",
		Body: "Do the work.", Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock", Machine: "small"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: r.repos[0].ID, BaseBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	r.h.SchedulePending(ctx)
	var task store.Task
	var chat store.ChatSession
	waitForState(t, 60*time.Second, "the issue's turn done on small and its snapshot on the hub", func() bool {
		cur, _ := r.st.GetIssue(ctx, tk.ID)
		tasks, _ := r.st.ListTasksByIssue(ctx, tk.ID)
		if cur.Status != store.IssueStatusReview || len(tasks) != 1 {
			return false
		}
		task = tasks[0]
		chat, _ = r.st.GetChatSessionByTaskID(ctx, task.ID)
		rows, _ := r.h.mods.snapshots.Rows(ctx, chat.ID)
		return len(rows) == 1 && rows[0].State == snapshot.StateStored
	}, func() string { return task.Status })
	r.proj.Autopilot = false
	if err := r.st.UpdateProject(ctx, r.proj); err != nil {
		t.Fatal(err)
	}
	// The work in small's checkout, then a turn whose snapshot records it.
	wtA := task.Checkouts[0].Path
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(wtA, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package a\n")
	gittest.Run(t, wtA, "add", "a.go")
	gittest.Run(t, wtA, "commit", "-q", "-m", "add a")
	write("a.go", "package a // wip\n")
	write("notes.txt", "wip\n")
	if err := os.Remove(filepath.Join(wtA, "README.md")); err != nil {
		t.Fatal(err)
	}
	headA := gittest.Run(t, wtA, "rev-parse", "HEAD")
	r.say(t, chat.ID, "Carry on.")
	if rows, _ := r.h.mods.snapshots.Rows(ctx, chat.ID); len(rows) != 2 || rows[1].State != snapshot.StateStored || rows[1].AfterHead != headA {
		t.Fatalf("the second turn's snapshot %+v", rows)
	}

	// Small goes offline; what it had is on the hub.
	r.stopDaemon[r.a]()
	waitFor(t, 10*time.Second, "small offline", func() bool { return !r.h.IsWorkerConnected(r.a) })

	res, err := r.migrate(t, tk.SID, MigrateRequest{})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if !res.FromOffline || len(res.Repos) != 1 || res.Repos[0].Source != snapshot.SourceTurn || res.Repos[0].Seq != 2 || res.Repos[0].Head != headA {
		t.Fatalf("result %+v", res)
	}
	wt := gitutil.CheckoutPath(r.rootB, tk.SID, "app")
	if res.Repos[0].Checkout != wt {
		t.Fatalf("checkout on big at %q, want %q", res.Repos[0].Checkout, wt)
	}
	if got := gittest.Run(t, wt, "rev-parse", "HEAD"); got != headA {
		t.Fatalf("big's HEAD %s, small's %s; big's log:\n%s\nsmall's log:\n%s\nresult %+v", got, headA, gittest.Run(t, wt, "log", "--format=%H %s", "-4"),
			gittest.Run(t, wtA, "log", "--format=%H %s", "-4"), res.Repos)
	}
	if got := gittest.Run(t, wt, "symbolic-ref", "--short", "HEAD"); got != "syre/"+tk.SID {
		t.Fatalf("big's branch %q", got)
	}
	if got := gittest.Run(t, wt, "show", "HEAD:a.go"); got != "package a" {
		t.Fatalf("committed a.go on big: %q", got)
	}
	if got := readFile(t, filepath.Join(wt, "a.go")); got != "package a // wip\n" {
		t.Fatalf("a.go on big: %q; big's status:\n%s\nsmall's status:\n%s\nsmall's a.go %q\nresult %+v", got, gittest.Run(t, wt, "status", "--porcelain"),
			gittest.Run(t, wtA, "status", "--porcelain"), readFile(t, filepath.Join(wtA, "a.go")), res.Repos)
	}
	if got := readFile(t, filepath.Join(wt, "notes.txt")); got != "wip\n" {
		t.Fatalf("notes.txt on big: %q", got)
	}
	if _, err := os.Stat(filepath.Join(wt, "README.md")); !os.IsNotExist(err) {
		t.Fatalf("README.md on big: %v", err)
	}
	status := gittest.Run(t, wt, "status", "--porcelain")
	for _, want := range []string{"M a.go", "D README.md", "?? notes.txt"} {
		if !strings.Contains(status, want) {
			t.Fatalf("git status on big lacks %q:\n%s", want, status)
		}
	}
	if !strings.Contains(res.HandoffNote, "as the hub last had it") || !strings.Contains(res.HandoffNote, "small is offline") {
		t.Fatalf("handoff note:\n%s", res.HandoffNote)
	}
	// The chat carries on on big, in that checkout.
	cs, err := r.st.GetChatSessionByTaskID(ctx, res.NewTaskID)
	if err != nil || cs.WorkerID != r.b || cs.IssueID != tk.ID {
		t.Fatalf("new chat %+v %v", cs, err)
	}
	waitForState(t, 30*time.Second, "the issue in review after the run on big", func() bool {
		cur, _ := r.st.GetIssue(ctx, tk.ID)
		return cur.Status == store.IssueStatusReview
	}, func() string { return "" })
	if got := readFile(t, filepath.Join(wt, "notes.txt")); got != "wip\n" {
		t.Fatalf("the run on big lost notes.txt: %q", got)
	}
}
