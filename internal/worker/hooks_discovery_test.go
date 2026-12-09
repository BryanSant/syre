package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// InstallAgentHooks installs claude's hooks and agy's skill and says so. How the settings
// file is edited (layout, user hooks, idempotence, backups) is claude_settings_test.go's.
func TestInstallAgentHooksReportsWhatItInstalled(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	rep, err := InstallAgentHooks(home, "/usr/local/bin/syred")
	if err != nil || !rep.ClaudeHooksInstalled || !rep.AgySkillInstalled {
		t.Fatalf("InstallAgentHooks: rep=%+v err=%v", rep, err)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil || !strings.Contains(string(raw), "/usr/local/bin/syred hook-event --agent claude --event PreToolUse") {
		t.Fatalf("settings.json (%v):\n%s", err, raw)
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
