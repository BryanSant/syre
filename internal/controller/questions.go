package controller

import (
	"context"
	"os/exec"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// questionPart is the Hub state of the question queue (internal/question).
type questionPart struct {
	// questions is the question queue.
	questions *question.Service
	// startOrchestratorChat creates an Orchestrator chat (the Server's createChat) for a
	// delegated question no live Orchestrator chat can take; nil fails the delegation.
	startOrchestratorChat func(ctx context.Context) (store.ChatSession, error)
	// AskUserTimeout bounds how long the ask_user MCP tool waits (default 30m).
	AskUserTimeout time.Duration
	// KaPath is the ka CLI used to resolve issue references ("" = ka on PATH).
	KaPath string
	// kaShowFn and ghPRFn replace ka/gh in tests.
	kaShowFn func(ctx context.Context, id string) ([]byte, error)
	ghPRFn   func(ctx context.Context, repo, number string) ([]byte, error)
}

// init builds the question queue and registers the question tools of a chat's MCP
// server: ask_user, and for an Orchestrator chat the delegated-question tools.
func (p *questionPart) init(h *Hub) {
	p.questions = newQuestionService(h)
	h.addChatTools(func(srv *mcp.Server, c chatMCPContext) { p.questions.AddChatTools(srv, c.cs) })
}

// stop stops any pending delegation timers so they cannot fire after Shutdown.
func (p *questionPart) stop(*Hub) { p.questions.Close() }

// askTimeout is how long ask_user waits for the user (AskUserTimeout, else the default).
func (h *Hub) askTimeout() time.Duration {
	if h.AskUserTimeout > 0 {
		return h.AskUserTimeout
	}
	return defaultAskUserTimeout
}

// mcpToolTimeoutSeconds is the MCP tool-call timeout handed to managed agents: longer
// than the hub's own ask_user wait, so the hub always answers first.
func (h *Hub) mcpToolTimeoutSeconds() int {
	return int((h.askTimeout() + 10*time.Minute) / time.Second)
}

// kaShow runs `ka show <id> --json --offline` on the hub host (replaceable in tests).
func (h *Hub) kaShow(ctx context.Context, id string) ([]byte, error) {
	if h.kaShowFn != nil {
		return h.kaShowFn(ctx, id)
	}
	bin := h.KaPath
	if bin == "" {
		bin = "ka"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, err
	}
	return executil.Probe(ctx, question.RefResolveTimeout, path, "show", id, "--json", "--offline")
}

// ghPRView runs `gh pr view` for a repository (replaceable in tests).
func (h *Hub) ghPRView(ctx context.Context, repo, number string) ([]byte, error) {
	if h.ghPRFn != nil {
		return h.ghPRFn(ctx, repo, number)
	}
	path, err := exec.LookPath("gh")
	if err != nil {
		return nil, err
	}
	return executil.Probe(ctx, question.RefResolveTimeout, path, "pr", "view", number, "-R", repo, "--json", "title,state,url,body")
}

// orchestratorChat returns the current Orchestrator chat: the default one while it is
// live, else the most recently active live Orchestrator chat. A chat detached by /clear
// or New chat (dormant) or released to another client is never current: the chat that
// replaced it is, so pulses and delegations follow the user to it.
func (h *Hub) orchestratorChat(ctx context.Context) (store.ChatSession, bool) {
	if id, _, _ := h.store.GetSetting(ctx, orchestratorChatSetting); id != "" {
		if cs, err := h.store.GetChatSession(ctx, id); err == nil && question.LiveOrchestratorChat(cs) {
			return cs, true
		}
	}
	for _, cs := range h.orchestratorChats(ctx) { // most recently active first
		if question.LiveOrchestratorChat(cs) {
			return cs, true
		}
	}
	return store.ChatSession{}, false
}
