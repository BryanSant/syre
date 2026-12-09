package drivers

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestClaudeSessionIDPerLaunch(t *testing.T) {
	d := &ClaudeDriver{}
	a := d.BuildCommand(LaunchOptions{TaskID: "A", Prompt: "x", Mode: protocol.TaskModeOneshot})
	b := d.BuildCommand(LaunchOptions{TaskID: "B", Prompt: "x", Mode: protocol.TaskModeInteractive})
	sa, sb := d.sessionFor("A"), d.sessionFor("B")
	if sa == "" || sb == "" || sa == sb {
		t.Fatalf("expected distinct session ids, got %q %q", sa, sb)
	}
	for _, c := range []struct {
		args []string
		sid  string
	}{{a.Args, sa}, {b.Args, sb}} {
		i := slices.Index(c.args, "--session-id")
		if i < 0 || i+1 >= len(c.args) || c.args[i+1] != c.sid {
			t.Fatalf("missing --session-id %s in %q", c.sid, c.args)
		}
	}
	_ = d.ExtractSummary(context.Background(), SummaryOptions{TaskID: "A"})
	if d.sessionFor("A") != "" {
		t.Fatal("session mapping not cleared after the task finished")
	}
}

// Telemetry must come only from the task's own session file, not from another session
// (a concurrent task or the user's own claude) in the same project directory.
func TestClaudeWatchTelemetryIsolatedPerSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	workdir := t.TempDir()
	d := &ClaudeDriver{}
	d.BuildCommand(LaunchOptions{TaskID: "mine", Prompt: "x"})
	sid := d.sessionFor("mine")

	projDir := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(workdir))
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mine := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"mine"}]}}` + "\n"
	other := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"OTHER"}]},"x":1}` + "\n"
	if err := os.WriteFile(filepath.Join(projDir, "00000000-0000-0000-0000-000000000000.jsonl"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, sid+".jsonl"), []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}

	lines := make(chan string)
	close(lines)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.WatchTelemetry(ctx, WatchOptions{TaskID: "mine", Workdir: workdir, OutputLines: lines}, func(TelemetryEvent) {})
	if got := d.ExtractSummary(ctx, SummaryOptions{TaskID: "mine"}); got != "mine" {
		t.Fatalf("summary = %q, want only this session's text", got)
	}
}

// A task on a second account (CLAUDE_CONFIG_DIR in its env) is tailed in that account's
// config folder, not ~/.claude.
func TestClaudeWatchTelemetryUsesConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	cfg := t.TempDir()
	workdir := t.TempDir()
	d := &ClaudeDriver{}
	d.BuildCommand(LaunchOptions{TaskID: "two", Prompt: "x", Env: []string{"CLAUDE_CONFIG_DIR=" + cfg}})
	projDir := filepath.Join(cfg, "projects", encodeClaudeProjectDir(workdir))
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"second account"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(projDir, d.sessionFor("two")+".jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string)
	close(lines)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.WatchTelemetry(ctx, WatchOptions{TaskID: "two", Workdir: workdir, OutputLines: lines}, func(TelemetryEvent) {})
	if got := d.ExtractSummary(ctx, SummaryOptions{TaskID: "two"}); got != "second account" {
		t.Fatalf("summary = %q, want the second account's session text", got)
	}
}
