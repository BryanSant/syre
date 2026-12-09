package observe

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// The Cursor agent host's conversation format. grok 2.0 (Grok Build, which replaced
// cursor-agent) keeps each session as content-addressed blobs: a root blob whose field 1
// lists the message blobs in order, each message a JSON object (role, content parts:
// text, reasoning, tool-call, tool-result; providerOptions). grok_host.go finds the
// sessions; this reads their messages and turns them into events (CursorEvents), with
// background shells and Task sub-agents as jobs (cursor_jobs.go).

// cursorReadMax caps the messages one Read turns into events; the registry reads the
// rest on its next pass.
const cursorReadMax = 400

// cursorConversation is what one read of a chat store found.
type cursorConversation struct {
	total    int      // messages in the conversation
	ids      []string // the ones read (from the offset, at most the read limit)
	messages []cursorMessage
}

type cursorMessage struct {
	BlobID  string
	ID      string         `json:"id"`
	Role    string         `json:"role"`
	Content jsontext.Value `json:"content"`
	// ProviderOptions: a tool message's carry what its result did (cursor_jobs.go).
	ProviderOptions jsontext.Value `json:"providerOptions"`
}

// readCursorBlobs reads a conversation from its root blob: the message blob ids in order
// (cursorRootMessageIDs), then the messages from offset, at most limit of them.
func readCursorBlobs(ctx context.Context, db *sql.DB, rootID string, offset, limit int) (cursorConversation, error) {
	const table, idCol, dataCol, prefix = "cursorDiskKV", "key", "value", "agentKv:blob:"
	var conv cursorConversation
	if rootID == "" {
		return conv, nil
	}
	var root []byte
	q := `SELECT ` + dataCol + ` FROM ` + table + ` WHERE ` + idCol + ` = ?`
	if err := db.QueryRowContext(ctx, q, prefix+rootID).Scan(&root); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return conv, nil
		}
		return conv, err
	}
	all := cursorRootMessageIDs(root)
	conv.total = len(all)
	if offset >= len(all) {
		return conv, nil
	}
	conv.ids = all[offset:min(len(all), offset+limit)]
	blobs := make(map[string][]byte, len(conv.ids))
	const chunk = 200
	for i := 0; i < len(conv.ids); i += chunk {
		part := conv.ids[i:min(len(conv.ids), i+chunk)]
		args := make([]any, len(part))
		for j, id := range part {
			args[j] = prefix + id
		}
		rows, err := db.QueryContext(ctx, `SELECT `+idCol+`, `+dataCol+` FROM `+table+` WHERE `+idCol+` IN (?`+strings.Repeat(",?", len(part)-1)+`)`, args...)
		if err != nil {
			return conv, err
		}
		for rows.Next() {
			var id string
			var data []byte
			if rows.Scan(&id, &data) == nil {
				blobs[strings.TrimPrefix(id, prefix)] = data
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return conv, err
		}
	}
	for _, id := range conv.ids {
		var m cursorMessage
		if unmarshal(blobs[id], &m) != nil || m.Role == "" {
			continue // not a message (or missing): skipped, still counted
		}
		m.BlobID = id
		conv.messages = append(conv.messages, m)
	}
	return conv, nil
}

// cursorRootMessageIDs reads the root blob's field 1 (repeated bytes): the message blob
// ids, in order, as hex (the blobs table's ids).
func cursorRootMessageIDs(b []byte) []string {
	var out []string
	for i := 0; i < len(b); {
		key, n := uvarint(b[i:])
		if n <= 0 {
			break
		}
		i += n
		switch key & 7 {
		case 0:
			_, n = uvarint(b[i:])
			if n <= 0 {
				return out
			}
			i += n
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			l, n := uvarint(b[i:])
			if n <= 0 || uint64(len(b)-i-n) < l {
				return out
			}
			i += n
			if key>>3 == 1 {
				out = append(out, hex.EncodeToString(b[i:i+int(l)]))
			}
			i += int(l)
		default:
			return out
		}
	}
	return out
}

// uvarint decodes a protobuf varint (n <= 0 when b is short or it overflows).
func uvarint(b []byte) (uint64, int) {
	var x uint64
	var s uint
	for i, c := range b {
		if i == 10 {
			return 0, -1
		}
		if c < 0x80 {
			return x | uint64(c)<<s, i + 1
		}
		x |= uint64(c&0x7f) << s
		s += 7
	}
	return 0, 0
}

