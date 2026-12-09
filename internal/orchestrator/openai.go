package orchestrator

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// OpenAIProvider talks to OpenAI and any OpenAI-compatible endpoint
// (OpenRouter, xAI/Grok, Ollama, vLLM, LiteLLM).
type OpenAIProvider struct {
	apiKey  string
	baseURL string
	// MaxTokens, when >0, is sent as max_completion_tokens.
	MaxTokens int
	httpOpts
}

func NewOpenAIProvider(apiKey, baseURL string) *OpenAIProvider {
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	return &OpenAIProvider{
		apiKey:   apiKey,
		baseURL:  baseURL,
		httpOpts: defaultHTTPOpts(),
	}
}

func (p *OpenAIProvider) Name() string { return "openai" }

// Complete sends one streamed chat-completions request and assembles the reply,
// streaming text deltas to onDelta.
func (p *OpenAIProvider) Complete(ctx context.Context, model, system string, messages []Message, tools []ToolDef, onDelta func(string)) (Message, error) {
	if model == "" {
		return Message{}, ErrNoModel
	}
	raw, err := json.Marshal(p.requestBody(model, system, messages, tools), requestJSONOpts)
	if err != nil {
		return Message{}, err
	}

	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")
	hdr.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		hdr.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.postJSON(ctx, p.baseURL+"/chat/completions", hdr, raw)
	if err != nil {
		return Message{}, fmt.Errorf("openai request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Message{}, fmt.Errorf("openai HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return readOpenAIStream(resp.Body, onDelta)
}

// requestBody is the chat-completions request: the system prompt and messages in
// OpenAI's shape, streaming with usage, the output cap and the tools.
func (p *OpenAIProvider) requestBody(model, system string, messages []Message, tools []ToolDef) map[string]any {
	reqBody := map[string]any{
		"model":          model,
		"messages":       openAIMessages(system, messages),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if p.MaxTokens > 0 {
		reqBody["max_completion_tokens"] = p.MaxTokens
	}
	if len(tools) > 0 {
		apiTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			apiTools = append(apiTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  t.Parameters,
				},
			})
		}
		reqBody["tools"] = apiTools
	}
	return reqBody
}

// openAIMessages converts the system prompt and history to OpenAI chat messages,
// with tool calls as function calls whose arguments are a JSON string.
func openAIMessages(system string, messages []Message) []map[string]any {
	apiMsgs := make([]map[string]any, 0, len(messages)+1)
	if system != "" {
		apiMsgs = append(apiMsgs, map[string]any{"role": "system", "content": system})
	}
	for _, m := range messages {
		entry := map[string]any{"role": m.Role, "content": m.Content}
		if m.Role == "tool" {
			entry["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]any
			for _, tc := range m.ToolCalls {
				argsStr := string(tc.Arguments)
				if argsStr == "" {
					argsStr = "{}"
				}
				tcs = append(tcs, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": argsStr,
					},
				})
			}
			entry["tool_calls"] = tcs
		}
		apiMsgs = append(apiMsgs, entry)
	}
	return apiMsgs
}

// openAIChunk is one server-sent event of a streamed chat completion.
type openAIChunk struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// openAIToolCall accumulates one tool call streamed in fragments.
type openAIToolCall struct {
	id   string
	name string
	args strings.Builder
}

// openAIStream accumulates a streamed reply: text, usage, tool calls in first-seen
// order, and whether the stream finished.
type openAIStream struct {
	content      strings.Builder
	inputTokens  int64
	outputTokens int64
	calls        map[int]*openAIToolCall
	order        []int
	sawDone      bool
	finishReason string
}

// readOpenAIStream reads a chat-completions event stream into the reply message. A
// stream that ends with neither [DONE] nor a finish reason is an error: the reply
// may be truncated.
func readOpenAIStream(body io.Reader, onDelta func(string)) (Message, error) {
	st := &openAIStream{calls: map[int]*openAIToolCall{}}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			st.sawDone = true
			break
		}
		var chunk openAIChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if err := st.apply(chunk, onDelta); err != nil {
			return Message{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return Message{}, fmt.Errorf("openai stream: %w", err)
	}
	if !st.sawDone && st.finishReason == "" {
		// The connection closed before the model finished: the reply (and any
		// tool-call arguments) may be truncated, so do not treat it as complete.
		return Message{}, errors.New("openai stream ended unexpectedly (no finish_reason or [DONE]); the response may be truncated")
	}
	return st.message(), nil
}

// apply folds one chunk into the stream, streaming its text to onDelta. An error
// chunk ends the stream with that error.
func (st *openAIStream) apply(chunk openAIChunk, onDelta func(string)) error {
	if chunk.Error != nil {
		// Providers report mid-stream failures (overload, moderation, context
		// length) as an error chunk; surface it instead of a silent short reply.
		msg := strings.TrimSpace(chunk.Error.Message)
		if msg == "" {
			msg = "unknown error"
		}
		if chunk.Error.Type != "" {
			msg = chunk.Error.Type + ": " + msg
		}
		return fmt.Errorf("openai stream error: %s", msg)
	}
	if chunk.Usage != nil {
		st.inputTokens = chunk.Usage.PromptTokens
		st.outputTokens = chunk.Usage.CompletionTokens
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	if fr := chunk.Choices[0].FinishReason; fr != "" {
		st.finishReason = fr
	}
	d := chunk.Choices[0].Delta
	if d.Content != "" {
		st.content.WriteString(d.Content)
		if onDelta != nil {
			onDelta(d.Content)
		}
	}
	for _, tc := range d.ToolCalls {
		acc, ok := st.calls[tc.Index]
		if !ok {
			acc = &openAIToolCall{}
			st.calls[tc.Index] = acc
			st.order = append(st.order, tc.Index)
		}
		if tc.ID != "" {
			acc.id = tc.ID
		}
		if tc.Function.Name != "" {
			acc.name = tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			acc.args.WriteString(tc.Function.Arguments)
		}
	}
	return nil
}

// message is the assembled assistant reply; a tool call with no arguments gets {}.
func (st *openAIStream) message() Message {
	out := Message{
		Role:         "assistant",
		Content:      st.content.String(),
		InputTokens:  st.inputTokens,
		OutputTokens: st.outputTokens,
	}
	for _, idx := range st.order {
		acc := st.calls[idx]
		argStr := strings.TrimSpace(acc.args.String())
		if argStr == "" {
			argStr = "{}"
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:        acc.id,
			Name:      acc.name,
			Arguments: jsontext.Value(argStr),
		})
	}
	return out
}
