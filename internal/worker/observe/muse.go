package observe

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// MuseDir is one muse data folder (<XDG_DATA_HOME or ~/.local/share>/muse). Account names
// it; "" for the default account.
type MuseDir struct {
	Account string
	Dir     string
}

// MuseSource observes Muse Code sessions (SYR-VGTJJ), verified against muse 1.4.25. Each
// session is <data>/sessions/<yyyy>/<mm>/<dd>/<session id>/ with
//
//   - session.jsonl: the session's durable log, one envelope per line ({schema_version, id,
//     stream, sequence, recorded_at, record_type, payload_type, payload}). Session records
//     carry the workspace (runtime.session.metadata: payload.record.workspace_root, model_id);
//     a run's events are payload_type "runtime.session" with payload {kind:"run",
//     event:{kind:...}}: started (prompt), assistant_message_committed (text),
//     assistant_tool_calls_committed (tool_calls[{name, args, call_id}]),
//     tool_result_committed / tool_result_batch_committed (results[{tool_call_id, text}]),
//     model_completed (model, usage) and terminal (terminal: completed | ...). A
//     session.end record closes the session;
//   - .session.lock, which the running muse holds open.
//
// muse publishes no live status, so status comes from the records, and the muse process
// holding the session's files (or the only interactive muse in its cwd) marks it alive, as
// for codex. Human-pending approval records (payload kind "approval") and
// user_input_prompt_requested set awaiting_decision until resolved.
type MuseSource struct {
	Dirs      func() []MuseDir
	Procs     CodexProcs
	Cwd       func(pid int) string
	OpenFiles func(pid int) []string
	// ListEvery overrides museListEvery and ProcTTL procTableTTL (negative: every time).
	ListEvery, ProcTTL time.Duration

	mu      sync.Mutex
	meta    *lru[string, museMeta] // session.jsonl → its head's cwd and model
	listed  map[string]*listing
	alive   map[string]string // sessions alive at the last discovery → session.jsonl
	finder  *procFinder
	replays *lru[string, *museReplay]
}

type museMeta struct{ cwd, model string }

// museReplay carries a session's read state across chunks, while they continue each other.
type museReplay struct {
	next   int64
	status protocol.ChatStatus
	model  string
	tools  map[string]*protocol.AgentToolCall // calls without a result yet
}

const museListEvery = 15 * time.Second

// Agent implements Source.
func (m *MuseSource) Agent() string { return "muse" }

// Discover implements Source.
func (m *MuseSource) Discover(_ context.Context, since time.Time) ([]Session, error) {
	if m.Dirs == nil {
		return nil, nil
	}
	m.mu.Lock()
	prevAlive := m.alive
	m.mu.Unlock()
	finder := m.procFinder()
	procs := finder.running()
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range m.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		for _, path := range m.candidates(d, prevAlive, procs) {
			dir := filepath.Dir(path)
			id := filepath.Base(dir)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			key := "muse/" + d.Account + "/" + id
			meta := m.metaOf(path)
			p := finder.holder(procs, func(f string) bool { return strings.HasPrefix(f, dir+string(filepath.Separator)) }, meta.cwd)
			_, wasAlive := prevAlive[key]
			if info.ModTime().Before(since) && p == nil && !wasAlive {
				continue
			}
			s := Session{Agent: "muse", Store: StoreMuse, Account: d.Account, ID: id, Path: path, Cwd: meta.cwd, Model: meta.model,
				Size: info.Size(), ModTime: info.ModTime()}
			switch {
			case p != nil:
				nowAlive[key] = path
				s.Alive, s.PID, s.Ancestors = true, p.pid, p.ancestors
			case wasAlive:
				s.Status = protocol.ChatStatusDone // its muse exited
			}
			out = append(out, s)
		}
	}
	m.mu.Lock()
	m.alive = nowAlive
	m.mu.Unlock()
	return out, nil
}

// museDayDirs are the day folders a session started now was filed under: muse names them
// by date, in whichever zone its host uses, so today's and yesterday's in local time and UTC.
func museDayDirs(now time.Time) []string {
	var out []string
	has := map[string]bool{}
	for _, t := range []time.Time{now, now.UTC(), now.AddDate(0, 0, -1), now.UTC().AddDate(0, 0, -1)} {
		day := filepath.Join(t.Format("2006"), t.Format("01"), t.Format("02"))
		if !has[day] {
			has[day] = true
			out = append(out, day)
		}
	}
	return out
}

