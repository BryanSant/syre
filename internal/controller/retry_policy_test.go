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
		cat      protocol.ErrorKind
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
		Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
			protocol.ErrKindVerify: {
				{Action: store.RecoveryActionRetrySame, MaxAttempts: 3},
				{Action: store.RecoveryActionGiveUp},
			},
			protocol.ErrKindAgentError: {
				{Action: store.RecoveryActionGiveUp},
			},
		},
	}
	project := &store.RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
			protocol.ErrKindVerify: {
				{Action: store.RecoveryActionSwitchModelOrAgent},
				{Action: store.RecoveryActionEscalateToDecisions},
			},
		},
	}

	eff := mergeRecoveryPolicies(fleet, project)
	// verify: overridden by project
	if got := eff.Ladders[protocol.ErrKindVerify]; len(got) != 2 || got[0].Action != store.RecoveryActionSwitchModelOrAgent {
		t.Fatalf("verify ladder = %+v, want project override", got)
	}
	// agent_error: inherited from fleet
	if got := eff.Ladders[protocol.ErrKindAgentError]; len(got) != 1 || got[0].Action != store.RecoveryActionGiveUp {
		t.Fatalf("agent_error ladder = %+v, want fleet override", got)
	}
	// oom: inherited from built-in default
	if got := eff.Ladders[protocol.ErrKindOOM]; len(got) != 2 || got[0].Action != store.RecoveryActionMigrateMachine {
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
			Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
				protocol.ErrKindAgentError: {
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
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindBug,
		Title:     "Flaky test",
		Status:    store.IssueStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	makeTask := func(id string) {
		t.Helper()
		if err := cs.st.CreateTask(ctx, store.Task{ID: id, Agent: "mock", Prompt: "run", Status: protocol.TaskStatusFailed, IssueID: tk.ID}); err != nil {
			t.Fatal(err)
		}
	}

	// Failure #1 -> retry_same(1) -> IssueStatusReady
	makeTask("task-1")
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{IssueID: tk.ID, TaskID: "task-1", Attempt: 1, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError}); err != nil {
		t.Fatal(err)
	}
	if status, _ := cs.h.retryOutcome(ctx, tk, protocol.ErrKindAgentError); status != store.IssueStatusReady {
		t.Fatalf("failure 1 status = %q, want ready", status)
	}

	// Failure #2 -> escalate_to_decisions -> IssueStatusAwaitingDecision
	makeTask("task-2")
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{IssueID: tk.ID, TaskID: "task-2", Attempt: 2, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError}); err != nil {
		t.Fatal(err)
	}
	if status, _ := cs.h.retryOutcome(ctx, tk, protocol.ErrKindAgentError); status != store.IssueStatusAwaitingDecision {
		t.Fatalf("failure 2 status = %q, want awaiting_decision", status)
	}

	// Failure #3 -> ladder exhausted -> IssueStatusFailed
	makeTask("task-3")
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{IssueID: tk.ID, TaskID: "task-3", Attempt: 3, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError}); err != nil {
		t.Fatal(err)
	}
	if status, _ := cs.h.retryOutcome(ctx, tk, protocol.ErrKindAgentError); status != store.IssueStatusFailed {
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
	cs.markChatCapable(t)
	// The big machine is known but offline when the first run fails.
	bigFacts, _ := json.Marshal(protocol.MachineFacts{CPUCores: 32, RAMTotalMB: 65536, DiskFreeGB: 500}, protocol.JSONOptions)
	if err := cs.st.UpsertWorker(ctx, store.Worker{ID: "w-big", Name: "w-big", HostGroup: "w-big", OS: "linux", Arch: "amd64", Agents: []string{"mock"}, Status: "offline", FactsJSON: string(bigFacts)}); err != nil {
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
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: "https://github.com/acme/api.git", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Big build", Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repos[0].ID, TargetBranch: "feat/x"})

	failRun := func(fw *fakeWorker) {
		t.Helper()
		open := decodeOpen(t, fw)
		prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
		code := 137
		fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: open.ChatID, Seq: 1, TurnID: prompt.TurnID, Kind: protocol.EventError,
			Error: &protocol.AgentChatError{Kind: protocol.ErrKindOOM, Message: "out of memory", ExitCode: &code}})
	}
	status := func() string { cur, _ := cs.st.GetIssue(ctx, tk.ID); return cur.Status }

	if _, err := cs.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
		t.Fatal(err)
	}
	failRun(small)
	// Back to ready, but only a machine with more than 8 GB may take it.
	waitFor(t, 3*time.Second, "issue requeued after oom", func() bool { return status() == store.IssueStatusReady })
	if got := small.drain(protocol.MsgAgentChatOpen, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("the retry went to the machine that ran out of memory")
	}
	big := cs.connectWorker(t, info("w-big", 65536), nil, "w-big")
	failRun(big)
	// Nothing is larger than the big machine: escalated to Decisions.
	waitFor(t, 3*time.Second, "issue awaiting_decision", func() bool { return status() == store.IssueStatusAwaitingDecision })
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

