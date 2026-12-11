package observe

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// CopilotDir is one copilot account's home (~/.copilot, or a COPILOT_HOME). Account
// names it; "" for the default account.
type CopilotDir struct {
	Account string
	Dir     string
}

// CopilotSource observes GitHub Copilot CLI sessions (SYR-EFQSX). copilot keeps each
// session in <home>/session-state/<session id>/:
//
//   - events.jsonl, one event per line ({type, data, id, timestamp, parentId}):
//     session.start (cwd), user.message, assistant.turn_start/turn_end (one per model
//     call), assistant.message (text, the tool requests, phase), tool.execution_start
//     and tool.execution_complete, permission.requested and permission.completed (an
//     approval prompt: copilot writes both even when a rule answers it at once),
//     session.usage_record, session.shutdown, hooks. Its other prompts
//     (user_input.requested, elicitation.requested, exit_plan_mode.requested) are
//     ephemeral, never written: the ask_user and exit_plan_mode tool calls stand in;
//   - inuse.<pid>.hold, held by the running copilot: the session's process, as claude's
//     sessions/<pid>.json (cross-platform, no open-file listing needed);
//   - workspace.yaml, whose client_name names the app that started the session
//     (github/cli, vscode-agent-host for VS Code's Copilot Chat agent mode, github/acp,
//     or another app's own name).
//
// Status comes from the records; the hold file's live process keeps the session alive,
// and session.shutdown or the process's exit ends it.
type CopilotSource struct {
	Dirs  func() []CopilotDir
	Procs ProcTable
	// ProcTTL overrides procTableTTL (negative: snapshot every discovery).
	ProcTTL time.Duration

	mu      sync.Mutex
	alive   map[string]string // sessions alive at the last discovery → events.jsonl
	cwds    *lru[string, string]
	ws      *lru[string, copilotWorkspace] // session dir → workspace.yaml metadata
	table   map[int]shells.Proc
	tableAt time.Time
	// todos is each session's todo list, kept between chunks of its events.jsonl.
	todos *lru[string, *copilotTodos]
}

// Agent implements Source.
func (c *CopilotSource) Agent() string { return "copilot" }

// Discover implements Source.
func (c *CopilotSource) Discover(_ context.Context, since time.Time) ([]Session, error) {
	if c.Dirs == nil {
		return nil, nil
	}
	c.mu.Lock()
	prevAlive := c.alive
	c.mu.Unlock()
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range c.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		holds := c.liveHolds(d.Dir)
		files, _ := filepath.Glob(filepath.Join(d.Dir, "session-state", "*", "events.jsonl"))
		for _, path := range files {
			dir := filepath.Dir(path)
			id := filepath.Base(dir)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			key := "copilot/" + d.Account + "/" + id
			p, live := holds[dir]
			_, wasAlive := prevAlive[key]
			if info.ModTime().Before(since) && !live && !wasAlive {
				continue
			}
			ws := c.workspaceOf(dir)
			s := Session{Agent: "copilot", Store: StoreCopilot, Account: d.Account, ID: id, Path: path, Cwd: c.cwdOf(path),
				Client: ws.client, Title: ws.summary, Size: info.Size(), ModTime: info.ModTime()}
			switch {
			case live:
				nowAlive[key] = path
				s.Alive, s.PID, s.Ancestors = true, p.PID, ancestors(c.table, p.PID)
			case wasAlive:
				s.Status = protocol.ChatStatusDone
			}
			out = append(out, s)
		}
	}
	c.mu.Lock()
	c.alive = nowAlive
	c.mu.Unlock()
	return out, nil
}

