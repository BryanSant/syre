package controller

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// chatMigrateRig is a hub and two syreds with the mock chat engine, "small" (A, 8 GB)
// and "big" (B, 64 GB), each with its own workdir root, a fake ssh first on PATH (as
// newTransferRig), and an autopilot project whose repos have local origins. Ticket
// chats run there as the lease path opens them (SYR-RWCFE).
type chatMigrateRig struct {
	*chatServer
	a, b           string
	stateA, stateB string
	rootA, rootB   string
	proj           store.Project
	repos          []store.Repo
}

func newChatMigrateRig(t *testing.T, repoNames ...string) *chatMigrateRig {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake ssh is a shell script")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	script := "#!/bin/sh\n" + fakeSSHDEnv + "=1 exec '" + exe + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := knownHostsFor
	knownHostsFor = func(context.Context, string) []string {
		return []string{"receiver.test ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"}
	}
	t.Cleanup(func() { knownHostsFor = old })

	evalDir := func() string {
		d, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	r := &chatMigrateRig{chatServer: newChatServer(t), a: ids.UUID(), b: ids.UUID(), stateA: t.TempDir(), stateB: t.TempDir(),
		rootA: evalDir(), rootB: evalDir()}
	start := func(id, name, state, root string) {
		cfg := config.DefaultWorkerConfig()
		cfg.ControllerURL = r.wsURL("/ws/worker")
		cfg.WorkerID, cfg.Name, cfg.StateDir = id, name, state
		cfg.AllowedRoots = []string{root}
		cfg.EnableMockDriver = true
		cfg.MaxConcurrent = 4
		d := newTestDaemon(t, cfg, drivers.DefaultRegistry, nil)
		d.HeartbeatInterval, d.FactsInterval = time.Hour, time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = d.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	start(r.a, "small", r.stateA, r.rootA)
	start(r.b, "big", r.stateB, r.rootB)
	ctx := context.Background()
	for _, w := range []struct {
		id, state string
		ramMB     uint64
	}{{r.a, r.stateA, 8192}, {r.b, r.stateB, 65536}} {
		waitFor(t, 15*time.Second, "daemon connected with its keys and the mock chat account", func() bool {
			_, kerr := r.st.GetTransferKey(ctx, w.id)
			m, _ := filepath.Glob(filepath.Join(w.state, "transfer-hub-*.pub"))
			views, _ := r.h.agentAccountViews(ctx, w.id)
			chat := false
			for _, v := range views {
				chat = chat || (v.Agent == "mock" && v.ChatSupported)
			}
			return r.h.IsWorkerConnected(w.id) && kerr == nil && len(m) == 1 && chat
		})
		// The machines' sizes: small is 8 GB, big 64 GB (classes .../8g and .../64g).
		wk, err := r.st.GetWorker(ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		var f protocol.MachineFacts
		if wk.FactsJSON != "" {
			_ = json.Unmarshal([]byte(wk.FactsJSON), &f, protocol.JSONOptions)
		}
		f.RAMTotalMB = w.ramMB
		raw, _ := json.Marshal(f, protocol.JSONOptions)
		wk.FactsJSON = string(raw)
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
		if err := r.st.CreateRepo(ctx, store.Repo{ProjectID: r.proj.ID, Name: name, RemoteURL: origin, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	repos, _ := r.st.ListRepos(ctx, r.proj.ID)
	r.repos = repos
	return r
}

// runTicket creates a ticket bound to every repo, pinned to small, lets the scheduler
// open its chat there, and turns autopilot off so nothing restarts it on its own.
// It returns the ticket and its task once the chat's worktrees are set up on A.
func (r *chatMigrateRig) runTicket(t *testing.T, title string) (store.Ticket, store.Task) {
	t.Helper()
	ctx := context.Background()
	tk, err := r.st.CreateTicket(ctx, store.Ticket{ProjectID: r.proj.ID, Kind: store.TicketKindFeature, Title: title,
		Body: "Do the work.", Status: store.TicketStatusReady, Hints: store.TicketHints{Agent: "mock", Machine: "small"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range r.repos {
		if err := r.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID, BaseBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	r.h.SchedulePending(ctx)
	var task store.Task
	waitForState(t, 20*time.Second, "the ticket's chat set up on small", func() bool {
		tasks, _ := r.st.ListTasksByTicket(ctx, tk.ID)
		if len(tasks) != 1 {
			return false
		}
		task = tasks[0]
		return task.WorkerID == r.a && len(task.Worktrees) == len(r.repos)
	}, func() string { return task.Status })
	r.proj.Autopilot = false
	if err := r.st.UpdateProject(ctx, r.proj); err != nil {
		t.Fatal(err)
	}
	tk, _ = r.st.GetTicket(ctx, tk.ID)
	return tk, task
}

// work leaves an agent's work in a worktree on A: a commit and an uncommitted file.
func work(t *testing.T, wt, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt, name+".go"), []byte("package "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, wt, "add", ".")
	gitT(t, wt, "commit", "-q", "-m", "work on "+name)
	if err := os.WriteFile(filepath.Join(wt, name+"-notes.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *chatMigrateRig) migrate(t *testing.T, ref string, req MigrateRequest) (MigrateResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(withAuditActor(context.Background(), "tester", auditSourceREST), 2*time.Minute)
	defer cancel()
	if req.To == "" {
		req.To = "big"
	}
	req.DirectTarget = "receiver.test"
	return r.svc.MigrateTask(ctx, ref, req)
}

// checkMovedChat checks the chat carrying on on B: the moved worktrees in the ticket
// layout, a new chat and task of the ticket holding its lease, and the attempt linked
// to the old one.
func (r *chatMigrateRig) checkMovedChat(t *testing.T, tk store.Ticket, old store.Task, res MigrateResult, prev store.Attempt) store.Task {
	t.Helper()
	ctx := context.Background()
	ticketDir := gitutil.TicketWorkdir(r.rootB, tk.SID)
	if res.Workdir != ticketDir || len(res.Repos) != len(r.repos) {
		t.Fatalf("workdir %q (want %q), repos %+v", res.Workdir, ticketDir, res.Repos)
	}
	for _, rr := range res.Repos {
		wt := filepath.Join(ticketDir, rr.Repo)
		if rr.Worktree != wt {
			t.Fatalf("%s's worktree at %q, want %q", rr.Repo, rr.Worktree, wt)
		}
		if got := gitT(t, wt, "symbolic-ref", "--short", "HEAD"); got != "syre/"+tk.SID {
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
	if err != nil || nt.WorkerID != r.b || nt.TicketID != tk.ID || nt.SessionKind != "chat" || nt.WorkKey != old.WorkKey {
		t.Fatalf("new task %+v %v", nt, err)
	}
	cs, err := r.st.GetChatSessionByTaskID(ctx, nt.ID)
	if err != nil || cs.ID != res.NewChatID || cs.WorkerID != r.b || cs.TicketID != tk.ID || cs.AgentSessionID != "" {
		t.Fatalf("new chat %+v %v", cs, err)
	}
	if res.Resumed || !strings.Contains(res.ResumeNote, "new session") {
		t.Fatalf("resume %v %q", res.Resumed, res.ResumeNote)
	}
	// The handoff note is the new chat's first message.
	evs, _ := r.st.ListChatEvents(ctx, cs.ID, 0, 100)
	first := ""
	for _, e := range evs {
		var ev protocol.AgentChatEvent
		if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) == nil && ev.Kind == eventUserMessage {
			first = ev.Text
			break
		}
	}
	if !strings.Contains(first, "moved from machine small to big") || !strings.Contains(first, "branch syre/"+tk.SID) {
		t.Fatalf("first message of the new chat:\n%s", first)
	}
	cur, _ := r.st.GetTicket(ctx, tk.ID)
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

func ticketAttempt(t *testing.T, st store.Store, ticketID string, n int) store.Attempt {
	t.Helper()
	rows, _ := st.ListAttempts(context.Background(), ticketID, "")
	for _, a := range rows {
		if a.Attempt == n {
			return a
		}
	}
	t.Fatalf("ticket has no attempt %d: %+v", n, rows)
	return store.Attempt{}
}

// The epic's scenario (SYR-03M8W) on ticket chats: a ticket run fails with OOM on
// small, is migrated (by its ticket ref, to big by name) and succeeds there; the hub
// learns "prefer <os>/<arch>/64g+" for the work key, and the next dispatch of the
// work key goes to big.
func TestMigrateTicketChatAfterOOMTeachesTheLargerClass(t *testing.T) {
	r := newChatMigrateRig(t, "app")
	ctx := context.Background()
	tk, task := r.runTicket(t, "Train the model (mock_oom_until_moved)")
	var failed store.Attempt
	waitForState(t, 20*time.Second, "the run on small failing with oom", func() bool {
		rows, _ := r.st.ListAttempts(ctx, tk.ID, "")
		if len(rows) == 1 {
			failed = rows[0]
		}
		return failed.Status == store.AttemptFailed
	}, func() string { return failed.Status + "/" + failed.FailureCategory })
	if failed.FailureCategory != protocol.ErrKindOOM || failed.WorkerID != r.a {
		t.Fatalf("failed attempt %+v", failed)
	}
	task, _ = r.st.GetTask(ctx, task.ID)
	work(t, task.Worktrees[0].WorktreePath, "app")

	res, err := r.migrate(t, tk.SID, MigrateRequest{})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if res.TaskID != task.ID || !strings.Contains(res.HandoffNote, "Failure category of the last run: oom") {
		t.Fatalf("result %+v", res)
	}
	nt := r.checkMovedChat(t, tk, task, res, failed)

	// The chat on big finishes the work: the ticket goes to review, the attempt closes.
	waitForState(t, 20*time.Second, "the ticket in review after the run on big", func() bool {
		tk, _ = r.st.GetTicket(ctx, tk.ID)
		return tk.Status == store.TicketStatusReview
	}, func() string { return tk.Status })
	done := ticketAttempt(t, r.st, tk.ID, 2)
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
	var ex DispatchResult
	if code != 200 || json.Unmarshal(raw, &ex) != nil || ex.Placement == nil {
		t.Fatalf("explain: %d %s", code, raw)
	}
	if ex.Placement.WorkerID != r.b || len(ex.Placement.Detail.Rules) != 1 || ex.Placement.Detail.Rules[0].ID != rule.ID {
		t.Fatalf("explain: on %s, rules %+v", ex.Placement.WorkerID, ex.Placement.Detail.Rules)
	}
	next, err := r.svc.DispatchTask(userCtx(), DispatchRequest{Agent: "mock", RepoPath: "~", Prompt: "WAIT_INPUT", WorkKey: nt.WorkKey})
	if err != nil || next.WorkerID != r.b {
		t.Fatalf("next dispatch: %+v %v", next, err)
	}
	_, _ = r.svc.CancelTask(ctx, next.TaskID)
	if a := migrateAudits(t, r.st, AuditTaskMigrate); len(a) != 1 || a[0]["new_chat_id"] != res.NewChatID {
		t.Fatalf("audits %v", a)
	}
}

// A chat migrated while its turn is running: the ticket stays running (the old chat's
// cancelled turn does not cancel it), its lease goes to the new task, and the stopped
// attempt records the request's failure category, so the success on big teaches a
// rule.
func TestMigrateRunningTicketChatKeepsTheTicketRunning(t *testing.T) {
	r := newChatMigrateRig(t, "app")
	ctx := context.Background()
	tk, task := r.runTicket(t, "Long job (mock_slow_until_moved)")
	waitFor(t, 10*time.Second, "the chat working on small", func() bool {
		cs, err := r.st.GetChatSessionByTaskID(ctx, task.ID)
		return err == nil && cs.Status == protocol.ChatStatusWorking
	})
	work(t, task.Worktrees[0].WorktreePath, "app")
	res, err := r.migrate(t, task.SID, MigrateRequest{Reason: "it is about to run out of memory", FailureCategory: protocol.ErrKindOOM, GraceS: 1})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	stopped := ticketAttempt(t, r.st, tk.ID, 1)
	if stopped.Status != store.AttemptFailed || stopped.FailureCategory != protocol.ErrKindOOM || stopped.EndedAt == nil || stopped.TaskID != task.ID {
		t.Fatalf("stopped attempt %+v", stopped)
	}
	cur, _ := r.st.GetTicket(ctx, tk.ID)
	if cur.Status != store.TicketStatusRunning || cur.Lease == nil || cur.Lease.WorkerID != r.b {
		t.Fatalf("ticket after the move: %s %+v", cur.Status, cur.Lease)
	}
	if o, _ := r.st.GetTask(ctx, task.ID); o.Status != protocol.TaskStatusCanceled {
		t.Fatalf("old task %s", o.Status)
	}
	r.checkMovedChat(t, tk, task, res, stopped)
	waitForState(t, 20*time.Second, "the ticket in review after the run on big", func() bool {
		cur, _ = r.st.GetTicket(ctx, tk.ID)
		return cur.Status == store.TicketStatusReview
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

// A ticket chat with two repos: each repo's state moves and gets its worktree in the
// ticket layout on big. When the second repo fails on big, the first one's worktree
// and branch there are rolled back, the ticket is given back, and a retry moves both.
func TestMigrateMultiRepoTicketChatRollsBackEveryRepo(t *testing.T) {
	r := newChatMigrateRig(t, "app", "lib")
	ctx := context.Background()
	tk, task := r.runTicket(t, "Change both (mock_oom_until_moved)")
	waitFor(t, 20*time.Second, "the run on small failing", func() bool {
		tk, _ = r.st.GetTicket(ctx, tk.ID)
		return tk.Lease == nil && tk.Status != store.TicketStatusRunning
	})
	priorStatus := tk.Status
	task, _ = r.st.GetTask(ctx, task.ID)
	for _, wt := range task.Worktrees {
		work(t, wt.WorktreePath, wt.RepoName)
	}
	// Big already has lib, with a syre/<ticket> branch of its own: never overwritten.
	var libOrigin string
	for _, repo := range r.repos {
		if repo.Name == "lib" {
			libOrigin = repo.RemoteURL
		}
	}
	libB := filepath.Join(r.rootB, "lib") // where big clones it (its checkout root)
	gitT(t, r.rootB, "clone", "-q", libOrigin, libB)
	gitT(t, libB, "checkout", "-q", "-b", "syre/"+tk.SID)
	gitT(t, libB, "commit", "-q", "--allow-empty", "-m", "big's own")
	gitT(t, libB, "checkout", "-q", "main")

	res, err := r.migrate(t, tk.SID, MigrateRequest{})
	if err == nil || res.Stage != migrateStageApply || res.Repo != "lib" || !strings.Contains(res.Error, "left alone") {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	ticketDir := gitutil.TicketWorkdir(r.rootB, tk.SID)
	if _, err := os.Stat(filepath.Join(ticketDir, "app")); !os.IsNotExist(err) {
		t.Fatalf("app's worktree is still on big: %v", err)
	}
	appB := filepath.Join(r.rootB, "app")
	if out := gitT(t, appB, "branch", "--list", "syre/"+tk.SID); out != "" {
		t.Fatalf("app's branch is still on big: %q", out)
	}
	if got := gitT(t, libB, "log", "-1", "--format=%s", "syre/"+tk.SID); got != "big's own" {
		t.Fatalf("lib's branch on big: %q", got)
	}
	cur, _ := r.st.GetTicket(ctx, tk.ID)
	if cur.Lease != nil || cur.Status != priorStatus {
		t.Fatalf("ticket after the failure: %s %+v (was %s)", cur.Status, cur.Lease, priorStatus)
	}
	failedMove := ticketAttempt(t, r.st, tk.ID, 2)
	if failedMove.Status != store.AttemptFailed || failedMove.FailureCategory != protocol.ErrKindMigration ||
		failedMove.TaskID != task.ID || !strings.Contains(failedMove.Detail, "apply (lib)") {
		t.Fatalf("failed migration attempt %+v", failedMove)
	}
	if chats, _ := r.st.ListChatSessionsByTicket(ctx, tk.ID); len(chats) != 1 {
		t.Fatalf("chats %d", len(chats))
	}

	// Big's stale branch goes; the retry moves both repos.
	gitT(t, libB, "branch", "-D", "syre/"+tk.SID)
	// The retry goes through the commander's manage_work action=migrate, by ticket.
	mctx, cancel := context.WithTimeout(withAuditActor(ctx, "commander", auditSourceCommander), 2*time.Minute)
	defer cancel()
	out, err := r.svc.ManageWork(mctx, ManageWorkInput{Action: "migrate", Items: []WorkItemInput{{ID: tk.SID, Machine: "big", Note: "small is out of memory"}}})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	sum, ok := out.Results[0].(MigrateSummary)
	if !ok || sum.Moves != 4 || sum.Repos != 2 || sum.Attempt != 3 || sum.NewChatSID == "" || sum.To != "big" {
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
	for _, wt := range nt0.Worktrees {
		res.Repos = append(res.Repos, MigrateRepoResult{Repo: wt.RepoName, Worktree: wt.WorktreePath})
	}
	nt := r.checkMovedChat(t, tk, task, res, failedMove)
	if len(nt.Worktrees) != 2 || !strings.Contains(res.HandoffNote, "Your work is in 2 repos") {
		t.Fatalf("new task worktrees %+v, note:\n%s", nt.Worktrees, res.HandoffNote)
	}
	waitForState(t, 20*time.Second, "the ticket in review", func() bool {
		cur, _ = r.st.GetTicket(ctx, tk.ID)
		return cur.Status == store.TicketStatusReview
	}, func() string { return cur.Status })
}

// A still-running PTY session migrated with a failure category: the attempt its stop
// closed records the category, so the success on B teaches a rule (SYR-KX2YR's gap).
func TestMigrateRunningTaskRecordsTheFailureCategory(t *testing.T) {
	r := newMigrateRig(t, false, false)
	ctx := context.Background()
	res, err := r.migrate(t, MigrateRequest{Reason: "the disk is full", FailureCategory: protocol.ErrKindDiskFull})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	prev, _ := r.th.st.ListAttempts(ctx, "", r.task.ID)
	if len(prev) != 1 || prev[0].Status != store.AttemptFailed || prev[0].FailureCategory != protocol.ErrKindDiskFull || prev[0].ID != res.PrevAttemptID {
		t.Fatalf("stopped attempt %+v", prev)
	}
	nt, _ := r.th.st.GetTask(ctx, res.NewTaskID)
	zero := 0
	r.th.h.recordAdHocAttempt(ctx, nt, r.b, protocol.RunDigest{Agent: "mock", Status: store.AttemptCompleted}, protocol.TaskStatusCompleted, &zero)
	rules, _ := r.th.st.ListPlacementRules(ctx, r.th.h.directiveClock())
	var got []store.PlacementRule
	for _, rl := range rules {
		if rl.Provenance == store.RuleProvenanceLearned {
			got = append(got, rl)
		}
	}
	if len(got) != 1 || got[0].TargetKind != store.RuleTargetMachine || got[0].Target != r.b {
		t.Fatalf("learned rules %+v", got)
	}
	_, _ = r.th.svc.CancelTask(ctx, nt.ID)
}

// TestMigrateWhyUsesTheFailedAttemptBeforeTheTaskCatchesUp: the attempt records an oom
// as the run ends; the task's own status trails it. A move in that window still tells
// the agent on the new machine why the run failed.
func TestMigrateWhyUsesTheFailedAttemptBeforeTheTaskCatchesUp(t *testing.T) {
	m := &migration{fromName: "small", prev: store.Attempt{Status: store.AttemptFailed, FailureCategory: protocol.ErrKindOOM}}
	reason, category := m.why(context.Background(), store.Task{Status: protocol.TaskStatusRunning})
	if category != protocol.ErrKindOOM || reason != "the run on small failed with oom" {
		t.Fatalf("reason %q, category %q", reason, category)
	}
	// A run that did not fail says nothing about failure.
	m.prev = store.Attempt{} // still open
	if _, category := m.why(context.Background(), store.Task{Status: protocol.TaskStatusRunning}); category != "" {
		t.Fatalf("category %q for a running attempt", category)
	}
}
