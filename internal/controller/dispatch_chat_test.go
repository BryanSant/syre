package controller

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// expectChatOpen waits for the agent.chat.open of chatID on fw.
func expectChatOpen(t *testing.T, fw *fakeWorker, chatID string) {
	t.Helper()
	expectWhere(t, fw, protocol.MsgAgentChatOpen, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatOpen](env)
		return p.ChatID == chatID
	})
}

// expectTaskStart waits for the task.start of taskID on fw and returns it.
func expectTaskStart(t *testing.T, fw *fakeWorker, taskID string) protocol.TaskStartPayload {
	t.Helper()
	env := expectWhere(t, fw, protocol.MsgTaskStart, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.TaskStartPayload](env)
		return p.TaskID == taskID
	})
	p, _ := protocol.DecodePayload[protocol.TaskStartPayload](env)
	return p
}

// Whether the Orchestrator's one-shot work runs as an agent chat is decided from the
// machine's worker.hello (chat_agents), never from its agent capability report: the
// same dispatch is placed the same way right after the machine connects, before the
// report, and after it. A machine without a chat engine for the agent runs it as a PTY
// task even when its report calls the account chat-capable.
func TestDispatchRunsTheSameBeforeAndAfterCapabilities(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	chatInfo := testWorkerInfo("w-chat", "chatbox")
	chatInfo.Agents, chatInfo.ChatAgents = []string{"claude"}, []string{"claude"}
	wChat := cs.connectWorker(t, chatInfo, nil, "w-chat")
	ptyInfo := testWorkerInfo("w-pty", "ptybox")
	ptyInfo.Agents = []string{"claude"}
	wPTY := cs.connectWorker(t, ptyInfo, nil, "w-pty")

	dispatch := func(workerID string) DispatchResult {
		t.Helper()
		res, err := cs.svc.DispatchTask(ctx, DispatchRequest{
			WorkerSelector: WorkerSelector{WorkerID: workerID}, Agent: "claude", RepoPath: "/repo", Prompt: "fix the flaky test",
		})
		if err != nil {
			t.Fatalf("dispatch on %s: %v", workerID, err)
		}
		return res
	}
	check := func(when string) {
		t.Helper()
		res := dispatch("w-chat")
		if res.ChatID == "" || res.Status != protocol.TaskStatusRunning {
			t.Fatalf("%s: dispatch on a machine that runs claude as a chat: %+v, want a running chat-backed task", when, res)
		}
		expectChatOpen(t, wChat, res.ChatID)
		if tk := mustTask(t, cs.st, res.TaskID); tk.Mode != "chat" {
			t.Fatalf("%s: chat-backed task mode %q", when, tk.Mode)
		}
		res = dispatch("w-pty")
		if res.ChatID != "" || res.Status != protocol.TaskStatusAssigned {
			t.Fatalf("%s: dispatch on a machine without a claude chat engine: %+v, want an assigned PTY task", when, res)
		}
		if p := expectTaskStart(t, wPTY, res.TaskID); p.Mode != protocol.TaskModeOneshot {
			t.Fatalf("%s: PTY task mode %q", when, p.Mode)
		}
	}

	check("before the capability report")
	for id, fw := range map[string]*fakeWorker{"w-chat": wChat, "w-pty": wPTY} {
		fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{claudeAccount("claude", true)}})
		waitFor(t, 3*time.Second, "accounts of "+id, func() bool {
			recs, _ := cs.st.ListAgentAccounts(ctx, id)
			return len(recs) == 1
		})
	}
	check("after the capability report")
}

