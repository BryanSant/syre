package orchestrator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// chatTurn is one HandleUserMessage call: the config and provider snapshotted at its
// start, and the prompt, tools and history its tool-calling rounds share.
type chatTurn struct {
	s         *Service
	ctx       context.Context
	sessionID string
	cb        StreamCallbacks
	cfg       config.OrchestratorConfig
	prov      Provider
	provErr   error

	// Filled by prepare.
	model   string
	system  string
	tools   []ToolDef
	history []Message
}

// newChatTurn snapshots the service's config and provider for one user message.
func (s *Service) newChatTurn(ctx context.Context, sessionID string, cb StreamCallbacks) *chatTurn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &chatTurn{
		s:         s,
		ctx:       ctx,
		sessionID: sessionID,
		cb:        cb,
		cfg:       s.cfg,
		prov:      s.provider,
		provErr:   s.providerErr,
	}
}

// fail scrubs secrets from err (errors reach every browser and MCP caller),
// reports it via OnError and returns the scrubbed error.
func (t *chatTurn) fail(err error) error {
	err = redactError(err, t.cfg.APIKey)
	if t.cb.OnError != nil {
		t.cb.OnError(t.sessionID, err.Error())
	}
	return err
}

// usable reports why the turn cannot reach a provider: a bad provider name or none.
func (t *chatTurn) usable() error {
	if t.provErr != nil {
		return t.provErr
	}
	if t.prov == nil {
		return errors.New("orchestrator LLM provider is not configured")
	}
	return nil
}

