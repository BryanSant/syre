package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// One placement decision (placement_gate.go): every path that puts work on a machine
// asks the same gate and gets the same answer. Each scenario below runs through every
// path, so a path that drifts from the others fails here.

// gatePath puts one piece of automatic work through one placement path and reports
// what it is (a task or issue ref for inspect) and whether it started.
type gatePath struct {
	name string
	chat bool // the machine runs the mock agent as an agent chat
	run  func(t *testing.T, th *testHub) (ref string, started func() bool)
}

var gatePaths = []gatePath{
	{name: "dispatch_pty", run: dispatchGateWork},
	{name: "dispatch_chat", chat: true, run: dispatchGateWork},
	{name: "queued_task", run: func(t *testing.T, th *testHub) (string, func() bool) {
		createQueuedTask(t, th.st, "t-gate", WorkerSelector{}, false)
		th.h.SchedulePending(context.Background())
		return "t-gate", func() bool { return mustTask(t, th.st, "t-gate").Status != protocol.TaskStatusQueued }
	}},
	{name: "issue_run", chat: true, run: func(t *testing.T, th *testHub) (string, func() bool) {
		ctx := context.Background()
		proj, repo := createProjectAndRepo(t, th.st, "Gate", true, false)
		tk, err := th.st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Gate work", Priority: "P1",
			Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := th.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID, BaseBranch: "main"}); err != nil {
			t.Fatal(err)
		}
		th.h.SchedulePending(ctx)
		return tk.ID, func() bool {
			cur, err := th.st.GetIssue(ctx, tk.ID)
			return err == nil && cur.Lease != nil
		}
	}},
}

