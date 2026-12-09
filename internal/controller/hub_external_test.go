package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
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
	report := func(id string, status protocol.ChatStatus, activity protocol.ObservedActivity) protocol.TaskStatus {
		t.Helper()
		th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
			ExternalID: id, Agent: "agy", Cwd: "/w", Status: status, Source: protocol.ObservedSourceTranscript, Activity: activity,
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
	if _, err := th.h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCompleted, "session ended before reconnect", "", nil, cause.Worker); err != nil {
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
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "working", Source: protocol.ObservedSourceTranscript,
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
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "working", Source: protocol.ObservedSourceTranscript,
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
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "done", Source: protocol.ObservedSourceTranscript,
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
		ExternalID: "sess-adopted", Agent: "agy", Cwd: "/w", Status: "working", Source: protocol.ObservedSourceTranscript,
		Title: "Original observed title",
	})
	orig, err := th.st.GetExternalTask(ctx, "w-obs", "sess-adopted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := th.h.setTaskStatus(ctx, orig.ID, protocol.TaskStatusCompleted, "adopted into chat", "", nil, cause.Worker); err != nil {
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
		ExternalID: "sess-adopted", Agent: "agy", Cwd: "/w", Status: "working", Source: protocol.ObservedSourceTranscript,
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
		ExternalID: "sess-fresh", Agent: "agy", Cwd: "/w", Status: "working", Source: protocol.ObservedSourceTranscript,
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
		ExternalID: "sess-adopted", Agent: "agy", Cwd: "/w", Status: "working", Source: protocol.ObservedSourceTranscript,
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
func TestObservedReadySession(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")

	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "agy-ready", Agent: "agy", Cwd: "/w", Status: protocol.ChatStatusReady, Source: protocol.ObservedSourceTranscript,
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
		ExternalID: "agy-ready", Agent: "agy", Cwd: "/w", Status: protocol.ChatStatusDone, Source: protocol.ObservedSourceTranscript,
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

// TestObservedSessionClearResetsTitleAndMetadata verifies that /clear on an external TUI
// session resets the task's title, summary, and dirty files so the previous conversation's
// title does not linger on the clean "New session" row.
func TestObservedSessionClearResetsTitleAndMetadata(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")

	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID:   "agy-1",
		Agent:        "agy",
		Cwd:          "/w",
		Status:       protocol.ChatStatusWorking,
		Title:        "Fixing Sub-Agent Chat Flicker",
		Summary:      "Editing transcript.tsx",
		ChangedFiles: []string{"web/src/a.tsx"},
		Source:       protocol.ObservedSourceTranscript,
	})
	task, err := th.st.GetExternalTask(ctx, "w-obs", "agy-1")
	if err != nil {
		t.Fatal(err)
	}
	if task.Title != "Fixing Sub-Agent Chat Flicker" || task.Status != protocol.TaskStatusRunning || task.GitSummaryJSON == "" {
		t.Fatalf("before /clear: %+v", task)
	}

	// /clear in the same TUI process: same ExternalID, Reset=true, Status=ready, empty Title.
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "agy-1",
		Agent:      "agy",
		Cwd:        "/w",
		Status:     protocol.ChatStatusReady,
		Reset:      true,
		Activity:   protocol.ActivityNew,
		Source:     protocol.ObservedSourceTranscript,
	})
	cleared, err := th.st.GetExternalTask(ctx, "w-obs", "agy-1")
	if err != nil {
		t.Fatal(err)
	}
	if cleared.ID != task.ID {
		t.Fatalf("row id changed across /clear: %q -> %q", task.ID, cleared.ID)
	}
	if cleared.Status != protocol.TaskStatusIdle || cleared.Title != "" || cleared.Summary != "" || cleared.GitSummaryJSON != "" {
		t.Fatalf("after /clear: status=%q title=%q summary=%q git=%q", cleared.Status, cleared.Title, cleared.Summary, cleared.GitSummaryJSON)
	}
	act, ok := th.h.sessionActivity("task:" + cleared.ID)
	if !ok || act.State != protocol.ActivityDone || act.Label != protocol.ActivityReadyLabel {
		t.Fatalf("after /clear activity = %+v (ok=%v), want done/Ready", act, ok)
	}
}

