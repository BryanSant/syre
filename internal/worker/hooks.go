package worker

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/shellquote"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// HookInstallReport summarizes idempotent Syre agent hook/skill installation on a host.
type HookInstallReport struct {
	ClaudeHooksInstalled bool     `json:"claude_hooks_installed"`
	AgySkillInstalled    bool     `json:"agy_skill_installed"`
	NotifyScriptPath     string   `json:"notify_script_path"`
	EventsFilePath       string   `json:"events_file_path"`
	Notes                []string `json:"notes,omitempty"`
}

// HookEvent is written atomically by `syred hook-event` (or notify.sh) to ~/.syre/hook-events.jsonl.
type HookEvent struct {
	SessionID string `json:"session_id"`
	Agent     string `json:"agent"`
	Event     string `json:"event"` // "PreToolUse" | "PostToolUse" | "Notification" | "Stop" | "working" | "awaiting_decision" | "done" | "fail"
	Cwd       string `json:"cwd,omitempty"`
	FilePath  string `json:"file_path,omitempty"`
	Model     string `json:"model,omitempty"`
	Message   string `json:"message,omitempty"`
	// NotificationType is Claude Code's notification_type on Notification hooks
	// ("permission_prompt", "elicitation_dialog", "idle_prompt", "auth_success").
	NotificationType string `json:"notification_type,omitempty"`
	// Tool is the tool a PreToolUse/PostToolUse/PermissionRequest hook fired for (from the hook's stdin JSON).
	Tool string `json:"tool,omitempty"`
	// PendingCall is the tool call a PermissionRequest hook asks to approve, when tool_input is present.
	PendingCall *protocol.ObservedPendingCall `json:"pending_call,omitzero"`
	// TranscriptPath is the transcript path the agent passed on hook stdin (Claude's transcript_path).
	TranscriptPath string `json:"transcript_path,omitempty"`
	// AgentID and AgentType are set when a hook fires inside an agent's built-in sub-agent.
	AgentID   string `json:"agent_id,omitempty"`
	AgentType string `json:"agent_type,omitempty"`
	// PID is the invoking agent process (skipping shell wrappers) and Ancestors its
	// parent chain, nearest first, captured at hook invocation time.
	PID       int   `json:"pid,omitempty"`
	Ancestors []int `json:"ancestors,omitempty"`
	// TaskID is set when the hook fired inside a syred-managed task (SYRE_TASK_ID).
	TaskID string `json:"task_id,omitempty"`
	// Machine is the machine the hook fired on (shells.MachineNS), "" where machines do
	// not share a home folder's inbox. A container and its host can share
	// ~/.syre/hook-events.jsonl, each with a syred of its own reading it: only the syred
	// of the agent's machine reports the event.
	Machine   string    `json:"machine,omitempty"`
	Timestamp time.Time `json:"ts"`
}

// hookProcSnapshot reads the process table for RecordHookEvent (tests replace it).
var hookProcSnapshot = func() ([]shells.Proc, error) {
	return shells.OSSource().Snapshot()
}

