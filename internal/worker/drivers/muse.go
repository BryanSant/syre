package drivers

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

func init() {
	Register(&MuseDriver{})
}

// MuseDriver runs Meta's Muse Code CLI (`muse`), verified against Muse Code 1.4.25.
//
// Flags (from `muse --help`, `muse exec --help` and runs with the echo provider):
//   - full_access: `--yolo` (no approval, no sandbox, trusts the workspace).
//   - sandboxed:   muse's default sandbox stays on. A headless run cannot answer an approval
//     prompt, so oneshot tasks add `--approval-mode never` (prompts off: what no rule covers
//     is denied); interactive ones keep muse's own on-request prompts.
//   - approval:    an approval mode ID of the muse chat adapter maps to `--approval-mode`
//     (denyUnmatched=never, promptUnmatched=untrusted, onRequest=on-request) and allowAll to
//     `--yolo`; with full access the sandbox is then disabled (`--disable-sandbox`).
//   - model:       `--model <id>`; effort: `--reasoning-effort <level>`.
//   - oneshot:     `muse exec [flags] --session-id <uuid> -- <prompt>` (prints the reply).
//   - interactive: the TUI, `muse [flags] -- <prompt>`. The TUI rejects --session-id, so
//     the task cannot name its session (see findSession).
//
// Telemetry tails the task's session log,
// <data>/sessions/<yyyy>/<mm>/<dd>/<session id>/session.jsonl, where <data> is
// $XDG_DATA_HOME/muse or ~/.local/share/muse. Its records are an envelope
// {stream, sequence, payload_type, payload}; a run's events are payload_type
// "runtime.session" with payload {kind:"run", event:{kind:...}}: assistant_message_committed
// (text), assistant_tool_calls_committed (tool_calls[{name, args, call_id}]), model_completed
// (model, usage), user_input_prompt_requested, and terminal (terminal: completed | ...).
// Approval prompts arrive as payload {kind:"approval", event:{kind:...}}: "requested" with
// presentation_phase "human_pending" (or "automated_review_completed" with status != "approved").
type MuseDriver struct {
	mu    sync.Mutex
	tasks map[string]*museTask
}

type museTask struct {
	sessionID    string // "" for an interactive task until its session is found
	interactive  bool
	dataDir      string
	startedAt    time.Time
	workdir      string
	lastMessage  string
	approvalTool map[string]string // pending_action_id -> tool_name
}

func (d *MuseDriver) Name() string { return "muse" }

func (d *MuseDriver) Detect() (string, bool) {
	return FindBinary("muse")
}

// museApprovalFlag maps a canonical Syre approval mode ID to --approval-mode.
func museApprovalFlag(mode protocol.ApprovalMode) string {
	norm, ok := protocol.KnownApprovalMode(string(mode))
	if !ok {
		return ""
	}
	switch norm {
	case protocol.ApprovalModePlan:
		return "never"
	case protocol.ApprovalModeAsk:
		return "untrusted"
	case protocol.ApprovalModeAuto:
		return "on-request"
	case protocol.ApprovalModeFullAccess:
		// --yolo, not an --approval-mode (BuildCommand).
	}
	return ""
}

func (d *MuseDriver) BuildCommand(opts LaunchOptions) LaunchSpec {
	bin, ok := d.Detect()
	if !ok {
		bin = "muse"
	}
	interactive := opts.Mode == "interactive"
	var args []string
	if !interactive {
		args = append(args, "exec")
	}
	mode := protocol.ApprovalMode(flagValue(string(opts.ApprovalMode)))
	switch {
	case ApprovalModeFullAccess("muse", mode):
		args = append(args, "--yolo")
	case museApprovalFlag(mode) != "":
		args = append(args, "--approval-mode", museApprovalFlag(mode))
		if IsFullAccess(opts.PermissionMode) {
			args = append(args, "--disable-sandbox")
		}
	case IsFullAccess(opts.PermissionMode):
		args = append(args, "--yolo")
	case !interactive:
		args = append(args, "--approval-mode", "never")
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		args = append(args, "--model", m)
	}
	if e := flagValue(opts.Effort); e != "" {
		args = append(args, "--reasoning-effort", e)
	}
	sessionID := d.newTask(opts)
	if !interactive {
		args = append(args, "--session-id", sessionID)
	}
	// "--" ends option parsing, so a prompt that begins with '-' stays a prompt.
	if !interactive || strings.TrimSpace(opts.Prompt) != "" {
		args = append(args, "--", opts.Prompt)
	}
	return LaunchSpec{Binary: bin, Args: args, Env: opts.Env}
}

