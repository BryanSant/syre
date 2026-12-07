package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// An observed session that ended by its own report stays ended when its worker reports
// it again without new work (a restarted syred reading its old records, SYR-78NFF); new
// work brings it back. One the hub ended itself (its worker reconnected) comes back
// whenever the worker still reports it open.
func TestObservedSessionStaysDoneWithoutNewActivity(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")
	report := func(id string, status protocol.ChatStatus, activity string) string {
		t.Helper()
		th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
			ExternalID: id, Agent: "agy", Cwd: "/w", Status: status, Source: "transcript", Activity: activity,
		})
		task, err := th.st.GetExternalTask(ctx, "w-obs", id)
		if err != nil {
			t.Fatal(err)
		}
		return task.Status
	}

	report("a", "idle", protocol.ActivityNone)
	if got := report("a", "done", protocol.ActivityNone); got != protocol.TaskStatusCompleted {
		t.Fatalf("done: %s", got)
	}
	if got := report("a", "idle", protocol.ActivityNone); got != protocol.TaskStatusCompleted {
		t.Fatalf("an ended session was reopened without new work: %s", got)
	}
	if got := report("a", "working", protocol.ActivityNew); got != protocol.TaskStatusRunning {
		t.Fatalf("a new prompt did not reopen it: %s", got)
	}

	// Ended by the hub (the worker's hello ends every open observed session): the
	// worker's report that it is still open brings it back.
	report("b", "idle", protocol.ActivityNone)
	task, _ := th.st.GetExternalTask(ctx, "w-obs", "b")
	if _, err := th.h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCompleted, "session ended before reconnect", "", nil, causeWorker); err != nil {
		t.Fatal(err)
	}
	if got := report("b", "idle", protocol.ActivityNone); got != protocol.TaskStatusIdle {
		t.Fatalf("a still open session stayed ended after a reconnect: %s", got)
	}
}

func TestObservedSessionTitleRetitleAndPush(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")

	rec := &pushRecorder{}
	th.h.push.send = rec.send
	p256, auth := fakeBrowserKeys(t)
	if err := th.st.UpsertPushSubscription(ctx, store.PushSubscription{
		Endpoint: "https://push.example/dev", P256DH: p256, Auth: auth,
	}); err != nil {
		t.Fatal(err)
	}

	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "working", Source: "transcript",
		Title: "Run the demo unit tests",
	})
	task, err := th.st.GetExternalTask(ctx, "w-obs", "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	if task.Title != "Run the demo unit tests" || task.Summary != "" {
		t.Fatalf("initial task: title=%q summary=%q", task.Title, task.Summary)
	}

	// Retitling updates Task.Title live without touching Summary.
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "working", Source: "transcript",
		Title: "Fix the failing demo tests",
	})
	task, err = th.st.GetExternalTask(ctx, "w-obs", "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	if task.Title != "Fix the failing demo tests" || task.Summary != "" {
		t.Fatalf("retitled task: title=%q summary=%q", task.Title, task.Summary)
	}

	// Completing the observed session pushes with the session's title.
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "done", Source: "transcript",
		Title: "Fix the failing demo tests",
	})
	deadline := time.Now().Add(2 * time.Second)
	for len(rec.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rec.all()
	if len(got) != 1 || got[0]["title"] != "Fix the failing demo tests is done" {
		t.Fatalf("push notifications = %+v", got)
	}
}

