package controller

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// An agent chat the user starts on an issue is a direct session on it, with the same
// lifecycle as a terminal or agent session started on it (direct_issue.go): the issue
// runs while the chat's work runs and moves on when it ends.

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
		"use_worktree": true,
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
	d.b.send(protocol.MsgChatSend, chatSendRequest{SessionID: chat.ID, Content: text})
	d.fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	p, err := protocol.DecodePayload[protocol.AgentChatPrompt](d.fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return p.TurnID
}

// endTurn reports the turn's end from the worker, with the digest syred attaches to an
// issue chat's turn (git lines name the changes).
func (d *directChatHarness) endTurn(t *testing.T, chat store.ChatSession, turn, stopReason string, git map[string]string) {
	t.Helper()
	dig := &protocol.RunDigest{Status: protocol.DigestStatusCompleted, Agent: "claude", Git: git}
	d.fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, TurnID: turn, Kind: protocol.EventTurnEnd, StopReason: stopReason, Digest: dig})
}

func (d *directChatHarness) waitIssue(t *testing.T, id, want string) store.Issue {
	t.Helper()
	var tk store.Issue
	waitFor(t, 5*time.Second, "issue to be "+want, func() bool {
		got, err := d.cs.st.GetIssue(context.Background(), id)
		tk = got
		return err == nil && got.Status == want
	})
	return tk
}

func (d *directChatHarness) waitTask(t *testing.T, id, want string) {
	t.Helper()
	waitFor(t, 5*time.Second, "task to be "+want, func() bool {
		got, err := d.cs.st.GetTask(context.Background(), id)
		return err == nil && got.Status == want
	})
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

func (d *directChatHarness) readyIssue(t *testing.T, title string) store.Issue {
	t.Helper()
	tk, err := d.cs.st.CreateIssue(context.Background(), store.Issue{ProjectID: d.proj.ID, Kind: store.IssueKindFeature, Title: title, Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

var chatChanges = map[string]string{"syre": "2 files, +10"}

// A new task's chat runs it at once, as the direct session it is, and its work's end
// moves it to review when it left changes.
func TestDirectChatNewTaskRunsAndEndsInReview(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	chat := d.start(t, "Speed up the board load", "")

	tk := d.waitIssue(t, chat.IssueID, store.IssueStatusRunning)
	if tk.Lease != nil || tk.Assignee != "" {
		t.Fatalf("a direct session holds no lease or assignee: lease %+v assignee %q", tk.Lease, tk.Assignee)
	}
	task := mustTask(t, d.cs.st, chat.TaskID)
	if task.Origin != protocol.TaskOriginDirect || task.Mode != "chat" || task.ParentChatID != chat.ID ||
		task.IssueID != chat.IssueID || task.Status != protocol.TaskStatusRunning || task.IssueFrom != store.IssueStatusBacklog ||
		task.RepoID != d.repos[0].ID || task.Branch != "feat/direct-chat" {
		t.Fatalf("direct chat task = %+v", task)
	}

	turn := d.turn(t, chat, "Make it faster")
	d.endTurn(t, chat, turn, "end_turn", chatChanges)
	d.waitIssue(t, chat.IssueID, store.IssueStatusReview)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCompleted)
	if c := d.lastComment(t, chat.IssueID); !strings.Contains(c, "with changes to review") {
		t.Fatalf("comment %q: want it to say why", c)
	}
}

// Without changes the issue goes back where it came from; the next turn works on it
// again, from where the last one left it.
func TestDirectChatTurnsWithoutChangesAndResume(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	ready := d.readyIssue(t, "Ready one")
	chat := d.start(t, "", ready.ID)
	d.waitIssue(t, ready.ID, store.IssueStatusRunning)
	if from := mustTask(t, d.cs.st, chat.TaskID).IssueFrom; from != store.IssueStatusReady {
		t.Fatalf("issue_from = %q, want ready", from)
	}

	turn := d.turn(t, chat, "Look around")
	d.endTurn(t, chat, turn, "end_turn", nil)
	d.waitIssue(t, ready.ID, store.IssueStatusReady)
	if c := d.lastComment(t, ready.ID); !strings.Contains(c, "without changes") {
		t.Fatalf("comment %q", c)
	}

	turn = d.turn(t, chat, "Now change it")
	d.waitIssue(t, ready.ID, store.IssueStatusRunning)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusRunning)
	d.endTurn(t, chat, turn, "end_turn", chatChanges)
	d.waitIssue(t, ready.ID, store.IssueStatusReview)

	// Reopened from review: running, then review again.
	turn = d.turn(t, chat, "One more thing")
	d.waitIssue(t, ready.ID, store.IssueStatusRunning)
	if from := mustTask(t, d.cs.st, chat.TaskID).IssueFrom; from != store.IssueStatusReview {
		t.Fatalf("issue_from after reopening = %q, want review", from)
	}
	d.endTurn(t, chat, turn, "end_turn", nil)
	d.waitIssue(t, ready.ID, store.IssueStatusReview)
}

// A stopped turn is a stopped session: back where it came from. A failed one needs the
// user (awaiting_decision), never failed.
func TestDirectChatStoppedOrFailedTurn(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)
	chat := d.start(t, "Never mind", "")
	turn := d.turn(t, chat, "go")
	d.endTurn(t, chat, turn, "cancelled", nil)
	d.waitIssue(t, chat.IssueID, store.IssueStatusBacklog)
	if c := d.lastComment(t, chat.IssueID); !strings.Contains(c, "was stopped") {
		t.Fatalf("comment %q: want it to say the session was stopped", c)
	}

	other := d.start(t, "Try the thing", "")
	turn = d.turn(t, other, "go")
	d.fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: other.ID, TurnID: turn, Kind: protocol.EventError,
		Error: &protocol.AgentChatError{Kind: protocol.ErrKindExit, Message: "the agent exited"}})
	d.waitIssue(t, other.IssueID, store.IssueStatusAwaitingDecision)
	d.waitTask(t, other.TaskID, protocol.TaskStatusFailed)
}