func (d *MuseDriver) newTask(opts LaunchOptions) string {
	t := &museTask{
		interactive: opts.Mode == "interactive",
		dataDir:     museDataDir(opts.Env),
		startedAt:   time.Now(),
		workdir:     opts.Workdir,
	}
	if !t.interactive {
		t.sessionID = ids.UUID()
	}
	if opts.TaskID != "" {
		d.mu.Lock()
		if d.tasks == nil {
			d.tasks = make(map[string]*museTask)
		}
		d.tasks[opts.TaskID] = t
		d.mu.Unlock()
	}
	return t.sessionID
}

func (d *MuseDriver) task(taskID string) *museTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.tasks[taskID]
}

// sessionFor returns the muse session ID assigned to taskID ("" if none).
func (d *MuseDriver) sessionFor(taskID string) string {
	if t := d.task(taskID); t != nil {
		return t.sessionID
	}
	return ""
}

// museDataDir resolves muse's data folder: $XDG_DATA_HOME/muse from the task env or the
// daemon env, then ~/.local/share/muse.
func museDataDir(env []string) string {
	if x := envValue(env, "XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "muse")
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "muse")
}

// museSessionLogs lists the session logs under dataDir, <yyyy>/<mm>/<dd>/<id>/session.jsonl.
func museSessionLogs(dataDir string) []string {
	if dataDir == "" {
		return nil
	}
	m, _ := filepath.Glob(filepath.Join(dataDir, "sessions", "*", "*", "*", "*", "session.jsonl"))
	return m
}

// museLogByID locates the log of session id.
func museLogByID(dataDir, id string) string {
	if dataDir == "" || id == "" {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(dataDir, "sessions", "*", "*", "*", id, "session.jsonl"))
	if len(m) > 0 {
		return m[0]
	}
	return ""
}

// museLogCwd reads the workspace root a session log records in its first records
// (a runtime.session.metadata record: payload.record.workspace_root).
func museLogCwd(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 256<<10)
	n, _ := f.Read(head)
	for line := range strings.SplitSeq(string(head[:n]), "\n") {
		if !strings.Contains(line, "workspace_root") {
			continue
		}
		var rec museRecord
		if unmarshal([]byte(line), &rec) != nil || rec.PayloadType != "runtime.session.metadata" {
			continue
		}
		var p struct {
			Record struct {
				WorkspaceRoot string `json:"workspace_root"`
			} `json:"record"`
		}
		if unmarshal(rec.Payload, &p) == nil && p.Record.WorkspaceRoot != "" {
			return p.Record.WorkspaceRoot
		}
	}
	return ""
}

// findSession returns the session log the task tails. A oneshot task names its session
// (--session-id). The TUI cannot be told one, so an interactive task adopts the first log
// created since it started whose workspace is its workdir and that no other muse task of
// this daemon has adopted.
func (d *MuseDriver) findSession(t *museTask) string {
	if t.sessionID != "" {
		return museLogByID(t.dataDir, t.sessionID)
	}
	if t.workdir == "" {
		return ""
	}
	for _, p := range museSessionLogs(t.dataDir) {
		info, err := os.Stat(filepath.Join(filepath.Dir(p), ".session.lock"))
		if err != nil {
			info, err = os.Stat(p)
		}
		if err != nil || info.ModTime().Before(t.startedAt.Add(-2*time.Second)) {
			continue
		}
		if cwd := museLogCwd(p); cwd == "" || !sameDir(cwd, t.workdir) {
			continue
		}
		if d.adopt(t, filepath.Base(filepath.Dir(p))) {
			return p
		}
	}
	return ""
}

// adopt makes session id the one t tails, unless another running task already tails it.
func (d *MuseDriver) adopt(t *museTask, id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, o := range d.tasks {
		if o.sessionID == id {
			return false
		}
	}
	t.sessionID = id
	return true
}

// sameDir reports whether two folders are the same, also through symlinks (a macOS /var
// versus /private/var).
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

