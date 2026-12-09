package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// What a dispatch produces (SYR-3AZCZ):
//
//   - session_kind "terminal" (or agent "shell"): a terminal session in a PTY.
//   - mode "interactive": the agent's own interactive session in a PTY. It stays open
//     across turns, is steered through its terminal (SteerTask) and ends when the agent
//     exits or is stopped. This holds for every agent, chat-capable or not.
//   - mode "oneshot" (the Orchestrator's default): the prompt runs to completion. On a
//     machine that runs the agent as a structured agent chat (runsAsChat) it runs as
//     one: the task is backed by a chat and completes when the chat's turn ends;
//     follow-ups go to the chat. Elsewhere it runs as a one-shot PTY task.
//
// Any other mode is refused (checkDispatchMode): nothing is silently converted.

// checkDispatchMode refuses a mode a dispatch cannot honour.
func checkDispatchMode(mode string) error {
	switch mode {
	case protocol.TaskModeOneshot, protocol.TaskModeInteractive:
		return nil
	}
	return fmt.Errorf("unknown mode %q: use %q (run the prompt to completion; an agent chat where the machine supports it) or %q (an open, steerable session of the agent)",
		mode, protocol.TaskModeOneshot, protocol.TaskModeInteractive)
}

// isChatTask reports whether t is backed by an agent chat (mode "chat") rather than a
// PTY session on its machine.
func isChatTask(t store.Task) bool { return t.Mode == "chat" }

// runsAsChat reports whether work runs as an agent chat on workerID rather than as a
// PTY task: the Orchestrator's one-shot work with a prompt, for an agent the machine
// runs as a structured chat. It reads only the machine's worker.hello (chat_agents),
// so the answer is the same the moment the machine connects as after its agent
// capability report, and the same for DispatchTask and the scheduler.
func (h *Hub) runsAsChat(workerID, origin, mode, sessionKind, agent, prompt string) bool {
	if origin != protocol.TaskOriginOrchestrator || mode != protocol.TaskModeOneshot ||
		sessionKind == "terminal" || agent == "shell" || strings.TrimSpace(prompt) == "" {
		return false
	}
	h.mu.RLock()
	wc := h.workers[workerID]
	h.mu.RUnlock()
	return wc != nil && wc.chatAgents[agent]
}

// startTaskChat starts task, placed on workerID and already stored as a running chat
// task, as an agent chat: the chat session backing it, opened with the task's prompt.
// p is the task's start payload (agent, account, effort, approval mode and workdir as
// placement settled them). A failure fails the task.
func (h *Hub) startTaskChat(ctx context.Context, task store.Task, p protocol.TaskStartPayload, workerID string, cause store.Cause) (store.ChatSession, error) {
	now := task.CreatedAt
	if task.StartedAt != nil {
		now = *task.StartedAt
	}
	chatSID, _ := h.store.NewSID(ctx, ids.Chat)
	title := textutil.Clip(task.Title, 80)
	if title == "" {
		title = textutil.Clip(p.Prompt, 80)
	}
	if title == "" {
		title = task.IssueTitle
	}
	if title == "" {
		title = p.Agent + " session"
	}
	cs := store.ChatSession{
		ID:           ids.UUID(),
		SID:          chatSID,
		Title:        title,
		Backend:      store.ChatBackendAgent,
		WorkerID:     workerID,
		Agent:        p.Agent,
		AccountID:    p.AccountID,
		Model:        task.Model,
		Effort:       strings.TrimSpace(p.Effort),
		ApprovalMode: p.ApprovalMode,
		Cwd:          p.Workdir,
		FleetTools:   false,
		ProjectID:    task.ProjectID,
		TaskID:       task.ID,
		IssueID:      task.IssueID,
		Origin:       store.ChatOriginOrchestrator,
		ParentChatID: task.ParentChatID,
		Status:       protocol.ChatStatusStarting,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	h.resolveChatTarget(ctx, &cs)
	h.initNotesCursor(ctx, &cs)
	if err := h.store.CreateChatSession(ctx, cs); err != nil {
		_, uErr := h.store.UpdateTaskStatus(ctx, task.ID, protocol.TaskStatusFailed, "chat creation failed: "+err.Error(), "", nil, cause)
		h.warnOnErr(uErr, "could not fail a task whose chat was not created", "task_id", task.ID)
		return store.ChatSession{}, err
	}
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
	if err := h.sendAgentChat(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: p.Prompt}); err != nil {
		_, uErr := h.store.UpdateTaskStatus(ctx, task.ID, protocol.TaskStatusFailed, "chat dispatch failed: "+err.Error(), "", nil, cause)
		h.warnOnErr(uErr, "could not fail a task whose chat was not sent", "task_id", task.ID)
		return store.ChatSession{}, err
	}
	return cs, nil
}