// candidates lists the sessions of d worth a stat on this poll: all at each full listing;
// between them those written recently, today's and yesterday's, those alive at the last
// poll and those a running muse holds open.
func (m *MuseSource) candidates(d MuseDir, prevAlive map[string]string, procs []agentProc) []string {
	sessions := filepath.Join(d.Dir, "sessions")
	set, full := startCandidates(&m.mu, &m.listed, d.Dir, m.ListEvery, museListEvery, func() []string {
		files, _ := filepath.Glob(filepath.Join(sessions, "*", "*", "*", "*", "session.jsonl"))
		return files
	})
	if full {
		return set.out
	}
	for _, day := range museDayDirs(time.Now()) {
		files, _ := filepath.Glob(filepath.Join(sessions, day, "*", "session.jsonl"))
		for _, f := range files {
			set.add(f)
		}
	}
	set.addAlive(prevAlive, "muse/"+d.Account+"/")
	for _, p := range procs {
		for _, f := range p.open {
			rel, err := filepath.Rel(sessions, f)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			if parts := strings.Split(filepath.ToSlash(rel), "/"); len(parts) >= 5 {
				set.add(filepath.Join(sessions, parts[0], parts[1], parts[2], parts[3], "session.jsonl"))
			}
		}
	}
	return set.out
}

func (m *MuseSource) procFinder() *procFinder {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finder == nil {
		m.finder = &procFinder{procs: m.Procs, cwd: m.Cwd, openFiles: m.OpenFiles, ttl: m.ProcTTL, isAgent: isMuseName,
			isServer: func(argv []string) bool {
				// Syre's muse chats (muse acp) and other hosts (muse serve, muse mxp).
				for i, a := range argv {
					if a == "--" {
						return false
					}
					if i > 0 && (a == "acp" || a == "serve" || a == "mxp") {
						return true
					}
				}
				return false
			}}
	}
	return m.finder
}

// isMuseName reports a muse executable: the `muse` launcher, which execs the versioned
// binary (muse-bin-<version>).
func isMuseName(name string) bool {
	n := strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")
	return n == "muse" || strings.HasPrefix(n, "muse-bin")
}

// metaOf reads a session log's head for its workspace and model (cached once known).
func (m *MuseSource) metaOf(path string) museMeta {
	m.mu.Lock()
	meta, ok := m.meta.get(path)
	m.mu.Unlock()
	if ok {
		return meta
	}
	f, err := os.Open(path)
	if err != nil {
		return museMeta{}
	}
	defer f.Close()
	head, _ := io.ReadAll(io.LimitReader(f, cwdHeadMax))
	for line := range bytes.Lines(head) {
		if !bytes.Contains(line, []byte(`"runtime.session.metadata"`)) {
			continue
		}
		var r museRecord
		if unmarshal(line, &r) != nil || r.PayloadType != "runtime.session.metadata" {
			continue
		}
		var p struct {
			Record struct {
				WorkspaceRoot string `json:"workspace_root"`
				ModelID       string `json:"model_id"`
			} `json:"record"`
		}
		if unmarshal(r.Payload, &p) == nil {
			meta.cwd = cmp.Or(meta.cwd, p.Record.WorkspaceRoot)
			meta.model = cmp.Or(meta.model, p.Record.ModelID)
		}
		if meta.cwd != "" && meta.model != "" {
			break
		}
	}
	if meta.cwd == "" {
		return meta
	}
	m.mu.Lock()
	if m.meta == nil {
		m.meta = newLRU[string, museMeta](4096)
	}
	m.meta.put(path, meta)
	m.mu.Unlock()
	return meta
}

// Read implements Source.
func (m *MuseSource) Read(_ context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	chunk, next, err := readRecords(s.Path, offset, claudeReadMax)
	if err != nil || len(chunk) == 0 {
		return nil, next, err
	}
	m.mu.Lock()
	st := m.replays.value(s.Path)
	if st == nil || st.next != offset {
		// A read that doesn't continue the last (a transcript fetch from the start, or a
		// restart) gets its own state; one from the start becomes the session's.
		st = &museReplay{next: offset, model: s.Model}
		if offset == 0 || m.replays.value(s.Path) == nil {
			if m.replays == nil {
				m.replays = newLRU[string, *museReplay](1024)
			}
			m.replays.put(s.Path, st)
		}
	}
	m.mu.Unlock()
	evs := museEvents(s.ID, chunk, st)
	st.next = next
	return evs, next, nil
}

