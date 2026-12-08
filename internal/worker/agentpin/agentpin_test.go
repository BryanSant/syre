package agentpin

import (
	"maps"
	"slices"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// TestPinnedAgentsRunWithTheirSelfUpdaterOff: only a pinned agent's sessions get its
// self-updater switch; an unpinned one runs as the user installed it.
func TestPinnedAgentsRunWithTheirSelfUpdaterOff(t *testing.T) {
	t.Cleanup(func() { Set(nil) })
	Set(nil)
	for _, a := range protocol.AgentCLIs {
		if env, args := LaunchEnv(string(a)), LaunchArgs(string(a)); env != nil || args != nil {
			t.Fatalf("unpinned %s launches with %v %v", a, env, args)
		}
	}

	Set(protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICopilot: "1.0.114", protocol.AgentCLICodex: "", protocol.AgentCLIMuse: ""})
	if got := LaunchEnv("claude"); !maps.Equal(got, map[string]string{"DISABLE_AUTOUPDATER": "1"}) {
		t.Fatalf("claude env = %v", got)
	}
	if got := LaunchArgs("Copilot"); !slices.Equal(got, []string{"--no-auto-update"}) {
		t.Fatalf("copilot args = %v", got)
	}
	if got := LaunchArgs("codex"); !slices.Equal(got, []string{"-c", "check_for_update_on_startup=false"}) {
		t.Fatalf("codex args = %v", got)
	}
	if got := LaunchEnv("muse"); !maps.Equal(got, map[string]string{"MUSE_NO_AUTO_UPDATE": "1"}) {
		t.Fatalf("muse env = %v", got)
	}
	if got := LaunchEnv("grok"); got != nil {
		t.Fatalf("unpinned grok env = %v", got)
	}
	// A value the daemon inherited can't turn the updater back on.
	got := WithLaunchEnv("claude", []string{"PATH=/bin", "DISABLE_AUTOUPDATER=0"})
	if !slices.Equal(got, []string{"PATH=/bin", "DISABLE_AUTOUPDATER=1"}) {
		t.Fatalf("WithLaunchEnv = %v", got)
	}
}

// TestProbesNeverStartAnUpdate: syred's own --version/--help runs carry the switches
// that don't change which version runs, pinned or not; copilot's (which does) only
// while pinned.
func TestProbesNeverStartAnUpdate(t *testing.T) {
	t.Cleanup(func() { Set(nil) })
	Set(nil)
	if got := ProbeEnv("muse"); got["MUSE_NO_AUTO_UPDATE"] != "1" {
		t.Fatalf("muse probe env = %v", got)
	}
	if got := LaunchArgs("copilot"); got != nil {
		t.Fatalf("unpinned copilot probe args = %v", got)
	}
	Hold(protocol.AgentCLICopilot, "1.0.114")
	if v, ok := Pin("copilot"); !ok || v != "1.0.114" {
		t.Fatalf("held pin = %q %v", v, ok)
	}
	if got := LaunchArgs("copilot"); !slices.Equal(got, []string{"--no-auto-update"}) {
		t.Fatalf("held copilot args = %v", got)
	}
	if _, ok := Pin("mock"); ok {
		t.Fatal("an agent Syre doesn't update is pinned")
	}
}
