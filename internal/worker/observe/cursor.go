package observe

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"

	_ "modernc.org/sqlite" // cursor-agent's chat stores are SQLite
)

// CursorDir is one cursor-agent account's config dir (~/.cursor, or a
// CURSOR_CONFIG_DIR). Account names it; "" for the default account.
type CursorDir struct {
	Account string
	Dir     string
}

// CursorSource observes cursor-agent CLI chats (SYR-JYEQC). cursor-agent keeps each chat
// in <dir>/chats/<workspace hash>/<chat id>/:
//
//   - meta.json: cwd, createdAtMs, updatedAtMs, hasConversation. Sub-agents' chats
//     (meta subagentInfo: parentAgentId, toolCallId) have none and are skipped;
//   - store.db, SQLite (WAL) with blobs(id, data) and meta(key, value). meta "0" is
//     hex-encoded JSON: agentId, name (the chat's title), latestRootBlobId. The root blob
//     is protobuf whose field 1 lists the conversation's message blob ids in order; each
//     message blob is JSON in the AI SDK's shape ({role, content}: text, reasoning,
//     tool-call and tool-result parts). User prompts are wrapped in <user_query>, with a
//     <timestamp>; user messages without one are context cursor-agent injects.
//
// Chats Syre runs itself go through `cursor-agent acp` and are stored under
// acp-sessions/, so everything here started outside Syre. The store is opened read-only
// for each read and closed at once, so cursor-agent's writes and checkpoints are never
// held up for long. Status comes from the records (a step without tool calls ends the
// turn); the cursor-agent process holding store.db open (or the only one in the chat's
// cwd) marks the chat alive. Permission prompts aren't recorded.
type CursorSource struct {
	Dirs      func() []CursorDir
	Procs     CodexProcs
	Cwd       func(pid int) string
	OpenFiles func(pid int) []string
	// ProcTTL overrides procTableTTL (negative: every time).
	ProcTTL time.Duration

	mu     sync.Mutex
	alive  map[string]string // chats alive at the last discovery → store.db
	cwds   map[string]string // chat dir → cwd
	titles map[string]string // session key → the title last reported
	finder *procFinder
}

// cursorReadMax caps the messages one Read turns into events; the registry reads the
// rest on the next poll.
const cursorReadMax = 400

// Agent implements Source.
func (c *CursorSource) Agent() string { return "cursor" }

