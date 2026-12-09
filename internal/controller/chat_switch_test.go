package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
	"github.com/BryanSant/syre/internal/hubchat"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/sessionmove"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tokenbudget"
)

// switchIssueChat runs an issue on small whose turn writes a.go, and returns the issue and
// its chat once the turn is done and its snapshot is on the hub.
func (r *chatMigrateRig) switchIssueChat(t *testing.T, body string) (store.Issue, store.ChatSession) {
	t.Helper()
	ctx := context.Background()
	tk, err := r.st.CreateIssue(ctx, store.Issue{ProjectID: r.proj.ID, Kind: store.IssueKindFeature, Title: "Switch me", Body: body,
		Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock", Machine: "small"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: r.repos[0].ID, BaseBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	r.h.SchedulePending(ctx)
	var chat store.ChatSession
	waitForState(t, 60*time.Second, "the issue's turn done on small and its snapshot on the hub", func() bool {
		cur, _ := r.st.GetIssue(ctx, tk.ID)
		chats, _ := r.st.ListChatSessionsByIssue(ctx, tk.ID)
		if cur.Status != store.IssueStatusReview || len(chats) != 1 {
			return false
		}
		chat = chats[0]
		rows, _ := r.h.mods.snapshots.Rows(ctx, chat.ID)
		return len(rows) == 1 && rows[0].State == snapshot.StateStored && !chat.Status.Busy()
	}, func() string { return string(chat.Status) })
	r.proj.Autopilot = false
	if err := r.st.UpdateProject(ctx, r.proj); err != nil {
		t.Fatal(err)
	}
	tk, _ = r.st.GetIssue(ctx, tk.ID)
	return tk, chat
}

// say sends a prompt to the chat and waits for its turn to end (and its snapshot to be on
// the hub, when it ran on a linked machine).
func (r *chatMigrateRig) say(t *testing.T, chatID, text string) {
	t.Helper()
	ctx := context.Background()
	cs, err := r.st.GetChatSession(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	before := len(r.chatEvents(t, chatID, protocol.EventTurnEnd))
	if err := r.h.sendAgentChat(audit.WithActor(ctx, "tester", audit.SourceREST), cs, hubchat.SendRequest{SessionID: cs.ID, Content: text}); err != nil {
		t.Fatal(err)
	}
	waitForState(t, 30*time.Second, "the turn of "+text[:min(len(text), 20)], func() bool {
		cur, _ := r.st.GetChatSession(ctx, chatID)
		rows, _ := r.h.mods.snapshots.Rows(ctx, chatID)
		stored := true
		for _, row := range rows {
			stored = stored && row.State != snapshot.StatePending
		}
		return len(r.chatEvents(t, chatID, protocol.EventTurnEnd)) > before && !cur.Status.Busy() && stored
	}, func() string { return "" })
}

// chatEvents are the chat's events of kind.
func (r *chatMigrateRig) chatEvents(t *testing.T, chatID string, kind protocol.ChatEventKind) []protocol.AgentChatEvent {
	t.Helper()
	evs, err := r.st.ListChatEvents(context.Background(), chatID, 0, 5000)
	if err != nil {
		t.Fatal(err)
	}
	var out []protocol.AgentChatEvent
	for _, e := range evs {
		var ev protocol.AgentChatEvent
		if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) == nil && ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

// switchChat is POST /api/chats/{chat}/switch-machine.
func (r *chatMigrateRig) switchChat(t *testing.T, chatSID string, req sessionmove.SwitchRequest) sessionmove.SwitchResult {
	t.Helper()
	code, raw := r.api(t, http.MethodPost, "/api/chats/"+chatSID+"/switch-machine", req)
	if code != http.StatusOK {
		t.Fatalf("switch: %d %s", code, raw)
	}
	var res sessionmove.SwitchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

// checkSwitched checks what a switch to big leaves: the chat, its task and the issue's
// attempt row on big, and the machine_switched event.
func (r *chatMigrateRig) checkSwitched(t *testing.T, tk store.Issue, chat store.ChatSession, res sessionmove.SwitchResult, session protocol.SwitchSession) store.ChatSession {
	t.Helper()
	ctx := context.Background()
	issueDir := gitutil.CheckoutWorkdir(r.rootB, tk.SID)
	if res.Session != session || res.To != r.b || res.Cwd != issueDir || len(res.Repos) != 1 || res.Repos[0].Path != filepath.Join(issueDir, "app") {
		t.Fatalf("switch result %+v", res)
	}
	cs, _ := r.st.GetChatSession(ctx, chat.ID)
	if cs.ID != chat.ID || cs.WorkerID != r.b || cs.Cwd != issueDir || cs.IssueID != tk.ID || cs.TaskID != chat.TaskID {
		t.Fatalf("chat after the switch %+v", cs)
	}
	task, _ := r.st.GetTask(ctx, cs.TaskID)
	if task.WorkerID != r.b || len(task.Checkouts) != 1 || task.Checkouts[0].Path != res.Repos[0].Path {
		t.Fatalf("task after the switch %+v", task)
	}
	evs := r.chatEvents(t, chat.ID, protocol.EventMachineSwitched)
	if len(evs) != 1 || evs[0].Switch == nil || evs[0].Switch.Session != session || evs[0].Switch.From != r.a || evs[0].Switch.To != r.b ||
		!strings.Contains(evs[0].Text, "Moved from small to big") {
		t.Fatalf("machine_switched events %+v", evs)
	}
	rows, _ := r.st.ListAttempts(ctx, tk.ID, "")
	last := rows[len(rows)-1]
	if last.Cause != store.AttemptCauseMachineSwitch || last.WorkerID != r.b || last.ChatID != chat.ID || last.TaskID != chat.TaskID ||
		last.Status != store.AttemptCompleted || last.ID != res.AttemptID || last.PrevAttemptID != rows[len(rows)-2].ID {
		t.Fatalf("the switch's attempt %+v (all %+v)", last, rows)
	}
	if got := readFile(t, filepath.Join(res.Repos[0].Path, "a.go")); got != "package a\n" {
		t.Fatalf("a.go on big: %q", got)
	}
	return cs
}

// An idle issue chat moves to another machine in place, with its agent's own session: the
// session file follows it (the mock keeps one, as claude and codex do), the chat resumes
// it there with the same session id and remembers the conversation, and its turns are
// snapshotted on the new machine.
func TestSwitchChatMachineMovesTheAgentSession(t *testing.T) {
	t.Parallel()
	r := newChatMigrateRig(t, "app")
	ctx := context.Background()
	tk, chat := r.switchIssueChat(t, "mock_write a.go package a")
	sid := chat.AgentSessionID
	fileA := filepath.Join(r.stateA, "sessions", chat.ID, "mock", "sessions", sid+".jsonl")
	if sid == "" || !fileExists(fileA) {
		t.Fatalf("the agent session %q has no file on small (%s)", sid, fileA)
	}
	// A busy chat does not move.
	busy := chat
	busy.Status = protocol.ChatStatusWorking
	if err := r.st.UpdateChatSession(ctx, busy); err != nil {
		t.Fatal(err)
	}
	if code, raw := r.api(t, http.MethodPost, "/api/chats/"+chat.SID+"/switch-machine", sessionmove.SwitchRequest{WorkerID: "big"}); code != http.StatusConflict {
		t.Fatalf("switching a working chat: %d %s", code, raw)
	}
	if err := r.st.UpdateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}

	res := r.switchChat(t, chat.SID, sessionmove.SwitchRequest{WorkerID: "big"})
	cs := r.checkSwitched(t, tk, chat, res, protocol.SwitchSessionNative)
	if cs.AgentSessionID != sid || res.FromOffline || res.SessionNote != "" {
		t.Fatalf("session %q (was %q), result %+v", cs.AgentSessionID, sid, res)
	}
	fileB := filepath.Join(r.stateB, "sessions", chat.ID, "mock", "sessions", sid+".jsonl")
	if !fileExists(fileB) {
		t.Fatalf("the session file is not on big (%s)", fileB)
	}
	// The hub's shadow repo keeps no capture refs once the switch is done.
	shadow, err := r.h.mods.githost.ShadowPath(r.repos[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if out := gittest.Run(t, shadow, "for-each-ref", gitutil.CaptureRefPrefix); out != "" {
		t.Fatalf("the shadow repo keeps %s", out)
	}

	// The next turn runs on big, resuming the session: it remembers the issue's prompt.
	r.say(t, chat.ID, "RECALL_PROMPTS")
	msgs := r.chatEvents(t, chat.ID, protocol.EventMessage)
	last := msgs[len(msgs)-1].Text
	if !strings.Contains(last, "I remember these prompts:") || !strings.Contains(last, "mock_write a.go") {
		t.Fatalf("the agent on big remembers %q", last)
	}
	if cur, _ := r.st.GetChatSession(ctx, chat.ID); cur.AgentSessionID != sid || cur.WorkerID != r.b {
		t.Fatalf("chat after its turn on big %+v", cur)
	}
	rows, _ := r.h.mods.snapshots.Rows(ctx, chat.ID)
	if len(rows) != 2 || rows[1].MachineID != r.b || rows[1].State != snapshot.StateStored || rows[1].Checkout != res.Repos[0].Path {
		t.Fatalf("the turn on big's snapshots %+v", rows)
	}
}

// With the old machine offline the agent's session cannot follow: the checkouts come from
// the hub's latest stored turn, the chat gets a new agent session, and its next prompt
// carries a raw-tail replay of the conversation, newest turns first within the
// configured token budget, with a pointer line for the older ones.
func TestSwitchChatMachineReplaysTheConversation(t *testing.T) {
	t.Parallel()
	const budget = 160
	r := newChatMigrateRigWith(t, func(c *config.ControllerConfig) { c.Snapshots.ReplayTokens = budget }, "app")
	ctx := context.Background()
	tk, chat := r.switchIssueChat(t, "mock_write a.go package a")
	r.say(t, chat.ID, "first follow-up: "+strings.Repeat("long words that use the budget ", 20))
	r.say(t, chat.ID, "second follow-up: short")
	sid := chat.AgentSessionID

	r.stopDaemon[r.a]()
	waitFor(t, 10*time.Second, "small offline", func() bool { return !r.h.IsWorkerConnected(r.a) })
	res := r.switchChat(t, chat.SID, sessionmove.SwitchRequest{WorkerID: "big"})
	cs := r.checkSwitched(t, tk, chat, res, protocol.SwitchSessionReplay)
	if !res.FromOffline || cs.AgentSessionID != "" || !strings.Contains(res.SessionNote, "small is offline") {
		t.Fatalf("result %+v, session %q", res, cs.AgentSessionID)
	}
	if res.ReplayOmitted < 1 || res.ReplayTurns < 1 || res.ReplayTokens > budget || res.States[0].Source != snapshot.SourceTurn {
		t.Fatalf("replay %+v", res)
	}

	// The first prompt on big carries the replay.
	r.say(t, chat.ID, "RECALL_PROMPTS")
	var note string
	for _, n := range r.chatEvents(t, chat.ID, protocol.EventSyreNote) {
		if strings.Contains(n.Text, "<syre-session-history") {
			note = n.Text
		}
	}
	for _, want := range []string{`<syre-session-history chat="` + chat.SID + `">`, "This chat moved from machine small to big",
		"(Older turns 1..", "chat " + chat.SID + " has them", "[user] second follow-up: short", "</syre-session-history>"} {
		if !strings.Contains(note, want) {
			t.Fatalf("the replay lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "objective: Switch me") {
		t.Fatalf("the replay kept the oldest turn past its budget:\n%s", note)
	}
	kept := note[strings.Index(note, "--- turn"):strings.Index(note, "</syre-session-history>")]
	if got := tokenbudget.Estimate(kept); got > budget+20 { // the turn markers are not counted
		t.Fatalf("the replay's turns are %d tokens, over the budget %d:\n%s", got, budget, note)
	}
	// A new session on big (the mock names it like the first one on small: its own count).
	if cur, _ := r.st.GetChatSession(ctx, chat.ID); cur.AgentSessionID == "" || sid == "" {
		t.Fatalf("the chat on big has session %q (was %q)", cur.AgentSessionID, sid)
	}
	// The replay is given once.
	r.say(t, chat.ID, "RECALL_PROMPTS again")
	msgs := r.chatEvents(t, chat.ID, protocol.EventMessage)
	if last := msgs[len(msgs)-1].Text; !strings.Contains(last, "<syre-session-history") {
		t.Fatalf("the agent on big did not get the replay: %q", last)
	}
	notes := 0
	for _, n := range r.chatEvents(t, chat.ID, protocol.EventSyreNote) {
		if strings.Contains(n.Text, "<syre-session-history") {
			notes++
		}
	}
	if notes != 1 {
		t.Fatalf("the replay went with %d prompts", notes)
	}
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}