// liveHolds maps each session dir with an inuse.<pid>.hold of a running process to it.
func (c *CopilotSource) liveHolds(home string) map[string]shells.Proc {
	if c.Procs == nil {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(home, "session-state", "*", "inuse.*.hold"))
	if len(files) == 0 {
		return nil
	}
	ttl := c.ProcTTL
	if ttl == 0 {
		ttl = procTableTTL
	}
	if c.table == nil || ttl < 0 || time.Since(c.tableAt) >= ttl {
		c.snapshot()
	}
	out := map[string]shells.Proc{}
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "inuse."), ".hold")
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			continue
		}
		p, ok := c.table[pid]
		if !ok {
			c.snapshot() // a process newer than the snapshot
			p, ok = c.table[pid]
		}
		if !ok || p.Zombie {
			continue // left by a copilot that died
		}
		if p.Start.IsZero() {
			c.Procs.Details(&p)
		}
		if info, err := os.Stat(f); err == nil && !p.Start.IsZero() && p.Start.After(info.ModTime().Add(pidReuseSlack)) {
			continue // the PID now belongs to a newer process
		}
		out[filepath.Dir(f)] = p
	}
	return out
}

func (c *CopilotSource) snapshot() {
	list, err := c.Procs.Snapshot()
	if err != nil {
		return
	}
	m := make(map[int]shells.Proc, len(list))
	for _, p := range list {
		m[p.PID] = p
	}
	c.table, c.tableAt = m, time.Now()
}

// cwdOf reads the cwd from the session's session.start event (cached once found).
func (c *CopilotSource) cwdOf(path string) string {
	c.mu.Lock()
	cwd, ok := c.cwds.get(path)
	c.mu.Unlock()
	if ok {
		return cwd
	}
	chunk, _, _ := readRecords(path, 0, cwdHeadMax)
	for line := range bytes.Lines(chunk) {
		var r copilotEvent
		if unmarshal(line, &r) != nil || r.Type != "session.start" {
			continue
		}
		var d struct {
			Context struct {
				Cwd string `json:"cwd"`
			} `json:"context"`
		}
		if unmarshal(r.Data, &d) == nil {
			cwd = d.Context.Cwd
		}
		break
	}
	if cwd == "" {
		return ""
	}
	c.mu.Lock()
	if c.cwds == nil {
		c.cwds = newLRU[string, string](4096)
	}
	c.cwds.put(path, cwd)
	c.mu.Unlock()
	return cwd
}

// copilotWorkspace is what a session's workspace.yaml says, with the file's mtime and
// size when read. copilot rewrites the file when it names the session (summary).
type copilotWorkspace struct {
	mod     time.Time
	size    int64
	client  string
	summary string
}

// workspaceOf reads client_name and summary from the session's workspace.yaml (re-read
// only when the file's mtime or size changes).
func (c *CopilotSource) workspaceOf(dir string) copilotWorkspace {
	p := filepath.Join(dir, "workspace.yaml")
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return copilotWorkspace{}
	}
	c.mu.Lock()
	prev, ok := c.ws.get(dir)
	c.mu.Unlock()
	if ok && prev.mod.Equal(info.ModTime()) && prev.size == info.Size() {
		return prev
	}
	b, err := readHead(p, cwdHeadMax)
	if err != nil {
		return copilotWorkspace{}
	}
	ws := copilotWorkspace{
		mod:     info.ModTime(),
		size:    info.Size(),
		client:  copilotYAMLField(b, "client_name:", 80),
		summary: copilotYAMLField(b, "summary:", 200),
	}
	c.mu.Lock()
	if c.ws == nil {
		c.ws = newLRU[string, copilotWorkspace](4096)
	}
	c.ws.put(dir, ws)
	c.mu.Unlock()
	return ws
}

// copilotYAMLField is workspace.yaml's top-level value for prefix ("" when absent). The
// file is flat key: value lines, so a line scan reads it without a YAML parser.
func copilotYAMLField(b []byte, prefix string, maxLen int) string {
	for line := range bytes.Lines(b) {
		v, ok := bytes.CutPrefix(line, []byte(prefix))
		if !ok {
			continue
		}
		s := strings.TrimSpace(string(v))
		if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
			s = s[1 : len(s)-1]
		}
		if strings.HasPrefix(s, "|") || strings.HasPrefix(s, ">") {
			return "" // a block scalar: its text is on the lines below, not read here
		}
		return textutil.EllipsizeBytes(s, maxLen)
	}
	return ""
}

