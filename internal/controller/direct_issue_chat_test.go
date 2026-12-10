package controller

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// An agent chat the user starts on an issue is one direct session on it for the life of
// the chat (direct_issue.go): the issue runs from the chat's creation until the chat is
// stopped, deleted, its task canceled or its machine removed, whatever its turns do.

type directChatHarness struct {
	cs    *chatServer
	fw    *fakeWorker
	b     *fakeWorker
	proj  store.Project
	repos []store.Repo
}

func newDirectChatHarness(t *testing.T) *directChatHarness {
	t.Helper()
	return newDirectChatHarnessAt(t, filepath.Join(t.TempDir(), "hub.db"))
}

func newDirectChatHarnessAt(t *testing.T, dbPath string) *directChatHarness {
	t.Helper()
	cs := newChatServerAt(t, dbPath)
	fw := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	proj, repos := newTaskProject(t, cs.st)
	return &directChatHarness{cs: cs, fw: fw, b: cs.dialBrowser(t), proj: proj, repos: repos}
}

// start creates the chat from the New session dialog: on a new task when title is set,
// else on issueID.
func (d *directChatHarness) start(t *testing.T, title, issueID string) store.ChatSession {
	t.Helper()
	body := map[string]any{
		"worker_id":    "w1",
		"agent":        "claude",
		"account_id":   "claude",
		"project_id":   d.proj.ID,
		"repo_id":      d.repos[0].ID,
		"branch":       "feat/direct-chat",
		"use_checkout": true,
	}
	if title != "" {
		body["new_task"] = map[string]any{"title": title, "repo_ids": []string{d.repos[0].ID}}
	} else {
		body["issue_id"] = issueID
	}
	chat := d.cs.createChat(t, body)
	if chat.IssueID == "" || chat.TaskID == "" {
		t.Fatalf("chat on an issue: issue %q task %q, want both", chat.IssueID, chat.TaskID)
	}
	return chat
}

// turn sends a prompt into the chat and returns the turn the worker was given.
func (d *directChatHarness) turn(t *testing.T, chat store.ChatSession, text string) string {
	t.Helper()
	d.b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: text})
	d.fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	p, err := protocol.DecodePayload[protocol.AgentChatPrompt](d.fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return p.TurnID
}

// endTurn reports the turn's end from the worker, with the digest syred attaches to an
// issue chat's turn (git lines name the changes).
func (d *directChatHarness) endTurn(t *testing.T, chat store.ChatSession, turn string, stopReason protocol.StopReason, git map[string]string) {
	t.Helper()
	dig := &protocol.RunDigest{Status: protocol.DigestStatusCompleted, Agent: "claude", Git: git}
	d.fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, TurnID: turn, Kind: protocol.EventTurnEnd, StopReason: stopReason, Digest: dig})
}

// failTurn reports a turn that failed with an error: the chat stays open and usable.
func (d *directChatHarness) failTurn(t *testing.T, chat store.ChatSession, turn string) {
	t.Helper()
	d.fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, TurnID: turn, Kind: protocol.EventError,
		Error: &protocol.AgentChatError{Kind: protocol.ErrKindExit, Message: "the agent exited", Retryable: true}})
}

// fullTurn runs one turn to its end and waits for the session to be idle again.
func (d *directChatHarness) fullTurn(t *testing.T, chat store.ChatSession, git map[string]string) {
	t.Helper()
	turn := d.turn(t, chat, "go")
	d.waitTask(t, d.taskOf(t, chat), protocol.TaskStatusRunning)
	d.endTurn(t, chat, turn, "end_turn", git)
	d.waitTask(t, d.taskOf(t, chat), protocol.TaskStatusIdle)
}

// taskOf is the task backing the chat's current session.
func (d *directChatHarness) taskOf(t *testing.T, chat store.ChatSession) string {
	t.Helper()
	return mustSession(t, d.cs.st, chat.ID).TaskID
}