// ensureSession loads the chat session, creating it when it does not exist yet.
func (t *chatTurn) ensureSession() (store.ChatSession, error) {
	sess, err := t.s.store.GetChatSession(t.ctx, t.sessionID)
	if err == nil {
		return sess, nil
	}
	// Auto-create session if needed.
	sess = store.ChatSession{
		ID:        t.sessionID,
		Title:     "Orchestrator",
		Backend:   store.ChatBackendAPI,
		Provider:  t.cfg.Provider,
		Model:     t.cfg.Model,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := t.s.store.CreateChatSession(t.ctx, sess); err != nil {
		return store.ChatSession{}, err
	}
	return sess, nil
}

// needsAPIKey reports a hosted provider configured without an API key. A custom
// BaseURL is allowed without one: local OpenAI-compatible servers (Ollama, vLLM)
// need none.
func (t *chatTurn) needsAPIKey() bool {
	name := t.prov.Name()
	return t.cfg.APIKey == "" && t.cfg.BaseURL == "" && (name == "openai" || name == "anthropic" || name == "gemini")
}

// replyNoAPIKey answers with a canned assistant message explaining that the API-key
// backend has no key, instead of sending a request that would fail.
func (t *chatTurn) replyNoAPIKey() {
	msg := fmt.Sprintf("This chat uses the optional API-key backend, which has no API key configured for provider %q. Agent chats run on your logged-in agent CLIs and need no API key: start a new chat with an agent, or add a key in Settings.", t.cfg.Provider)
	if t.cb.OnDelta != nil {
		t.cb.OnDelta(t.sessionID, msg)
	}
	msgID, _ := t.s.store.AppendChatMessage(t.ctx, store.ChatMessage{
		SessionID: t.sessionID,
		Role:      "assistant",
		Content:   msg,
	})
	if t.cb.OnDone != nil {
		t.cb.OnDone(t.sessionID, msgID)
	}
}

// prepare loads the bounded history and builds the system prompt, model and tool
// list the rounds use.
func (t *chatTurn) prepare(sess store.ChatSession) error {
	history, checkpoint, err := t.s.loadBoundedHistory(t.ctx, t.sessionID, 24)
	if err != nil {
		return err
	}
	t.history = history

	system := defaultSystemPrompt
	if cp, ok := t.s.runner.(ContextProvider); ok {
		if compact := strings.TrimSpace(cp.BuildCompactContext(t.ctx, t.sessionID)); compact != "" {
			system += "\n\n## Live Fleet & Memory Snapshot\n" + compact
		}
	}
	if checkpoint != "" {
		system += "\n\n## Thread Checkpoint (Earlier Compacted Turns)\n" + checkpoint
	}
	if t.cfg.SystemExtra != "" {
		system += "\n\n" + t.cfg.SystemExtra
	}
	t.system = system

	t.model = t.cfg.Model
	if t.model == "" {
		t.model = sess.Model
	}
	t.tools = t.s.runner.ToolDefinitions()
	return nil
}

// round runs one LLM call and the tool calls it asks for. It returns the id of the
// saved assistant message and whether the model answered without calling tools.
func (t *chatTurn) round() (int64, bool, error) {
	reply, err := t.prov.Complete(t.ctx, t.model, t.system, t.history, t.tools, func(delta string) {
		if t.cb.OnDelta != nil && delta != "" {
			t.cb.OnDelta(t.sessionID, delta)
		}
	})
	if err != nil {
		return 0, false, err
	}
	t.recordUsage(reply)

	// Validate tool calls before anything is persisted: a call with malformed
	// arguments must not be dropped from the assistant row while its tool
	// result is saved (that orphan would 400 every later request).
	invalid := sanitizeToolCalls(reply.ToolCalls)

	msgID, err := t.saveReply(reply)
	if err != nil {
		return 0, false, err
	}
	t.history = append(t.history, reply)
	if len(reply.ToolCalls) == 0 {
		return msgID, true, nil
	}
	for i, tc := range reply.ToolCalls {
		reason, bad := invalid[i]
		if err := t.runTool(tc, reason, bad); err != nil {
			return msgID, false, err
		}
	}
	return msgID, false, nil
}

// recordUsage stores a reply's token counts and pushes the new usage summary.
func (t *chatTurn) recordUsage(reply Message) {
	if reply.InputTokens <= 0 && reply.OutputTokens <= 0 {
		return
	}
	_ = t.s.store.RecordUsage(t.ctx, store.UsageEvent{
		Provider:     t.prov.Name(),
		Model:        t.model,
		InputTokens:  reply.InputTokens,
		OutputTokens: reply.OutputTokens,
	})
	if t.cb.OnUsage != nil {
		if sum, uErr := t.s.store.GetUsageSummary(t.ctx); uErr == nil {
			t.cb.OnUsage(sum)
		}
	}
}

// saveReply persists an assistant reply with its tool calls.
func (t *chatTurn) saveReply(reply Message) (int64, error) {
	toolJSON := ""
	if len(reply.ToolCalls) > 0 {
		b, mErr := json.Marshal(reply.ToolCalls, storeJSONOpts)
		if mErr != nil {
			return 0, fmt.Errorf("encode tool calls: %w", mErr)
		}
		toolJSON = string(b)
	}
	id, err := t.s.store.AppendChatMessage(t.ctx, store.ChatMessage{
		SessionID: t.sessionID,
		Role:      "assistant",
		Content:   reply.Content,
		ToolJSON:  toolJSON,
	})
	if err != nil {
		return 0, fmt.Errorf("save assistant message: %w", err)
	}
	return id, nil
}

// runTool executes one tool call (or, when bad, reports invalidReason to the model
// without executing it), streams its progress, and persists and replays its result.
func (t *chatTurn) runTool(tc ToolCall, invalidReason string, bad bool) error {
	var parsedArgs any
	_ = json.Unmarshal(tc.Arguments, &parsedArgs)

	if t.cb.OnTool != nil {
		t.cb.OnTool(protocol.ChatToolPayload{
			SessionID: t.sessionID,
			CallID:    tc.ID,
			Name:      tc.Name,
			Args:      parsedArgs,
			Status:    "running",
		})
	}

	status := "completed"
	var resultPayload any
	if bad {
		// Never execute a call whose arguments we could not parse; tell the model instead.
		status = "error"
		resultPayload = map[string]string{"error": invalidReason}
	} else {
		res, execErr := t.s.runner.ExecuteTool(t.ctx, tc.Name, tc.Arguments)
		resultPayload = res
		if execErr != nil {
			status = "error"
			resultPayload = map[string]string{"error": execErr.Error()}
		}
	}

	resBytes, mErr := json.Marshal(resultPayload, storeJSONOpts)
	if mErr != nil {
		status = "error"
		resultPayload = map[string]string{"error": "tool result could not be encoded: " + mErr.Error()}
		resBytes, _ = json.Marshal(resultPayload, storeJSONOpts) // map[string]string always encodes
	}
	content := capToolResultReplay(string(resBytes))
	if content != string(resBytes) {
		resultPayload = content
	}
	if t.cb.OnTool != nil {
		t.cb.OnTool(protocol.ChatToolPayload{
			SessionID: t.sessionID,
			CallID:    tc.ID,
			Name:      tc.Name,
			Args:      parsedArgs,
			Result:    resultPayload,
			Status:    status,
		})
	}

	metaBytes, mErr := json.Marshal(map[string]any{
		"call_id": tc.ID,
		"name":    tc.Name,
		"status":  status,
	})
	if mErr != nil {
		return fmt.Errorf("encode tool metadata: %w", mErr)
	}
	if _, err := t.s.store.AppendChatMessage(t.ctx, store.ChatMessage{
		SessionID: t.sessionID,
		Role:      "tool",
		Content:   content,
		ToolJSON:  string(metaBytes),
	}); err != nil {
		return fmt.Errorf("save tool result: %w", err)
	}

	t.history = append(t.history, Message{
		Role:       "tool",
		Content:    content,
		ToolCallID: tc.ID,
		ToolName:   tc.Name,
	})
	return nil
}

// stopAtRoundLimit ends a turn whose model was still calling tools when the round
// limit hit with an explicit assistant message instead of silently stopping, and
// returns that message's id.
func (t *chatTurn) stopAtRoundLimit() (int64, error) {
	msg := fmt.Sprintf("I stopped after %d tool-calling rounds without reaching a final answer. Ask me to continue if you want me to keep going.", maxTurns)
	if t.cb.OnDelta != nil {
		t.cb.OnDelta(t.sessionID, msg)
	}
	id, err := t.s.store.AppendChatMessage(t.ctx, store.ChatMessage{
		SessionID: t.sessionID,
		Role:      "assistant",
		Content:   msg,
	})
	if err != nil {
		return 0, fmt.Errorf("save assistant message: %w", err)
	}
	return id, nil
}