// readHead reads at most max bytes from the start of path. Unlike readRecords it keeps a
// last line with no newline: workspace.yaml is written whole, not appended to.
func readHead(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// Read implements Source.
func (c *CopilotSource) Read(_ context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	chunk, next, err := readRecords(s.Path, offset, claudeReadMax)
	if err != nil || len(chunk) == 0 {
		return nil, next, err
	}
	c.mu.Lock()
	if c.todos == nil {
		c.todos = newLRU[string, *copilotTodos](1024)
	}
	td := c.todos.value(s.Path)
	if td == nil || offset == 0 {
		td = &copilotTodos{}
		c.todos.put(s.Path, td)
	}
	c.mu.Unlock()
	return copilotEvents(s.ID, chunk, td), next, nil
}

type copilotEvent struct {
	Type      string         `json:"type"`
	Data      jsontext.Value `json:"data"`
	ID        string         `json:"id"`
	Timestamp time.Time      `json:"timestamp"`
	// AgentID is set on a sub-agent's own records (its id), which copilot writes into
	// the parent's events.jsonl; "" on the session's own.
	AgentID string `json:"agentId"`
}

type copilotData struct {
	Content     jsontext.Value `json:"content"`
	MessageID   string         `json:"messageId"`
	Model       string         `json:"model"`
	NewModel    string         `json:"newModel"`
	ChosenModel string         `json:"chosenModel"`
	Phase       string         `json:"phase"`
	// ReasoningText is an assistant.message's reasoning, in clear (reasoningOpaque is
	// the encrypted form, which says nothing).
	ReasoningText string `json:"reasoningText"`
	ToolRequests  []struct {
		ToolCallID string `json:"toolCallId"`
	} `json:"toolRequests"`
	ToolCallID       string         `json:"toolCallId"`
	ParentToolCallID string         `json:"parentToolCallId"`
	ToolName         string         `json:"toolName"`
	ToolTitle        string         `json:"toolTitle"`
	Arguments        jsontext.Value `json:"arguments"`
	Success          *bool          `json:"success"`
	ShellExecution   *struct {
		ExitCode *int `json:"exitCode"`
	} `json:"shellExecution"`
	Result *struct {
		Content string `json:"content"`
		Kind    string `json:"kind"` // permission.completed: approved, denied-..., cancelled
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		Model           string `json:"model"`
		InputTokens     int64  `json:"inputTokens"`
		OutputTokens    int64  `json:"outputTokens"`
		CacheReadTokens int64  `json:"cacheReadTokens"`
		CacheWrite      int64  `json:"cacheWriteTokens"`
	} `json:"usage"`
	// RequestID and PermissionRequest are permission.requested's prompt;
	// permission.completed names the request it answers.
	RequestID         string             `json:"requestId"`
	PermissionRequest *copilotPermission `json:"permissionRequest"`
}

// copilotPermission is what a permission.requested prompt asks for. Kind is shell,
// write, read, mcp, url, memory, custom-tool, hook, ...; each kind fills its own fields.
type copilotPermission struct {
	Kind            string `json:"kind"`
	ToolCallID      string `json:"toolCallId"`
	FullCommandText string `json:"fullCommandText"`
	FileName        string `json:"fileName"`
	Path            string `json:"path"`
	URL             string `json:"url"`
	ServerName      string `json:"serverName"`
	ToolName        string `json:"toolName"`
	ToolTitle       string `json:"toolTitle"`
	Intention       string `json:"intention"`
}

// waiting says what the prompt waits for: "approve shell: make clean".
func (p *copilotPermission) waiting() string {
	what := cmp.Or(p.FullCommandText, cmp.Or(p.FileName, cmp.Or(p.Path, p.URL)))
	if what == "" && p.ServerName != "" {
		what = p.ServerName + "/" + cmp.Or(p.ToolTitle, p.ToolName)
	}
	what = cmp.Or(what, cmp.Or(p.ToolTitle, p.Intention))
	w := "approve " + cmp.Or(p.Kind, "tool")
	if what != "" {
		w += ": " + what
	}
	return copilotWaitingText(w)
}

// elicitation is the read-only card for the prompt: what Copilot asks to do (the tool
// and its command, file or URL) with no way to answer it from here.
func (p *copilotPermission) elicitation(id string) *protocol.AgentElicitation {
	name, title := "tool", ""
	args := map[string]string{}
	switch p.Kind {
	case "shell":
		name, title = "bash", "Run a shell command"
		args["command"] = p.FullCommandText
	case "write":
		name, title = "edit", "Write "+cmp.Or(p.FileName, p.Path)
		args["path"] = cmp.Or(p.FileName, p.Path)
	case "read":
		name, title = "view", "Read "+cmp.Or(p.Path, p.FileName)
		args["path"] = cmp.Or(p.Path, p.FileName)
	case "url":
		name, title = "web_fetch", "Fetch "+p.URL
		args["url"] = p.URL
	case "mcp":
		name = cmp.Or(p.ToolName, p.ToolTitle)
		title = "Use " + p.ServerName + "/" + cmp.Or(p.ToolTitle, p.ToolName)
	default:
		name, title = cmp.Or(p.ToolName, p.Kind), "Approve "+cmp.Or(p.Kind, "tool")
	}
	raw, _ := json.Marshal(args)
	callID := cmp.Or(p.ToolCallID, id)
	tc := copilotToolCall(callID, name, "", raw)
	tc.Status = protocol.ToolPending
	if len(args) == 0 {
		tc.Input = ""
	}
	el := &protocol.AgentElicitation{
		ID: id, Kind: protocol.ElicitPermission,
		Title:    copilotWaitingText(title),
		ToolCall: tc,
		Permission: &protocol.AgentPermission{
			Summary: chat.Redact(textutil.EllipsizeBytes(p.Intention, 500)),
		},
	}
	protocol.NormalizePermission(el)
	return el
}

// pendingCall is the tool call the prompt asks about: a shell command, a file to write or
// read, or a URL to fetch, as the request itself names it. nil for the kinds whose
// request does not say what would run (mcp, memory, custom-tool, hook, ...).
func (p *copilotPermission) pendingCall(id string) *protocol.ObservedPendingCall {
	switch p.Kind {
	case "shell", "write", "read", "url":
	default:
		return nil
	}
	el := p.elicitation(id)
	perm := el.Permission
	if perm == nil || perm.Command == "" && len(perm.Paths) == 0 && perm.URL == "" {
		return nil
	}
	// The summary is copilot's own stated intention, never the card's composed title.
	return protocol.ObservedPendingCallOf(el.ToolCall, chat.Redact(textutil.EllipsizeBytes(p.Intention, 500)))
}

// copilotPromptTool says what a tool call that blocks on the user waits for (ask_user
// asks a question, exit_plan_mode asks to approve the plan); "" for other tools.
func copilotPromptTool(name string, args jsontext.Value) string {
	var a struct {
		Message  string `json:"message"`  // ask_user's form
		Question string `json:"question"` // its older question form
		Summary  string `json:"summary"`
	}
	_ = unmarshal(args, &a)
	var w, what string
	switch name {
	case "ask_user":
		w, what = "answer", cmp.Or(a.Message, a.Question)
	case "exit_plan_mode":
		w, what = "approve plan", a.Summary
	default:
		return ""
	}
	if what != "" {
		w += ": " + what
	}
	return copilotWaitingText(w)
}

// copilotWaitingText is Waiting text on one line, redacted and capped.
func copilotWaitingText(s string) string {
	return chat.Redact(textutil.EllipsizeBytes(strings.Join(strings.Fields(s), " "), 200))
}

// copilotPrompt is a prompt waiting for the user: a permission request (by request id)
// or a prompting tool call ("tool:" + its call id), and what it waits for.
type copilotPrompt struct {
	id, what string
	// call is the tool call a permission request asks about (nil when it does not say).
	call *protocol.ObservedPendingCall
	// perm marks a permission request, which has a card to resolve (not a prompting
	// tool call, whose own card ends with the call).
	perm bool
}

var copilotShellExitRe = regexp.MustCompile(`<shellId: [^>]*?exit code (-?\d+)>\s*$`)

// copilotShellExitCode reads the exit code from a trailing "<shellId: … exit code N>"
// marker when shellExecution.exitCode is absent.
func copilotShellExitCode(s string) (int, bool) {
	m := copilotShellExitRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// copilotToolCall describes a tool call from its name and arguments.
func copilotToolCall(id, name, title string, args jsontext.Value) *protocol.AgentToolCall {
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: protocol.ToolRunning, Kind: protocol.ToolOther, Title: cmp.Or(title, name),
		Input: chat.Redact(chat.TruncateJSON(string(args), 4000))}
	var a struct {
		Command     string `json:"command"`
		Path        string `json:"path"`
		Description string `json:"description"`
	}
	_ = unmarshal(args, &a)
	switch name {
	case "bash", "powershell", "shell", "write_bash", "write_powershell":
		tc.Kind = protocol.ToolExecute
		if a.Command != "" {
			tc.Title = "Run: " + chat.Redact(textutil.EllipsizeBytes(a.Command, 200))
		}
	case "edit", "create", "str_replace_editor", "str_replace", "write", "apply_patch":
		tc.Kind = protocol.ToolEdit
		if a.Path != "" {
			tc.Paths = []string{a.Path}
			tc.Title = "Edit: " + a.Path
		}
	case "view", "read", "read_file":
		tc.Kind = protocol.ToolRead
		if a.Path != "" {
			tc.Paths = []string{a.Path}
			tc.Title = "Read: " + a.Path
		}
	case "grep", "glob", "search":
		tc.Kind = protocol.ToolSearch
	case "web_fetch", "fetch":
		tc.Kind = protocol.ToolFetch
	case "task", "agent":
		tc.Kind = protocol.ToolThink
		if a.Description != "" && title == "" {
			tc.Title = "Agent: " + textutil.EllipsizeBytes(a.Description, 200)
		}
	}
	return tc
}

// CopilotEvents turns events.jsonl lines into normalized events:
//
//   - user.message: user_message, status working;
//   - assistant.message: thought_delta (its reasoning, when written in clear), then
//     message (its text), with status working;
//   - tool.execution_start/complete: tool_call running, then completed or failed with
//     the result;
//   - permission.requested: status awaiting_decision, its Text saying what the prompt waits for;
//     the same event carries an elicitation (the tool and its command, read-only: it
//     is answered in the agent's own terminal) that permission.completed (or the end of
//     the session) resolves; permission.completed: working again, unless the prompt was cancelled (the abort
//     just before it ends the turn). An ask_user or exit_plan_mode tool call waits the
//     same way, from its start to its completion;
//   - assistant.turn_end after a final answer (no tool requests): turn_end, status idle
//     (copilot ends a "turn" after every model call);
//   - abort: the tool calls still running fail (copilot writes no completion for them),
//     turn_end cancelled, status idle; session.shutdown: status done;
//   - session.usage_record: usage;
//   - sql calls that edit the todos table: plan (copilotTodos);
//   - background shells and sub-agents: job (copilotJobs).
//
// A sub-agent's records (agentId set) are in the same file: its tool calls and prompts
// show, its messages and turns don't.
func CopilotEvents(sessionID string, lines []byte) []protocol.AgentChatEvent {
	return copilotEvents(sessionID, lines, &copilotTodos{})
}

// copilotEvents is CopilotEvents with the todo list kept from the file's earlier chunks.
func copilotEvents(sessionID string, lines []byte, todos *copilotTodos) []protocol.AgentChatEvent {
	r := &copilotReader{sessionID: sessionID, todos: todos, tools: map[string]*protocol.AgentToolCall{},
		aborted: map[string]bool{}, resolved: map[string]bool{}}
	for line := range bytes.Lines(lines) {
		r.line(line)
	}
	return r.out
}

// copilotRunningTool is a tool call still running, with its parent (a sub-agent's).
type copilotRunningTool struct{ id, parent string }

// copilotReader is the state copilotEvents keeps across the lines of one read.
type copilotReader struct {
	sessionID string
	todos     *copilotTodos
	out       []protocol.AgentChatEvent
	// status and waiting are the last status emitted and its Text.
	status  protocol.ChatStatus
	waiting string
	model   string
	// final is set when the last assistant message requested no tools.
	final bool
	tools map[string]*protocol.AgentToolCall
	// running lists the tool calls of these lines still running, in start order: an
	// abort fails them, as copilot writes no completion for a call it interrupts.
	running []copilotRunningTool
	aborted map[string]bool
	// prompts are the prompts still open in these lines, oldest first (copilot can ask
	// about several tool calls at once).
	prompts []copilotPrompt
	// resolved holds the permission requests whose card was closed.
	resolved map[string]bool
}

// line turns one events.jsonl line into events.
func (r *copilotReader) line(line []byte) {
	var e copilotEvent
	if unmarshal(line, &e) != nil {
		return
	}
	at := e.Timestamp
	for _, j := range copilotJobs(e, r.tools) {
		r.add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j}, at)
	}
	if e.AgentID != "" {
		switch e.Type {
		case "user.message", "assistant.message", "assistant.turn_start", "assistant.turn_end", "abort":
			// A sub-agent's prompt, replies and turns are its own, not the session's.
			return
		}
	}
	var d copilotData
	if unmarshal(e.Data, &d) != nil {
		return
	}
	switch e.Type {
	case "session.model_change":
		if d.NewModel != "" && d.NewModel != "auto" {
			r.model = d.NewModel
		}
	case "session.auto_mode_resolved":
		r.model = cmp.Or(d.ChosenModel, r.model)
	case "user.message":
		r.userMessage(e, d, at)
	case "assistant.turn_start":
		r.set(protocol.ChatStatusWorking, at)
		r.final = false
	case "assistant.message":
		r.assistantMessage(e, d, at)
	case "tool.execution_start":
		r.toolStart(d, at)
	case "permission.requested":
		if p := d.PermissionRequest; p != nil && d.RequestID != "" {
			r.prompts = append(r.prompts, copilotPrompt{id: d.RequestID, what: p.waiting(), call: p.pendingCall(d.RequestID), perm: true})
			r.add(protocol.AgentChatEvent{Kind: protocol.EventElicitation, Elicitation: p.elicitation(d.RequestID)}, at)
			r.needsYou(at)
		}
	case "permission.completed":
		r.permissionCompleted(d, at)
	case "tool.execution_complete":
		r.toolComplete(d, at)
	case "human_response.recorded":
		// The user answered a prompting tool call (written just before its completion,
		// which carries no tool name: this one closes a prompt raised in an earlier read).
		if d.ToolCallID != "" {
			r.answered("tool:"+d.ToolCallID, at)
		}
	case "assistant.turn_end":
		if r.final {
			r.turnEnd("end_turn", at)
		}
	case "abort", "session.abort":
		r.abort(at)
	case "session.usage_record":
		if u := d.Usage; u != nil {
			r.add(protocol.AgentChatEvent{Kind: protocol.EventUsage, MessageID: e.ID, Model: u.Model,
				Usage: &protocol.AgentTokenUsage{InputTokens: max(0, u.InputTokens-u.CacheReadTokens), OutputTokens: u.OutputTokens,
					CacheReadTokens: u.CacheReadTokens, CacheCreateTokens: u.CacheWrite}}, at)
		}
	case "session.shutdown":
		r.resolveOpen(at)
		r.prompts = nil
		r.turnEnd("end_turn", at)
		r.set(protocol.ChatStatusDone, at)
	}
}