// Discover implements Source. A chat's change time is the later of store.db's and its
// WAL's (writes land in the WAL until a checkpoint); its size is their sum.
func (c *CursorSource) Discover(_ context.Context, since time.Time) ([]Session, error) {
	if c.Dirs == nil {
		return nil, nil
	}
	c.mu.Lock()
	prevAlive := c.alive
	c.mu.Unlock()
	finder := c.procFinder()
	procs := finder.running()
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range c.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		files, _ := filepath.Glob(filepath.Join(d.Dir, "chats", "*", "*", "store.db"))
		for _, path := range files {
			dir := filepath.Dir(path)
			id := filepath.Base(dir)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			mod, size := info.ModTime(), info.Size()
			if w, err := os.Stat(path + "-wal"); err == nil {
				size += w.Size()
				if w.ModTime().After(mod) {
					mod = w.ModTime()
				}
			}
			key := "cursor/" + d.Account + "/" + id
			cwd := c.cwdOf(dir)
			if cwd == "" {
				// A sub-agent's chat (its meta has subagentInfo, and there's no meta.json):
				// part of its parent's work, not a session of its own.
				continue
			}
			p := finder.holder(procs, func(f string) bool { return strings.HasPrefix(f, dir+string(filepath.Separator)) }, cwd)
			_, wasAlive := prevAlive[key]
			if mod.Before(since) && p == nil && !wasAlive {
				continue
			}
			s := Session{Agent: "cursor", Account: d.Account, ID: id, Path: path, Cwd: cwd, Size: size, ModTime: mod}
			switch {
			case p != nil:
				nowAlive[key] = path
				s.Alive, s.PID, s.Ancestors = true, p.pid, p.ancestors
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

func (c *CursorSource) procFinder() *procFinder {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finder == nil {
		c.finder = &procFinder{procs: c.Procs, cwd: c.Cwd, openFiles: c.OpenFiles, ttl: c.ProcTTL, isAgentArgv: isCursorProc,
			isServer: func(argv []string) bool {
				// Syre's own cursor chats (cursor-agent [--force] acp), and the
				// worker-server a chat leaves running in its cwd after it exits (it holds
				// no chat store): neither is matched to a chat by cwd.
				for _, a := range argv[min(1, len(argv)):] {
					if a == "acp" || a == "worker-server" {
						return true
					}
				}
				return false
			}}
	}
	return c.finder
}

// isCursorProc reports a cursor-agent process: the executable itself, or the JavaScript
// runtime its launcher execs with argv[0] set to its own path (and versions/<v>/index.js).
// The Cursor desktop app ("Cursor") is not one.
func isCursorProc(name string, argv func() []string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(filepath.ToSlash(name))), ".exe")
	if base == "cursor-agent" {
		return true
	}
	if base != "node" && !strings.HasPrefix(base, "node") {
		return false
	}
	a := argv()
	for _, s := range a[:min(2, len(a))] {
		if strings.Contains(filepath.ToSlash(strings.ToLower(s)), "cursor-agent") {
			return true
		}
	}
	return false
}

// cwdOf reads the chat's cwd from meta.json (cached once found).
func (c *CursorSource) cwdOf(dir string) string {
	c.mu.Lock()
	cwd, ok := c.cwds[dir]
	c.mu.Unlock()
	if ok {
		return cwd
	}
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || len(b) > 64<<10 {
		return ""
	}
	var m struct {
		Cwd string `json:"cwd"`
	}
	if json.Unmarshal(b, &m) != nil || m.Cwd == "" {
		return ""
	}
	c.mu.Lock()
	if c.cwds == nil || len(c.cwds) > 4096 {
		c.cwds = map[string]string{}
	}
	c.cwds[dir] = m.Cwd
	c.mu.Unlock()
	return m.Cwd
}

// Read implements Source. The offset is the number of the conversation's messages
// already turned into events.
func (c *CursorSource) Read(ctx context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	conv, err := readCursorStore(ctx, s.Path, int(offset), cursorReadMax)
	if err != nil {
		return nil, offset, err
	}
	if conv.total <= int(offset) {
		// Nothing new, or cursor-agent rewrote the history shorter (a summary): keep
		// going from its end.
		return nil, int64(conv.total), nil
	}
	title := ""
	c.mu.Lock()
	if conv.title != "" && conv.title != "New Agent" && c.titles[s.Key()] != conv.title {
		if c.titles == nil || len(c.titles) > 4096 {
			c.titles = map[string]string{}
		}
		title, c.titles[s.Key()] = conv.title, conv.title
	}
	c.mu.Unlock()
	evs := CursorEvents(s.ID, title, conv.messages, s.ModTime)
	return evs, offset + int64(len(conv.ids)), nil
}

// cursorConversation is what one read of a chat store found.
type cursorConversation struct {
	title    string
	total    int      // messages in the conversation
	ids      []string // the ones read (from the offset, at most the read limit)
	messages []cursorMessage
}

type cursorMessage struct {
	BlobID  string
	ID      string         `json:"id"`
	Role    string         `json:"role"`
	Content jsontext.Value `json:"content"`
}

// cursorStoreDSN opens path read-only (a WAL reader never blocks cursor-agent's writer),
// waiting briefly when it holds a lock.
func cursorStoreDSN(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/Users/... → file:///C:/Users/...
	}
	return (&url.URL{Scheme: "file", Path: p}).String() + "?mode=ro&_pragma=busy_timeout(2000)&_pragma=query_only(1)"
}