type cursorPart struct {
	Type       string         `json:"type"`
	Text       string         `json:"text"`
	ToolCallID string         `json:"toolCallId"`
	ToolName   string         `json:"toolName"`
	Args       jsontext.Value `json:"args"`
	Result     jsontext.Value `json:"result"`
	IsError    bool           `json:"isError"`
}

var (
	cursorQueryRe     = regexp.MustCompile(`(?s)<user_query>(.*?)</user_query>`)
	cursorTimestampRe = regexp.MustCompile(`<timestamp>([^<]*)</timestamp>`)
)

// cursorTimestamp parses the <timestamp> cursor-agent puts in a prompt
// ("Friday, Nov 13, 2026, 7:54 PM (UTC-5)"); zero when it can't.
func cursorTimestamp(s string) time.Time {
	s = strings.TrimSpace(s)
	open := strings.LastIndex(s, "(UTC")
	if open < 0 || !strings.HasSuffix(s, ")") {
		return time.Time{}
	}
	off := s[open+4 : len(s)-1]
	s = strings.TrimSpace(s[:open])
	if _, rest, ok := strings.Cut(s, ", "); ok {
		s = rest // drop the weekday
	}
	secs := 0
	if off != "" {
		sign := 1
		switch off[0] {
		case '-':
			sign = -1
			off = off[1:]
		case '+':
			off = off[1:]
		}
		h, m, _ := strings.Cut(off, ":")
		var hh, mm int
		for _, r := range h {
			hh = hh*10 + int(r-'0')
		}
		for _, r := range m {
			mm = mm*10 + int(r-'0')
		}
		secs = sign * (hh*3600 + mm*60)
	}
	t, err := time.ParseInLocation("Jan 2, 2006, 3:04 PM", s, time.FixedZone("", secs))
	if err != nil {
		return time.Time{}
	}
	return t
}

// cursorConv is the state CursorEvents carries across a chat's messages.
type cursorConv struct {
	sessionID string
	mod       time.Time
	last      int // index of the batch's last prompt, -1 if none
	at        time.Time
	status    protocol.ChatStatus
	tools     map[string]*protocol.AgentToolCall
	made      map[string]cursorToolUse // tool calls of this batch, for their results' jobs
	cut       map[string]bool          // an interrupted step's calls still without a result
	out       []protocol.AgentChatEvent
}

// CursorEvents turns a chat's messages (in order) into normalized events:
//
//   - a user message with a <user_query>: user_message (the query), status working; other
//     user messages (rules, environment, reminders) and system ones are skipped;
//   - assistant text: message; tool-call parts: tool_call running; a step without tool
//     calls ends the turn (turn_end, status idle);
//   - a step the user interrupted (cursorInterrupted) ends the turn cancelled: right
//     there without tool calls, after their results with them (or at the next prompt);
//   - tool-result parts: tool_call completed (failed when marked an error);
//   - background shells and sub-agents: job events (cursor_jobs.go); a user message that
//     tells the model a background job ended ends that job and is no prompt.
//
// Messages carry no times: events of a turn take its prompt's <timestamp>, and those
// after the batch's last prompt take mod (the store's last write). A non-empty title
// (cursor-agent named the chat) comes first.
func CursorEvents(sessionID, title string, msgs []cursorMessage, mod time.Time) []protocol.AgentChatEvent {
	last := -1
	for i, m := range msgs {
		if m.Role == "user" && cursorQueryRe.Match(m.Content) {
			last = i
		}
	}
	c := &cursorConv{
		sessionID: sessionID,
		mod:       mod,
		last:      last,
		at:        mod,
		tools:     map[string]*protocol.AgentToolCall{},
		made:      map[string]cursorToolUse{},
	}
	if title != "" {
		c.add(protocol.AgentChatEvent{Kind: protocol.EventTitle, Text: textutil.EllipsizeBytes(title, 200)})
	}
	for i, m := range msgs {
		var parts []cursorPart
		var text string
		if unmarshal(m.Content, &text) != nil {
			_ = unmarshal(m.Content, &parts)
		} else {
			parts = []cursorPart{{Type: "text", Text: text}}
		}
		switch m.Role {
		case "user":
			c.user(i, m, parts)
		case "assistant":
			c.assistant(m, parts)
		case "tool":
			c.toolResults(m, parts)
		}
	}
	return c.out
}

// add stamps ev with the current time and session and appends it, dropping a
// status event that repeats the current status.
func (c *cursorConv) add(ev protocol.AgentChatEvent) {
	ev.At, ev.AgentSessionID = c.at, c.sessionID
	if ev.Kind == protocol.EventStatus {
		if ev.Status == c.status {
			return
		}
		c.status = ev.Status
	}
	c.out = append(c.out, ev)
}