// An explicit interactive dispatch of an agent the machine runs as a chat is honoured:
// a PTY session that stays open across turns and is steered through its terminal, never
// a chat-backed task that completes at its first turn end. A mode Syre does not know is
// refused on every surface.
func TestDispatchInteractiveStaysAnOpenSteerableSession(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	info := withChatAgents(testWorkerInfo("w1", "box"), claudeAccount("claude", true))
	info.Agents = []string{"claude"}
	w := cs.connectWorker(t, info, nil, "w1")
	w.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{claudeAccount("claude", true)}})
	waitFor(t, 3*time.Second, "accounts stored", func() bool {
		recs, _ := cs.st.ListAgentAccounts(ctx, "w1")
		return len(recs) == 1
	})

	res, err := cs.svc.DispatchTask(ctx, DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: "w1"}, Agent: "claude", RepoPath: "/repo",
		Prompt: "pair with me on the parser", Mode: protocol.TaskModeInteractive,
	})
	if err != nil || res.ChatID != "" || res.Status != protocol.TaskStatusAssigned {
		t.Fatalf("interactive dispatch: %+v %v, want an assigned PTY task", res, err)
	}
	if p := expectTaskStart(t, w, res.TaskID); p.Mode != protocol.TaskModeInteractive {
		t.Fatalf("task.start mode %q, want interactive", p.Mode)
	}
	w.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: res.TaskID, Status: protocol.TaskStatusRunning})
	waitFor(t, 3*time.Second, "task running", func() bool { return mustTask(t, cs.st, res.TaskID).Status == protocol.TaskStatusRunning })
	for _, input := range []string{"now the lexer", "and the tests"} {
		if _, err := cs.svc.SteerTask(ctx, res.TaskID, input, true); err != nil {
			t.Fatalf("steer %q: %v", input, err)
		}
		env := w.expect(protocol.MsgTaskSteer, 3*time.Second)
		if p, _ := protocol.DecodePayload[protocol.TaskSteerPayload](env); p.TaskID != res.TaskID || p.InputText != input {
			t.Fatalf("task.steer: %+v", p)
		}
	}
	if tk := mustTask(t, cs.st, res.TaskID); tk.Status != protocol.TaskStatusRunning || tk.Mode != protocol.TaskModeInteractive {
		t.Fatalf("interactive session after steering: status %s mode %s", tk.Status, tk.Mode)
	}

	if _, err := cs.svc.DispatchTask(ctx, DispatchRequest{Agent: "claude", RepoPath: "/repo", Prompt: "x", Mode: "chat"}); err == nil ||
		!strings.Contains(err.Error(), `unknown mode "chat"`) {
		t.Fatalf("dispatch with mode chat: %v, want refused", err)
	}
	code, raw := cs.api(t, http.MethodPost, "/api/tasks", map[string]any{"agent": "claude", "repo_path": "/repo", "prompt": "x", "mode": "pty"})
	if code == http.StatusCreated || !strings.Contains(string(raw), `unknown mode \"pty\"`) {
		t.Fatalf("REST dispatch with mode pty: %d %s", code, raw)
	}
}

// Work that waited in the queue runs the way it would have if placed at once: the
// scheduler starts the Orchestrator's one-shot work as an agent chat on a machine that
// runs the agent as one.
func TestQueuedDispatchStartsAsChatWhenPlaced(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	info := withChatAgents(testWorkerInfo("w1", "box"), claudeAccount("claude", true))
	info.Agents = []string{"claude", "mock"}
	info.MaxConcurrent = 1
	w := cs.connectWorker(t, info, nil, "w1")
	first := startTask(t, cs.svc, w, ctx, "w1", "build", nil) // mock: a PTY task, the machine's one slot

	res, err := cs.svc.DispatchTask(ctx, DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: "w1"}, Agent: "claude", RepoPath: "/repo", Prompt: "review the build",
	})
	if err != nil || res.Status != protocol.TaskStatusQueued || res.ChatID != "" {
		t.Fatalf("dispatch on a full machine: %+v %v, want queued", res, err)
	}
	w.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: first.ID, Status: protocol.TaskStatusCompleted})

	var chat store.ChatSession
	waitFor(t, 5*time.Second, "the queued work started as a chat", func() bool {
		c, err := cs.st.GetChatSessionByTaskID(ctx, res.TaskID)
		chat = c
		return err == nil && c.ID != ""
	})
	expectChatOpen(t, w, chat.ID)
	tk := mustTask(t, cs.st, res.TaskID)
	if tk.Status != protocol.TaskStatusRunning || tk.Mode != "chat" || tk.WorkerID != "w1" || tk.StartedAt == nil {
		t.Fatalf("placed task: status %s mode %s worker %s started %v", tk.Status, tk.Mode, tk.WorkerID, tk.StartedAt)
	}
	if chat.Agent != "claude" || chat.Cwd != "/repo" || chat.Origin != store.ChatOriginOrchestrator {
		t.Fatalf("chat: %+v", chat)
	}
}