func TestSwitchExcludeHelper(t *testing.T) {
	t.Parallel()

	policy := &store.RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
			protocol.ErrKindVerify: {
				{Action: store.RecoveryActionSwitchModelOrAgent, MaxAttempts: 2},
				{Action: store.RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindAgentError: {
				{Action: store.RecoveryActionRetrySame, MaxAttempts: 1},
				{Action: store.RecoveryActionSwitchModelOrAgent, MaxAttempts: 1},
				{Action: store.RecoveryActionEscalateToDecisions},
			},
		},
	}

	t.Run("verify_switch_excludes_prior_failed_pairs_and_ignores_sheds", func(t *testing.T) {
		attempts := []store.Attempt{
			{Attempt: 1, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindMemoryPressureShed, Agent: "agy", Model: "gemini-4-neon"},
			{Attempt: 2, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindVerify, Agent: "claude", Model: "opus"},
			{Attempt: 3, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindVerify, Agent: "codex", Model: "gpt-5"},
			// Duplicate (claude, opus) should be deduplicated.
			{Attempt: 0, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindVerify, Agent: "Claude", Model: "OPUS"},
		}
		// Only 2 non-shed verify failures for attempt 2 and 3? Note attempt 0 is also verify, making 3 total ->
		// use 2 verify failures so prior=1 stays within MaxAttempts=2 of switch_model_or_agent.
		attempts = attempts[:3]
		got := excludedAgentsModelsForSwitch(attempts, policy)
		if len(got) != 2 {
			t.Fatalf("excluded = %+v, want 2 entries", got)
		}
		if got[0].Agent != "claude" || got[0].Model != "opus" {
			t.Fatalf("excluded[0] = %+v, want claude/opus", got[0])
		}
		if got[1].Agent != "codex" || got[1].Model != "gpt-5" {
			t.Fatalf("excluded[1] = %+v, want codex/gpt-5", got[1])
		}
	})

	t.Run("retry_same_does_not_exclude_then_switch_excludes", func(t *testing.T) {
		// Failure #1 of agent_error hits retry_same(1) -> must NOT exclude.
		attempts1 := []store.Attempt{
			{Attempt: 1, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError, Agent: "claude", Model: "opus"},
		}
		if got := excludedAgentsModelsForSwitch(attempts1, policy); len(got) != 0 {
			t.Fatalf("retry_same excluded = %+v, want empty", got)
		}

		// Failure #2 of agent_error hits switch_model_or_agent -> excludes (claude, opus) once.
		attempts2 := []store.Attempt{
			{Attempt: 1, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError, Agent: "claude", Model: "opus"},
			{Attempt: 2, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindAgentError, Agent: "Claude", Model: "opus"},
		}
		got := excludedAgentsModelsForSwitch(attempts2, policy)
		if len(got) != 1 || got[0].Agent != "claude" || got[0].Model != "opus" {
			t.Fatalf("switch excluded = %+v, want [{Agent:claude Model:opus}]", got)
		}
	})

	t.Run("default_usage_limit_switch_then_retry_same", func(t *testing.T) {
		// Default usage_limit ladder: switch_model_or_agent -> retry_same(1).
		def := store.DefaultRecoveryPolicy()
		first := []store.Attempt{
			{Attempt: 1, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindUsageLimit, Agent: "claude", Model: "opus"},
		}
		if got := excludedAgentsModelsForSwitch(first, def); len(got) != 1 || got[0].Agent != "claude" || got[0].Model != "opus" {
			t.Fatalf("usage_limit #1 excluded = %+v, want claude/opus", got)
		}
		second := append(first, store.Attempt{
			Attempt: 2, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindUsageLimit, Agent: "codex", Model: "gpt-5",
		})
		if got := excludedAgentsModelsForSwitch(second, def); len(got) != 0 {
			t.Fatalf("usage_limit #2 (retry_same) excluded = %+v, want empty", got)
		}
	})
}

