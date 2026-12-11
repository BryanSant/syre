// Package oneshot is what Syre's one-shot model calls share: a single bounded,
// tool-free prompt to a cheap model whose answer is one JSON object, read strictly, with
// a deterministic result standing whenever the call or its answer fails. The discovery
// classifier (internal/controller) and the prose-question classifier (internal/question)
// both call through it; the hub runs the turn (an ephemeral, unpersisted agent chat).
package oneshot

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// DefaultTimeout bounds a one-shot call, start of the agent included.
const DefaultTimeout = 20 * time.Second

// ErrUnavailable says no agent or model is configured or online to take the call.
var ErrUnavailable = errors.New("no classifier agent or model is configured")

// Result is a call's raw answer with the model and effort the hub chose for it.
type Result struct {
	Raw    string
	Model  string
	Effort string
}

// ExtractJSONObject is the JSON object in raw: a code fence around it and any text
// before its first '{' or after its last '}' are dropped.
func ExtractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return strings.TrimSpace(s[start : end+1])
	}
	return s
}

// DecodeClosed reads raw's JSON object into v under a closed schema: the object must
// have exactly the members named in members, each of the type v gives it.
func DecodeClosed(raw string, members []string, v any) error {
	obj := ExtractJSONObject(raw)
	if obj == "" {
		return errors.New("empty answer")
	}
	var got map[string]jsontext.Value
	if err := json.Unmarshal([]byte(obj), &got); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	for _, m := range members {
		if _, ok := got[m]; !ok {
			return fmt.Errorf("missing member %q", m)
		}
	}
	for m := range got {
		if !slices.Contains(members, m) {
			return fmt.Errorf("unknown member %q", m)
		}
	}
	if err := json.Unmarshal([]byte(obj), v, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}
