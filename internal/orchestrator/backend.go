package orchestrator

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// maxTurns bounds LLM round-trips (tool-calling rounds) per user message.
const maxTurns = 10

// defaultSystemPrompt is the API-key backend's system prompt.
const defaultSystemPrompt = RolePrompt + "\n\n" + SchedulingPrompt

// ContextProvider optionally supplies a compact live fleet + taxonomy + memory digest for every LLM turn.
type ContextProvider interface {
	BuildCompactContext(ctx context.Context, sessionID string) string
}

// ToolDef describes an orchestrator tool in JSON Schema format.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolCall represents a single model-initiated tool invocation.
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments"`
}

// Message is the provider-agnostic chat message representation.
type Message struct {
	Role         string     `json:"role"` // "user", "assistant", "tool"
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID   string     `json:"tool_call_id,omitempty"`
	ToolName     string     `json:"tool_name,omitempty"`
	InputTokens  int64      `json:"input_tokens,omitzero"`
	OutputTokens int64      `json:"output_tokens,omitzero"`
	// AnthropicContent holds the raw assistant content blocks (including
	// signed thinking blocks) so a tool-use turn can be continued exactly as
	// the Anthropic API requires. It lives only in memory for the current turn.
	AnthropicContent jsontext.Value `json:"-"`
}

// Provider implements a direct LLM API client.
type Provider interface {
	Name() string
	Complete(ctx context.Context, model, system string, messages []Message, tools []ToolDef, onDelta func(string)) (Message, error)
}

// ToolRunner bridges the orchestrator loop to the controller's FleetService.
type ToolRunner interface {
	ToolDefinitions() []ToolDef
	ExecuteTool(ctx context.Context, name string, args jsontext.Value) (any, error)
}

// StreamCallbacks receives real-time chat events for forwarding over browser WebSocket.
type StreamCallbacks struct {
	OnDelta func(sessionID, delta string)
	OnTool  func(payload protocol.ChatToolPayload)
	OnDone  func(sessionID string, messageID int64)
	OnError func(sessionID, errMsg string)
	OnUsage func(summary store.UsageSummary)
}

// Service runs the built-in Orchestrator Chat backend with server-side tool execution.
type Service struct {
	mu       sync.RWMutex
	cfg      config.OrchestratorConfig
	store    store.Store
	runner   ToolRunner
	provider Provider
	// maxTokens caps output tokens per LLM call; 0 means provider defaults
	// (DefaultMaxTokens for Anthropic, unset for OpenAI/Gemini).
	maxTokens int
	// providerErr is set when cfg names an unsupported provider.
	providerErr error
}

// ErrUnknownProvider is returned (wrapped) for a provider name the orchestrator
// does not support.
var ErrUnknownProvider = errors.New("unknown LLM provider")

// ValidateProvider reports whether name is one of config.SupportedProviders ("" is
// allowed and means openai). Use it to reject bad config before it is applied.
func ValidateProvider(name string) error {
	if slices.Contains(config.SupportedProviders, normalizeProvider(name)) {
		return nil
	}
	return fmt.Errorf("%w %q (supported: %s)", ErrUnknownProvider, strings.TrimSpace(name), strings.Join(config.SupportedProviders, ", "))
}

// buildProvider constructs the configured provider. An unknown provider name is
// an error: silently falling back to OpenAI would send the configured API key
// to api.openai.com.
func buildProvider(cfg config.OrchestratorConfig, maxTokens int) (Provider, error) {
	if err := ValidateProvider(cfg.Provider); err != nil {
		return nil, err
	}
	switch normalizeProvider(cfg.Provider) {
	case "anthropic":
		p := NewAnthropicProvider(cfg.APIKey, cfg.BaseURL)
		p.MaxTokens = maxTokens
		return p, nil
	case "gemini":
		p := NewGeminiProvider(cfg.APIKey, cfg.BaseURL)
		p.MaxTokens = maxTokens
		return p, nil
	default:
		p := NewOpenAIProvider(cfg.APIKey, cfg.BaseURL)
		p.MaxTokens = maxTokens
		return p, nil
	}
}

// NewService creates an Orchestrator Service for the configured LLM provider.
// If the provider name is unknown the Service is still returned (so the hub can
// start), but every chat turn fails with that error and no request is sent;
// ProviderError reports it.
func NewService(cfg config.OrchestratorConfig, st store.Store, runner ToolRunner) *Service {
	s := &Service{
		cfg:    cfg,
		store:  st,
		runner: runner,
	}
	s.provider, s.providerErr = buildProvider(cfg, 0)
	return s
}

// UpdateConfig hot-reloads the LLM provider, model, base URL, and API key at
// runtime. It returns an error for an unknown provider; the new config is
// still recorded and chat turns fail with that error until it is fixed (they
// never fall back to another provider).
func (s *Service) UpdateConfig(cfg config.OrchestratorConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
	s.provider, s.providerErr = buildProvider(cfg, s.maxTokens)
	return s.providerErr
}

// ProviderError returns the error from building the configured provider, if any.
func (s *Service) ProviderError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.providerErr
}