func (d *directChatHarness) stop(t *testing.T, chat store.ChatSession) {
	t.Helper()
	if code, raw := d.cs.api(t, http.MethodPost, "/api/chats/"+chat.ID+"/stop", map[string]any{"grace_s": 1}); code != http.StatusOK {
		t.Fatalf("stop chat: %d %s", code, raw)
	}
}

// waitNotice waits for the chat's transcript to carry a notice line containing want
// (the session's end writes one).
func (d *directChatHarness) waitNotice(t *testing.T, chat store.ChatSession, want string) {
	t.Helper()
	waitFor(t, 5*time.Second, "a notice "+want, func() bool {
		evs, err := d.cs.st.ListChatEvents(context.Background(), chat.ID, 0, 1000)
		if err != nil {
			return false
		}
		for _, ev := range evs {
			if ev.Kind == protocol.EventNotice && strings.Contains(ev.JSON, want) {
				return true
			}
		}
		return false
	})
}

func (d *directChatHarness) waitIssue(t *testing.T, id string, want store.IssueStatus) store.Issue {
	t.Helper()
	var tk store.Issue
	waitFor(t, 5*time.Second, "issue to be "+string(want), func() bool {
		got, err := d.cs.st.GetIssue(context.Background(), id)
		tk = got
		return err == nil && got.Status == want
	})
	return tk
}

func (d *directChatHarness) waitTask(t *testing.T, id string, want protocol.TaskStatus) store.Task {
	t.Helper()
	var task store.Task
	waitFor(t, 5*time.Second, "task to be "+string(want), func() bool {
		got, err := d.cs.st.GetTask(context.Background(), id)
		task = got
		return err == nil && got.Status == want
	})
	return task
}

