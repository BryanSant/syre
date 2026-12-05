package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestOrchestratorDispatchUsesStructuredAgentChatAndRespectsControlHold(t *testing.T) {
	cs := newChatServer(t)
	ctx := context.Background()

	info := testWorkerInfo("w-chat-1", "box1")
	info.Agents = []string{"claude", "shell"}
	info.ChatAgents = []string{"claude"}
	w := cs.connectWorker(t, info, nil, "w-chat-1")
	w.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{claudeAccount("claude", true)}})
	waitFor(t, 3*time.Second, "accounts stored", func() bool {
		recs, _ := cs.st.ListAgentAccounts(ctx, "w-chat-1")
		return len(recs) == 1
	})

	execCtx := withChatOrigin(withCause(ctx, store.Cause{Actor: store.ActorOrchestrator, ActorID: "c-exec-root"}), "c-exec-root", true)
	res, err := cs.svc.DispatchTask(execCtx, DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: "w-chat-1"},
		Agent:          "claude",
		RepoPath:       "/repo",
		Title:          "Fix flaky test",
		Prompt:         "Investigate and fix the flaky test",
	})
	if err != nil {
		t.Fatalf("DispatchTask: %v", err)
	}
	if res.ChatID == "" || res.ChatSID == "" {
		t.Fatalf("expected structured chat dispatch, got %+v", res)
	}

	// Worker receives agent.chat.open + agent.chat.prompt (not task.start).
	openP := decodeOpen(t, w)
	if openP.ChatID != res.ChatID {
		t.Fatalf("open payload = %+v, want chat_id=%s", openP, res.ChatID)
	}
	promptEnv := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	promptP, err := protocol.DecodePayload[protocol.AgentChatPrompt](promptEnv)
	if err != nil || promptP.ChatID != res.ChatID || promptP.Text != "Investigate and fix the flaky test" {
		t.Fatalf("prompt payload = %+v, err=%v", promptP, err)
	}

	gotChat, err := cs.st.GetChatSession(ctx, res.ChatID)
	if err != nil {
		t.Fatalf("GetChatSession: %v", err)
	}
	if gotChat.Origin != store.ChatOriginOrchestrator || gotChat.ParentChatID != "c-exec-root" || gotChat.TaskID != res.TaskID {
		t.Fatalf("chat metadata = %+v", gotChat)
	}

	// Taking control of the chat places a session hold that blocks automatic steering and cancel.
	if code, raw := cs.api(t, http.MethodPost, "/api/chats/"+res.ChatID+"/control", map[string]bool{"enabled": true}); code != http.StatusOK {
		t.Fatalf("take control: %d %s", code, raw)
	}
	if _, err := cs.svc.SteerTask(execCtx, res.TaskID, "change direction", true); err == nil {
		t.Fatal("expected automatic SteerTask to be blocked while user holds control")
	}
	if _, err := cs.svc.CancelTask(execCtx, res.TaskID); err == nil {
		t.Fatal("expected automatic CancelTask to be blocked while user holds control")
	}

	// Handing back releases the hold. Complete the initial turn so steering dispatches immediately.
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:     res.ChatID,
		Seq:        1,
		TurnID:     promptP.TurnID,
		Kind:       protocol.EventTurnEnd,
		StopReason: "end_turn",
		Text:       "Done",
	})
	waitFor(t, 3*time.Second, "chat done", func() bool {
		c, err := cs.st.GetChatSession(ctx, res.ChatID)
		return err == nil && c.Status == protocol.ChatStatusDone
	})
	if code, raw := cs.api(t, http.MethodPost, "/api/chats/"+res.ChatID+"/control", map[string]bool{"enabled": false}); code != http.StatusOK {
		t.Fatalf("release control: %d %s", code, raw)
	}
	// Reset task to running or verify steering on an in-flight chat works before turn end.
	if _, err := cs.svc.CancelTask(execCtx, res.TaskID); err != nil {
		t.Fatalf("CancelTask on completed task should be idempotent: %v", err)
	}

	// Terminal/shell dispatches still use PTY (task.start).
	shellRes, err := cs.svc.DispatchTask(ctx, DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: "w-chat-1"},
		Agent:          "shell",
		SessionKind:    "terminal",
		Origin:         protocol.TaskOriginDirect,
		RepoPath:       "~",
	})
	if err != nil {
		t.Fatalf("shell DispatchTask: %v", err)
	}
	if shellRes.ChatID != "" {
		t.Fatalf("shell dispatch should not create a chat: %+v", shellRes)
	}
	w.expect(protocol.MsgTaskStart, 3*time.Second)
}

