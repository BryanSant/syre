package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestRecoveryLadderDefaultsPerCategory(t *testing.T) {
	t.Parallel()
	def := store.DefaultRecoveryPolicy()

	for _, c := range []struct {
		cat      string
		failures int
		want     string
		wantOK   bool
	}{
		// oom / disk_full / timeout -> migrate_machine -> escalate_to_decisions -> exhausted
		{protocol.ErrKindOOM, 0, store.RecoveryActionMigrateMachine, true},
		{protocol.ErrKindOOM, 1, store.RecoveryActionEscalateToDecisions, true},
		{protocol.ErrKindOOM, 2, store.RecoveryActionGiveUp, false},
		{protocol.ErrKindDiskFull, 0, store.RecoveryActionMigrateMachine, true},
		{protocol.ErrKindTimeout, 0, store.RecoveryActionMigrateMachine, true},
		// usage_limit / rate_limit -> switch_model_or_agent -> retry_same(1) -> exhausted
		{protocol.ErrKindUsageLimit, 0, store.RecoveryActionSwitchModelOrAgent, true},
		{protocol.ErrKindUsageLimit, 1, store.RecoveryActionRetrySame, true},
		{protocol.ErrKindUsageLimit, 2, store.RecoveryActionGiveUp, false},
		{protocol.ErrKindRateLimit, 0, store.RecoveryActionSwitchModelOrAgent, true},
		{protocol.ErrKindRateLimit, 1, store.RecoveryActionRetrySame, true},
		// auth / model / not_installed / missing_tool -> escalate_to_decisions
		{protocol.ErrKindAuth, 0, store.RecoveryActionEscalateToDecisions, true},
		{protocol.ErrKindModel, 0, store.RecoveryActionEscalateToDecisions, true},
		{protocol.ErrKindNotFound, 0, store.RecoveryActionEscalateToDecisions, true},
		{protocol.ErrKindMissingTool, 0, store.RecoveryActionEscalateToDecisions, true},
		// verify / agent_error -> retry_same(2) -> escalate_to_decisions -> exhausted
		{protocol.ErrKindVerify, 0, store.RecoveryActionRetrySame, true},
		{protocol.ErrKindVerify, 1, store.RecoveryActionRetrySame, true},
		{protocol.ErrKindVerify, 2, store.RecoveryActionEscalateToDecisions, true},
		{protocol.ErrKindVerify, 3, store.RecoveryActionGiveUp, false},
		{protocol.ErrKindAgentError, 0, store.RecoveryActionRetrySame, true},
		{protocol.ErrKindAgentError, 1, store.RecoveryActionRetrySame, true},
		{protocol.ErrKindAgentError, 2, store.RecoveryActionEscalateToDecisions, true},
	} {
		step, _, _, ok := evaluateRecoveryLadder(def, c.cat, c.failures)
		if step.Action != c.want || ok != c.wantOK {
			t.Errorf("%s prior=%d: got (%q, ok=%v), want (%q, ok=%v)", c.cat, c.failures, step.Action, ok, c.want, c.wantOK)
		}
	}
}

// A guardrails shed is not a failure of the work: it never spends a ladder step, and it is
// told apart from oom (SYR-SNAYZ keeps requeueing sheds on its own path).
func TestShedNeverSpendsTheRecoveryLadder(t *testing.T) {
	t.Parallel()
	def := store.DefaultRecoveryPolicy()
	attempts := []store.Attempt{
		{Attempt: 1, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindMemoryPressureShed},
		{Attempt: 2, Status: store.AttemptFailed, FailureCategory: protocol.FailureHostMemoryFull},
		{Attempt: 3, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindOOM, WorkerID: "w-small"},
		{Attempt: 4, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindMemoryPressureShed},
	}
	if n := categoryFailuresCount(attempts, protocol.ErrKindOOM); n != 1 {
		t.Fatalf("oom failures = %d, want 1", n)
	}
	if n := categoryFailuresCount(attempts, protocol.ErrKindMemoryPressureShed); n != 0 {
		t.Fatalf("shed failures = %d, want 0", n)
	}
	if a, ok := lastMigrateFailure(attempts, def); !ok || a.Attempt != 3 {
		t.Fatalf("last migrate failure = %+v %v, want attempt 3 (oom)", a, ok)
	}
	if step, _, _, ok := evaluateRecoveryLadder(def, protocol.ErrKindMemoryPressureShed, 0); ok || step.Action != store.RecoveryActionGiveUp {
		t.Fatalf("shed must not be retried as a failure: got %+v ok=%v", step, ok)
	}
}