// museRecord is one session.jsonl envelope.
type museRecord struct {
	RecordedAt  int64          `json:"recorded_at"` // microseconds since the epoch
	PayloadType string         `json:"payload_type"`
	Payload     jsontext.Value `json:"payload"`
}

type museRunPayload struct {
	Kind  string `json:"kind"`
	Event struct {
		Kind              string `json:"kind"`
		MessageID         string `json:"message_id"`
		Prompt            string `json:"prompt"`
		Text              string `json:"text"`
		Terminal          string `json:"terminal"`
		Model             string `json:"model"`
		PresentationPhase string `json:"presentation_phase"`
		Status            string `json:"status"`
		ToolCalls         []struct {
			Name   string         `json:"name"`
			Args   jsontext.Value `json:"args"`
			CallID string         `json:"call_id"`
			ID     string         `json:"id"`
		} `json:"tool_calls"`
		Results []museToolResult `json:"results"`
		Usage   *struct {
			InputTokens     int64 `json:"input_tokens"`
			OutputTokens    int64 `json:"output_tokens"`
			CachedTokens    int64 `json:"cached_tokens"`
			CacheReadTokens int64 `json:"cache_read_tokens"`
			CacheWrite      int64 `json:"cache_write_tokens"`
		} `json:"usage"`
	} `json:"event"`
}

// museToolResult is one result of a tool_result_*_committed event (a lone tool_result_committed
// carries the fields on the event itself, which museToolResult also reads).
type museToolResult struct {
	ToolCallID string         `json:"tool_call_id"`
	CallID     string         `json:"call_id"`
	Text       string         `json:"text"`
	Output     jsontext.Value `json:"output"`
	Error      jsontext.Value `json:"error"`
	IsError    bool           `json:"is_error"`
}

// MuseEvents turns session.jsonl lines into normalized events (a fresh read state; see
// museEvents).
func MuseEvents(sessionID string, lines []byte) []protocol.AgentChatEvent {
	return museEvents(sessionID, lines, &museReplay{})
}

// museConv is the state museEvents carries across a batch of session.jsonl records.
type museConv struct {
	sessionID string
	st        *museReplay
	out       []protocol.AgentChatEvent
}

// museEvents turns session.jsonl lines into normalized events:
//
//   - a run starts (its prompt): user_message, status working;
//   - the assistant's messages (committed ones): message;
//   - tool calls: tool_call running, completed with their result when it arrives;
//   - a model response completes: usage (and the model, for the events after it);
//   - the run's terminal record: turn_end with its outcome, status idle;
//   - session.end: status done.
//
// Events carry the record's time and the session id.
func museEvents(sessionID string, lines []byte, st *museReplay) []protocol.AgentChatEvent {
	if st.tools == nil {
		st.tools = map[string]*protocol.AgentToolCall{}
	}
	c := &museConv{sessionID: sessionID, st: st}
	for line := range bytes.Lines(lines) {
		var r museRecord
		if unmarshal(line, &r) != nil {
			continue
		}
		at := time.UnixMicro(r.RecordedAt)
		if r.RecordedAt == 0 {
			at = time.Time{}
		}
		switch r.PayloadType {
		case "session.end":
			c.finishTools(true, at)
			c.status(protocol.ChatStatusDone, at)
			continue
		case "runtime.session.metadata":
			c.metadata(r.Payload)
			continue
		case "runtime.session":
		default:
			continue
		}
		var p museRunPayload
		if unmarshal(r.Payload, &p) != nil {
			continue
		}
		if p.Kind == "approval" {
			c.approval(&p, at)
			continue
		}
		if p.Kind != "run" {
			continue
		}
		c.run(&r, &p, at)
	}
	return c.out
}