func TestOrchestratorDispatchInheritsParentFullAccessAndRespectsSandbox(t *testing.T) {
	cs := newChatServer(t)
	ctx := context.Background()

	// Connect one full-access worker and one sandboxed worker, both offering agy.
	agyAcct := protocol.AgentAccount{
		ID: "agy", Agent: "agy", Label: "Antigravity", IsDefault: true, ChatSupported: true,
		Auth: protocol.AgentAuthStatus{State: protocol.AuthOK},
		Approvals: []protocol.AgentApprovalMode{
			{ID: protocol.ApprovalModeAuto, Label: "Auto", Risk: 3},
			{ID: protocol.ApprovalModeFullAccess, Label: "Full access", Risk: 4},
		},
		DefaultApproval: protocol.ApprovalModeAuto,
	}
	infoFull := testWorkerInfo("w-full-exec", "full-box")
	infoFull.Agents = []string{"agy"}
	infoFull.ChatAgents = []string{"agy"}
	wFull := cs.connectWorker(t, infoFull, nil, "w-full-exec")
	wFull.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{agyAcct}})

	infoSand := testWorkerInfo("w-sand-exec", "sand-box")
	infoSand.Agents = []string{"agy"}
	infoSand.ChatAgents = []string{"agy"}
	infoSand.PermissionMode = protocol.PermissionSandboxed
	wSand := cs.connectWorker(t, infoSand, nil, "w-sand-exec")
	wSand.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{agyAcct}})

	waitFor(t, 3*time.Second, "accounts stored", func() bool {
		a, _ := cs.st.ListAgentAccounts(ctx, "w-full-exec")
		b, _ := cs.st.ListAgentAccounts(ctx, "w-sand-exec")
		return len(a) == 1 && len(b) == 1
	})

	// Create parent Orchestrator chat explicitly set to Full access.
	now := time.Now().UTC()
	parent := store.ChatSession{
		ID: "c-exec-full", SID: "c-efull", Title: "Orchestrator", Backend: store.ChatBackendAgent,
		WorkerID: "w-full-exec", Agent: "agy", AccountID: "agy",
		ApprovalMode: protocol.ApprovalModeFullAccess, FleetTools: true,
		Status: protocol.ChatStatusIdle, CreatedAt: now, UpdatedAt: now,
	}
	if err := cs.st.CreateChatSession(ctx, parent); err != nil {
		t.Fatal(err)
	}

	execCtx := withChatOrigin(withCause(ctx, store.Cause{Actor: store.ActorOrchestrator, ActorID: parent.ID}), parent.ID, true)
	resFull, err := cs.svc.DispatchTask(execCtx, DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: "w-full-exec"},
		Agent:          "agy",
		RepoPath:       "/repo",
		Prompt:         "check git status",
	})
	if err != nil {
		t.Fatalf("DispatchTask full: %v", err)
	}
	openFull := decodeOpen(t, wFull)
	if openFull.ApprovalMode != protocol.ApprovalModeFullAccess {
		t.Fatalf("child chat ApprovalMode = %q, want %q", openFull.ApprovalMode, protocol.ApprovalModeFullAccess)
	}
	gotChild, err := cs.st.GetChatSession(ctx, resFull.ChatID)
	if err != nil || gotChild.ApprovalMode != protocol.ApprovalModeFullAccess {
		t.Fatalf("stored child chat ApprovalMode = %q (err=%v), want %q", gotChild.ApprovalMode, err, protocol.ApprovalModeFullAccess)
	}

	// Same parent dispatching onto a sandboxed worker must cap at auto.
	resSand, err := cs.svc.DispatchTask(execCtx, DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: "w-sand-exec"},
		Agent:          "agy",
		PermissionMode: string(store.PermissionSandboxed),
		RepoPath:       "/repo",
		Prompt:         "check git status",
	})
	if err != nil {
		t.Fatalf("DispatchTask sandboxed: %v", err)
	}
	openSand := decodeOpen(t, wSand)
	if openSand.ApprovalMode != protocol.ApprovalModeAuto {
		t.Fatalf("sandboxed child chat ApprovalMode = %q, want %q", openSand.ApprovalMode, protocol.ApprovalModeAuto)
	}
	gotSand, err := cs.st.GetChatSession(ctx, resSand.ChatID)
	if err != nil || gotSand.ApprovalMode != protocol.ApprovalModeAuto {
		t.Fatalf("stored sandboxed child chat ApprovalMode = %q (err=%v), want %q", gotSand.ApprovalMode, err, protocol.ApprovalModeAuto)
	}
}
