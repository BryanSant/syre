package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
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

// touch creates an empty file (and its parents) for detection tests.
func touch(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestDetectAgentUpgradeUsesTheOwningNpmPrefix: an npm install is upgraded in the prefix
// it lives in, with that prefix's npm, never through whatever npm is on PATH.
func TestDetectAgentUpgradeUsesTheOwningNpmPrefix(t *testing.T) {
	prefix := t.TempDir()
	touch(t, filepath.Join(prefix, "bin", "npm"), "")
	touch(t, filepath.Join(prefix, "npm.cmd"), "")
	resolved := filepath.Join(prefix, "lib", "node_modules", "@openai", "codex", "bin", "codex.js")
	plan, reason := DetectAgentUpgrade("codex", filepath.Join(prefix, "bin", "codex"), resolved)
	if reason != "" {
		t.Fatalf("unsupported: %s", reason)
	}
	if plan.Method != protocol.AgentUpdateNPM || !strings.HasPrefix(plan.Binary, prefix) {
		t.Fatalf("plan = %+v, want npm from %s", plan, prefix)
	}
	want := []string{"install", "-g", "--prefix", prefix, "@openai/codex@latest"}
	if !slices.Equal(plan.Args, want) {
		t.Fatalf("args = %q, want %q", plan.Args, want)
	}
}

// TestDetectAgentUpgradeReadsAWindowsNpmShim: on Windows PATH holds claude.cmd, a shim
// naming the package; the upgrade targets the shim's own prefix.
func TestDetectAgentUpgradeReadsAWindowsNpmShim(t *testing.T) {
	prefix := t.TempDir()
	touch(t, filepath.Join(prefix, "npm.cmd"), "")
	shim := filepath.Join(prefix, "claude.cmd")
	touch(t, shim, "@ECHO off\r\n"+`"%_prog%"  "%dp0%\node_modules\@anthropic-ai\claude-code\cli.js" %*`+"\r\n")
	plan, reason := DetectAgentUpgrade("claude", shim, shim)
	if reason != "" {
		t.Fatalf("unsupported: %s", reason)
	}
	if plan.Method != protocol.AgentUpdateNPM || !slices.Contains(plan.Args, "@anthropic-ai/claude-code@latest") || !slices.Contains(plan.Args, prefix) {
		t.Fatalf("plan = %+v, want npm in %s", plan, prefix)
	}
}

// TestDetectAgentUpgradeRefusesWhatSyreDoesNotOwn: Syre never installs a package it has
// not named for the agent, never touches an agent it doesn't know, and leaves CLIs that
// update themselves alone.
func TestDetectAgentUpgradeRefusesWhatSyreDoesNotOwn(t *testing.T) {
	cases := []struct{ agent, bin, resolved string }{
		{"grok", "/usr/local/bin/grok", "/usr/local/lib/node_modules/grok-cli/dist/index.js"}, // a lookalike package
		{"grok", "/home/u/.local/bin/grok", "/home/u/.grok/downloads/agent-host-2.0.5-linux-x64"},
		{"copilot", "/home/u/.local/bin/copilot", "/home/u/.local/bin/copilot"},
		{"codex", "/home/u/.local/bin/codex", "/home/u/.local/bin/codex"}, // no updater of its own
		{"npm", "/usr/local/bin/npm", "/usr/local/lib/node_modules/npm/bin/npm-cli.js"},
	}
	for _, c := range cases {
		if plan, reason := DetectAgentUpgrade(c.agent, c.bin, c.resolved); reason == "" {
			t.Errorf("%s at %s: plan %+v, want it left alone", c.agent, c.resolved, plan)
		}
	}
	if runtime.GOOS == "linux" {
		if _, reason := DetectAgentUpgrade("claude", "/mnt/c/Users/u/.local/bin/claude.exe", "/mnt/c/Users/u/.local/bin/claude.exe"); !strings.Contains(reason, "Windows") {
			t.Errorf("a Windows install seen from WSL: reason %q", reason)
		}
	}
}

// TestAgentUpdateFailsItsHealthCheck: an update after which the CLI reports no version
// is a failure, not "up to date".
func TestAgentUpdateFailsItsHealthCheck(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.versions = []string{"2.1.0"} // the probe after the update returns nothing
	f.d.runAgentUpdate("claude")
	sts := f.statuses()
	if got := lastState(sts); got != protocol.AgentUpdateFailed {
		t.Fatalf("state = %q, want failed", got)
	}
	if !strings.Contains(sts[len(sts)-1].Error, "version") {
		t.Fatalf("error = %q, want the health check named", sts[len(sts)-1].Error)
	}
}