// After a syred restart wipes its in-memory ManagedSet, the transcript observer can
// re-report an agent session already owned by a non-released managed chat (even if the
// chat is failed after the disconnect). The hub must ignore those reports so Live work
// never shows a duplicate spinning observed row alongside the managed chat. Once the
// chat is released, observer reports resume normally.
func TestObservedSessionIgnoredWhenOwnedByManagedChat(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")

	// 1. An observed task existed before adoption and was completed on adopt.
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "sess-adopted", Agent: "agy", Cwd: "/w", Status: "working", Source: "transcript",
		Title: "Original observed title",
	})
	orig, err := th.st.GetExternalTask(ctx, "w-obs", "sess-adopted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := th.h.setTaskStatus(ctx, orig.ID, protocol.TaskStatusCompleted, "adopted into chat", "", nil, causeWorker); err != nil {
		t.Fatal(err)
	}

	// 2. Managed chat owns sess-adopted and is now failed (simulating a syred restart mid-turn).
	chat := store.ChatSession{
		ID:             "chat-adopted-1",
		Title:          "Adopted chat",
		Backend:        store.ChatBackendAgent,
		WorkerID:       "w-obs",
		Agent:          "agy",
		AgentSessionID: "sess-adopted",
		Status:         protocol.ChatStatusFailed,
	}
	if err := th.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}

	// 3. Restarted syred's observer reports new activity on sess-adopted: must be ignored.
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "sess-adopted", Agent: "agy", Cwd: "/w", Status: "working", Source: "transcript",
		Activity: protocol.ActivityNew,
	})
	got, err := th.st.GetExternalTask(ctx, "w-obs", "sess-adopted")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != protocol.TaskStatusCompleted {
		t.Fatalf("adopted observed task was reopened while owned by managed chat: status=%s", got.Status)
	}

	// 4. A brand-new managed chat (never previously observed) must not spawn an external task either.
	chat2 := store.ChatSession{
		ID:             "chat-managed-2",
		Title:          "Fresh managed chat",
		Backend:        store.ChatBackendAgent,
		WorkerID:       "w-obs",
		Agent:          "agy",
		AgentSessionID: "sess-fresh",
		Status:         protocol.ChatStatusWorking,
	}
	if err := th.st.CreateChatSession(ctx, chat2); err != nil {
		t.Fatal(err)
	}
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "sess-fresh", Agent: "agy", Cwd: "/w", Status: "working", Source: "transcript",
		Activity: protocol.ActivityNew,
	})
	if _, err := th.st.GetExternalTask(ctx, "w-obs", "sess-fresh"); err == nil {
		t.Fatalf("expected no external task for session owned by managed chat")
	}

	// 5. Once the chat is released, observer reports for sess-adopted are accepted again.
	chat.Status = protocol.ChatStatusReleased
	if err := th.st.UpdateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "sess-adopted", Agent: "agy", Cwd: "/w", Status: "working", Source: "transcript",
		Activity: protocol.ActivityNew,
	})
	got, err = th.st.GetExternalTask(ctx, "w-obs", "sess-adopted")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != protocol.TaskStatusRunning {
		t.Fatalf("released chat's session should be observable again, got status=%s", got.Status)
	}
}