// SetMaxTokens sets the per-call output token ceiling (0 restores provider
// defaults) and rebuilds the provider. It exists until OrchestratorConfig grows
// a max_tokens field that NewService/UpdateConfig can read directly.
func (s *Service) SetMaxTokens(n int) {
	if n < 0 {
		n = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxTokens = n
	s.provider, s.providerErr = buildProvider(s.cfg, n)
}

// SetProvider replaces the LLM provider (useful for tests).
func (s *Service) SetProvider(p Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.provider = p
	s.providerErr = nil
}

// CompleteOneShot runs a bounded, tool-free single-turn completion using the
// configured API-key provider. If no API-key provider or model is configured,
// it returns ("", false, nil) so callers can try another backend or fall back.
func (s *Service) CompleteOneShot(ctx context.Context, system, userPrompt string) (string, string, bool, error) {
	s.mu.RLock()
	cfg := s.cfg
	prov := s.provider
	provErr := s.providerErr
	s.mu.RUnlock()

	if provErr != nil || prov == nil {
		return "", "", false, nil //nolint:nilerr // no usable provider: the one-shot is skipped (ok=false)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return "", "", false, nil
	}
	if cfg.APIKey == "" && cfg.BaseURL == "" && (prov.Name() == "openai" || prov.Name() == "anthropic" || prov.Name() == "gemini") {
		return "", "", false, nil
	}
	msg, err := prov.Complete(ctx, model, system, []Message{{Role: "user", Content: userPrompt}}, nil, nil)
	if err != nil {
		return "", model, true, redactError(err, cfg.APIKey)
	}
	return msg.Content, model, true, nil
}

// HandleUserMessage persists the user's message, runs the LLM + tool-calling loop,
// persists assistant & tool turns, and streams events via cb.
func (s *Service) HandleUserMessage(ctx context.Context, sessionID, content string, cb StreamCallbacks) error {
	t := s.newChatTurn(ctx, sessionID, cb)
	if err := t.usable(); err != nil {
		return t.fail(err)
	}
	sess, err := t.ensureSession()
	if err != nil {
		return t.fail(err)
	}
	if _, err := s.store.AppendChatMessage(ctx, store.ChatMessage{
		SessionID: sessionID,
		Role:      "user",
		Content:   content,
	}); err != nil {
		return t.fail(err)
	}
	if t.needsAPIKey() {
		t.replyNoAPIKey()
		return nil
	}
	if err := t.prepare(sess); err != nil {
		return t.fail(err)
	}

	var lastMsgID int64
	finished := false
	for turn := 0; turn < maxTurns; turn++ {
		lastMsgID, finished, err = t.round()
		if err != nil {
			return t.fail(err)
		}
		if finished {
			break
		}
	}
	if !finished {
		if lastMsgID, err = t.stopAtRoundLimit(); err != nil {
			return t.fail(err)
		}
	}
	if cb.OnDone != nil {
		cb.OnDone(sessionID, lastMsgID)
	}
	return nil
}

// toolResultReplayCap is how much of a stored tool result is replayed into a later
// turn. The note tells the model to page the artifact with inspect instead of
// expecting the full payload again.
const toolResultReplayCap = 2048

const toolResultReplayNote = "\n...[truncated; call inspect again]"

func capToolResultReplay(s string) string {
	if len(s) <= toolResultReplayCap {
		return s
	}
	budget := toolResultReplayCap - len(toolResultReplayNote)
	if budget < 0 {
		budget = 0
	}
	if budget > len(s) {
		budget = len(s)
	}
	for budget > 0 && !utf8.RuneStart(s[budget]) {
		budget--
	}
	return s[:budget] + toolResultReplayNote
}

// sanitizeToolCalls makes every tool call safe to persist and replay: missing
// IDs are generated, and arguments that are not a valid JSON object are
// replaced with {}. It returns the indexes of invalid calls with a reason that
// is sent back to the model as the tool's error result.
func sanitizeToolCalls(calls []ToolCall) map[int]string {
	invalid := map[int]string{}
	for i := range calls {
		tc := &calls[i]
		if strings.TrimSpace(tc.ID) == "" {
			tc.ID = "call_" + strings.ReplaceAll(ids.UUID(), "-", "")
		}
		args := bytes.TrimSpace(tc.Arguments)
		if len(args) == 0 {
			tc.Arguments = jsontext.Value("{}")
			continue
		}
		var obj map[string]any
		if json.Unmarshal(args, &obj) != nil {
			preview := string(args)
			if len(preview) > 200 {
				preview = preview[:200] + "..."
			}
			invalid[i] = fmt.Sprintf("invalid tool arguments: expected a JSON object, got %q; the call was not executed. Retry with valid JSON arguments.", preview)
			tc.Arguments = jsontext.Value("{}")
			continue
		}
		tc.Arguments = jsontext.Value(args)
		if strings.TrimSpace(tc.Name) == "" {
			invalid[i] = "tool call is missing a tool name; the call was not executed."
		}
	}
	return invalid
}

// loadBoundedHistory keeps the prompt compact when threads grow long by summarizing overflow turns
// into persistent SQLite orchestrator_memory ("session:<id>", "thread_checkpoint") so context wipes never lose state.
func (s *Service) loadBoundedHistory(ctx context.Context, sessionID string, maxRecent int) ([]Message, string, error) {
	rows, err := s.store.ListChatMessages(ctx, sessionID)
	if err != nil {
		return nil, "", err
	}
	var checkpoint string
	if maxRecent > 0 && len(rows) > maxRecent {
		overflow := rows[:len(rows)-maxRecent]
		rows = rows[len(rows)-maxRecent:]
		// Never start recent slice on a stray tool result without its parent assistant tool_call.
		for len(rows) > 0 && rows[0].Role == "tool" {
			overflow = append(overflow, rows[0])
			rows = rows[1:]
		}
		checkpoint = compactOverflowDigest(overflow)
		if checkpoint != "" {
			_ = s.store.UpsertMemory(ctx, store.MemoryEntry{
				Scope:   "session:" + sessionID,
				Key:     "thread_checkpoint",
				Summary: checkpoint,
			})
		}
	} else {
		// Re-hydrate any previously persisted checkpoint for this session if present.
		if mems, mErr := s.store.ListMemory(ctx, "session:"+sessionID, 5); mErr == nil {
			for _, m := range mems {
				if m.Key == "thread_checkpoint" {
					checkpoint = m.Summary
					break
				}
			}
		}
	}

	msgs := make([]Message, 0, len(rows))
	for _, r := range rows {
		m := Message{
			Role:    r.Role,
			Content: r.Content,
		}
		if r.Role == "assistant" && r.ToolJSON != "" {
			_ = json.Unmarshal([]byte(r.ToolJSON), &m.ToolCalls)
		}
		if r.Role == "tool" {
			m.Content = capToolResultReplay(m.Content)
			if r.ToolJSON != "" {
				var meta struct {
					CallID string `json:"call_id"`
					Name   string `json:"name"`
				}
				_ = json.Unmarshal([]byte(r.ToolJSON), &meta)
				m.ToolCallID = meta.CallID
				m.ToolName = meta.Name
			}
		}
		msgs = append(msgs, m)
	}
	return pairToolMessages(msgs), checkpoint, nil
}

// pairToolMessages enforces the provider contract that every tool result
// directly follows the assistant message that issued its call, and every
// issued call has a result. Anywhere in the window (not only at its start) it
// drops tool rows with no matching preceding call, and removes calls whose
// results are missing (e.g. a turn interrupted mid-way). Otherwise every later
// request in the session would be rejected with HTTP 400.
func pairToolMessages(in []Message) []Message {
	out := make([]Message, 0, len(in))
	for i := 0; i < len(in); i++ {
		m := in[i]
		if m.Role == "tool" {
			continue // a tool row not consumed by the assistant branch below is an orphan
		}
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			if m.Role == "assistant" && strings.TrimSpace(m.Content) == "" {
				continue // empty assistant turns are rejected by some providers
			}
			out = append(out, m)
			continue
		}
		// Collect the contiguous run of tool results after this assistant message.
		pending := make(map[string]bool, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			pending[tc.ID] = true
		}
		var results []Message
		answered := map[string]bool{}
		j := i + 1
		for ; j < len(in) && in[j].Role == "tool"; j++ {
			id := in[j].ToolCallID
			if pending[id] && !answered[id] {
				answered[id] = true
				results = append(results, in[j])
			}
		}
		var kept []ToolCall
		for _, tc := range m.ToolCalls {
			if answered[tc.ID] {
				kept = append(kept, tc)
			}
		}
		m.ToolCalls = kept
		if len(kept) > 0 || strings.TrimSpace(m.Content) != "" {
			out = append(out, m)
			out = append(out, results...)
		}
		i = j - 1
	}
	return out
}

