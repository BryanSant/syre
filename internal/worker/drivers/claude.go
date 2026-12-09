package drivers

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/textutil"
)

func init() {
	Register(&ClaudeDriver{})
}

type usageCounter struct {
	in  int64
	out int64
}

// ClaudeDriver runs Anthropic's Claude Code CLI (`claude`).
// In default full_access mode, it passes `--dangerously-skip-permissions`.
//
// Each launch gets a fresh `--session-id <uuid>`, and telemetry tails only that session's
// <CLAUDE_CONFIG_DIR or ~/.claude>/projects/<dir>/<uuid>.jsonl, so concurrent tasks (or the user's own session) in
// the same directory never mix usage or summaries.
type ClaudeDriver struct {
	mu          sync.Mutex
	lastSummary map[string]string
	seenUsage   map[string]map[string]usageCounter // taskID -> model -> last reported cumulative totals
	sessions    map[string]claudeTask              // taskID -> its claude session
}

// claudeTask is the claude session a task runs: its UUID and the config folder
// (CLAUDE_CONFIG_DIR, else ~/.claude) whose projects/ holds its log.
type claudeTask struct {
	sessionID string
	configDir string
}

// sessionFor returns the Claude session UUID assigned to taskID ("" if none).
func (d *ClaudeDriver) sessionFor(taskID string) string {
	return d.task(taskID).sessionID
}

func (d *ClaudeDriver) task(taskID string) claudeTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[taskID]
}

func (d *ClaudeDriver) newSession(taskID string, env []string) string {
	t := claudeTask{sessionID: ids.UUID(), configDir: agentHomeDir(env, "CLAUDE_CONFIG_DIR", ".claude")}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sessions == nil {
		d.sessions = make(map[string]claudeTask)
	}
	if taskID != "" {
		d.sessions[taskID] = t
	}
	return t.sessionID
}

func (d *ClaudeDriver) Name() string { return "claude" }

func (d *ClaudeDriver) Detect() (string, bool) {
	return FindBinary("claude")
}

func (d *ClaudeDriver) BuildCommand(opts LaunchOptions) LaunchSpec {
	return d.buildCommand(defaultShellLookup(), opts)
}

func (d *ClaudeDriver) buildCommand(l shellLookup, opts LaunchOptions) LaunchSpec {
	bin, ok := d.Detect()
	if !ok {
		bin = "claude"
	}
	args := []string{}
	if mode := permissionModeFlag(opts.ApprovalMode); mode != "" {
		args = append(args, "--permission-mode", mode)
	} else if IsFullAccess(opts.PermissionMode) {
		args = append(args, "--dangerously-skip-permissions")
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		args = append(args, "--model", m)
	}
	if e := flagValue(opts.Effort); e != "" {
		args = append(args, "--effort", e)
	}
	args = append(args, "--session-id", d.newSession(opts.TaskID, opts.Env))
	var cleanupFiles []string
	if len(opts.MCPServers) > 0 {
		if path, err := WritePrivateMCPConfig(opts.MCPServers, false); err == nil && path != "" {
			cleanupFiles = append(cleanupFiles, path)
			args = append(args, "--mcp-config", path)
			for _, srv := range opts.MCPServers {
				if name := strings.TrimSpace(srv.Name); name != "" {
					args = append(args, "--allowedTools", "mcp__"+name)
				}
			}
		}
	}
	// "--" terminates option parsing so a prompt that begins with '-' (for example
	// "--dangerously-skip-permissions") can never be interpreted as a CLI flag.
	if opts.Mode == "interactive" {
		if strings.TrimSpace(opts.Prompt) != "" {
			args = append(args, "--", opts.Prompt)
		}
	} else {
		args = append(args, "-p", "--", opts.Prompt)
	}
	env := applyEnvMap(opts.Env, gitBashAgentEnv(l, "claude", opts.UseGitBash))
	env = applyEnvMap(env, ClaudeMCPTimeoutEnv(opts.MCPServers))
	env = applyEnvMap(env, ChildMCPEnv(opts.MCPServers))
	return LaunchSpec{
		Binary:       bin,
		Args:         args,
		Env:          env,
		CleanupFiles: cleanupFiles,
	}
}