// lastComment waits for the comment the session's end writes (after it moves the
// issue) and returns the newest one.
func (d *directChatHarness) lastComment(t *testing.T, id string) string {
	t.Helper()
	body := ""
	deadline := time.Now().Add(3 * time.Second)
	for body == "" && time.Now().Before(deadline) {
		if cms, err := d.cs.st.ListIssueComments(context.Background(), id); err == nil && len(cms) > 0 {
			body = cms[len(cms)-1].Body
		} else {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return body
}

// noComments asserts no session ended on the issue (its end writes a comment).
func (d *directChatHarness) noComments(t *testing.T, id string) {
	t.Helper()
	if cms, err := d.cs.st.ListIssueComments(context.Background(), id); err != nil || len(cms) > 0 {
		t.Fatalf("issue comments %v (%v): no session should have ended", cms, err)
	}
}

func (d *directChatHarness) readyIssue(t *testing.T, title string) store.Issue {
	t.Helper()
	tk, err := d.cs.st.CreateIssue(context.Background(), store.Issue{ProjectID: d.proj.ID, Kind: store.IssueKindFeature, Title: title, Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// watchIssue samples the issue's status until the returned func is called, which
// returns every status it saw.
func (d *directChatHarness) watchIssue(t *testing.T, id string) func() map[store.IssueStatus]bool {
	t.Helper()
	seen := map[store.IssueStatus]bool{}
	var mu sync.Mutex
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			if tk, err := d.cs.st.GetIssue(context.Background(), id); err == nil {
				mu.Lock()
				seen[tk.Status] = true
				mu.Unlock()
			}
			select {
			case <-done:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	return func() map[store.IssueStatus]bool {
		close(done)
		<-stopped
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

var chatChanges = map[string]string{"syre": "2 files, +10"}

// A new task's chat runs it at once, as an open session that waits for the user. Every
// turn runs the session and leaves it open: the issue stays running throughout and the
// task is idle between turns, with when the last turn ended and when the agent was last
// active recorded. Stopping the chat ends the session once, judged over all its turns.
func TestDirectChatSessionStaysRunningAcrossTurns(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	chat := d.start(t, "Speed up the board load", "")

	tk := d.waitIssue(t, chat.IssueID, store.IssueStatusRunning)
	if tk.Lease != nil || tk.Assignee != "" {
		t.Fatalf("a direct session holds no lease or assignee: lease %+v assignee %q", tk.Lease, tk.Assignee)
	}
	task := mustTask(t, d.cs.st, chat.TaskID)
	if task.Origin != protocol.TaskOriginDirect || task.Mode != "chat" || task.ParentChatID != chat.ID ||
		task.IssueID != chat.IssueID || task.Status != protocol.TaskStatusIdle || task.IssueFrom != store.IssueStatusBacklog ||
		task.RepoID != d.repos[0].ID || task.Branch != "feat/direct-chat" || task.TurnEndedAt != nil {
		t.Fatalf("direct chat task before its first turn = %+v", task)
	}

	seen := d.watchIssue(t, chat.IssueID)
	before := time.Now().UTC()
	d.fullTurn(t, chat, chatChanges)
	task = mustTask(t, d.cs.st, chat.TaskID)
	if task.TurnEndedAt == nil || task.TurnEndedAt.Before(before.Add(-time.Second)) || task.AgentActiveAt == nil {
		t.Fatalf("after a turn: turn_ended_at %v agent_active_at %v, want both set", task.TurnEndedAt, task.AgentActiveAt)
	}
	d.fullTurn(t, chat, nil) // a later turn that reports no changes
	turn := d.turn(t, chat, "one more")
	d.failTurn(t, chat, turn) // a failed turn leaves the chat open
	d.waitTask(t, chat.TaskID, protocol.TaskStatusIdle)
	d.fullTurn(t, chat, nil)
	if got := seen(); len(got) != 1 || !got[store.IssueStatusRunning] {
		t.Fatalf("issue statuses during the session: %v, want running only", got)
	}
	if mustSession(t, d.cs.st, chat.ID).TaskID != chat.TaskID {
		t.Fatal("turns of one session started another")
	}
	d.noComments(t, chat.IssueID)

	d.stop(t, chat)
	d.waitIssue(t, chat.IssueID, store.IssueStatusReview)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCompleted)
	if c := d.lastComment(t, chat.IssueID); !strings.Contains(c, "ended with changes to review") {
		t.Fatalf("comment %q: want it to say why", c)
	}
	d.waitNotice(t, chat, "Session ended: issue moved to Review.")
}

// Ending the session (the chat's End session: POST /api/chats/{id}/stop with a grace)
// while a turn runs stops the turn and ends the session canceled; the issue settles by
// the same rules and the chat says where it went. The chat stays usable: its next turn
// starts a new session and the issue runs again.
func TestDirectChatEndSessionDuringATurn(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)

	// Mid-turn, nothing changed: canceled, back to ready.
	ready := d.readyIssue(t, "Ended mid-turn")
	chat := d.start(t, "", ready.ID)
	d.waitIssue(t, ready.ID, store.IssueStatusRunning)
	first := d.turn(t, chat, "go")
	d.waitTask(t, chat.TaskID, protocol.TaskStatusRunning)
	d.stop(t, chat)
	cl, err := protocol.DecodePayload[protocol.AgentChatClose](d.fw.expect(protocol.MsgAgentChatClose, 3*time.Second))
	if err != nil || !cl.CancelTurn || cl.GraceS != 1 {
		t.Fatalf("close sent to the machine = %+v (%v), want the turn canceled with the grace", cl, err)
	}
	d.endTurn(t, chat, first, protocol.StopCanceled, nil) // the machine reports the stopped turn
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCanceled)
	d.waitIssue(t, ready.ID, store.IssueStatusReady)
	if c := d.lastComment(t, ready.ID); !strings.Contains(c, "was stopped without changes") {
		t.Fatalf("comment %q", c)
	}
	d.waitNotice(t, chat, "Session ended: issue moved to Ready.")

	// The chat goes on: its next turn is a new session, and the issue runs again.
	turn := d.turn(t, chat, "one more thing")
	d.waitIssue(t, ready.ID, store.IssueStatusRunning)
	next := d.taskOf(t, chat)
	if next == chat.TaskID {
		t.Fatal("the new session reused the ended one's task")
	}
	d.waitTask(t, next, protocol.TaskStatusRunning)
	d.endTurn(t, chat, turn, "end_turn", nil)
	d.waitTask(t, next, protocol.TaskStatusIdle)

	// Mid-turn after a turn that left changes: review.
	changed := d.readyIssue(t, "Ended mid-turn with changes")
	chat = d.start(t, "", changed.ID)
	d.fullTurn(t, chat, chatChanges)
	d.turn(t, chat, "and more")
	d.waitTask(t, chat.TaskID, protocol.TaskStatusRunning)
	d.stop(t, chat)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCanceled)
	d.waitIssue(t, changed.ID, store.IssueStatusReview)
	if c := d.lastComment(t, changed.ID); !strings.Contains(c, "was stopped with changes to review") {
		t.Fatalf("comment %q", c)
	}
	d.waitNotice(t, chat, "Session ended: issue moved to Review.")
}

// A session that ends while another is still on its issue says the issue stays running.
func TestDirectChatEndSessionWhileAnotherIsOnTheIssue(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	shared := d.readyIssue(t, "Shared end")
	first := d.start(t, "", shared.ID)
	d.start(t, "", shared.ID)
	d.waitIssue(t, shared.ID, store.IssueStatusRunning)
	d.stop(t, first)
	d.waitTask(t, first.TaskID, protocol.TaskStatusCompleted)
	d.waitNotice(t, first, "Session ended: the issue stays Running while another session is on it.")
	d.waitIssue(t, shared.ID, store.IssueStatusRunning)
}

// Stopping the chat, canceling its task or deleting it ends the session and settles the
// issue: review when any turn left changes, else back where it came from. A failed turn
// followed by a good one is no failed session.
func TestDirectChatStopCancelOrDeleteSettles(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)

	// Stopped between turns, nothing changed: back to ready.
	stopped := d.readyIssue(t, "Stopped")
	chat := d.start(t, "", stopped.ID)
	d.waitIssue(t, stopped.ID, store.IssueStatusRunning)
	d.fullTurn(t, chat, nil)
	d.stop(t, chat)
	d.waitIssue(t, stopped.ID, store.IssueStatusReady)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCompleted)
	if c := d.lastComment(t, stopped.ID); !strings.Contains(c, "ended without changes") {
		t.Fatalf("comment %q", c)
	}

	// Its task canceled after a turn that left changes: review.
	canceled := d.readyIssue(t, "Canceled")
	chat = d.start(t, "", canceled.ID)
	d.fullTurn(t, chat, chatChanges)
	if code, raw := d.cs.api(t, http.MethodPost, "/api/tasks/"+chat.TaskID+"/cancel", map[string]any{}); code != http.StatusOK {
		t.Fatalf("cancel task: %d %s", code, raw)
	}
	d.waitIssue(t, canceled.ID, store.IssueStatusReview)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCanceled)
	if c := d.lastComment(t, canceled.ID); !strings.Contains(c, "was stopped with changes to review") {
		t.Fatalf("comment %q", c)
	}

	// Deleted mid-turn, nothing changed: the turn was interrupted, back to backlog.
	deleted := d.start(t, "Delete me", "")
	d.turn(t, deleted, "go")
	d.waitTask(t, deleted.TaskID, protocol.TaskStatusRunning)
	if code, raw := d.cs.api(t, http.MethodDelete, "/api/chats/"+deleted.ID, nil); code != http.StatusOK {
		t.Fatalf("delete chat: %d %s", code, raw)
	}
	d.waitIssue(t, deleted.IssueID, store.IssueStatusBacklog)
	d.waitTask(t, deleted.TaskID, protocol.TaskStatusCanceled)
	if c := d.lastComment(t, deleted.IssueID); !strings.Contains(c, "was stopped without changes") {
		t.Fatalf("comment %q", c)
	}

	// A failed turn, then a good one with changes: review, not awaiting_decision.
	recovered := d.readyIssue(t, "Recovered")
	chat = d.start(t, "", recovered.ID)
	turn := d.turn(t, chat, "go")
	d.failTurn(t, chat, turn)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusIdle)
	d.waitIssue(t, recovered.ID, store.IssueStatusRunning)
	d.fullTurn(t, chat, chatChanges)
	d.stop(t, chat)
	d.waitIssue(t, recovered.ID, store.IssueStatusReview)

	// A failed turn, then a good one without changes: back to ready.
	retried := d.readyIssue(t, "Retried")
	chat = d.start(t, "", retried.ID)
	turn = d.turn(t, chat, "go")
	d.failTurn(t, chat, turn)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusIdle)
	d.fullTurn(t, chat, nil)
	d.stop(t, chat)
	d.waitIssue(t, retried.ID, store.IssueStatusReady)
}