// Stopping the chat, canceling its task or deleting it ends the session, idle or not.
func TestDirectChatStopCancelOrDeleteEndsTheSession(t *testing.T) {
	t.Parallel()
	d := newDirectChatHarness(t)

	stopped := d.readyIssue(t, "Stopped")
	chat := d.start(t, "", stopped.ID)
	d.waitIssue(t, stopped.ID, store.IssueStatusRunning)
	if code, raw := d.cs.api(t, http.MethodPost, "/api/chats/"+chat.ID+"/stop", map[string]any{"grace_s": 1}); code != http.StatusOK {
		t.Fatalf("stop chat: %d %s", code, raw)
	}
	d.waitIssue(t, stopped.ID, store.IssueStatusReady)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCanceled)

	canceled := d.readyIssue(t, "Canceled")
	chat = d.start(t, "", canceled.ID)
	d.waitIssue(t, canceled.ID, store.IssueStatusRunning)
	if code, raw := d.cs.api(t, http.MethodPost, "/api/tasks/"+chat.TaskID+"/cancel", map[string]any{}); code != http.StatusOK {
		t.Fatalf("cancel task: %d %s", code, raw)
	}
	d.waitIssue(t, canceled.ID, store.IssueStatusReady)

	deleted := d.start(t, "Delete me", "")
	d.turn(t, deleted, "go") // deleted mid-turn
	if code, raw := d.cs.api(t, http.MethodDelete, "/api/chats/"+deleted.ID, nil); code != http.StatusOK {
		t.Fatalf("delete chat: %d %s", code, raw)
	}
	d.waitIssue(t, deleted.IssueID, store.IssueStatusBacklog)
	d.waitTask(t, deleted.TaskID, protocol.TaskStatusCanceled)
	if c := d.lastComment(t, deleted.IssueID); !strings.Contains(c, "was stopped") {
		t.Fatalf("comment %q", c)
	}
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
	turn := d.turn(t, chat, "peek")
	d.endTurn(t, chat, turn, "end_turn", chatChanges)
	d.waitTask(t, chat.TaskID, protocol.TaskStatusCompleted)
	if tk := d.waitIssue(t, leased.ID, store.IssueStatusRunning); tk.Lease == nil {
		t.Fatal("the lease was dropped")
	}
}

// A hub restart is no end of the session: a chat-backed task is not a PTY session the
// machine lists, so it is not reconciled as lost. A turn the machine lost with the old
// connection fails, as any chat's does, and the issue then needs the user.
func TestDirectChatSurvivesHubRestart(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	d := newDirectChatHarnessAt(t, dbPath)
	idle := d.start(t, "Idle across the restart", "")
	busy := d.start(t, "Working across the restart", "")
	d.turn(t, busy, "go")
	d.waitIssue(t, idle.IssueID, store.IssueStatusRunning)
	d.waitIssue(t, busy.IssueID, store.IssueStatusRunning)

	d.fw.close()
	d.cs.stop()
	cs2 := newChatServerAt(t, dbPath)
	cs2.h.LostTaskGrace = 100 * time.Millisecond
	cs2.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	d2 := &directChatHarness{cs: cs2}

	d2.waitIssue(t, busy.IssueID, store.IssueStatusAwaitingDecision)
	d2.waitTask(t, busy.TaskID, protocol.TaskStatusFailed)

	time.Sleep(500 * time.Millisecond) // well past the lost-task grace
	if got := mustTask(t, cs2.st, idle.TaskID); got.Status != protocol.TaskStatusRunning {
		t.Fatalf("idle chat's task after the restart: %s (%s), want running", got.Status, got.Summary)
	}
	d2.waitIssue(t, idle.IssueID, store.IssueStatusRunning)
}