func TestRecoveryPolicyProjectOverridePrecedence(t *testing.T) {
	t.Parallel()
	fleet := &store.RecoveryPolicy{
		Ladders: map[string][]store.RecoveryStep{
			store.RecoveryCategoryVerify: {
				{Action: store.RecoveryActionRetrySame, MaxAttempts: 3},
				{Action: store.RecoveryActionGiveUp},
			},
			store.RecoveryCategoryAgentError: {
				{Action: store.RecoveryActionGiveUp},
			},
		},
	}
	project := &store.RecoveryPolicy{
		Ladders: map[string][]store.RecoveryStep{
			store.RecoveryCategoryVerify: {
				{Action: store.RecoveryActionSwitchModelOrAgent},
				{Action: store.RecoveryActionEscalateToDecisions},
			},
		},
	}

	eff := mergeRecoveryPolicies(fleet, project)
	// verify: overridden by project
	if got := eff.Ladders[store.RecoveryCategoryVerify]; len(got) != 2 || got[0].Action != store.RecoveryActionSwitchModelOrAgent {
		t.Fatalf("verify ladder = %+v, want project override", got)
	}
	// agent_error: inherited from fleet
	if got := eff.Ladders[store.RecoveryCategoryAgentError]; len(got) != 1 || got[0].Action != store.RecoveryActionGiveUp {
		t.Fatalf("agent_error ladder = %+v, want fleet override", got)
	}
	// oom: inherited from built-in default
	if got := eff.Ladders[store.RecoveryCategoryOOM]; len(got) != 2 || got[0].Action != store.RecoveryActionMigrateMachine {
		t.Fatalf("oom ladder = %+v, want built-in default", got)
	}
}