// A chat whose machine is removed can take no turn there: its session fails, as a
// terminal session its machine lost does, and the issue needs the user (or review, when
// the session left changes).
func TestDirectChatSessionFailsWhenItsMachineIsRemoved(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	idle := d.readyIssue(t, "Idle on a removed machine")
	changed := d.readyIssue(t, "Changed on a removed machine")
	a := d.start(t, "", idle.ID)
	b := d.start(t, "", changed.ID)
	d.fullTurn(t, a, nil)
	d.fullTurn(t, b, chatChanges)

	if code, raw := d.cs.api(t, http.MethodDelete, "/api/workers/w1", nil); code != http.StatusOK {
		t.Fatalf("remove machine: %d %s", code, raw)
	}
	d.waitIssue(t, idle.ID, store.IssueStatusAwaitingDecision)
	d.waitTask(t, a.TaskID, protocol.TaskStatusFailed)
	if c := d.lastComment(t, idle.ID); !strings.Contains(c, "failed") {
		t.Fatalf("comment %q", c)
	}
	d.waitIssue(t, changed.ID, store.IssueStatusReview)
}

// A turn in a chat whose session ended starts a new session: a new task, and the issue
// runs again from where the last session left it.
func TestDirectChatTurnAfterTheSessionEndedStartsANewOne(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	ready := d.readyIssue(t, "Again")
	chat := d.start(t, "", ready.ID)
	d.stop(t, chat)
	d.waitIssue(t, ready.ID, store.IssueStatusReady)

	turn := d.turn(t, chat, "one more thing")
	d.waitIssue(t, ready.ID, store.IssueStatusRunning)
	next := d.taskOf(t, chat)
	if next == chat.TaskID {
		t.Fatal("the new session reused the ended one's task")
	}
	nt := d.waitTask(t, next, protocol.TaskStatusRunning)
	if nt.IssueFrom != store.IssueStatusReady || !isDirectChatSession(nt) || nt.ParentChatID != chat.ID || nt.RepoID != d.repos[0].ID {
		t.Fatalf("new session task = %+v", nt)
	}
	if old := mustTask(t, d.cs.st, chat.TaskID); old.Status != protocol.TaskStatusCompleted {
		t.Fatalf("ended session's task is %s again", old.Status)
	}
	d.endTurn(t, chat, turn, "end_turn", chatChanges)
	d.waitTask(t, next, protocol.TaskStatusIdle)
	d.waitIssue(t, ready.ID, store.IssueStatusRunning)
	d.stop(t, chat)
	d.waitIssue(t, ready.ID, store.IssueStatusReview)
}