// add stamps ev with at, the session and (when unset) the current model and appends
// it, dropping a status event that repeats the current status.
func (c *museConv) add(ev protocol.AgentChatEvent, at time.Time) {
	ev.At, ev.AgentSessionID = at, c.sessionID
	if ev.Model == "" {
		ev.Model = c.st.model
	}
	if ev.Kind == protocol.EventStatus {
		if ev.Status == c.st.status {
			return
		}
		c.st.status = ev.Status
	}
	c.out = append(c.out, ev)
}

// status adds a status event.
func (c *museConv) status(s protocol.ChatStatus, at time.Time) {
	c.add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s}, at)
}

// finishTools completes the calls still waiting for a result (failed when the run was
// cancelled or errored).
func (c *museConv) finishTools(failed bool, at time.Time) {
	for _, id := range slices.Sorted(maps.Keys(c.st.tools)) {
		tc := c.st.tools[id]
		delete(c.st.tools, id)
		tc.Status = protocol.ToolCompleted
		if failed {
			tc.Status = protocol.ToolFailed
		}
		c.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
	}
}

// metadata takes the session's model from a runtime.session.metadata payload when
// none is known yet.
func (c *museConv) metadata(payload jsontext.Value) {
	var p struct {
		Record struct {
			ModelID string `json:"model_id"`
		} `json:"record"`
	}
	if unmarshal(payload, &p) == nil && p.Record.ModelID != "" && c.st.model == "" {
		c.st.model = p.Record.ModelID
	}
}

// approval moves the status to awaiting a decision while an approval is pending,
// and back to working once it is decided.
func (c *museConv) approval(p *museRunPayload, at time.Time) {
	ev := &p.Event
	switch ev.Kind {
	case "requested":
		if ev.PresentationPhase == "" || ev.PresentationPhase == "human_pending" {
			c.status(protocol.ChatStatusAwaitingDecision, at)
		}
	case "automated_review_completed":
		if ev.Status != "" && ev.Status != "approved" {
			c.status(protocol.ChatStatusAwaitingDecision, at)
		}
	case "decision_applied", "already_terminal":
		if c.st.status == protocol.ChatStatusAwaitingDecision {
			c.status(protocol.ChatStatusWorking, at)
		}
	}
}

// run handles one run event of record r.
func (c *museConv) run(r *museRecord, p *museRunPayload, at time.Time) {
	ev := &p.Event
	switch ev.Kind {
	case "started":
		if text := strings.TrimSpace(ev.Prompt); text != "" {
			c.add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: redactCut(text, claudePromptMax)}, at)
			c.status(protocol.ChatStatusWorking, at)
		}
	case "user_input_prompt_requested":
		c.status(protocol.ChatStatusAwaitingDecision, at)
	case "user_input_prompt_settled":
		if c.st.status == protocol.ChatStatusAwaitingDecision {
			c.status(protocol.ChatStatusWorking, at)
		}
	case "assistant_message_committed":
		if text := strings.TrimSpace(ev.Text); text != "" {
			c.status(protocol.ChatStatusWorking, at)
			c.add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: ev.MessageID,
				Text: redactCut(text, claudeMessageMax)}, at)
		}
	case "assistant_tool_calls_committed":
		c.toolCalls(p, at)
	case "tool_result", "tool_result_committed", "tool_results_committed", "tool_result_batch_committed":
		c.toolResults(r.Payload, p, at)
	case "model_completed":
		c.modelCompleted(r.RecordedAt, p, at)
	case "terminal":
		reason := chat.StopReasonOf(ev.Terminal) // completed: end_turn
		c.finishTools(reason == protocol.StopCancelled || reason == protocol.StopError, at)
		if c.st.status != protocol.ChatStatusIdle {
			c.add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: reason}, at)
		}
		c.status(protocol.ChatStatusIdle, at)
	}
}

// toolCalls starts each committed tool call (running), keeping it until its result.
func (c *museConv) toolCalls(p *museRunPayload, at time.Time) {
	for _, call := range p.Event.ToolCalls {
		id := cmp.Or(call.CallID, call.ID)
		if id == "" || call.Name == "" {
			continue
		}
		c.status(protocol.ChatStatusWorking, at)
		input := museArgsText(call.Args)
		tc := museToolCall(id, call.Name, input)
		chat.SetFullInput(tc, input, museInputMax, chat.Redact)
		c.st.tools[id] = tc
		cp := *tc
		tc.FullInput, tc.FullInputTruncated = "", false // once, with the call's start
		c.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp}, at)
	}
}

