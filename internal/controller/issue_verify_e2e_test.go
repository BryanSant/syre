package controller

import (
	"context"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestFormatVerifyRepairPromptTokenBudget(t *testing.T) {
	t.Parallel()
	var longTail []string
	for i := 0; i < 40; i++ {
		longTail = append(longTail, "pkg/auth/handler_test.go:42: expected status 200 OK but got 500 Internal Server Error on iteration")
	}
	dig := &protocol.RunDigest{
		Verify: &protocol.DigestVerify{Cmd: "go test ./pkg/auth/...", Exit: 1, Passed: 3, Failed: 2},
		Failure: &protocol.DigestFailure{
			Category: protocol.ErrKindVerify,
			Tests:    []string{"TestRotateToken", "TestReuseInvalidatesFamily"},
			Tail:     longTail,
		},
	}
	prompt := formatVerifyRepairPrompt(1, 2, dig)
	if !strings.HasPrefix(prompt, "Verification failed (attempt 1/2). Fix the failures below, then end your turn.") {
		t.Fatalf("unexpected prompt prefix: %q", prompt)
	}
	if !strings.Contains(prompt, "go test ./pkg/auth/...") {
		t.Fatalf("expected verify cmd in repair prompt: %q", prompt)
	}
	if !strings.Contains(prompt, "TestRotateToken") {
		t.Fatalf("expected failing test in repair prompt: %q", prompt)
	}
	if tok := protocol.EstimateTokens(prompt); tok > verifyRepairMaxTokens {
		t.Fatalf("repair prompt exceeded %d token cap: got %d tokens\n%s", verifyRepairMaxTokens, tok, prompt)
	}
}

// commitPipeline adds a .syre/pipeline.toml to the git repo at dir, on its checked-out
// branch.
func commitPipeline(t *testing.T, dir, pipeline string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".syre", "pipeline.toml"), []byte(pipeline), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", ".syre/pipeline.toml"}, {"commit", "-q", "-m", "pipeline"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// The issue gate runs from each repo's .syre/pipeline.toml: a failing gate step feeds
// self-repair, retries run out into failed (or awaiting_decision with
// escalate_on_blocker), release steps never run at the gate, and an agent that edits the
// pipeline is still gated by the base commit's and must go through a person's review.
func TestIssueVerifySelfRepairEndToEnd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh verify commands")
	}

	cs := newChatServer(t)
	ctx := context.Background()

	workdirRoot := t.TempDir()
	// app's gate passes once the agent creates verify_fixed.ok; its release step would
	// fail the run if the gate ran it.
	const fixStep = "test -f verify_fixed.ok # mock_fix_file"
	appOrigin := filepath.Join(t.TempDir(), "app-origin")
	initTestGitRepo(t, appOrigin, "main")
	commitPipeline(t, appOrigin, "[[step]]\nname = \"test\"\nrun = \""+fixStep+"\"\n\n[[step]]\nname = \"ship\"\nrun = \"exit 9\"\nneeds = [\"test\"]\nrelease = true\n")
	// broken's gate never passes.
	alwaysFailCmd := `printf '%s\n' '--- FAIL: TestAlwaysBroken (0.00s)' 'FAIL	example.com/app	0.01s' && exit 1`
	brokenOrigin := filepath.Join(t.TempDir(), "broken-origin")
	initTestGitRepo(t, brokenOrigin, "main")
	commitPipeline(t, brokenOrigin, "[[step]]\nname = \"test\"\nrun = '''"+alwaysFailCmd+"'''\n")

	daemon, stop := startIssueTestDaemon(t, cs, workdirRoot)
	defer stop()

	if err := cs.st.CreateProject(ctx, store.Project{Name: "VerifyE2E", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	repoByName := map[string]store.Repo{}
	for name, origin := range map[string]string{"app": appOrigin, "broken": brokenOrigin} {
		if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: name, RemoteURL: origin, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	for _, r := range repos {
		repoByName[r.Name] = r
	}
	app, broken := repoByName["app"], repoByName["broken"]

	isOpen := func(chatID string) bool {
		for _, ci := range daemon.ChatManager().Chats() {
			if ci.ChatID == chatID && ci.Open {
				return true
			}
		}
		return false
	}
	latestDigest := func(issueID string) protocol.RunDigest {
		t.Helper()
		tasks, _ := cs.st.ListTasksByIssue(ctx, issueID)
		if len(tasks) == 0 {
			t.Fatalf("no task row for issue %s", issueID)
		}
		var d protocol.RunDigest
		if err := json.Unmarshal([]byte(tasks[0].DigestJSON), &d, protocol.JSONOptions); err != nil {
			t.Fatalf("unmarshal digest: %v", err)
		}
		return d
	}
	replay := func(after string) {
		t.Helper()
		waitFor(t, 3*time.Second, "autopilot auto-off after "+after, func() bool {
			p, err := cs.st.GetProject(ctx, proj.ID)
			return err == nil && !p.Autopilot
		})
		if _, err := cs.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
			t.Fatal(err)
		}
	}

	// 1. app's gate step fails on attempt 1, the mock creates verify_fixed.ok on the
	//    repair prompt, the gate passes on attempt 2 -> review with attempt 2.
	tkRepair, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Fix flaky check",
		Status:    store.IssueStatusReady,
		Hints:     store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{
		IssueID: tkRepair.ID, RepoID: app.ID, BaseBranch: "main", TargetBranch: "feat/repair",
	}); err != nil {
		t.Fatal(err)
	}

	cs.h.SchedulePending(ctx)

	waitFor(t, 15*time.Second, "repaired issue reaches review on attempt 2", func() bool {
		cur, err := cs.st.GetIssue(ctx, tkRepair.ID)
		return err == nil && cur.Status == store.IssueStatusReview && cur.Attempt == 2
	})

	curRepair, _ := cs.st.GetIssue(ctx, tkRepair.ID)
	if curRepair.Lease != nil {
		t.Fatalf("expected lease released in review, got %+v", curRepair.Lease)
	}
	if curRepair.SyreChanged {
		t.Fatalf("a run that left .syre/ alone is flagged: %+v", curRepair)
	}
	digRepair := latestDigest(tkRepair.ID)
	if digRepair.Status != protocol.DigestStatusReview || digRepair.Attempt != 2 {
		t.Fatalf("expected review digest attempt 2, got %+v", digRepair)
	}
	if digRepair.Verify == nil || digRepair.Verify.Exit != 0 || digRepair.Verify.Cmd != fixStep || len(digRepair.SyreChanged) != 0 {
		t.Fatalf("expected the passing gate step in the digest, got %+v", digRepair)
	}
	repairRows, err := cs.st.ListAttempts(ctx, tkRepair.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(repairRows) != 2 || repairRows[0].Attempt != 1 || repairRows[1].Attempt != 2 {
		t.Fatalf("repair attempts: %+v", repairRows)
	}
	if repairRows[0].Status != store.AttemptFailed || repairRows[0].FailureCategory != protocol.ErrKindVerify ||
		repairRows[0].VerifyExit == nil || *repairRows[0].VerifyExit == 0 {
		t.Fatalf("attempt 1: %+v", repairRows[0])
	}
	if repairRows[1].Status != store.AttemptReview || repairRows[1].VerifyExit == nil || *repairRows[1].VerifyExit != 0 {
		t.Fatalf("attempt 2: %+v", repairRows[1])
	}
	// The failing turn is the default mock path (usage once). The repair turn reports its own usage.
	if repairRows[0].TokensIn != 120 || repairRows[0].TokensOut != 42 || repairRows[0].CostUSD == nil {
		t.Fatalf("attempt 1 usage: %+v", repairRows[0])
	}
	if repairRows[1].TokensIn != 120 || repairRows[1].TokensOut != 42 || repairRows[1].CostUSD == nil {
		t.Fatalf("attempt 2 usage: %+v", repairRows[1])
	}
	// The repair prompt went to the same chat session and named the failing step.
	chatsRepair, _ := cs.st.ListChatSessionsByIssue(ctx, tkRepair.ID)
	if len(chatsRepair) != 1 {
		t.Fatalf("expected 1 chat session, got %d", len(chatsRepair))
	}
	evsRepair, _ := cs.st.ListChatEvents(ctx, chatsRepair[0].ID, 0, 500)
	sawRepairPrompt := false
	for _, ce := range evsRepair {
		if ce.Kind == protocol.EventUserMessage && strings.Contains(ce.JSON, "Verification failed (attempt 1/2).") && strings.Contains(ce.JSON, "app/test") {
			sawRepairPrompt = true
			break
		}
	}
	if !sawRepairPrompt {
		t.Fatalf("expected a repair prompt naming app/test in chat history, got %d events", len(evsRepair))
	}

	// 2. broken's gate always fails with default retry_limit=2 -> retries exhausted -> failed.
	replay("tkRepair")
	tkFail, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindBug,
		Title:     "Broken gate exhausts retries",
		Status:    store.IssueStatusReady,
		Hints:     store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tkFail.ID, RepoID: broken.ID})
	cs.h.SchedulePending(ctx)

	waitFor(t, 15*time.Second, "exhausted issue reaches failed on attempt 2", func() bool {
		cur, err := cs.st.GetIssue(ctx, tkFail.ID)
		return err == nil && cur.Status == store.IssueStatusFailed && cur.Attempt == 2
	})

	curFail, _ := cs.st.GetIssue(ctx, tkFail.ID)
	if curFail.Lease != nil {
		t.Fatalf("expected lease released on failed issue")
	}
	digFail := latestDigest(tkFail.ID)
	if digFail.Attempt != 2 || digFail.Status != protocol.DigestStatusFailed {
		t.Fatalf("expected failed digest attempt 2, got %+v", digFail)
	}
	if digFail.Verify == nil || digFail.Verify.Exit != 1 || digFail.Verify.Failed != 1 || digFail.Verify.Step != "broken/test" {
		t.Fatalf("expected verify failure details, got %+v", digFail.Verify)
	}
	if digFail.Failure == nil || digFail.Failure.Category != protocol.ErrKindVerify || !slices.Contains(digFail.Failure.Tests, "TestAlwaysBroken") {
		t.Fatalf("expected verify failure category + TestAlwaysBroken, got %+v", digFail.Failure)
	}
	chatsFail, _ := cs.st.ListChatSessionsByIssue(ctx, tkFail.ID)
	waitFor(t, 5*time.Second, "failed issue chat closed on daemon", func() bool {
		return len(chatsFail) > 0 && !isOpen(chatsFail[0].ID)
	})

	// 3. The agent rewrites app's pipeline to pass anything. The gate still runs the base
	//    commit's step and fails, self-repair fixes the code, and the issue reaches
	//    review flagged: syre_changed on the digest and the issue, and a comment.
	replay("tkFail")
	tkWeak, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindChore,
		Title:     "Relax the checks mock_weaken_gate",
		Status:    store.IssueStatusReady,
		Hints:     store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tkWeak.ID, RepoID: app.ID, BaseBranch: "main", TargetBranch: "feat/weak"})
	cs.h.SchedulePending(ctx)

	waitFor(t, 15*time.Second, "weakening issue reaches review on attempt 2", func() bool {
		cur, err := cs.st.GetIssue(ctx, tkWeak.ID)
		return err == nil && cur.Status == store.IssueStatusReview && cur.Attempt == 2
	})
	curWeak, _ := cs.st.GetIssue(ctx, tkWeak.ID)
	if !curWeak.SyreChanged {
		t.Fatalf("issue not flagged for a .syre/ change: %+v", curWeak)
	}
	weakRows, _ := cs.st.ListAttempts(ctx, tkWeak.ID, "")
	if len(weakRows) != 2 || weakRows[0].FailureCategory != protocol.ErrKindVerify || weakRows[0].VerifyCmd != fixStep {
		t.Fatalf("the edited pipeline let attempt 1 through: %+v", weakRows)
	}
	digWeak := latestDigest(tkWeak.ID)
	if !slices.Equal(digWeak.SyreChanged, []string{"app"}) || digWeak.Verify == nil || digWeak.Verify.Cmd != fixStep {
		t.Fatalf("weakening digest = %+v", digWeak)
	}
	comments, _ := cs.st.ListIssueComments(ctx, tkWeak.ID)
	flagged := false
	for _, c := range comments {
		if c.Author == "syre" && strings.Contains(c.Body, "changed .syre/ in app") {
			flagged = true
		}
	}
	if !flagged {
		t.Fatalf("no .syre/ comment on the issue: %+v", comments)
	}

	// 4. broken's gate with autonomy.escalate_on_blocker=true -> awaiting_decision.
	replay("tkWeak")
	escalate := true
	tkEsc, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindBug,
		Title:     "Broken gate escalates to awaiting_decision",
		Status:    store.IssueStatusReady,
		Autonomy:  store.AutonomyPolicy{EscalateOnBlocker: &escalate},
		Hints:     store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tkEsc.ID, RepoID: broken.ID})
	cs.h.SchedulePending(ctx)

	waitFor(t, 15*time.Second, "escalated issue reaches awaiting_decision on attempt 2", func() bool {
		cur, err := cs.st.GetIssue(ctx, tkEsc.ID)
		return err == nil && cur.Status == store.IssueStatusAwaitingDecision && cur.Attempt == 2
	})

	curEsc, _ := cs.st.GetIssue(ctx, tkEsc.ID)
	if curEsc.Lease != nil {
		t.Fatalf("expected lease released on escalated awaiting_decision issue")
	}
	digEsc := latestDigest(tkEsc.ID)
	if digEsc.Attempt != 2 || digEsc.Verify == nil || digEsc.Verify.Exit != 1 || digEsc.Failure == nil || digEsc.Failure.Category != protocol.ErrKindVerify {
		t.Fatalf("unexpected escalated digest: %+v", digEsc)
	}
	chatsEsc, _ := cs.st.ListChatSessionsByIssue(ctx, tkEsc.ID)
	if len(chatsEsc) == 0 || !isOpen(chatsEsc[0].ID) {
		t.Fatalf("expected escalated issue chat to remain open for operator follow-up")
	}
}