func (d *MuseDriver) WatchTelemetry(ctx context.Context, opts WatchOptions, emit func(TelemetryEvent)) {
	t := d.task(opts.TaskID)
	if t != nil && t.interactive && t.workdir == "" {
		t.workdir = opts.Workdir
	}
	var (
		path   string
		offset int64
	)
	poll := func() {
		if t == nil {
			return // no session of our own to tail; never read other sessions' logs
		}
		if path == "" {
			if path = d.findSession(t); path == "" {
				return
			}
		}
		offset = tailJSONL(path, offset, func(line []byte) { d.parseLine(t, line, emit) })
	}
	watchLoop(ctx, opts.OutputLines, poll, func(line string) {
		if ev, ok := scanCLIOutput(line); ok {
			emit(ev)
		}
	})
}

// museRecord is one session.jsonl envelope.
type museRecord struct {
	PayloadType string         `json:"payload_type"`
	Payload     jsontext.Value `json:"payload"`
}

// museRunPayload is the payload of a run or approval record.
type museRunPayload struct {
	Kind  string `json:"kind"`
	Event struct {
		Kind              string `json:"kind"`
		Text              string `json:"text"`
		Terminal          string `json:"terminal"`
		Model             string `json:"model"`
		PendingActionID   string `json:"pending_action_id"`
		ToolName          string `json:"tool_name"`
		PresentationPhase string `json:"presentation_phase"`
		Status            string `json:"status"`
		ToolCalls         []struct {
			Name   string         `json:"name"`
			Args   jsontext.Value `json:"args"`
			CallID string         `json:"call_id"`
		} `json:"tool_calls"`
		Usage *struct {
			InputTokens     int64 `json:"input_tokens"`
			OutputTokens    int64 `json:"output_tokens"`
			CachedTokens    int64 `json:"cached_tokens"`
			CacheReadTokens int64 `json:"cache_read_tokens"`
		} `json:"usage"`
		DurationMS int64 `json:"duration_ms"`
		TurnMS     int64 `json:"turn_duration_ms"`
	} `json:"event"`
}

func (d *MuseDriver) parseLine(t *museTask, raw []byte, emit func(TelemetryEvent)) {
	var rec museRecord
	if unmarshal(raw, &rec) != nil || rec.PayloadType != "runtime.session" {
		return
	}
	var p museRunPayload
	if unmarshal(rec.Payload, &p) != nil {
		return
	}
	ev := p.Event
	if p.Kind == "approval" {
		switch ev.Kind {
		case "requested":
			if ev.PendingActionID != "" && ev.ToolName != "" {
				d.mu.Lock()
				if t.approvalTool == nil {
					t.approvalTool = map[string]string{}
				}
				t.approvalTool[ev.PendingActionID] = ev.ToolName
				d.mu.Unlock()
			}
			if ev.PresentationPhase == "" || ev.PresentationPhase == "human_pending" {
				msg := "muse is waiting for approval"
				if ev.ToolName != "" {
					msg = "muse needs approval for " + ev.ToolName
				}
				emit(TelemetryEvent{Kind: "waiting_input", Message: msg})
			}
		case "automated_review_completed":
			if ev.Status != "" && ev.Status != "approved" {
				d.mu.Lock()
				tool := t.approvalTool[ev.PendingActionID]
				d.mu.Unlock()
				msg := "muse is waiting for approval"
				if tool != "" {
					msg = "muse needs approval for " + tool
				}
				emit(TelemetryEvent{Kind: "waiting_input", Message: msg})
			}
		case "decision_applied", "already_terminal":
			if ev.PendingActionID != "" {
				d.mu.Lock()
				delete(t.approvalTool, ev.PendingActionID)
				d.mu.Unlock()
			}
		}
		return
	}
	if p.Kind != "run" {
		return
	}
	switch ev.Kind {
	case "assistant_message_committed":
		if s := strings.TrimSpace(ev.Text); s != "" {
			d.mu.Lock()
			t.lastMessage = s
			d.mu.Unlock()
		}
	case "assistant_tool_calls_committed":
		for _, c := range ev.ToolCalls {
			if c.Name != "" {
				emit(museToolEvent(c.Name, museArgs(c.Args)))
			}
		}
	case "user_input_prompt_requested":
		emit(TelemetryEvent{Kind: "waiting_input", Message: "muse is asking a question"})
	case "model_completed":
		if u := ev.Usage; u != nil && (u.InputTokens > 0 || u.OutputTokens > 0) {
			emit(museUsageEvent(ev.Model, u.InputTokens, u.OutputTokens, max(u.CachedTokens, u.CacheReadTokens)))
		}
	case "terminal":
		msg := "Turn completed"
		if ev.Terminal != "" && ev.Terminal != "completed" {
			msg = "Turn ended (" + ev.Terminal + ")"
		}
		if ev.TurnMS > 0 {
			msg += fmt.Sprintf(" in %.1fs", float64(ev.TurnMS)/1000)
		}
		emit(TelemetryEvent{Kind: "milestone", Message: msg, Meta: map[string]any{"terminal": ev.Terminal}})
		if t.interactive {
			emit(TelemetryEvent{Kind: "waiting_input", Message: "muse is waiting for your next prompt"})
		}
	}
}