// toolResults completes the calls a tool-result event answers (a lone result carries
// its fields on the event itself, read from payload).
func (c *museConv) toolResults(payload jsontext.Value, p *museRunPayload, at time.Time) {
	results := p.Event.Results
	if len(results) == 0 {
		var one museToolResult
		if unmarshal(payload, &struct {
			Event *museToolResult `json:"event"`
		}{&one}) == nil {
			results = []museToolResult{one}
		}
	}
	for _, res := range results {
		id := cmp.Or(res.ToolCallID, res.CallID)
		tc := c.st.tools[id]
		if tc == nil {
			continue // a call read in an earlier pass
		}
		delete(c.st.tools, id)
		tc.Status = protocol.ToolCompleted
		if res.IsError || len(res.Error) > 0 && string(res.Error) != "null" {
			tc.Status = protocol.ToolFailed
		}
		tc.Output = redactCut(cmp.Or(res.Text, museOutputText(res.Output)), chat.ClaudeOutputMax)
		c.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
	}
}

// modelCompleted takes the response's model and adds its usage, named after the
// record's time recordedAt.
func (c *museConv) modelCompleted(recordedAt int64, p *museRunPayload, at time.Time) {
	ev := &p.Event
	c.st.model = cmp.Or(ev.Model, c.st.model)
	if u := ev.Usage; u != nil && (u.InputTokens > 0 || u.OutputTokens > 0) {
		cached := max(u.CachedTokens, u.CacheReadTokens)
		c.add(protocol.AgentChatEvent{Kind: protocol.EventUsage, MessageID: usageID(c.sessionID, recordedAt),
			Usage: &protocol.AgentTokenUsage{InputTokens: max(0, u.InputTokens-cached),
				OutputTokens: u.OutputTokens, CacheReadTokens: cached, CacheCreateTokens: u.CacheWrite}}, at)
	}
}

// usageID names a usage event after its record, so it is reported once.
func usageID(sessionID string, recordedAt int64) string {
	return sessionID + "/" + time.UnixMicro(recordedAt).UTC().Format("20060102T150405.000000")
}

// museInputMax bounds an observed Muse call's card input.
const museInputMax = 4000

// museArgsText is a tool call's input as JSON text: args is a JSON object, or a string
// holding one.
func museArgsText(raw jsontext.Value) string {
	var s string
	if unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// museOutputText is a tool result's output field as text (a string, or its JSON).
func museOutputText(raw jsontext.Value) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

var musePatchRe = regexp.MustCompile(`(?m)^\*\*\* (?:Update|Add|Delete) File: (.+?)\s*$`)

// museToolCall describes a muse tool call from its name and input. Names are muse's tool
// ids, possibly with a server prefix (mcp__srv__tool).
func museToolCall(id, rawName, input string) *protocol.AgentToolCall {
	name := rawName
	for _, sep := range []string{"__", ".", "/"} {
		if i := strings.LastIndex(name, sep); i >= 0 {
			name = name[i+len(sep):]
		}
	}
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: protocol.ToolRunning, Kind: protocol.ToolOther, Title: name,
		Input: chat.Redact(chat.TruncateJSON(input, museInputMax))}
	var args map[string]any
	_ = unmarshal([]byte(input), &args)
	str := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	path := str("path", "file_path", "target_path", "target", "filename")
	switch name {
	case "apply_patch", "edit_file", "write_file", "delete_file":
		tc.Kind = protocol.ToolEdit
		if path != "" {
			tc.Paths = []string{path}
		}
		for _, m := range musePatchRe.FindAllStringSubmatch(str("patch", "input"), 20) {
			tc.Paths = append(tc.Paths, m[1])
		}
		if len(tc.Paths) > 0 {
			tc.Title = "Edit: " + strings.Join(tc.Paths, ", ")
		}
	case "bash", "exec_command", "shell":
		tc.Kind = protocol.ToolExecute
		if cmd := str("cmd", "command"); cmd != "" {
			tc.Title = "Run: " + chat.Redact(textutil.EllipsizeBytes(cmd, 200))
		}
	case "read_file":
		tc.Kind = protocol.ToolRead
		if path != "" {
			tc.Paths = []string{path}
			tc.Title = "Read: " + path
		}
	}
	return tc
}