// Two sessions on one issue (two chats, or a chat and a terminal): the issue settles when
// the last one ends.
func TestDirectChatTwoSessionsOnOneIssue(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	ctx := context.Background()
	shared := d.readyIssue(t, "Shared")
	first := d.start(t, "", shared.ID)
	second := d.start(t, "", shared.ID)
	d.waitIssue(t, shared.ID, store.IssueStatusRunning)
	if from := mustTask(t, d.cs.st, second.TaskID).IssueFrom; from != "" {
		t.Fatalf("the second session joined a running issue: issue_from %q, want empty", from)
	}
	d.fullTurn(t, second, chatChanges)
	d.stop(t, first)
	d.waitTask(t, first.TaskID, protocol.TaskStatusCompleted)
	d.waitIssue(t, shared.ID, store.IssueStatusRunning)
	d.noComments(t, shared.ID)
	d.stop(t, second)
	d.waitIssue(t, shared.ID, store.IssueStatusReview)

	// A chat and a terminal session (a direct PTY task on the same issue).
	mixed := d.readyIssue(t, "Mixed")
	chat := d.start(t, "", mixed.ID)
	d.waitIssue(t, mixed.ID, store.IssueStatusRunning)
	now := time.Now().UTC()
	term := store.Task{ID: "term-on-mixed", SID: "tmixed1", WorkerID: "w1", ProjectID: d.proj.ID, Agent: "shell", SessionKind: "terminal",
		Workdir: "/repo", Mode: protocol.TaskModeInteractive, Origin: protocol.TaskOriginDirect, Status: protocol.TaskStatusRunning,
		IssueID: mixed.ID, CreatedAt: now, StartedAt: &now}
	if err := d.cs.st.CreateTask(ctx, term); err != nil {
		t.Fatal(err)
	}
	d.stop(t, chat)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCompleted)
	d.waitIssue(t, mixed.ID, store.IssueStatusRunning)
	if _, err := d.cs.h.setTaskStatus(ctx, term.ID, protocol.TaskStatusCompleted, "", "", nil, cause.Worker); err != nil {
		t.Fatal(err)
	}
	d.waitIssue(t, mixed.ID, store.IssueStatusReady)
}