// encodeClaudeProjectDir converts a filesystem path to Claude Code's ~/.claude/projects/<encoded> directory name.
func encodeClaudeProjectDir(workdir string) string {
	cleaned := filepath.Clean(workdir)
	var b strings.Builder
	for _, r := range cleaned {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// claudeCandidateProjectDirs are the folders under configDir/projects that may hold the
// logs of sessions run in workdir (as given, and with its symlinks resolved).
func claudeCandidateProjectDirs(configDir, workdir string) []string {
	if configDir == "" || workdir == "" {
		return nil
	}
	base := filepath.Join(configDir, "projects")
	seen := make(map[string]bool)
	var dirs []string
	add := func(p string) {
		if p == "" {
			return
		}
		enc := filepath.Join(base, encodeClaudeProjectDir(p))
		if !seen[enc] {
			seen[enc] = true
			dirs = append(dirs, enc)
		}
	}
	add(workdir)
	if resolved, err := filepath.EvalSymlinks(workdir); err == nil {
		add(resolved)
	}
	return dirs
}

func (d *ClaudeDriver) setLastSummary(taskID, text string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastSummary == nil {
		d.lastSummary = make(map[string]string)
	}
	d.lastSummary[taskID] = text
}

func (d *ClaudeDriver) getAndClearState(taskID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var s string
	if d.lastSummary != nil {
		s = d.lastSummary[taskID]
		delete(d.lastSummary, taskID)
	}
	if d.seenUsage != nil {
		delete(d.seenUsage, taskID)
	}
	delete(d.sessions, taskID)
	return s
}

func (d *ClaudeDriver) computeUsageDelta(taskID, model string, cumIn, cumOut int64) (int64, int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seenUsage == nil {
		d.seenUsage = make(map[string]map[string]usageCounter)
	}
	byModel := d.seenUsage[taskID]
	if byModel == nil {
		byModel = make(map[string]usageCounter)
		d.seenUsage[taskID] = byModel
	}
	prev := byModel[model]
	dIn := cumIn - prev.in
	dOut := cumOut - prev.out
	if dIn < 0 {
		dIn = 0
	}
	if dOut < 0 {
		dOut = 0
	}
	if cumIn > prev.in {
		prev.in = cumIn
	}
	if cumOut > prev.out {
		prev.out = cumOut
	}
	byModel[model] = prev
	return dIn, dOut
}

func (d *ClaudeDriver) WatchTelemetry(ctx context.Context, opts WatchOptions, emit func(TelemetryEvent)) {
	task := d.task(opts.TaskID)
	projectDirs := claudeCandidateProjectDirs(task.configDir, opts.Workdir)
	sessionID := task.sessionID

	offsets := make(map[string]int64)
	poll := func() {
		if sessionID == "" {
			return // no session of our own to tail; never read other sessions' logs
		}
		for _, dir := range projectDirs {
			path := filepath.Join(dir, sessionID+".jsonl")
			offsets[path] = tailJSONL(path, offsets[path], func(line []byte) { d.parseJSONLLine(opts.TaskID, line, emit) })
		}
	}
	watchLoop(ctx, opts.OutputLines, poll, func(line string) {
		if ev, ok := claudeScanOutput(line); ok {
			emit(ev)
		}
	})
}

// claudeScanOutput finds claude's permission prompts in a PTY output line.
func claudeScanOutput(line string) (TelemetryEvent, bool) {
	clean := strings.TrimSpace(StripANSI(line))
	if clean == "" {
		return TelemetryEvent{}, false
	}
	lower := strings.ToLower(clean)
	for _, prompt := range []string{"do you want to", "allow this", "yes, allow", "allow once", "[y/n]"} {
		if strings.Contains(lower, prompt) {
			return TelemetryEvent{Kind: "waiting_input", Message: clean}, true
		}
	}
	return TelemetryEvent{}, false
}

type claudeJSONLLine struct {
	Type    string `json:"type"`
	Message *struct {
		Role    string         `json:"role"`
		Model   string         `json:"model"`
		Content jsontext.Value `json:"content"`
	} `json:"message"`
	ModelUsage map[string]struct {
		InputTokens              int64 `json:"inputTokens"`
		OutputTokens             int64 `json:"outputTokens"`
		CacheReadInputTokens     int64 `json:"cacheReadInputTokens"`
		CacheCreationInputTokens int64 `json:"cacheCreationInputTokens"`
	} `json:"modelUsage"`
}

type claudeContentBlock struct {
	Type  string         `json:"type"`
	Text  string         `json:"text"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

func (d *ClaudeDriver) parseJSONLLine(taskID string, raw []byte, emit func(TelemetryEvent)) {
	var rec claudeJSONLLine
	if err := unmarshal(raw, &rec); err != nil {
		return
	}

	// Capture cumulative modelUsage deltas from Claude Code cost-state entries.
	if rec.Type == "cost-state" && len(rec.ModelUsage) > 0 {
		for model, mu := range rec.ModelUsage {
			totalIn := mu.InputTokens + mu.CacheReadInputTokens + mu.CacheCreationInputTokens
			dIn, dOut := d.computeUsageDelta(taskID, model, totalIn, mu.OutputTokens)
			if dIn > 0 || dOut > 0 {
				emit(TelemetryEvent{
					Kind:    "usage",
					Message: fmt.Sprintf("Claude usage (%s): +%d in / +%d out", model, dIn, dOut),
					Meta: map[string]any{
						"provider":      "claude",
						"model":         model,
						"input_tokens":  dIn,
						"output_tokens": dOut,
					},
				})
			}
		}
		return
	}

	if rec.Message == nil || rec.Message.Role != "assistant" || len(rec.Message.Content) == 0 {
		return
	}

	// Content may be a JSON string or an array of content blocks.
	var textOnly string
	if err := unmarshal(rec.Message.Content, &textOnly); err == nil {
		if t := strings.TrimSpace(textOnly); t != "" {
			d.setLastSummary(taskID, t)
		}
		return
	}

	var blocks []claudeContentBlock
	if err := unmarshal(rec.Message.Content, &blocks); err != nil {
		return
	}
	var textParts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				textParts = append(textParts, t)
			}
		case "tool_use":
			kind := "tool_call"
			msg := b.Name
			switch strings.ToLower(b.Name) {
			case "edit", "write", "multiedit", "notebookedit":
				kind = "file_edit"
				if fp, ok := b.Input["file_path"].(string); ok {
					msg = fmt.Sprintf("%s: %s", b.Name, fp)
				}
			case "bash":
				if cmd, ok := b.Input["command"].(string); ok {
					if len(cmd) > 120 {
						cmd = textutil.TruncateBytes(cmd, 120) + "..."
					}
					msg = fmt.Sprintf("Bash: %s", cmd)
				}
			case "read":
				if fp, ok := b.Input["file_path"].(string); ok {
					msg = fmt.Sprintf("Read: %s", fp)
				}
			}
			emit(TelemetryEvent{
				Kind:    kind,
				Message: msg,
				Meta:    map[string]any{"tool": b.Name},
			})
		}
	}
	if len(textParts) > 0 {
		d.setLastSummary(taskID, strings.Join(textParts, "\n"))
	}
}

func (d *ClaudeDriver) ExtractSummary(_ context.Context, opts SummaryOptions) string {
	if s := d.getAndClearState(opts.TaskID); s != "" {
		if len(s) > 2000 {
			return textutil.TruncateBytes(s, 2000) + "..."

		}
		return s
	}
	if opts.RingSnapshot != nil {
		if tail := TailCleanSummary(opts.RingSnapshot(), 15, 1500); tail != "" {
			return tail
		}
	}
	return fmt.Sprintf("claude exited with code %d", opts.ExitCode)
}
