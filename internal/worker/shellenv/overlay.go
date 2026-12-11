package shellenv

import (
	"runtime"
	"strings"
)

// Overlay returns base with overrides (KEY=VALUE) applied: a later entry for a key
// replaces every earlier one, and an entry with an empty value (KEY=) removes the
// variable. Removing matters: a slot clears a variable so an inherited one does not
// leak into the agent (XAI_API_KEY, ANTHROPIC_API_KEY), and a CLI that finds it set
// but empty treats it as given (grok says "You are using XAI_API_KEY" and ignores its
// login). Keys compare without case on Windows. base is not changed.
func Overlay(base, overrides []string) []string {
	return overlay(base, overrides, runtime.GOOS == "windows")
}

func overlay(base, overrides []string, foldCase bool) []string {
	norm := func(k string) string {
		if foldCase {
			return strings.ToUpper(k)
		}
		return k
	}
	last := make(map[string]int, len(overrides))
	for i, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "" {
			last[norm(k)] = i
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, over := last[norm(k)]; !over {
			out = append(out, kv)
		}
	}
	for i, kv := range overrides {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || last[norm(k)] != i || v == "" {
			continue
		}
		out = append(out, kv)
	}
	return out
}