// A hub restart is no end of the session: the issue stays running, idle or mid-turn. A
// turn the machine lost with the old connection fails in the chat, as any chat's does,
// and the session waits for the user.
func TestDirectChatSurvivesHubRestart(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	d := newDirectChatHarnessAt(t, dbPath)
	idle := d.start(t, "Idle across the restart", "")
	busy := d.start(t, "Working across the restart", "")
	d.fullTurn(t, idle, nil)
	d.turn(t, busy, "go")
	d.waitTask(t, busy.TaskID, protocol.TaskStatusRunning)

	d.fw.close()
	d.cs.stop()
	cs2 := newChatServerAt(t, dbPath)
	cs2.h.LostTaskGrace = 100 * time.Millisecond
	fw2 := cs2.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	d2 := &directChatHarness{cs: cs2, fw: fw2, b: cs2.dialBrowser(t), proj: d.proj, repos: d.repos}

	d2.waitTask(t, busy.TaskID, protocol.TaskStatusIdle)
	// The lost-task grace over: reconcile the tasks the machine did not list on its hello
	// now, as the check that grace schedules does.
	cs2.h.mu.RLock()
	wc := cs2.h.workers["w1"]
	cs2.h.mu.RUnlock()
	if wc == nil {
		t.Fatal("w1 is not linked to the restarted hub")
	}
	cs2.h.reconcileLostTasks(context.Background(), wc, []string{idle.TaskID, busy.TaskID})
	for _, chat := range []store.ChatSession{idle, busy} {
		if got := mustTask(t, cs2.st, chat.TaskID); got.Status != protocol.TaskStatusIdle {
			t.Fatalf("chat task after the restart: %s (%s), want idle", got.Status, got.Summary)
		}
		d2.waitIssue(t, chat.IssueID, store.IssueStatusRunning)
		d2.noComments(t, chat.IssueID)
	}
	// The session goes on in the restarted hub.
	d2.fullTurn(t, busy, chatChanges)
	d2.stop(t, busy)
	d2.waitIssue(t, busy.IssueID, store.IssueStatusReview)
}

// A machine that drops off and comes back keeps the session: the orphan policies leave
// it alone while the machine is away, and a turn the machine lost fails in the chat.
func TestDirectChatSurvivesWorkerReconnect(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	ctx := context.Background()
	idle := d.start(t, "Idle across a reconnect", "")
	busy := d.start(t, "Working across a reconnect", "")
	d.fullTurn(t, idle, nil)
	d.turn(t, busy, "go")
	d.waitTask(t, busy.TaskID, protocol.TaskStatusRunning)

	d.fw.close()
	waitFor(t, 5*time.Second, "the machine to drop off", func() bool { return !d.cs.h.IsWorkerConnected("w1") })
	d.cs.h.handleOrphanTasks(ctx, "w1") // as the reaper does once the machine stays away
	for _, chat := range []store.ChatSession{idle, busy} {
		if got := mustTask(t, d.cs.st, chat.TaskID); protocol.IsTerminalTaskStatus(got.Status) {
			t.Fatalf("an absent machine ended the session: %s (%s)", got.Status, got.Summary)
		}
	}

	d.fw = d.cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	d.waitTask(t, busy.TaskID, protocol.TaskStatusIdle)
	for _, chat := range []store.ChatSession{idle, busy} {
		d.waitIssue(t, chat.IssueID, store.IssueStatusRunning)
		d.noComments(t, chat.IssueID)
	}
	d.fullTurn(t, idle, chatChanges)
	d.stop(t, idle)
	d.waitIssue(t, idle.IssueID, store.IssueStatusReview)
}