// add appends ev, stamped with the time, the session and the model; a status that
// repeats the last one (with the same Text) is dropped.
func (r *copilotReader) add(ev protocol.AgentChatEvent, at time.Time) {
	ev.At, ev.AgentSessionID = at, r.sessionID
	if ev.Model == "" {
		ev.Model = r.model
	}
	if ev.Kind == protocol.EventStatus {
		if ev.Status == r.status && ev.Text == r.waiting {
			return
		}
		r.status, r.waiting = ev.Status, ev.Text
	}
	r.out = append(r.out, ev)
}

// set emits status s.
func (r *copilotReader) set(s protocol.ChatStatus, at time.Time) {
	r.add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s}, at)
}

// needsYou emits the awaiting-decision status for the oldest open prompt.
func (r *copilotReader) needsYou(at time.Time) {
	r.add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusAwaitingDecision, Text: r.prompts[0].what,
		PendingCall: r.prompts[0].call}, at)
}

// drop removes the open prompt id, reporting whether it was open.
func (r *copilotReader) drop(id string) bool {
	n := len(r.prompts)
	r.prompts = slices.DeleteFunc(r.prompts, func(p copilotPrompt) bool { return p.id == id })
	return len(r.prompts) < n
}

// answered closes a prompt. While others are open the session still waits (on the
// oldest); otherwise it works again if it was waiting, or if the prompt was raised in
// an earlier read (status "").
func (r *copilotReader) answered(id string, at time.Time) {
	r.drop(id)
	switch {
	case len(r.prompts) > 0:
		r.needsYou(at)
	case r.status == protocol.ChatStatusAwaitingDecision || r.status == "":
		r.set(protocol.ChatStatusWorking, at)
	}
}

