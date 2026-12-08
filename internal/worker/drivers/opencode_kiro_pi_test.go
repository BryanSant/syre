package drivers

import (
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestOpenCodeDriver_BuildCommand(t *testing.T) {
	d := &OpenCodeDriver{}
	spec := d.BuildCommand(LaunchOptions{
		Mode:         "oneshot",
		ApprovalMode: protocol.ApprovalModeFullAccess,
		Model:        "openrouter/anthropic/claude-sonnet",
		Effort:       "high",
		Prompt:       "fix tests",
	})
	if !slices.Contains(spec.Args, "run") || !slices.Contains(spec.Args, "--auto") || !slices.Contains(spec.Args, "--variant") {
		t.Fatalf("unexpected opencode args: %v", spec.Args)
	}
	if !slices.Contains(spec.Env, `OPENCODE_CONFIG_CONTENT={"permission":"allow"}`) {
		t.Fatalf("missing allow permission env: %v", spec.Env)
	}

	plan := d.BuildCommand(LaunchOptions{Mode: "interactive", ApprovalMode: protocol.ApprovalModePlan})
	if !slices.Contains(plan.Args, "--agent") || !slices.Contains(plan.Args, "plan") {
		t.Fatalf("expected --agent plan in %v", plan.Args)
	}
}

func TestKiroDriver_BuildCommand(t *testing.T) {
	d := &KiroDriver{}
	spec := d.BuildCommand(LaunchOptions{
		Mode:         "oneshot",
		ApprovalMode: protocol.ApprovalModeFullAccess,
		Model:        "claude-sonnet",
		Effort:       "medium",
		Prompt:       "check",
	})
	for _, want := range []string{"chat", "--agent-engine", "v3", "--trust-workspace", "--no-interactive", "--trust-all-tools"} {
		if !slices.Contains(spec.Args, want) {
			t.Fatalf("kiro args %v missing %q", spec.Args, want)
		}
	}
}

func TestPiDriver_BuildCommand(t *testing.T) {
	d := &PiDriver{}
	plan := d.BuildCommand(LaunchOptions{
		Mode:         "oneshot",
		ApprovalMode: protocol.ApprovalModePlan,
		Model:        "anthropic/claude-sonnet",
		Effort:       "high",
		Prompt:       "review",
	})
	if !slices.Contains(plan.Args, "-p") || !slices.Contains(plan.Args, "--tools") || !slices.Contains(plan.Args, piPlanTools) || !slices.Contains(plan.Args, "--thinking") {
		t.Fatalf("unexpected pi plan args: %v", plan.Args)
	}
	full := d.BuildCommand(LaunchOptions{Mode: "interactive", ApprovalMode: protocol.ApprovalModeFullAccess})
	if slices.Contains(full.Args, "--tools") {
		t.Fatalf("full access pi should not restrict --tools: %v", full.Args)
	}
}

// TestOpenCodeApprovalEnv: each approval mode sets the config OpenCode merges last.
func TestOpenCodeApprovalEnv(t *testing.T) {
	for _, tc := range []struct {
		mode protocol.ApprovalMode
		want string
	}{
		{protocol.ApprovalModeAsk, `OPENCODE_CONFIG_CONTENT={"permission":{"edit":"ask","bash":"ask"}}`},
		{protocol.ApprovalModeFullAccess, `OPENCODE_CONFIG_CONTENT={"permission":"allow"}`},
		{protocol.ApprovalModeAuto, ""},
		{protocol.ApprovalModePlan, ""},
	} {
		spec := (&OpenCodeDriver{}).BuildCommand(LaunchOptions{Prompt: "x", ApprovalMode: tc.mode})
		var got string
		for _, e := range spec.Env {
			if strings.HasPrefix(e, "OPENCODE_CONFIG_CONTENT=") {
				got = e
			}
		}
		if got != tc.want {
			t.Errorf("%s: env %q, want %q", tc.mode, got, tc.want)
		}
	}
}