// A row reports ready on every report until its first prompt: those reports keep the
// row's start (and leave it no title of an earlier conversation), and only a switch to
// another conversation starts it again.
func TestObservedReadyReportsKeepTheRowsStart(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")
	report := func(p protocol.ExternalSessionPayload) store.Task {
		t.Helper()
		p.ExternalID, p.Agent, p.Cwd, p.Source = "agy-1", "agy", "/w", protocol.ObservedSourceTranscript
		th.h.handleExternalSession(ctx, "w-obs", p)
		task, err := th.st.GetExternalTask(ctx, "w-obs", "agy-1")
		if err != nil {
			t.Fatal(err)
		}
		if task.StartedAt == nil {
			t.Fatalf("no start: %+v", task)
		}
		return task
	}
	first := report(protocol.ExternalSessionPayload{Status: protocol.ChatStatusReady})
	again := report(protocol.ExternalSessionPayload{Status: protocol.ChatStatusReady, Model: "gemini-4-neon"})
	if !again.StartedAt.Equal(*first.StartedAt) {
		t.Fatalf("a second ready report moved the start: %v -> %v", first.StartedAt, again.StartedAt)
	}
	worked := report(protocol.ExternalSessionPayload{Status: protocol.ChatStatusWorking, Title: "Fix the flicker", Activity: protocol.ActivityNew})
	if worked.Title != "Fix the flicker" || !worked.StartedAt.Equal(*first.StartedAt) {
		t.Fatalf("the first prompt: %+v", worked)
	}
	cleared := report(protocol.ExternalSessionPayload{Status: protocol.ChatStatusReady, Reset: true, Activity: protocol.ActivityNew})
	if cleared.Title != "" || !cleared.StartedAt.After(*first.StartedAt) {
		t.Fatalf("after /clear: title %q start %v (was %v); want no title, a later start", cleared.Title, cleared.StartedAt, first.StartedAt)
	}
	idle := report(protocol.ExternalSessionPayload{Status: protocol.ChatStatusReady})
	if !idle.StartedAt.Equal(*cleared.StartedAt) {
		t.Fatalf("a ready report after /clear moved the start: %v -> %v", cleared.StartedAt, idle.StartedAt)
	}
}

func TestConversationChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		p    protocol.ExternalSessionPayload
		want store.ConversationChange
	}{
		{protocol.ExternalSessionPayload{Status: protocol.ChatStatusWorking}, store.ConversationSame},
		{protocol.ExternalSessionPayload{Status: protocol.ChatStatusIdle}, store.ConversationSame},
		{protocol.ExternalSessionPayload{Status: protocol.ChatStatusReady}, store.ConversationUnused},
		{protocol.ExternalSessionPayload{Status: protocol.ChatStatusReady, Reset: true}, store.ConversationSwitched},
		{protocol.ExternalSessionPayload{Status: protocol.ChatStatusWorking, Reset: true}, store.ConversationSwitched},
	} {
		if got := conversationChange(tc.p); got != tc.want {
			t.Errorf("conversationChange(status %q, reset %v) = %q, want %q", tc.p.Status, tc.p.Reset, got, tc.want)
		}
	}
}

// An observed session whose conversation went on in another row (claude moved it to a
// background session) links to that row's task; a report without it clears the link.
func TestObservedSessionContinuedIn(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")
	report := func(id, continuedIn string) store.Task {
		t.Helper()
		th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
			ExternalID: id, Agent: "claude", Cwd: "/w", Status: "idle", Source: protocol.ObservedSourceTranscript,
			ContinuedIn: continuedIn,
		})
		task, err := th.st.GetExternalTask(ctx, "w-obs", id)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	if got := report("old", "new").ContinuedInTaskID; got != "" {
		t.Fatalf("linked to a row the hub doesn't have: %q", got)
	}
	next := report("new", "")
	if got := report("old", "new").ContinuedInTaskID; got != next.ID {
		t.Fatalf("continued in %q, want %q", got, next.ID)
	}
	if got := report("old", "").ContinuedInTaskID; got != "" {
		t.Fatalf("the link stayed: %q", got)
	}
}