// resolve closes a permission request's card; outcome is copilot's result kind
// (approved, denied-..., cancelled), "" when it names none.
func (r *copilotReader) resolve(id, outcome string, at time.Time) {
	if r.resolved[id] {
		return // Esc aborts first, and its cancelled completion follows
	}
	r.resolved[id] = true
	r.add(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, Text: outcome,
		Elicitation: &protocol.AgentElicitation{ID: id, Kind: protocol.ElicitPermission}}, at)
}

// resolveOpen closes the cards of the open permission requests as cancelled.
func (r *copilotReader) resolveOpen(at time.Time) {
	for _, p := range r.prompts {
		if p.perm {
			r.resolve(p.id, "cancelled", at) // copilot's own result kind for an aborted prompt
		}
	}
}

// turnEnd ends the turn with reason and goes idle, unless the session is idle or done.
func (r *copilotReader) turnEnd(reason protocol.StopReason, at time.Time) {
	if r.status == protocol.ChatStatusIdle || r.status == protocol.ChatStatusDone {
		return
	}
	r.add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: reason}, at)
	r.set(protocol.ChatStatusIdle, at)
}

// userMessage emits the user's prompt and starts working.
func (r *copilotReader) userMessage(e copilotEvent, d copilotData, at time.Time) {
	var text string
	if unmarshal(d.Content, &text) == nil && strings.TrimSpace(text) != "" {
		r.add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: e.ID, Text: redactCut(text, claudePromptMax)}, at)
		r.set(protocol.ChatStatusWorking, at)
		r.final = false
	}
}