// set adds a status event.
func (c *cursorConv) set(s protocol.ChatStatus) {
	c.add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s})
}

// end ends the turn with reason and goes idle, forgetting any interrupted step.
func (c *cursorConv) end(reason protocol.StopReason) {
	c.cut = nil
	c.add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: reason})
	c.set(protocol.ChatStatusIdle)
}

// user handles user message i: a background-job notification ends those jobs;
// a <user_query> starts a turn at its prompt's timestamp; anything else is skipped.
func (c *cursorConv) user(i int, m cursorMessage, parts []cursorPart) {
	var all strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			all.WriteString(p.Text)
		}
	}
	// cursor-agent telling the model background jobs ended: their end, no prompt.
	if jobs, ok := cursorNotificationJobs(all.String()); ok {
		if i == c.last {
			c.at = c.mod
		}
		for _, j := range jobs {
			c.add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
		}
		if cursorQueryRe.MatchString(all.String()) {
			c.set(protocol.ChatStatusWorking) // the model takes a turn to report it
		}
		return
	}
	q := cursorQueryRe.FindStringSubmatch(all.String())
	if q == nil {
		return
	}
	if c.cut != nil {
		c.end(protocol.StopCancelled) // the interrupted step's calls got no result
	}
	c.at = c.mod
	if i != c.last {
		if ts := cursorTimestampRe.FindStringSubmatch(all.String()); ts != nil {
			if t := cursorTimestamp(ts[1]); !t.IsZero() {
				c.at = t
			}
		}
	}
	if prompt := strings.TrimSpace(q[1]); prompt != "" {
		c.add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: m.BlobID, Text: redactCut(prompt, claudePromptMax)})
		c.set(protocol.ChatStatusWorking)
	}
}

// assistant handles an assistant step: its tool calls (and the jobs they start)
// and its text; a step without tool calls ends the turn, and an interrupted step
// with tool calls is remembered until their results.
func (c *cursorConv) assistant(m cursorMessage, parts []cursorPart) {
	calls := 0
	var ids []string
	var b strings.Builder
	for _, p := range parts {
		switch p.Type {
		case "text":
			b.WriteString(p.Text)
		case "tool-call":
			calls++
			ids = append(ids, p.ToolCallID)
			var call cursorToolUse
			call.name, call.args = cursorUnwrap(p.ToolName, p.Args)
			c.made[p.ToolCallID] = call
			tc := cursorToolCall(p.ToolCallID, call.name, call.args)
			c.tools[p.ToolCallID] = tc
			cp := *tc
			c.set(protocol.ChatStatusWorking)
			c.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp})
			if j := cursorStartJob(p.ToolCallID, call); j != nil {
				c.add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
			}
		}
	}
	if t := strings.TrimSpace(b.String()); t != "" {
		c.set(protocol.ChatStatusWorking)
		c.add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: cmp.Or(m.ID, m.BlobID), Text: redactCut(t, claudeMessageMax)})
	}
	// A batch that continues a turn starts with no status: its final step still
	// ends the turn.
	interrupted := cursorInterrupted(m.ProviderOptions)
	switch {
	case calls == 0 && c.status != protocol.ChatStatusIdle:
		if interrupted {
			c.end(protocol.StopCancelled)
		} else {
			c.end(protocol.StopEndTurn)
		}
	case calls > 0 && interrupted:
		c.cut = make(map[string]bool, len(ids))
		for _, id := range ids {
			c.cut[id] = true
		}
	}
}

// toolResults handles a tool message: each tool-result part completes its call.
func (c *cursorConv) toolResults(m cursorMessage, parts []cursorPart) {
	results := 0
	for _, p := range parts {
		if p.Type == "tool-result" {
			results++
		}
	}
	for _, p := range parts {
		if p.Type != "tool-result" {
			continue
		}
		var opts jsontext.Value
		if results == 1 { // the message's options describe its only result
			opts = m.ProviderOptions
		}
		c.toolResult(p, opts)
	}
}

