package worker

import (
	"testing"
)

func TestExtractNodePackageName(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js", "@anthropic-ai/claude-code"},
		{"C:/Users/bryan/AppData/Roaming/npm/node_modules/@openai/codex/bin/codex.js", "@openai/codex"},
		{"/home/bryan/.local/share/pnpm/global/5/node_modules/grok-cli/dist/index.js", "grok-cli"},
		{"/usr/local/bin/claude", ""},
	}
	for _, tc := range cases {
		if got := extractNodePackageName(tc.path); got != tc.want {
			t.Errorf("extractNodePackageName(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestDetectAgentUpgradeNativeFallback(t *testing.T) {
	plan, reason := DetectAgentUpgrade("claude", "/home/bryan/.local/bin/claude", "/home/bryan/.local/bin/claude")
	if reason != "" {
		t.Fatalf("unexpected unsupported reason: %s", reason)
	}
	if plan.Method != "native" || plan.Binary != "/home/bryan/.local/bin/claude" || len(plan.Args) != 1 || plan.Args[0] != "update" {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	plan, reason = DetectAgentUpgrade("agy", "/usr/local/bin/agy", "/usr/local/bin/agy")
	if reason != "" || plan.Method != "native" {
		t.Fatalf("unexpected agy plan: %+v reason=%q", plan, reason)
	}
}