func compactOverflowDigest(rows []store.ChatMessage) string {
	var lines []string
	for _, r := range rows {
		text := strings.TrimSpace(r.Content)
		if text == "" {
			continue
		}
		if r.Role == "tool" {
			var meta struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			}
			_ = json.Unmarshal([]byte(r.ToolJSON), &meta)
			if meta.Name != "" {
				lines = append(lines, fmt.Sprintf("- tool %s (%s)", meta.Name, meta.Status))
			}
			continue
		}
		if len(text) > 140 {
			text = text[:140] + "..."
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", r.Role, strings.ReplaceAll(text, "\n", " ")))
	}
	if len(lines) > 16 {
		lines = lines[len(lines)-16:]
	}
	return strings.Join(lines, "\n")
}

// requestJSONOpts encode provider request bodies. Map keys are sorted (as v1 did)
// so identical requests serialize identically: tool schemas are maps, and a
// stable prefix keeps provider prompt caching effective. Tool results can carry
// command output that is not valid UTF-8; it is replaced with U+FFFD rather than
// failing the request.
var requestJSONOpts = json.JoinOptions(json.Deterministic(true), jsontext.AllowInvalidUTF8(true))

// storeJSONOpts encode JSON the backend persists and replays (tool calls and
// results, Anthropic content blocks).
var storeJSONOpts = jsontext.AllowInvalidUTF8(true)