// assistantMessage emits the model's reasoning (the session's own, when written in
// clear) and text, and notes whether it was a final answer (no tool requests).
func (r *copilotReader) assistantMessage(e copilotEvent, d copilotData, at time.Time) {
	r.model = cmp.Or(d.Model, r.model)
	if e.AgentID == "" && strings.TrimSpace(d.ReasoningText) != "" {
		r.set(protocol.ChatStatusWorking, at)
		r.add(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, Text: redactCut(d.ReasoningText, claudeMessageMax)}, at)
	}
	var text string
	if unmarshal(d.Content, &text) == nil && strings.TrimSpace(text) != "" {
		r.set(protocol.ChatStatusWorking, at)
		r.add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: cmp.Or(d.MessageID, e.ID), Text: redactCut(text, claudeMessageMax)}, at)
	}
	r.final = len(d.ToolRequests) == 0
}

// toolStart emits a tool call that started; a prompting tool (ask_user, exit_plan_mode)
// also opens a prompt.
func (r *copilotReader) toolStart(d copilotData, at time.Time) {
	if len(r.prompts) == 0 {
		r.set(protocol.ChatStatusWorking, at)
	}
	tc := copilotToolCall(d.ToolCallID, d.ToolName, d.ToolTitle, d.Arguments)
	r.todos.start(d.ToolCallID, d.ToolName, d.Arguments)
	r.tools[d.ToolCallID] = tc
	r.running = append(r.running, copilotRunningTool{d.ToolCallID, d.ParentToolCallID})
	cp := *tc
	r.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ParentToolCallID: d.ParentToolCallID, ToolCall: &cp}, at)
	if what := copilotPromptTool(d.ToolName, d.Arguments); what != "" {
		r.prompts = append(r.prompts, copilotPrompt{id: "tool:" + d.ToolCallID, what: what})
		r.needsYou(at)
	}
}