// dispatchGateWork dispatches the Orchestrator's one-shot prompt at once (DispatchTask):
// a PTY task, or an agent chat on a machine that runs the agent as one.
func dispatchGateWork(t *testing.T, th *testHub) (string, func() bool) {
	res, err := th.svc.DispatchTask(context.Background(), DispatchRequest{Agent: "mock", Prompt: "do it", RepoPath: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	return res.TaskID, func() bool { return mustTask(t, th.st, res.TaskID).Status != protocol.TaskStatusQueued }
}

// occupyPTY puts a running PTY task on w1, as its heartbeat reports it.
func occupyPTY(t *testing.T, th *testHub, fw *fakeWorker) {
	t.Helper()
	if err := th.st.CreateTask(context.Background(), store.Task{ID: "t-pty-busy", WorkerID: "w1", Agent: "mock", Workdir: "/repo",
		Mode: protocol.TaskModeOneshot, Status: protocol.TaskStatusRunning, Prompt: "busy", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	fw.send(protocol.MsgWorkerHeartbeat, testHeartbeat(testMachineFacts(), []protocol.ActiveTaskInfo{{TaskID: "t-pty-busy"}}))
	waitFor(t, 3*time.Second, "busy PTY task reported", func() bool { return th.h.ptyTaskCounts()["w1"] == 1 })
}

// occupyChat puts a running chat-backed task on w1: it runs in no PTY there.
func occupyChat(t *testing.T, th *testHub) {
	t.Helper()
	if err := th.st.CreateTask(context.Background(), store.Task{ID: "t-chat-busy", WorkerID: "w1", Agent: "mock", Workdir: "/repo",
		Mode: "chat", SessionKind: "chat", Origin: protocol.TaskOriginOrchestrator, Status: protocol.TaskStatusRunning,
		Prompt: "busy", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

type gateScenario struct {
	name     string
	maxSess  int // optional policy max_sessions cap (0 = unbounded)
	setup    func(t *testing.T, th *testHub, fw *fakeWorker)
	starts   bool
	whyWaits string // the refusal the explain/inspect surfaces show
}

var gateScenarios = []gateScenario{
	{name: "free machine", starts: true},
	{name: "chat task holds the policy cap", maxSess: 1, whyWaits: "at most 1 sessions at once",
		setup: func(t *testing.T, th *testHub, _ *fakeWorker) { occupyChat(t, th) }},
	{name: "PTY task holds the policy cap", maxSess: 1, whyWaits: "at most 1 sessions at once",
		setup: func(t *testing.T, th *testHub, fw *fakeWorker) { occupyPTY(t, th, fw) }},
	{name: "policy override lifts max_sessions", maxSess: 1, starts: true,
		setup: func(t *testing.T, th *testHub, fw *fakeWorker) {
			occupyPTY(t, th, fw)
			approvePolicyOverride(t, th, "w1", "max_sessions")
		}},
	{name: "throttle directive caps the machine", whyWaits: "at concurrency cap (1/1)",
		setup: func(t *testing.T, th *testHub, fw *fakeWorker) {
			occupyPTY(t, th, fw)
			mustDirective(t, th.h, DirectiveInput{Kind: store.DirectiveMachineThrottle, Target: "w1", Params: store.DirectiveParams{MaxConcurrency: intPtr(1)}})
		}},
	{name: "Syre Share 0%", whyWaits: "Syre Share is set to 0%",
		setup: func(t *testing.T, th *testHub, _ *fakeWorker) {
			if err := th.st.SetWorkerPolicy(context.Background(), "w1", `{"share_pct":0}`); err != nil {
				t.Fatal(err)
			}
		}},
	{name: "AIMD ceiling after a shed", whyWaits: "at concurrency ceiling (1/1)",
		setup: func(t *testing.T, th *testHub, fw *fakeWorker) {
			occupyPTY(t, th, fw)
			th.h.aimd.onShed("w1", 2, testMachineFacts(), 0, time.Now())
		}},
	{name: "shed cooldown", whyWaits: "cooling down after memory-pressure shed",
		setup: func(t *testing.T, th *testHub, _ *fakeWorker) { th.h.shedCooldown.start("w1", time.Now()) }},
	{name: "serving machine runs no agent work", whyWaits: "this machine is serving",
		setup: func(t *testing.T, th *testHub, _ *fakeWorker) { setRole(t, th, "w1", protocol.MachineRoleServing) }},
	{name: "no override lifts the serving role", whyWaits: "this machine is serving",
		setup: func(t *testing.T, th *testHub, _ *fakeWorker) {
			setRole(t, th, "w1", protocol.MachineRoleServing)
			approvePolicyOverride(t, th, "w1", "role", "allowed_work")
		}},
}

// setRole stores a policy naming only role on workerID.
func setRole(t *testing.T, th *testHub, workerID, role string) {
	t.Helper()
	if err := th.st.SetWorkerPolicy(context.Background(), workerID, `{"role":"`+role+`"}`); err != nil {
		t.Fatal(err)
	}
}

// The gate places each work class only where the machine's role (or its explicit
// allowed_work) lets it run: agent work never on a serving machine, pipeline runs only
// where pipeline is allowed, deploys only where deploy is (docs/design/factory.md,
// "Machine roles"). Pipeline and deploy work have no placement path yet; the gate rules
// are what those paths will ask.
func TestPlacementGateWorkClassesByRole(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	machines := []struct{ id, role, allowed string }{
		{"w-ded", protocol.MachineRoleDedicated, ""},
		{"w-int", protocol.MachineRoleInteractive, ""},
		{"w-int-deploy", protocol.MachineRoleInteractive, `"chat","task","issue","pipeline","deploy"`},
		{"w-srv", protocol.MachineRoleServing, ""},
		{"w-ctl", protocol.MachineRoleControlOnly, ""},
		{"w-none", "", ""}, // no policy: a dedicated machine
	}
	for _, m := range machines {
		th.connectWorker(t, testWorkerInfo(m.id, m.id), nil, m.id)
		switch {
		case m.allowed != "":
			if err := th.st.SetWorkerPolicy(context.Background(), m.id, `{"role":"`+m.role+`","allowed_work":[`+m.allowed+`]}`); err != nil {
				t.Fatal(err)
			}
		case m.role != "":
			setRole(t, th, m.id, m.role)
		}
	}
	// Who may run what: agent work (chat, task, issue), pipeline runs, deploys.
	want := map[string][3]bool{
		"w-ded":        {true, true, true},
		"w-int":        {true, true, false},
		"w-int-deploy": {true, true, true},
		"w-srv":        {false, false, true},
		"w-ctl":        {false, false, false},
		"w-none":       {true, true, true},
	}
	ctx := withDryRun(context.Background())
	fleet, err := th.h.placementFleet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range machines {
		w, ok := fleet.worker(m.id)
		if !ok {
			t.Fatalf("%s is not in the placement fleet: %+v", m.id, fleet.dropped)
		}
		for i, works := range [][]string{
			{protocol.WorkChat, protocol.WorkTask, protocol.WorkIssue},
			{protocol.WorkPipeline},
			{protocol.WorkDeploy},
		} {
			for _, work := range works {
				// A person's ask: admission and the in-use hold are for automatic work.
				v := th.h.gate(ctx, &fleet, w, placementAsk{work: work, subject: work})
				if runs := v.reason == ""; runs != want[m.id][i] {
					t.Errorf("%s (%s) %s work: runs=%v (%q), want %v", m.id, cmpOr(m.role, "no policy"), work, runs, v.reason, want[m.id][i])
				}
			}
		}
	}
}

// approvePolicyOverride approves a policy override lifting rules on workerID.
func approvePolicyOverride(t *testing.T, th *testHub, workerID string, rules ...string) {
	t.Helper()
	ctx := context.Background()
	o, err := th.st.CreateOverride(ctx, store.Override{ScopeKind: store.OverrideScopePolicy, WorkerID: workerID, Rules: rules,
		DurationSeconds: 3600, Reason: "test", Status: store.OverridePending, CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	until := now.Add(time.Hour)
	if ok, err := th.st.DecideOverride(ctx, o.ID, store.OverrideApproved, "tester", "", now, &until); err != nil || !ok {
		t.Fatalf("approve override: %v %v", ok, err)
	}
}

func TestPlacementGateSameDecisionOnEveryPath(t *testing.T) {
	t.Parallel()
	for _, sc := range gateScenarios {
		for _, p := range gatePaths {
			t.Run(sc.name+"/"+p.name, func(t *testing.T) {
				t.Parallel()
				th := newTestHub(t)
				if p.chat {
					th.markChatCapable(t)
				}
				info := testWorkerInfo("w1", "box")
				fw := th.connectWorker(t, info, nil, "w1")
				if sc.maxSess > 0 {
					if err := th.st.SetWorkerPolicy(context.Background(), "w1", fmt.Sprintf(`{"max_sessions":%d}`, sc.maxSess)); err != nil {
						t.Fatal(err)
					}
				}
				if sc.setup != nil {
					sc.setup(t, th, fw)
				}
				ref, started := p.run(t, th)
				// A later pass agrees with the first answer.
				th.h.SchedulePending(context.Background())
				res, err := th.svc.Inspect(context.Background(), InspectRequest{Target: ref, Kind: protocol.InspectKindPlacement})
				if err != nil {
					t.Fatal(err)
				}
				if got := started(); got != sc.starts {
					t.Fatalf("started = %v, want %v; placements: %s", got, sc.starts, res.Text)
				}
				if sc.starts {
					return
				}
				if !strings.Contains(res.Text, sc.whyWaits) {
					t.Fatalf("inspect kind=placement does not say why it waits (%q): %s", sc.whyWaits, res.Text)
				}
			})
		}
	}
}

// Who asks is the one explicit difference: a person's work (a dispatch they make, a task
// they queued) is held only by the machine policy and an explicit cap; automatic work
// also by admission (here Syre Share 0%) and holds.
func TestPlacementGatePersonAndAutomatic(t *testing.T) {
	t.Parallel()
	user := store.Cause{Actor: store.ActorUser, Source: store.SourceUI, ActorID: "tester", Confidence: store.ConfidenceCertain}
	queueAs := func(t *testing.T, th *testHub, id string, cause *store.Cause) {
		t.Helper()
		createQueuedTask(t, th.st, id, WorkerSelector{}, false)
		if cause != nil {
			// The task as a person queued it: DispatchTask stores its cause.
			if _, err := th.st.UpdateTaskStatus(context.Background(), id, protocol.TaskStatusQueued, "", "", nil, *cause); err != nil {
				t.Fatal(err)
			}
		}
	}
	setup := func(t *testing.T, maxSess int) (*testHub, *fakeWorker) {
		th := newTestHub(t)
		info := testWorkerInfo("w1", "box")
		fw := th.connectWorker(t, info, nil, "w1")
		if maxSess > 0 {
			if err := th.st.SetWorkerPolicy(context.Background(), "w1", fmt.Sprintf(`{"max_sessions":%d}`, maxSess)); err != nil {
				t.Fatal(err)
			}
		}
		return th, fw
	}

	t.Run("Syre Share 0% holds automatic work only", func(t *testing.T) {
		t.Parallel()
		th, _ := setup(t, 0)
		if err := th.st.SetWorkerPolicy(context.Background(), "w1", `{"share_pct":0}`); err != nil {
			t.Fatal(err)
		}
		auto, err := th.svc.DispatchTask(context.Background(), DispatchRequest{Agent: "mock", Prompt: "do it", RepoPath: "/repo"})
		if err != nil || auto.Status != protocol.TaskStatusQueued {
			t.Fatalf("automatic dispatch: %+v %v", auto, err)
		}
		mine, err := th.svc.DispatchTask(userCtx(), DispatchRequest{Agent: "mock", Prompt: "do it", RepoPath: "/repo"})
		if err != nil || mine.Status == protocol.TaskStatusQueued {
			t.Fatalf("the user's dispatch: %+v %v", mine, err)
		}
		queueAs(t, th, "t-user", &user)
		queueAs(t, th, "t-auto", nil)
		th.h.SchedulePending(context.Background())
		if got := mustTask(t, th.st, "t-user").Status; got == protocol.TaskStatusQueued {
			t.Fatal("the task the user queued waits on Syre Share")
		}
		if got := mustTask(t, th.st, "t-auto").Status; got != protocol.TaskStatusQueued {
			t.Fatalf("automatic queued task %s under Syre Share 0%%", got)
		}
	})

	t.Run("an explicit cap holds everyone", func(t *testing.T) {
		t.Parallel()
		th, _ := setup(t, 1)
		occupyChat(t, th)
		mine, err := th.svc.DispatchTask(userCtx(), DispatchRequest{Agent: "mock", Prompt: "do it", RepoPath: "/repo"})
		if err != nil || mine.Status != protocol.TaskStatusQueued {
			t.Fatalf("the user's dispatch on a full machine: %+v %v", mine, err)
		}
		queueAs(t, th, "t-user", &user)
		th.h.SchedulePending(context.Background())
		if got := mustTask(t, th.st, "t-user").Status; got != protocol.TaskStatusQueued {
			t.Fatalf("the user's queued task %s on a full machine", got)
		}
	})
}

// Work waiting on a slot a chat-backed task holds starts when that task ends, with no
// other event to run the scheduler.
func TestWaitingIssueStartsWhenChatTaskFreesSlot(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.markChatCapable(t)
	info := testWorkerInfo("w1", "box")
	th.connectWorker(t, info, nil, "w1")
	if err := th.st.SetWorkerPolicy(context.Background(), "w1", `{"max_sessions":1}`); err != nil {
		t.Fatal(err)
	}
	occupyChat(t, th)
	i := slices.IndexFunc(gatePaths, func(p gatePath) bool { return p.name == "issue_run" })
	ref, started := gatePaths[i].run(t, th)
	if started() {
		t.Fatal("the issue started on a full machine")
	}
	if _, err := th.h.setTaskStatus(context.Background(), "t-chat-busy", protocol.TaskStatusCompleted, "", "", nil, causeWorker); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "issue "+ref+" placed once the slot freed", started)
}