// A chat on an issue autopilot holds joins it but never moves it: the lease's run does.
func TestDirectChatOnLeasedIssueLeavesIt(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	ctx := context.Background()
	leased := d.readyIssue(t, "Autopilot's")
	if err := d.cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: leased.ID, RepoID: d.repos[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.cs.st.ClaimIssue(ctx, leased.ID, "w1", "t-autopilot", time.Now(), time.Hour); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	chat := d.start(t, "", leased.ID)
	if from := mustTask(t, d.cs.st, chat.TaskID).IssueFrom; from != "" {
		t.Fatalf("issue_from = %q, want empty", from)
	}
	d.fullTurn(t, chat, chatChanges)
	d.stop(t, chat)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCompleted)
	if tk := d.waitIssue(t, leased.ID, store.IssueStatusRunning); tk.Lease == nil {
		t.Fatal("the lease was dropped")
	}
}

// An open chat between turns holds no capacity: its machine takes its full number of
// sessions, its project its full cap, and its subscription keeps every run slot.
func TestDirectChatBetweenTurnsHoldsNoCapacity(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	ctx := context.Background()
	const slots = 4
	d.proj.MaxConcurrent = slots
	if err := d.cs.st.UpdateProject(ctx, d.proj); err != nil {
		t.Fatal(err)
	}
	a := d.start(t, "Open between turns", "")
	b := d.start(t, "Open, never prompted", "")
	d.fullTurn(t, a, chatChanges)
	d.waitTask(t, b.TaskID, protocol.TaskStatusIdle)

	if n := d.cs.h.slotUse(ctx)["w1"]; n != 0 {
		t.Fatalf("machine slots held by idle chats: %d", n)
	}
	if caps := d.cs.h.loadProjectCaps(ctx); caps == nil || caps.running[d.proj.ID] != 0 {
		t.Fatalf("project slots held by idle chats: %+v", caps)
	}
	if p, err := d.cs.st.GetSubscription(ctx, "claude"); err != nil || p.ActiveSlots != 0 {
		t.Fatalf("subscription run slots held by idle chats: %+v (%v)", p, err)
	}

	queuedAt := time.Now().UTC()
	want := map[string]bool{}
	for i := range slots {
		queuedAt = queuedAt.Add(time.Millisecond)
		id := "full-" + string(rune('a'+i))
		task := store.Task{ID: id, SID: "tfull" + string(rune('a'+i)), ProjectID: d.proj.ID, Agent: "mock", Workdir: "/repo", Prompt: "p",
			Mode: protocol.TaskModeOneshot, Status: protocol.TaskStatusQueued, CreatedAt: queuedAt}
		if err := d.cs.st.CreateTaskWithStartSpec(ctx, task, startSpecFor(task)); err != nil {
			t.Fatal(err)
		}
		want[id] = true
	}
	d.cs.h.kickScheduler()
	waitFor(t, 5*time.Second, "every slot to take a task", func() bool {
		for id := range want {
			if mustTask(t, d.cs.st, id).Status == protocol.TaskStatusQueued {
				return false
			}
		}
		return true
	})
	for _, env := range d.fw.drain(protocol.MsgTaskStart, 500*time.Millisecond) {
		p, _ := protocol.DecodePayload[protocol.TaskStartPayload](env)
		delete(want, p.TaskID)
	}
	if len(want) > 0 {
		t.Fatalf("not started on w1: %v", want)
	}
}