// toolResult completes the call a tool-result part answers (failed when marked
// an error or exiting non-zero), adds the job it ends, and ends an interrupted
// turn once its last call has a result.
func (c *cursorConv) toolResult(p cursorPart, opts jsontext.Value) {
	call, ok := c.made[p.ToolCallID]
	if !ok {
		call.name, _ = cursorUnwrap(p.ToolName, nil)
	}
	tc := c.tools[p.ToolCallID]
	if tc == nil {
		tc = cursorToolCall(p.ToolCallID, call.name, nil)
	}
	delete(c.tools, p.ToolCallID)
	delete(c.made, p.ToolCallID)
	done := *tc
	done.Status = protocol.ToolCompleted
	if p.IsError || cursorResultFailed(opts) {
		done.Status = protocol.ToolFailed
	}
	var res string
	if unmarshal(p.Result, &res) != nil {
		res = string(p.Result)
	}
	if done.Kind == protocol.ToolExecute {
		if code, ok := cursorOutputExitCode(res); ok {
			done.ExitCode = &code
			if code != 0 {
				done.Status = protocol.ToolFailed
			}
		}
	}
	done.Output = chat.Redact(textutil.EllipsizeBytes(res, 4000))
	if j := cursorResultJob(p, call, opts, res); j != nil {
		c.add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
	}
	c.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &done})
	if c.cut != nil {
		delete(c.cut, p.ToolCallID)
		if len(c.cut) == 0 {
			c.end(protocol.StopCancelled)
		}
	}
}

// cursorInterrupted reports a step the user interrupted, from its message's providerOptions:
// grok 2.0 marks the step it was in when a Ctrl-C cancelled the run with
// cursor.pendingToolCallStartedAtMs (and the calls it was running under
// pendingToolExecutionContracts), and writes it only when the next prompt starts a run
// (grok 2.0.15, 2026-12-08): empty while the model still thought, the streamed text
// mid-reply, its tool calls mid-tool (then their results: "Shell command was interrupted by
// the user…"). A step that finished carries neither.
func cursorInterrupted(opts jsontext.Value) bool {
	if len(opts) == 0 {
		return false
	}
	var o struct {
		Cursor struct {
			PendingSince int64 `json:"pendingToolCallStartedAtMs"`
		} `json:"cursor"`
	}
	return unmarshal(opts, &o) == nil && o.Cursor.PendingSince != 0
}

var cursorExitCodeRe = regexp.MustCompile(`(?i)^Exit code:\s*(-?\d+)$`)

// cursorOutputExitCode reads a finished Shell result's leading "Exit code: N" line.
func cursorOutputExitCode(res string) (int, bool) {
	line, _, _ := strings.Cut(res, "\n")
	m := cursorExitCodeRe.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// cursorToolCall describes a cursor-agent tool call from its name and arguments.
func cursorToolCall(id, name string, args jsontext.Value) *protocol.AgentToolCall {
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: protocol.ToolRunning, Kind: protocol.ToolOther, Title: name,
		Input: chat.Redact(chat.TruncateJSON(string(args), 4000))}
	var a struct {
		Command     string `json:"command"`
		Path        string `json:"path"`
		FilePath    string `json:"file_path"`
		TargetFile  string `json:"target_file"`
		Pattern     string `json:"pattern"`
		Glob        string `json:"glob_pattern"`
		URL         string `json:"url"`
		Description string `json:"description"`
	}
	_ = unmarshal(args, &a)
	path := cmp.Or(a.Path, cmp.Or(a.FilePath, a.TargetFile))
	switch strings.ToLower(name) {
	case "shell", "bash", "run_terminal_cmd":
		tc.Kind = protocol.ToolExecute
		if a.Command != "" {
			tc.Title = "Run: " + chat.Redact(textutil.EllipsizeBytes(a.Command, 200))
		}
	case "edit", "write", "strreplace", "str_replace", "multiedit", "edit_file", "search_replace", "delete", "delete_file", "applypatch", "apply_patch":
		tc.Kind = protocol.ToolEdit
		if path != "" {
			tc.Paths = []string{path}
			tc.Title = "Edit: " + path
		}
	case "read", "read_file":
		tc.Kind = protocol.ToolRead
		if path != "" {
			tc.Paths = []string{path}
			tc.Title = "Read: " + path
		}
	case "grep", "glob", "codebase_search", "file_search", "list_dir", "ls":
		tc.Kind = protocol.ToolSearch
		if q := cmp.Or(a.Pattern, a.Glob); q != "" {
			tc.Title = name + ": " + textutil.EllipsizeBytes(q, 120)
		}
	case "websearch", "web_search", "webfetch", "fetch":
		tc.Kind = protocol.ToolFetch
		if a.URL != "" {
			tc.Title = "Fetch: " + textutil.EllipsizeBytes(a.URL, 200)
		}
	case "task", "agent":
		tc.Kind = protocol.ToolThink
		if a.Description != "" {
			tc.Title = "Agent: " + textutil.EllipsizeBytes(a.Description, 200)
		}
	}
	return tc
}