func TestSwitchExcludeSchedulerIntegration(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, strategy string, recPolicy *store.RecoveryPolicy, failureCat protocol.ErrorKind) (*chatServer, *fakeWorker, store.Issue) {
		t.Helper()
		cs := newChatServer(t)
		ctx := context.Background()

		fleetRouting := &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Name: "switch-pool",
					Pool: []store.RoutingEntry{
						{AccountID: "claude-sub-1", Agent: "claude", Model: "opus", Effort: "high"},
						{AccountID: "codex-sub-1", Agent: "codex", Model: "gpt-5", Effort: "medium"},
					},
					Strategy:     strategy,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		}
		raw, err := json.Marshal(fleetRouting)
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(raw)}); err != nil {
			t.Fatal(err)
		}

		acctClaude := testAgentAccount("claude-sub-1", "claude", true, nil)
		acctCodex := testAgentAccount("codex-sub-1", "codex", true, nil)
		fw := cs.connectAgentWorker(t, "w-switch", "box-switch", acctClaude, acctCodex)
		if wRow, err := cs.st.GetWorker(ctx, "w-switch"); err == nil {
			wRow.Agents = []string{"claude", "codex"}
			if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
				t.Fatal(err)
			}
		}

		proj, repo := createProjectAndRepo(t, cs.st, "SwitchProj-"+strategy+"-"+string(failureCat), true, false)
		proj.RecoveryPolicy = recPolicy
		if err := cs.st.UpdateProject(ctx, proj); err != nil {
			t.Fatal(err)
		}
		tk, err := cs.st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID,
			Kind:      store.IssueKindBug,
			Title:     "Retry with model switch",
			Status:    store.IssueStatusReady,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		if err := cs.st.CreateTask(ctx, store.Task{
			ID:      "prev-task-1",
			Agent:   "claude",
			Model:   "opus",
			Prompt:  "initial run",
			Status:  protocol.TaskStatusFailed,
			IssueID: tk.ID,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{
			IssueID:         tk.ID,
			TaskID:          "prev-task-1",
			Attempt:         1,
			Status:          store.AttemptFailed,
			FailureCategory: failureCat,
			Agent:           "claude",
			Model:           "opus",
		}); err != nil {
			t.Fatal(err)
		}
		return cs, fw, tk
	}

	t.Run("verify_switch_picks_next_pool_entry", func(t *testing.T) {
		t.Parallel()
		rec := &store.RecoveryPolicy{
			Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
				protocol.ErrKindVerify: {
					{Action: store.RecoveryActionSwitchModelOrAgent},
					{Action: store.RecoveryActionEscalateToDecisions},
				},
			},
		}
		cs, fw, _ := setup(t, store.RoutingStrategyPriorityOrder, rec, protocol.ErrKindVerify)
		ctx := context.Background()

		cs.h.SchedulePending(ctx)
		_ = fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)

		sessions, err := cs.st.ListChatSessions(ctx, 10)
		if err != nil || len(sessions) == 0 {
			t.Fatalf("expected chat session, err=%v len=%d", err, len(sessions))
		}
		got := sessions[0]
		if got.Agent != "codex" || got.AccountID != "codex-sub-1" || got.Model != "gpt-5" {
			t.Fatalf("dispatched session = (agent=%q acct=%q model=%q), want codex/codex-sub-1/gpt-5", got.Agent, got.AccountID, got.Model)
		}
	})

	t.Run("agent_error_retry_same_keeps_primary_entry", func(t *testing.T) {
		t.Parallel()
		rec := &store.RecoveryPolicy{
			Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
				protocol.ErrKindAgentError: {
					{Action: store.RecoveryActionRetrySame, MaxAttempts: 2},
					{Action: store.RecoveryActionEscalateToDecisions},
				},
			},
		}
		cs, fw, _ := setup(t, store.RoutingStrategyPriorityOrder, rec, protocol.ErrKindAgentError)
		ctx := context.Background()

		cs.h.SchedulePending(ctx)
		_ = fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)

		sessions, err := cs.st.ListChatSessions(ctx, 10)
		if err != nil || len(sessions) == 0 {
			t.Fatalf("expected chat session, err=%v len=%d", err, len(sessions))
		}
		got := sessions[0]
		if got.Agent != "claude" || got.AccountID != "claude-sub-1" || got.Model != "opus" {
			t.Fatalf("dispatched session = (agent=%q acct=%q model=%q), want claude/claude-sub-1/opus", got.Agent, got.AccountID, got.Model)
		}
	})

	t.Run("agent_error_switch_best_on_machine_picks_next_entry", func(t *testing.T) {
		t.Parallel()
		rec := &store.RecoveryPolicy{
			Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
				protocol.ErrKindAgentError: {
					{Action: store.RecoveryActionSwitchModelOrAgent},
					{Action: store.RecoveryActionEscalateToDecisions},
				},
			},
		}
		cs, fw, _ := setup(t, store.RoutingStrategyBestOnMachine, rec, protocol.ErrKindAgentError)
		ctx := context.Background()

		cs.h.SchedulePending(ctx)
		_ = fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)

		sessions, err := cs.st.ListChatSessions(ctx, 10)
		if err != nil || len(sessions) == 0 {
			t.Fatalf("expected chat session, err=%v len=%d", err, len(sessions))
		}
		got := sessions[0]
		if got.Agent != "codex" || got.AccountID != "codex-sub-1" || got.Model != "gpt-5" {
			t.Fatalf("dispatched session = (agent=%q acct=%q model=%q), want codex/codex-sub-1/gpt-5", got.Agent, got.AccountID, got.Model)
		}
	})
}

// A larger machine counts only if it is connected and can run the issue: a bigger Mac does
// not take a Linux issue that ran out of memory, nor does an offline Linux box.
func TestLargerMachineMustBeAbleToRunTheIssue(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	put := func(id, osName string, status store.WorkerStatus, ramMB uint64) {
		t.Helper()
		facts, _ := json.Marshal(protocol.MachineFacts{OSName: osName, RAMTotalMB: ramMB})
		if err := th.st.UpsertWorker(ctx, store.Worker{ID: id, Name: id, OS: osName, Status: status, FactsJSON: string(facts)}); err != nil {
			t.Fatal(err)
		}
	}
	sel := WorkerSelector{OS: "linux", MinRAMMB: 32769}
	put("w-small", "linux", store.WorkerOnline, 32768)
	put("w-mac", "darwin", store.WorkerOnline, 131072)
	put("w-big-off", "linux", store.WorkerOffline, 131072)
	if th.h.largerMachineExists(ctx, sel) {
		t.Fatal("a Mac or an offline box counted as a larger machine for a Linux issue")
	}
	put("w-big", "linux", store.WorkerOnline, 131072)
	if !th.h.largerMachineExists(ctx, sel) {
		t.Fatal("a connected larger Linux machine did not count")
	}
}
