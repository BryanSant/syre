package schedtest

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// Tools calls the orchestrator's MCP tools: text is the result's text content, and a
// tool error (the result's isError) comes back as an error with that text.
type Tools interface {
	Call(ctx context.Context, name string, args map[string]any) (string, error)
}

// ToolError is a tool's own error result (isError), as opposed to a transport error.
type ToolError struct{ Text string }

func (e *ToolError) Error() string { return e.Text }

// Call is one recorded tool call.
type Call struct {
	Tool   string         `json:"tool"`
	Args   map[string]any `json:"args,omitempty"`
	Error  string         `json:"error,omitempty"`
	TookMS int64          `json:"took_ms"`
}

// String is the call in a line: tool and its action, kind or detail.
func (c Call) String() string {
	s := c.Tool
	for _, k := range []string{"action", "kind", "detail", "scope"} {
		if v, ok := c.Args[k].(string); ok && v != "" {
			s += " " + k + "=" + v
		}
	}
	if c.Error != "" {
		s += " (error)"
	}
	return s
}

// Recorder records every call an orchestrator makes, for scoring.
type Recorder struct {
	Tools Tools
	mu    sync.Mutex
	calls []Call
}

// Call calls the tool and records it.
func (r *Recorder) Call(ctx context.Context, name string, args map[string]any) (string, error) {
	start := time.Now()
	text, err := r.Tools.Call(ctx, name, args)
	c := Call{Tool: name, Args: args, TookMS: time.Since(start).Milliseconds()}
	if err != nil {
		c.Error = err.Error()
	}
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
	return text, err
}

// Record adds a call made outside Call (an agent orchestrator's calls, as the hub saw
// them).
func (r *Recorder) Record(c Call) {
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
}

// Calls are the calls so far.
func (r *Recorder) Calls() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Call(nil), r.calls...)
}

// Count is the number of calls of tool with args matching every key of match.
func (r *Recorder) Count(tool string, match map[string]string) int {
	n := 0
	for _, c := range r.Calls() {
		if c.Tool != tool {
			continue
		}
		ok := true
		for k, v := range match {
			if fmt.Sprint(c.Args[k]) != v {
				ok = false
			}
		}
		if ok {
			n++
		}
	}
	return n
}

// Find is the calls of tool with args matching every key of match.
func (r *Recorder) Find(tool string, match map[string]string) []Call {
	var out []Call
	for _, c := range r.Calls() {
		if c.Tool != tool {
			continue
		}
		ok := true
		for k, v := range match {
			if fmt.Sprint(c.Args[k]) != v {
				ok = false
			}
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

// decode unmarshals a tool's JSON text into v.
func decode(text string, v any) error {
	if err := json.Unmarshal([]byte(text), v); err != nil {
		return fmt.Errorf("decode %.200q: %w", text, err)
	}
	return nil
}