func TestRecoveryOutcomeCustomProjectLadder(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Fleet default sets agent_error -> give_up, while project overrides agent_error -> retry_same(1) -> escalate_to_decisions.
	if err := cs.st.SetSettings(ctx, map[string]string{
		recoveryPolicySetting: `{"ladders":{"agent_error":[{"action":"give_up"}]}}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, store.Project{
		Name: "CustomRecovery",
		RecoveryPolicy: &store.RecoveryPolicy{
			Ladders: map[string][]store.RecoveryStep{
				store.RecoveryCategoryAgentError: {
					{Action: store.RecoveryActionRetrySame, MaxAttempts: 1},
					{Action: store.RecoveryActionEscalateToDecisions},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	tk, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindBug,
		Title:     "Flaky test",
		Status:    store.TicketStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	makeTask := func(id string) {
		t.Helper()
		if err := cs.st.CreateTask(ctx, store.Task{ID: id, Agent: "mock", Prompt: "run", Status: protocol.TaskStatusFailed, TicketID: tk.ID}); err != nil {
			t.Fatal(err)
		}
	}

	// Failure #1 -> retry_same(1) -> TicketStatusReady
	makeTask("task-1")
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{TicketID: tk.ID, TaskID: "task-1", Attempt: 1, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError}); err != nil {
		t.Fatal(err)
	}
	if status, _ := cs.h.retryOutcome(ctx, tk, protocol.ErrKindAgentError); status != store.TicketStatusReady {
		t.Fatalf("failure 1 status = %q, want ready", status)
	}

	// Failure #2 -> escalate_to_decisions -> TicketStatusAwaitingDecision
	makeTask("task-2")
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{TicketID: tk.ID, TaskID: "task-2", Attempt: 2, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError}); err != nil {
		t.Fatal(err)
	}
	if status, _ := cs.h.retryOutcome(ctx, tk, protocol.ErrKindAgentError); status != store.TicketStatusAwaitingDecision {
		t.Fatalf("failure 2 status = %q, want awaiting_decision", status)
	}

	// Failure #3 -> ladder exhausted -> TicketStatusFailed
	makeTask("task-3")
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{TicketID: tk.ID, TaskID: "task-3", Attempt: 3, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError}); err != nil {
		t.Fatal(err)
	}
	if status, _ := cs.h.retryOutcome(ctx, tk, protocol.ErrKindAgentError); status != store.TicketStatusFailed {
		t.Fatalf("failure 3 status = %q, want failed", status)
	}
}

func TestOOMRetriesOnALargerMachineThenAsks(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	info := func(id string, ramMB uint64) protocol.WorkerInfo {
		wi := testWorkerInfo(id, id)
		wi.Facts = &protocol.MachineFacts{CPUCores: 8, RAMTotalMB: ramMB, DiskFreeGB: 100}
		return wi
	}
	small := cs.connectWorker(t, info("w-small", 8192), nil, "w-small")
	// The big machine is known but offline when the first run fails.
	bigFacts, _ := json.Marshal(protocol.MachineFacts{CPUCores: 32, RAMTotalMB: 65536, DiskFreeGB: 500}, protocol.JSONOptions)
	if err := cs.st.UpsertWorker(ctx, store.Worker{ID: "w-big", Name: "w-big", HostGroup: "w-big", OS: "linux", Arch: "amd64", Agents: []string{"mock"}, MaxConcurrent: 4, Status: "offline", FactsJSON: string(bigFacts)}); err != nil {
		t.Fatal(err)
	}
	if code, _ := cs.api(t, http.MethodPut, "/api/settings", map[string]any{"retry_limit": 11}); code != http.StatusBadRequest {
		t.Fatalf("retry_limit 11 accepted: %d", code)
	}

	if err := cs.st.CreateProject(ctx, store.Project{Name: "Mem"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectID: proj.ID, Name: "api", RemoteURL: "https://github.com/acme/api.git", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	tk, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: proj.ID, Kind: store.TicketKindFeature, Title: "Big build", Status: store.TicketStatusReady, Hints: store.TicketHints{Agent: "mock"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repos[0].ID, TargetBranch: "feat/x"})

	failRun := func(fw *fakeWorker) {
		t.Helper()
		open := decodeOpen(t, fw)
		prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
		code := 137
		fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: open.ChatID, Seq: 1, TurnID: prompt.TurnID, Kind: protocol.EventError,
			Error: &protocol.AgentChatError{Kind: protocol.ErrKindOOM, Message: "out of memory", ExitCode: &code}})
	}
	status := func() string { cur, _ := cs.st.GetTicket(ctx, tk.ID); return cur.Status }

	if _, err := cs.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
		t.Fatal(err)
	}
	failRun(small)
	// Back to ready, but only a machine with more than 8 GB may take it.
	waitFor(t, 3*time.Second, "ticket requeued after oom", func() bool { return status() == store.TicketStatusReady })
	if got := small.drain(protocol.MsgAgentChatOpen, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("the retry went to the machine that ran out of memory")
	}
	big := cs.connectWorker(t, info("w-big", 65536), nil, "w-big")
	failRun(big)
	// Nothing is larger than the big machine: escalated to Decisions.
	waitFor(t, 3*time.Second, "ticket awaiting_decision", func() bool { return status() == store.TicketStatusAwaitingDecision })
	attempts, _ := cs.st.ListAttempts(ctx, tk.ID, "")
	oom := 0
	for _, a := range attempts {
		if a.FailureCategory == protocol.ErrKindOOM {
			oom++
		}
	}
	if oom != 2 {
		t.Fatalf("attempts = %+v, want two oom", attempts)
	}
}