// museArgs reads a tool call's args: a JSON object, or a string holding one.
func museArgs(raw jsontext.Value) map[string]any {
	var m map[string]any
	if unmarshal(raw, &m) == nil {
		return m
	}
	var s string
	if unmarshal(raw, &s) == nil {
		if unmarshal([]byte(s), &m) == nil {
			return m
		}
	}
	return nil
}

func museUsageEvent(model string, in, out, cached int64) TelemetryEvent {
	label := model
	if label == "" {
		label = "unknown model"
	}
	meta := map[string]any{
		"provider":      "muse",
		"model":         model,
		"input_tokens":  in,
		"output_tokens": out,
	}
	if cached > 0 {
		meta["cached_input_tokens"] = cached
	}
	return TelemetryEvent{
		Kind:    "usage",
		Message: fmt.Sprintf("Muse usage (%s): +%d in / +%d out", label, in, out),
		Meta:    meta,
	}
}

var musePatchPathRe = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update|Delete) File: (.+?)\s*$`)

// musePath is the file a tool call works on: its path-like argument, or the first file of an
// apply_patch body.
func musePath(args map[string]any) string {
	if p := firstString(args, "path", "file_path", "target_path", "target", "filename"); p != "" {
		return p
	}
	if body := firstString(args, "patch", "input"); body != "" {
		if m := musePatchPathRe.FindStringSubmatch(body); m != nil {
			return m[1]
		}
	}
	return ""
}

// museToolEvent maps an assistant_tool_calls_committed call to a telemetry event. Names are
// muse's tool ids (shell: bash, exec_command, shell; edits: apply_patch, edit_file,
// write_file, delete_file; read_file; request_user_input), possibly with a server prefix.
func museToolEvent(rawName string, args map[string]any) TelemetryEvent {
	name := rawName
	for _, sep := range []string{"__", ".", "/"} {
		if i := strings.LastIndex(name, sep); i >= 0 {
			name = name[i+len(sep):]
		}
	}
	ev := TelemetryEvent{Kind: "tool_call", Message: name, Meta: map[string]any{"tool": name}}
	switch name {
	case "apply_patch", "edit_file", "write_file", "delete_file":
		ev.Kind = "file_edit"
		if fp := musePath(args); fp != "" {
			ev.Message = name + ": " + fp
		}
	case "bash", "exec_command", "shell":
		if cmd := firstString(args, "cmd", "command"); cmd != "" {
			ev.Message = "Run: " + truncateRunes(cmd, 120)
		}
	case "read_file":
		if fp := musePath(args); fp != "" {
			ev.Message = "Read: " + fp
		}
	case "request_user_input":
		ev.Kind = "waiting_input"
		ev.Message = "muse is asking a question"
		if q := firstString(args, "question", "prompt"); q != "" {
			ev.Message = truncateRunes(q, 300)
		}
	}
	return ev
}

func (d *MuseDriver) ExtractSummary(_ context.Context, opts SummaryOptions) string {
	d.mu.Lock()
	t := d.tasks[opts.TaskID]
	delete(d.tasks, opts.TaskID)
	var s string
	if t != nil {
		s = t.lastMessage
	}
	d.mu.Unlock()
	if s != "" {
		return truncateRunes(s, 2000)
	}
	// `muse exec` prints only the reply, so the PTY tail is a usable fallback; the TUI
	// repaints with cursor addressing, so skip it for interactive tasks.
	if opts.RingSnapshot != nil && (t == nil || !t.interactive) {
		if tail := TailCleanSummary(opts.RingSnapshot(), 15, 1500); tail != "" {
			return tail
		}
	}
	return fmt.Sprintf("muse exited with code %d", opts.ExitCode)
}
