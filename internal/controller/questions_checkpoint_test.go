package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/store"
)

func initControllerCheckpointRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "Test User")
	run("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("before-decision\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "initial commit")
	return dir
}

func TestQuestionDecisionCheckpointCaptureAndRevert(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	ctx := context.Background()

	repoDir := initControllerCheckpointRepo(t)
	headBefore, err := gitutil.CurrentSHA(ctx, repoDir)
	if err != nil || headBefore == "" {
		t.Fatalf("CurrentSHA: %q err=%v", headBefore, err)
	}

	// Enable full_autopilot (recommendation-first) so auto-decision commits immediately.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyFullAutopilot,
		"answer_source":  QuestionAnswerSourceRecommendation,
	}); code != 200 {
		t.Fatalf("put full_autopilot: %d %s", code, raw)
	}

	chat := cs.createChat(t, map[string]any{
		"worker_id":  "worker-q",
		"agent":      "mock",
		"account_id": acct,
		"cwd":        repoDir,
	})
	cs.send(t, chat, "ASK_USER")
	cs.waitReply(t, chat.ID, "Syre auto-answered with your recommendation", `"Yes"`)

	q := cs.waitQuestion(t, chat.ID, "auto-answered with checkpoint", func(x store.Question) bool {
		return x.Status == store.QuestionAnswered && x.Answer != nil && x.Answer.DeliveredAt != nil
	})
	wantRef := gitutil.DecisionCheckpointRefPrefix + q.SID
	if q.CheckpointRef != wantRef {
		t.Fatalf("CheckpointRef = %q, want %q", q.CheckpointRef, wantRef)
	}
	if q.CheckpointSHA != headBefore {
		t.Fatalf("CheckpointSHA = %q, want %q", q.CheckpointSHA, headBefore)
	}
	if q.CheckpointWorkdir != repoDir {
		t.Fatalf("CheckpointWorkdir = %q, want %q", q.CheckpointWorkdir, repoDir)
	}
	waitFor(t, 5*time.Second, "chat idle after auto-decision", func() bool {
		return chatIdle(mustSession(t, cs.st, chat.ID).Status)
	})

	// Verify GET /api/questions/{id} exposes checkpoint_ref and checkpoint_sha.
	code, raw := cs.api(t, http.MethodGet, "/api/questions/"+q.SID, nil)
	if code != 200 {
		t.Fatalf("GET question: %d %s", code, raw)
	}
	var view QuestionView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	if view.CheckpointRef != wantRef || view.CheckpointSHA != headBefore {
		t.Fatalf("QuestionView checkpoint mismatch: ref=%q sha=%q", view.CheckpointRef, view.CheckpointSHA)
	}

	// Simulate post-decision changes made by the agent after the auto-decision.
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("after-auto-decision\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "unwanted.txt"), []byte("should be cleaned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", repoDir, "add", "app.txt")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	cmd = exec.Command("git", "-C", repoDir, "commit", "-m", "post-decision work")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}

	// Revert to checkpoint and re-run with option_2 ("No").
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/revert", map[string]any{
		"option_id": "option_2",
	})
	if code != 200 {
		t.Fatalf("POST revert: %d %s", code, raw)
	}
	var reverted QuestionView
	if err := json.Unmarshal(raw, &reverted); err != nil {
		t.Fatal(err)
	}
	if reverted.Answer == nil || reverted.Answer.OptionID != "option_2" || !reverted.Answer.Reverted || !reverted.Answer.Correction {
		t.Fatalf("unexpected reverted answer: %+v", reverted.Answer)
	}
	if reverted.Delegation == nil || reverted.Delegation.State != store.DelegationOverridden {
		t.Fatalf("expected overridden delegation state, got %+v", reverted.Delegation)
	}

	// Checkout must be back at pre-decision HEAD with pre-decision file content.
	headAfter, _ := gitutil.CurrentSHA(ctx, repoDir)
	if headAfter != headBefore {
		t.Fatalf("HEAD after revert = %q, want %q", headAfter, headBefore)
	}
	gotApp, err := os.ReadFile(filepath.Join(repoDir, "app.txt"))
	if err != nil || string(gotApp) != "before-decision\n" {
		t.Fatalf("app.txt after revert = %q err=%v", string(gotApp), err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "unwanted.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected unwanted.txt to be cleaned on revert, err=%v", err)
	}

	// Chat session must resume with a fresh turn containing the revert + new answer note.
	cs.waitReply(t, chat.ID, "Checkout reverted to pre-decision checkpoint", `"No, keep the strict exit criteria"`)

	// A second revert (a double click, a stale card) does not reset the checkout under the
	// work done since the first.
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("after-revert-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/revert", map[string]any{"option_id": "option_1"}); code != http.StatusConflict {
		t.Fatalf("second revert: %d %s", code, raw)
	}
	if got, _ := os.ReadFile(filepath.Join(repoDir, "app.txt")); string(got) != "after-revert-work\n" {
		t.Fatalf("app.txt after a second revert = %q", got)
	}

	// Fleet events (Actions) must record the revert.
	events, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{ChatID: chat.ID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	foundRevertEvent := false
	for _, ev := range events {
		if ev.Kind == store.EventKindQuestion && ev.Action == "reverted" && strings.Contains(ev.Summary, q.SID) {
			foundRevertEvent = true
			break
		}
	}
	if !foundRevertEvent {
		t.Fatalf("expected reverted fleet event in Actions timeline, got %+v", events)
	}
}