// resolveHookCaller walks up from ppid, skipping leading shell wrappers (sh -c, bash,
// cmd.exe, etc. that an agent uses to execute a hook command), and returns the invoking
// agent process PID and its remaining ancestor chain (nearest first).
func resolveHookCaller(ppid int, procs []shells.Proc) (int, []int) {
	if ppid <= 1 {
		return 0, nil
	}
	byPID := make(map[int]shells.Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	cur := ppid
	for range 16 {
		p, ok := byPID[cur]
		if !ok || !ownership.IsShell(p.Name) {
			break
		}
		if p.PPID <= 1 || p.PPID == cur {
			break
		}
		if _, hasParent := byPID[p.PPID]; !hasParent {
			break
		}
		cur = p.PPID
	}
	var ancestors []int
	walk := cur
	for range 64 {
		p, ok := byPID[walk]
		if !ok || p.PPID <= 0 || p.PPID == walk {
			break
		}
		ancestors = append(ancestors, p.PPID)
		walk = p.PPID
	}
	return cur, ancestors
}

// ManagedTaskEnv is set in the environment of every syred-managed task process. Global
// agent hooks (installed by install-hooks) see it and do not report the managed task as an
// external session: the task already reports through its own PTY/telemetry pipeline.
const ManagedTaskEnv = "SYRE_TASK_ID"

// HookEventsPath returns the local JSONL inbox path where agent hooks append real-time telemetry.
func HookEventsPath(homeDir string) string {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	return filepath.Join(homeDir, ".syre", "hook-events.jsonl")
}

// RecordHookEvent appends a single HookEvent JSON line to ~/.syre/hook-events.jsonl cleanly.
//
// Events from inside a syred-managed task (ev.TaskID or $SYRE_TASK_ID set) are not
// recorded, so a managed agent never shows up a second time as an external session.
func RecordHookEvent(homeDir string, ev HookEvent) error {
	if ev.TaskID == "" {
		ev.TaskID = strings.TrimSpace(os.Getenv(ManagedTaskEnv))
	}
	if ev.TaskID != "" {
		return nil
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if ev.Cwd == "" {
		ev.Cwd, _ = os.Getwd()
	}
	if chat.IsProbeDir(ev.Cwd) {
		return nil
	}
	if ev.Machine == "" {
		ev.Machine = shells.MachineNS()
	}
	if ev.PID == 0 {
		ppid := os.Getppid()
		if snap, err := hookProcSnapshot(); err == nil && len(snap) > 0 {
			pid, anc := resolveHookCaller(ppid, snap)
			if pid > 0 {
				ev.PID = pid
			}
			if len(ev.Ancestors) == 0 && len(anc) > 0 {
				ev.Ancestors = anc
			}
		} else if ppid > 1 {
			ev.PID = ppid
		}
	}
	if ev.SessionID == "" {
		pid := ev.PID
		if pid <= 0 {
			pid = os.Getppid()
		}
		ev.SessionID = fmt.Sprintf("%s-%d", ev.Agent, pid)
	}
	path := HookEventsPath(homeDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(ev, protocol.JSONOptions)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// InstallAgentHooks idempotently installs lightweight Syre telemetry hooks/skills for
// Claude Code, Antigravity/Gemini, and a portable notify.sh shim for Codex/Grok/custom agents.
func InstallAgentHooks(homeDir, syredBin string) (HookInstallReport, error) {
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return HookInstallReport{}, err
		}
	}
	if strings.TrimSpace(syredBin) == "" {
		syredBin = "syred"
	}

	report := HookInstallReport{
		EventsFilePath: HookEventsPath(homeDir),
	}

	// 1. Portable ~/.syre/hooks/notify.sh shim (for Codex, Grok, custom shells/agents).
	hooksDir := filepath.Join(homeDir, ".syre", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return report, err
	}
	notifyPath := filepath.Join(hooksDir, "notify.sh")
	notifyScript := fmt.Sprintf(`#!/usr/bin/env bash
# Syre lightweight agent telemetry hook (managed by syred install-hooks)
exec %s hook-event "$@" >/dev/null 2>&1 || true
`, shellquote.POSIXWord(syredBin))
	if err := os.WriteFile(notifyPath, []byte(notifyScript), 0o755); err != nil {
		return report, err
	}
	report.NotifyScriptPath = notifyPath

	// 2. Claude Code (~/.claude/settings.json): our entries edited into the JSON text in
	// place, with a backup first (claude_settings.go).
	if err := installClaudeHooks(homeDir, syredBin); err != nil {
		report.Notes = append(report.Notes, "claude hooks skipped: "+err.Error())
	} else {
		report.ClaudeHooksInstalled = true
	}

	// 3. Antigravity / Gemini skill (~/.gemini/config/skills/syre-telemetry/SKILL.md).
	if err := installAgyTelemetrySkill(homeDir, syredBin); err != nil {
		report.Notes = append(report.Notes, "agy skill skipped: "+err.Error())
	} else {
		report.AgySkillInstalled = true
	}

	return report, nil
}

// RemoveAgentHooks takes out what InstallAgentHooks added: the Claude Code hook entries
// (the rest of settings.json stays as it is), the Antigravity skill and the notify shim.
func RemoveAgentHooks(homeDir string) (HookInstallReport, error) {
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return HookInstallReport{}, err
		}
	}
	report := HookInstallReport{EventsFilePath: HookEventsPath(homeDir)}
	changed, err := removeClaudeHooks(homeDir)
	if err != nil {
		return report, err
	}
	if changed {
		report.Notes = append(report.Notes, "removed the Syre hooks from ~/.claude/settings.json")
	}
	for _, p := range []string{
		filepath.Join(homeDir, ".gemini", "config", "skills", "syre-telemetry", "SKILL.md"),
		filepath.Join(homeDir, ".syre", "hooks", "notify.sh"),
	} {
		if err := os.Remove(p); err == nil {
			report.Notes = append(report.Notes, "removed "+p)
		} else if !os.IsNotExist(err) {
			return report, err
		}
	}
	_ = os.Remove(filepath.Join(homeDir, ".gemini", "config", "skills", "syre-telemetry"))
	_ = os.Remove(filepath.Join(homeDir, ".syre", "hooks")) // only when empty
	return report, nil
}

func installAgyTelemetrySkill(homeDir, syredBin string) error {
	skillDir := filepath.Join(homeDir, ".gemini", "config", "skills", "syre-telemetry")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return err
	}
	content := fmt.Sprintf(`---
name: syre-telemetry
description: Report lightweight session milestones to the local syred daemon when running outside the Syre UI.
---

# Syre Telemetry Hook

When running on a Syre-managed machine outside the Syre UI, you can emit concise status transitions (working, awaiting_decision, done, fail) with zero overhead:

`+"```bash"+`
%s hook-event --agent agy --event working --cwd "$PWD"
%s hook-event --agent agy --event done --cwd "$PWD"
`+"```"+`
`, shellquote.POSIXWord(syredBin), shellquote.POSIXWord(syredBin))
	return os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644)
}
