package worker

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/shells"
)

func TestInstallAgentHooksIdempotentAndPreservesExistingSettings(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{"theme":"dark","customFlag":true,"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"echo user-hook"}]}]}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	// Run twice to verify idempotency
	rep1, err := InstallAgentHooks(home, "/usr/local/bin/syred")
	if err != nil || !rep1.ClaudeHooksInstalled || !rep1.AgySkillInstalled {
		t.Fatalf("InstallAgentHooks #1 failed: rep=%+v err=%v", rep1, err)
	}
	rep2, err := InstallAgentHooks(home, "/usr/local/bin/syred")
	if err != nil || !rep2.ClaudeHooksInstalled {
		t.Fatalf("InstallAgentHooks #2 failed: rep=%+v err=%v", rep2, err)
	}

	raw, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The user's file is edited in place, never re-encoded: the compact one-liner keeps
	// its key order and layout, with our entries added in the same style.
	if !strings.HasPrefix(string(raw), `{"theme":"dark","customFlag":true,"hooks":{"PreToolUse":[{"matcher":"Bash"`) || strings.Contains(string(raw), "\n") {
		t.Fatalf("settings.json layout:\n%s", raw)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["theme"] != "dark" || parsed["customFlag"] != true {
		t.Fatalf("existing claude settings were not preserved: %+v", parsed)
	}
	hooks := parsed["hooks"].(map[string]any)
	pre := hooks["PreToolUse"].([]any)
	if len(pre) != 2 { // 1 user hook + 1 Syre hook (no duplicate on second install!)
		t.Fatalf("expected 2 PreToolUse hooks (1 user + 1 syre), got %d: %+v", len(pre), pre)
	}
}

func TestHookEventDiscoveryAndQuotaCollection(t *testing.T) {
	home := t.TempDir()

	var emitted []protocol.ExternalSessionPayload
	disc := NewSessionDiscovery(home, nil, func(p protocol.ExternalSessionPayload) {
		emitted = append(emitted, p)
	})

	if err := RecordHookEvent(home, HookEvent{
		SessionID: "ext-agy-1",
		Agent:     "agy",
		Event:     "PreToolUse",
		Cwd:       "/srv/app1",
		FilePath:  "main.go",
	}); err != nil {
		t.Fatalf("RecordHookEvent failed: %v", err)
	}
	disc.PollHookEvents(context.Background())

	if len(emitted) != 1 || emitted[0].Agent != "agy" || emitted[0].Status != "working" || emitted[0].Cwd != "/srv/app1" {
		t.Fatalf("unexpected hook discovery emission: %+v", emitted)
	}

	// Stop hook transitions an open interactive session to "idle" (not spinning, not exited)
	if err := RecordHookEvent(home, HookEvent{
		SessionID: "ext-agy-1",
		Agent:     "agy",
		Event:     "Stop",
		Cwd:       "/srv/app1",
	}); err != nil {
		t.Fatalf("RecordHookEvent Stop failed: %v", err)
	}
	disc.PollHookEvents(context.Background())
	if len(emitted) != 2 || emitted[1].Status != "idle" {
		t.Fatalf("expected Stop hook to emit idle status, got %+v", emitted)
	}
}

func TestResolveHookCallerSkipsShellWrappers(t *testing.T) {
	// Tree: init(1) -> sshd(10) -> bash(20) -> claude(100) -> bash(150, jt.sh) -> claude(200) -> sh(250, hook wrapper)
	procs := []shells.Proc{
		{PID: 1, PPID: 0, Name: "systemd"},
		{PID: 10, PPID: 1, Name: "sshd"},
		{PID: 20, PPID: 10, Name: "bash"},
		{PID: 100, PPID: 20, Name: "claude"},
		{PID: 150, PPID: 100, Name: "bash"},
		{PID: 200, PPID: 150, Name: "claude"},
		{PID: 250, PPID: 200, Name: "sh"},
	}
	pid, anc := resolveHookCaller(250, procs)
	if pid != 200 {
		t.Fatalf("expected caller PID 200, got %d", pid)
	}
	wantAnc := []int{150, 100, 20, 10, 1}
	if !slices.Equal(anc, wantAnc) {
		t.Fatalf("expected ancestors %v, got %v", wantAnc, anc)
	}
}

func TestHookSessionReapedWhenPIDExits(t *testing.T) {
	home := t.TempDir()
	var emitted []protocol.ExternalSessionPayload
	disc := NewSessionDiscovery(home, nil, func(p protocol.ExternalSessionPayload) {
		emitted = append(emitted, p)
	})

	if err := RecordHookEvent(home, HookEvent{
		SessionID: "child-claude-1",
		Agent:     "claude",
		Event:     "Stop",
		Cwd:       "/srv/app1",
		PID:       200,
		Ancestors: []int{150, 100},
	}); err != nil {
		t.Fatalf("RecordHookEvent failed: %v", err)
	}
	disc.PollHookEvents(context.Background())
	if len(emitted) != 1 || emitted[0].Status != "idle" {
		t.Fatalf("expected initial idle emission, got %+v", emitted)
	}
	if pids := disc.observedPIDs(); pids["child-claude-1"] != 200 {
		t.Fatalf("expected observedPIDs to include hook PID 200, got %+v", pids)
	}

	// Process 200 is still alive: stays idle (no new emission).
	disc.scanProcessList(context.Background(), []psEntry{
		{pid: 100, ppid: 1, comm: "claude", checked: true},
		{pid: 200, ppid: 150, comm: "claude", checked: true},
	})
	if len(emitted) != 1 {
		t.Fatalf("expected no done emission while PID 200 is alive, got %+v", emitted)
	}

	// Process 200 exits: hook session is reaped to done.
	disc.scanProcessList(context.Background(), []psEntry{
		{pid: 100, ppid: 1, comm: "claude", checked: true},
	})
	if len(emitted) != 2 || emitted[1].ExternalID != "child-claude-1" || emitted[1].Status != "done" {
		t.Fatalf("expected hook session to be reaped to done, got %+v", emitted)
	}
}

func TestCrossAgentParentAndTranscriptDetection(t *testing.T) {
	home := t.TempDir()
	var emitted []protocol.ExternalSessionPayload
	disc := NewSessionDiscovery(home, nil, func(p protocol.ExternalSessionPayload) {
		emitted = append(emitted, p)
	})
	disc.observed = newObservedSessions(observedConfig{Fresh: true}, disc.emitIfChanged)

	// 1. Parent claude session (transcript-backed, PID 100).
	handleRow(disc.observed, observe.Update{
		Kind: observe.UpdateEvents,
		Session: observe.Session{
			Agent:     "claude",
			ID:        "parent-claude",
			Path:      "/home/u/.claude/projects/p/parent-claude.jsonl",
			Cwd:       "/srv/app",
			PID:       100,
			Ancestors: []int{20, 10, 1},
			Status:    protocol.ChatStatusWorking,
		},
	})
	if len(emitted) != 1 || !emitted[0].HasTranscript || emitted[0].ParentExternalID != "" {
		t.Fatalf("unexpected parent emission: %+v", emitted)
	}

	// 2. Child claude -p spawned via jt.sh (hook-only, no transcript, PID 200 -> 150 -> 100).
	if err := RecordHookEvent(home, HookEvent{
		SessionID: "child-claude-p",
		Agent:     "claude",
		Event:     "PreToolUse",
		Tool:      "Bash",
		Cwd:       "/srv/app",
		PID:       200,
		Ancestors: []int{150, 100, 20, 10, 1},
	}); err != nil {
		t.Fatalf("RecordHookEvent failed: %v", err)
	}
	disc.PollHookEvents(context.Background())
	if len(emitted) != 2 {
		t.Fatalf("expected 2 emissions, got %+v", emitted)
	}
	if emitted[1].ExternalID != "child-claude-p" || emitted[1].ParentExternalID != "parent-claude" || emitted[1].HasTranscript {
		t.Fatalf("expected transcript-less child linked to parent-claude, got %+v", emitted[1])
	}

	// 3. Cross-agent transcript-backed child: claude(100) -> bash(160) -> grok(300).
	handleRow(disc.observed, observe.Update{
		Kind: observe.UpdateEvents,
		Session: observe.Session{
			Agent:     "grok",
			ID:        "child-grok",
			Path:      "/home/u/.grok/sessions/child-grok.jsonl",
			Cwd:       "/srv/app",
			PID:       300,
			Ancestors: []int{160, 100, 20, 10, 1},
			Alive:     true,
		},
	})
	if len(emitted) != 3 {
		t.Fatalf("expected 3 emissions, got %+v", emitted)
	}
	if emitted[2].Agent != "grok" || emitted[2].ParentExternalID != "parent-claude" || !emitted[2].HasTranscript {
		t.Fatalf("expected cross-agent grok child linked to parent-claude with HasTranscript=true, got %+v", emitted[2])
	}

	// 4. Grandchild: grok(300) -> codex(400) picks nearest ancestor (child-grok, not parent-claude).
	handleRow(disc.observed, observe.Update{
		Kind: observe.UpdateEvents,
		Session: observe.Session{
			Agent:     "codex",
			ID:        "grandchild-codex",
			Path:      "/home/u/.codex/sessions/grandchild-codex.jsonl",
			Cwd:       "/srv/app",
			PID:       400,
			Ancestors: []int{300, 160, 100, 20, 10, 1},
			Alive:     true,
		},
	})
	if len(emitted) != 4 || emitted[3].ParentExternalID != "child-grok" || !emitted[3].HasTranscript {
		t.Fatalf("expected grandchild-codex linked to nearest ancestor child-grok, got %+v", emitted[3])
	}

	// 5. Reaping child-claude-p preserves ParentExternalID on its final done emission.
	disc.scanProcessList(context.Background(), []psEntry{
		{pid: 100, ppid: 20, comm: "claude", checked: true},
		{pid: 300, ppid: 160, comm: "grok", checked: true},
	})
	if len(emitted) != 5 || emitted[4].ExternalID != "child-claude-p" || emitted[4].Status != "done" || emitted[4].ParentExternalID != "parent-claude" {
		t.Fatalf("expected reaped child to keep ParentExternalID, got %+v", emitted[4])
	}
}
