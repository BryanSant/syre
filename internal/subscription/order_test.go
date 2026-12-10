package subscription

import (
	"slices"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func days(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "2026-12-" + string(rune('0'+(i+1)/10)) + string(rune('0'+(i+1)%10))
	}
	return out
}

// Agents are ordered by the days they were used across the fleet, then by sessions;
// agents nobody used follow, in the popularity order.
func TestCompareAgentsPutsEvidenceFirst(t *testing.T) {
	use := fleetUse([][]protocol.AgentUse{
		{{Agent: "grok", Days: days(12), Sessions: 30}, {Agent: "claude", Days: days(9), Sessions: 400}},
		// The same days on a second machine count once; its sessions add up.
		{{Agent: "claude", Days: days(9), Sessions: 100}, {Agent: "pi", Days: days(9), Sessions: 20}},
		{{Agent: "kiro", Days: nil, Sessions: 5}, {Agent: "muse", Days: days(1), Sessions: 900}},
	})
	if _, ok := use["muse"]; ok {
		t.Fatal("one day of use counted as evidence")
	}
	if got := len(use["claude"].days); got != 9 {
		t.Fatalf("claude days = %d, want 9 (a day counts once)", got)
	}
	agents := []string{"kiro", "muse", "pi", "codex", "claude", "copilot", "grok", "agy", "opencode"}
	slices.SortFunc(agents, func(a, b string) int { return compareAgents(use, a, b) })
	want := []string{"grok", "claude", "pi", "codex", "copilot", "agy", "opencode", "muse", "kiro"}
	if !slices.Equal(agents, want) {
		t.Fatalf("order = %v\nwant    %v", agents, want)
	}
}

// With no evidence at all the order is the popularity order.
func TestCompareAgentsFallsBackToPopularity(t *testing.T) {
	agents := []string{"kiro", "muse", "pi", "codex", "claude", "copilot", "grok", "agy", "opencode"}
	slices.SortFunc(agents, func(a, b string) int { return compareAgents(nil, a, b) })
	want := []string{"claude", "codex", "copilot", "agy", "opencode", "grok", "muse", "pi", "kiro"}
	if !slices.Equal(agents, want) {
		t.Fatalf("order = %v\nwant    %v", agents, want)
	}
}