func TestQuestionDecisionCheckpointGraceWindowAndRollForward(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	ctx := context.Background()

	repoDir := initControllerCheckpointRepo(t)
	headBefore, _ := gitutil.CurrentSHA(ctx, repoDir)

	// Level 1 (auto_override) with 1s grace window captures checkpoint on commit.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           store.QuestionAutonomyAutoOverride,
		"answer_source":            QuestionAnswerSourceRecommendation,
		"delegation_grace_seconds": 1,
	}); code != 200 {
		t.Fatalf("put auto_override: %d %s", code, raw)
	}

	chat := cs.createChat(t, map[string]any{
		"worker_id":  "worker-q",
		"agent":      "mock",
		"account_id": acct,
		"cwd":        repoDir,
	})
	cs.send(t, chat, "ASK_USER")
	cs.waitReply(t, chat.ID, "Syre auto-answered with your recommendation", `"Yes"`)

	q := cs.waitQuestion(t, chat.ID, "auto_override committed with checkpoint", func(x store.Question) bool {
		return x.Status == store.QuestionAnswered && x.Answer != nil && x.Answer.DeliveredAt != nil
	})
	if q.CheckpointRef != gitutil.DecisionCheckpointRefPrefix+q.SID || q.CheckpointSHA != headBefore {
		t.Fatalf("expected checkpoint after auto_override commit, got ref=%q sha=%q", q.CheckpointRef, q.CheckpointSHA)
	}
	waitFor(t, 5*time.Second, "chat idle", func() bool {
		return chatIdle(mustSession(t, cs.st, chat.ID).Status)
	})

	// Modify file post-decision, then use default POST /answer (roll-forward).
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("keep-this-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/answer", map[string]any{
		"option_id": "option_2",
	})
	if code != 200 {
		t.Fatalf("POST roll-forward answer: %d %s", code, raw)
	}
	// Roll-forward must NOT revert the working tree.
	gotApp, _ := os.ReadFile(filepath.Join(repoDir, "app.txt"))
	if string(gotApp) != "keep-this-work\n" {
		t.Fatalf("roll-forward override should preserve checkout, got %q", string(gotApp))
	}
	cs.waitReply(t, chat.ID, "Correction to your question", `"No, keep the strict exit criteria"`)
}