// permissionCompleted closes a permission request's card and its prompt; a cancelled
// one (Esc at the prompt) leaves the status to the abort just before it.
func (r *copilotReader) permissionCompleted(d copilotData, at time.Time) {
	outcome := ""
	if d.Result != nil {
		outcome = d.Result.Kind
	}
	r.resolve(d.RequestID, outcome, at)
	if outcome == "cancelled" {
		r.drop(d.RequestID) // Esc at the prompt: the abort before it ended the turn
		return
	}
	r.answered(d.RequestID, at)
}

// toolComplete emits a finished tool call with its exit code and output, the plan when
// the call edited the session's todos, and closes the call's prompt if it had one. A
// call the abort already failed is skipped.
func (r *copilotReader) toolComplete(d copilotData, at time.Time) {
	r.running = slices.DeleteFunc(r.running, func(rt copilotRunningTool) bool { return rt.id == d.ToolCallID })
	if r.aborted[d.ToolCallID] {
		return // the abort before it failed the call
	}
	tc := r.tools[d.ToolCallID]
	if tc == nil {
		tc = &protocol.AgentToolCall{ID: d.ToolCallID, Name: "tool"}
	}
	delete(r.tools, d.ToolCallID)
	tc.Status = protocol.ToolCompleted
	if d.Success != nil && !*d.Success {
		tc.Status = protocol.ToolFailed
	}
	if d.ShellExecution != nil && d.ShellExecution.ExitCode != nil {
		n := *d.ShellExecution.ExitCode
		tc.ExitCode = &n
		if n != 0 {
			tc.Status = protocol.ToolFailed
		}
	} else if tc.Kind == protocol.ToolExecute && d.Result != nil {
		if code, ok := copilotShellExitCode(d.Result.Content); ok {
			tc.ExitCode = &code
			if code != 0 {
				tc.Status = protocol.ToolFailed
			}
		}
	}
	switch {
	case d.Result != nil:
		tc.Output = redactCut(d.Result.Content, chat.ClaudeOutputMax)
	case d.Error != nil:
		tc.Output = redactCut(d.Error.Message, chat.ClaudeOutputMax)
	}
	r.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ParentToolCallID: d.ParentToolCallID, ToolCall: tc}, at)
	// A sub-agent's todos don't replace the session's plan card.
	if plan := r.todos.done(d.ToolCallID, tc.Status == protocol.ToolCompleted); plan != nil && d.ParentToolCallID == "" {
		r.add(protocol.AgentChatEvent{Kind: protocol.EventPlan, Plan: plan}, at)
	}
	if slices.ContainsFunc(r.prompts, func(p copilotPrompt) bool { return p.id == "tool:"+d.ToolCallID }) {
		r.answered("tool:"+d.ToolCallID, at)
	}
}

// abort cancels the open prompts, fails the tool calls still running and ends the turn
// as cancelled.
func (r *copilotReader) abort(at time.Time) {
	r.resolveOpen(at)
	r.prompts = nil
	// A Ctrl-C mid-tool (copilot 1.0.114) writes the abort and no completion of the
	// running call: it failed.
	for _, rt := range r.running {
		tc := *r.tools[rt.id]
		tc.Status, tc.Output = protocol.ToolFailed, "Interrupted by the user"
		r.aborted[rt.id] = true
		r.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ParentToolCallID: rt.parent, ToolCall: &tc}, at)
	}
	r.running = nil
	r.turnEnd(protocol.StopCanceled, at)
}