func TestExternalSubagentFoldingAndParentLinks(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	if err := th.st.UpsertWorker(ctx, store.Worker{ID: "w-boca", Name: "bocabox", Status: "online"}); err != nil {
		t.Fatal(err)
	}

	// 1. Parent transcript-backed claude session.
	th.h.handleExternalSession(ctx, "w-boca", protocol.ExternalSessionPayload{
		ExternalID:    "parent-claude",
		Agent:         "claude",
		Cwd:           "/srv/app",
		Title:         "Maven Central 429 Google fallback",
		Status:        "working",
		Source:        "transcript",
		HasTranscript: true,
	})
	parent, err := th.st.GetExternalTask(ctx, "w-boca", "parent-claude")
	if err != nil {
		t.Fatalf("parent task missing: %v", err)
	}

	// 2. Transcript-less child (claude -p via hook) folds into parent's Subagents; no standalone task created.
	th.h.handleExternalSession(ctx, "w-boca", protocol.ExternalSessionPayload{
		ExternalID:       "child-claude-p",
		ParentExternalID: "parent-claude",
		Agent:            "claude",
		Cwd:              "/srv/app",
		Status:           "working",
		Tool:             "Bash",
		Summary:          "Bash: jt.sh",
		Source:           "hook",
		Event:            "PreToolUse",
		HasTranscript:    false,
	})
	if _, err := th.st.GetExternalTask(ctx, "w-boca", "child-claude-p"); err == nil {
		t.Fatalf("expected no standalone task for transcript-less child session")
	}
	act, ok := th.h.sessionActivity("task:" + parent.ID)
	// The folded child is an agent job on the parent's activity.
	if !ok || len(act.Jobs) != 1 || act.Jobs[0].ID != "ext:child-claude-p" || act.Jobs[0].Kind != protocol.JobAgent ||
		act.Jobs[0].State != protocol.JobWorking || act.Jobs[0].Label != "Bash: jt.sh" {
		t.Fatalf("expected 1 folded agent job on parent activity, got ok=%v jobs=%+v", ok, act.Jobs)
	}
	// A worker's jobs report for the parent keeps the folded job beside its own.
	if got := withFoldedJobs([]protocol.BackgroundJob{{ID: "call-1", Kind: protocol.JobShell}}, act.Jobs); len(got) != 2 || got[1].ID != "ext:child-claude-p" {
		t.Fatalf("worker jobs report dropped the folded job: %+v", got)
	}

	// 3. Parent status update preserves folded sub-agent jobs (keepDetail).
	th.h.handleExternalSession(ctx, "w-boca", protocol.ExternalSessionPayload{
		ExternalID:    "parent-claude",
		Agent:         "claude",
		Cwd:           "/srv/app",
		Status:        "working",
		Tool:          "Read",
		Source:        "transcript",
		HasTranscript: true,
	})
	act, _ = th.h.sessionActivity("task:" + parent.ID)
	if len(act.Jobs) != 1 || act.Jobs[0].ID != "ext:child-claude-p" {
		t.Fatalf("expected parent status update to preserve the folded job, got %+v", act.Jobs)
	}

	// 4. Child finishes (idle/done) -> removed from parent's Jobs.
	th.h.handleExternalSession(ctx, "w-boca", protocol.ExternalSessionPayload{
		ExternalID:       "child-claude-p",
		ParentExternalID: "parent-claude",
		Agent:            "claude",
		Cwd:              "/srv/app",
		Status:           "done",
		Source:           "hook",
		HasTranscript:    false,
	})
	act, _ = th.h.sessionActivity("task:" + parent.ID)
	if len(act.Jobs) != 0 {
		t.Fatalf("expected the folded job to be removed on done, got %+v", act.Jobs)
	}

	// 5. Transcript-backed cross-agent child (grok under claude) creates a real task linked via ParentTaskID.
	th.h.handleExternalSession(ctx, "w-boca", protocol.ExternalSessionPayload{
		ExternalID:       "child-grok",
		ParentExternalID: "parent-claude",
		Agent:            "grok",
		Cwd:              "/srv/app",
		Title:            "Audit fallback mirrors",
		Status:           "working",
		Source:           "transcript",
		HasTranscript:    true,
	})
	child, err := th.st.GetExternalTask(ctx, "w-boca", "child-grok")
	if err != nil {
		t.Fatalf("expected real task for transcript-backed child: %v", err)
	}
	if child.ParentTaskID != parent.ID || child.Agent != "grok" {
		t.Fatalf("expected child.ParentTaskID=%s agent=grok, got parent=%q agent=%q", parent.ID, child.ParentTaskID, child.Agent)
	}
}

// An observed session that has not taken a prompt (an agent CLI just started, or a new
// conversation after /clear) reports ready: an idle task whose activity says Ready. When
// it ends unused, its completion is not pushed; one that did work is.
func TestObservedReadySession(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")

	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "agy-ready", Agent: "agy", Cwd: "/w", Status: protocol.ChatStatusReady, Source: "transcript",
	})
	task, err := th.st.GetExternalTask(ctx, "w-obs", "agy-ready")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != protocol.TaskStatusIdle {
		t.Fatalf("ready observed task status = %q, want idle", task.Status)
	}
	act, ok := th.h.sessionActivity("task:" + task.ID)
	if !ok || act.State != protocol.ActivityDone || act.Label != protocol.ActivityReadyLabel || act.Settlement != "" {
		t.Fatalf("ready observed activity = %+v (ok=%v), want done, Ready, no settlement", act, ok)
	}

	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "agy-ready", Agent: "agy", Cwd: "/w", Status: protocol.ChatStatusDone, Source: "transcript",
	})
	ended, err := th.st.GetExternalTask(ctx, "w-obs", "agy-ready")
	if err != nil {
		t.Fatal(err)
	}
	if ended.Status != protocol.TaskStatusCompleted {
		t.Fatalf("ended observed task status = %q, want completed", ended.Status)
	}
	if m, ok := taskTransitionPush(ended, protocol.TaskStatusIdle); ok {
		t.Fatalf("an unused observed session's end is pushed: %+v", m)
	}
	worked := ended
	worked.Title = "Fix the flaky test"
	if m, ok := taskTransitionPush(worked, protocol.TaskStatusIdle); !ok || m.Category != PushCompleted {
		t.Fatalf("a used observed session's end = %+v (ok=%v), want a completed push", m, ok)
	}
}