func readCursorStore(ctx context.Context, path string, offset, limit int) (cursorConversation, error) {
	var conv cursorConversation
	db, err := sql.Open("sqlite", cursorStoreDSN(path))
	if err != nil {
		return conv, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var hexMeta string
	if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = '0'`).Scan(&hexMeta); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return conv, nil // a chat with no conversation yet
		}
		return conv, err
	}
	raw, err := hex.DecodeString(strings.TrimSpace(hexMeta))
	if err != nil {
		return conv, err
	}
	var meta struct {
		Name string `json:"name"`
		Root string `json:"latestRootBlobId"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return conv, err
	}
	conv.title = meta.Name
	if meta.Root == "" {
		return conv, nil
	}
	var root []byte
	if err := db.QueryRowContext(ctx, `SELECT data FROM blobs WHERE id = ?`, meta.Root).Scan(&root); err != nil {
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
			args[j] = id
		}
		rows, err := db.QueryContext(ctx, `SELECT id, data FROM blobs WHERE id IN (?`+strings.Repeat(",?", len(part)-1)+`)`, args...)
		if err != nil {
			return conv, err
		}
		for rows.Next() {
			var id string
			var data []byte
			if rows.Scan(&id, &data) == nil {
				blobs[id] = data
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return conv, err
		}
	}
	for _, id := range conv.ids {
		var m cursorMessage
		if json.Unmarshal(blobs[id], &m) != nil || m.Role == "" {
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

// CursorEvents turns a chat's messages (in order) into normalized events:
//
//   - a user message with a <user_query>: user_message (the query), status working; other
//     user messages (rules, environment, reminders) and system ones are skipped;
//   - assistant text: message; tool-call parts: tool_call running; a step without tool
//     calls ends the turn (turn_end, status idle);
//   - tool-result parts: tool_call completed (failed when marked an error).
//
// Messages carry no times: events of a turn take its prompt's <timestamp>, and those
// after the batch's last prompt take mod (the store's last write). A non-empty title
// (cursor-agent named the chat) comes first.
func CursorEvents(sessionID, title string, msgs []cursorMessage, mod time.Time) []protocol.AgentChatEvent {
	var out []protocol.AgentChatEvent
	last := -1
	for i, m := range msgs {
		if m.Role == "user" && cursorQueryRe.Match(m.Content) {
			last = i
		}
	}
	at := mod
	status := ""
	tools := map[string]*protocol.AgentToolCall{}
	add := func(ev protocol.AgentChatEvent) {
		ev.At, ev.AgentSessionID = at, sessionID
		if ev.Kind == protocol.EventStatus {
			if ev.Status == status {
				return
			}
			status = ev.Status
		}
		out = append(out, ev)
	}
	set := func(s string) { add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s}) }
	if title != "" {
		add(protocol.AgentChatEvent{Kind: protocol.EventTitle, Text: chat.Truncate(title, 200)})
	}
	for i, m := range msgs {
		var parts []cursorPart
		var text string
		if json.Unmarshal(m.Content, &text) != nil {
			_ = json.Unmarshal(m.Content, &parts)
		} else {
			parts = []cursorPart{{Type: "text", Text: text}}
		}
		switch m.Role {
		case "user":
			var all strings.Builder
			for _, p := range parts {
				if p.Type == "text" {
					all.WriteString(p.Text)
				}
			}
			q := cursorQueryRe.FindStringSubmatch(all.String())
			if q == nil {
				continue
			}
			at = mod
			if i != last {
				if ts := cursorTimestampRe.FindStringSubmatch(all.String()); ts != nil {
					if t := cursorTimestamp(ts[1]); !t.IsZero() {
						at = t
					}
				}
			}
			if prompt := strings.TrimSpace(q[1]); prompt != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: m.BlobID, Text: redactCut(prompt, claudePromptMax)})
				set(protocol.ChatStatusWorking)
			}
		case "assistant":
			calls := 0
			var b strings.Builder
			for _, p := range parts {
				switch p.Type {
				case "text":
					b.WriteString(p.Text)
				case "tool-call":
					calls++
					tc := cursorToolCall(p.ToolCallID, p.ToolName, p.Args)
					tools[p.ToolCallID] = tc
					cp := *tc
					set(protocol.ChatStatusWorking)
					add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp})
				}
			}
			if t := strings.TrimSpace(b.String()); t != "" {
				set(protocol.ChatStatusWorking)
				add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: cmpOr(m.ID, m.BlobID), Text: redactCut(t, claudeMessageMax)})
			}
			// A batch that continues a turn starts with no status: its final step still
			// ends the turn.
			if calls == 0 && status != protocol.ChatStatusIdle {
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "end_turn"})
				set(protocol.ChatStatusIdle)
			}
		case "tool":
			for _, p := range parts {
				if p.Type != "tool-result" {
					continue
				}
				tc := tools[p.ToolCallID]
				if tc == nil {
					tc = cursorToolCall(p.ToolCallID, p.ToolName, nil)
				}
				delete(tools, p.ToolCallID)
				done := *tc
				done.Status = "completed"
				if p.IsError {
					done.Status = "failed"
				}
				var res string
				if json.Unmarshal(p.Result, &res) != nil {
					res = string(p.Result)
				}
				done.Output = chat.Redact(chat.Truncate(res, 4000))
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &done})
			}
		}
	}
	return out
}

// cursorToolCall describes a cursor-agent tool call from its name and arguments.
func cursorToolCall(id, name string, args jsontext.Value) *protocol.AgentToolCall {
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: "running", Kind: "other", Title: name,
		Input: chat.Redact(chat.Truncate(string(args), 4000))}
	var a struct {
		Command    string `json:"command"`
		Path       string `json:"path"`
		FilePath   string `json:"file_path"`
		TargetFile string `json:"target_file"`
		Pattern    string `json:"pattern"`
		Glob       string `json:"glob_pattern"`
		URL        string `json:"url"`
	}
	_ = json.Unmarshal(args, &a)
	path := cmpOr(a.Path, cmpOr(a.FilePath, a.TargetFile))
	switch strings.ToLower(name) {
	case "shell", "bash", "run_terminal_cmd":
		tc.Kind = "execute"
		if a.Command != "" {
			tc.Title = "Run: " + chat.Redact(chat.Truncate(a.Command, 200))
		}
	case "edit", "write", "strreplace", "str_replace", "multiedit", "edit_file", "search_replace", "delete", "delete_file", "applypatch", "apply_patch":
		tc.Kind = "edit"
		if path != "" {
			tc.Paths = []string{path}
			tc.Title = "Edit: " + path
		}
	case "read", "read_file":
		tc.Kind = "read"
		if path != "" {
			tc.Paths = []string{path}
			tc.Title = "Read: " + path
		}
	case "grep", "glob", "codebase_search", "file_search", "list_dir", "ls":
		tc.Kind = "search"
		if q := cmpOr(a.Pattern, a.Glob); q != "" {
			tc.Title = name + ": " + chat.Truncate(q, 120)
		}
	case "websearch", "web_search", "webfetch", "fetch":
		tc.Kind = "fetch"
		if a.URL != "" {
			tc.Title = "Fetch: " + chat.Truncate(a.URL, 200)
		}
	}
	return tc
}
