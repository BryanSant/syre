package observe

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// OpencodeDir is one opencode data folder (<XDG_DATA_HOME or ~/.local/share>/opencode).
// Account names it; "" for the default account.
type OpencodeDir struct {
	Account string
	Dir     string
}

// OpencodeSource observes opencode sessions, verified against opencode 1.19.6. Every
// session of a data folder is in one SQLite database, <data>/opencode.db (WAL):
//
//   - session: id, parent_id (a sub-agent's session: its parent's job, not a session of
//     its own), directory (the cwd), title ("New session - <time>" until one is
//     generated), model ({"id", "providerID"}), time_updated, time_archived;
//   - message: id, session_id, time_created, data: {role, time: {created, completed},
//     finish ("tool-calls" while the turn goes on, "stop" at its end), error ({name:
//     "MessageAbortedError"} when the user interrupted it), tokens};
//   - part: id, message_id, data: {type: text | reasoning | tool | step-start |
//     step-finish | ...}; a tool part's state is {status: pending | running | completed
//     | error, input, output}. A text part is written empty when it starts and whole
//     when it ends (no deltas).
//
// An interrupt (Esc twice, or Ctrl-C, which quits opencode) completes the assistant
// message with error MessageAbortedError; a command running then completes with "User
// aborted the command" in its output. opencode publishes no live status (its busy/idle
// state lives in the running process only) and every opencode process holds the one
// database open, so status comes from the records and the session a process runs is the
// one last written in its cwd (cwdHolders).
type OpencodeSource struct {
	Dirs  func() []OpencodeDir
	Procs CodexProcs
	Cwd   func(pid int) string
	// ProcTTL overrides procTableTTL (negative: every time).
	ProcTTL time.Duration

	mu      sync.Mutex
	alive   map[string]string // sessions alive at the last discovery → the database
	finder  *procFinder
	reads   map[string]agyReadMark
	replays map[string]*opencodeReplay
}

// opencodeReplay carries a session's read state while reads continue each other: the
// message in progress and what of it was reported.
type opencodeReplay struct {
	next   int64
	status protocol.ChatStatus
	model  string
	// msg is the message in progress (not complete when last read); seen maps its parts to
	// what was reported of each ("running", "completed", "text", "usage").
	msg  string
	seen map[string]string
	// tools are calls reported running and not finished yet.
	tools map[string]*protocol.AgentToolCall
}

// Agent implements Source.
func (o *OpencodeSource) Agent() string { return "opencode" }

// opencodeDB is a data folder's database.
func opencodeDB(dir string) string { return filepath.Join(dir, "opencode.db") }

// opencodeSessionRow is one session row as discovery reads it.
type opencodeSessionRow struct {
	id, cwd, title, model string
	updated               time.Time
}

// Discover implements Source.
func (o *OpencodeSource) Discover(ctx context.Context, since time.Time) ([]Session, error) {
	if o.Dirs == nil {
		return nil, nil
	}
	o.mu.Lock()
	prevAlive := o.alive
	o.mu.Unlock()
	procs := o.procFinder().running()
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range o.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		path := opencodeDB(d.Dir)
		_, size, err := sqliteStamp(path)
		if err != nil {
			continue
		}
		prefix := "opencode/" + d.Account + "/"
		var was []string
		for key := range prevAlive {
			if strings.HasPrefix(key, prefix) {
				was = append(was, strings.TrimPrefix(key, prefix))
			}
		}
		var cwds []string
		for _, p := range procs {
			if !p.server && p.cwd != "" {
				cwds = append(cwds, p.cwd)
			}
		}
		rows, err := opencodeSessions(ctx, path, since, was, cwds)
		if err != nil {
			continue
		}
		weigh := make([]cwdSession, 0, len(rows))
		for _, r := range rows {
			weigh = append(weigh, cwdSession{key: prefix + r.id, cwd: r.cwd, mod: r.updated})
		}
		held := cwdHolders(procs, weigh)
		for _, r := range rows {
			key := prefix + r.id
			h := held[key]
			_, wasAlive := prevAlive[key]
			if r.updated.Before(since) && h == nil && !wasAlive {
				continue
			}
			s := Session{Agent: "opencode", Store: StoreOpencode, Account: d.Account, ID: r.id, Path: path, Cwd: r.cwd, Model: r.model,
				Title: r.title, Size: size, ModTime: r.updated}
			switch {
			case h != nil:
				nowAlive[key] = path
				s.Alive, s.PID, s.Ancestors = true, h.pid, h.ancestors
			case wasAlive:
				s.Status = protocol.ChatStatusDone // its opencode exited, or runs another session now
			}
			out = append(out, s)
		}
	}
	o.mu.Lock()
	o.alive = nowAlive
	o.mu.Unlock()
	return out, nil
}

// opencodeSessions reads the root sessions written since since, those named in ids and
// the latest of each of cwds, each with when it was last written: its row's, its
// messages' or its parts' last update.
func opencodeSessions(ctx context.Context, path string, since time.Time, ids, cwds []string) ([]opencodeSessionRow, error) {
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	const cols = `SELECT id, directory, title, model, time_updated FROM session WHERE parent_id IS NULL AND time_archived IS NULL`
	byID := map[string]*opencodeSessionRow{}
	var order []string
	scan := func(rows *sql.Rows, err error) error {
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r opencodeSessionRow
			var model sql.NullString
			var updated int64
			if rows.Scan(&r.id, &r.cwd, &r.title, &model, &updated) != nil || byID[r.id] != nil {
				continue
			}
			r.updated = time.UnixMilli(updated)
			r.model = opencodeModel(model.String)
			if isOpencodePlaceholderTitle(r.title) {
				r.title = ""
			}
			byID[r.id] = &r
			order = append(order, r.id)
		}
		return rows.Err()
	}
	if err := scan(db.QueryContext(ctx, cols+` AND time_updated >= ?`, since.UnixMilli())); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := scan(db.QueryContext(ctx, cols+` AND id = ?`, id)); err != nil {
			return nil, err
		}
	}
	for _, cwd := range cwds {
		if err := scan(db.QueryContext(ctx, cols+` AND directory = ? ORDER BY time_updated DESC LIMIT 1`, cwd)); err != nil {
			return nil, err
		}
	}
	out := make([]opencodeSessionRow, 0, len(order))
	for _, id := range order {
		r := byID[id]
		for _, q := range []string{`SELECT max(time_updated) FROM message WHERE session_id = ?`, `SELECT max(time_updated) FROM part WHERE session_id = ?`} {
			var t sql.NullInt64
			if db.QueryRowContext(ctx, q, id).Scan(&t) == nil && t.Valid && time.UnixMilli(t.Int64).After(r.updated) {
				r.updated = time.UnixMilli(t.Int64)
			}
		}
		out = append(out, *r)
	}
	return out, nil
}

// opencodeModel is a session's model id from its model column ({"id", "providerID"}).
func opencodeModel(raw string) string {
	var m struct {
		ID string `json:"id"`
	}
	if json.Unmarshal([]byte(raw), &m) != nil {
		return ""
	}
	return m.ID
}

// isOpencodePlaceholderTitle reports the title opencode gives a session until it
// generates one ("New session - 2026-12-08T16:17:06.858Z"; a sub-agent's "Child session
// - ...").
func isOpencodePlaceholderTitle(t string) bool {
	return strings.HasPrefix(t, "New session - ") || strings.HasPrefix(t, "Child session - ")
}

func (o *OpencodeSource) procFinder() *procFinder {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finder == nil {
		o.finder = &procFinder{procs: o.Procs, cwd: o.Cwd, ttl: o.ProcTTL, isAgent: isOpencodeName,
			isServer: func(argv []string) bool {
				// Syre's opencode chats (opencode acp) and other hosts (serve, web).
				for i, a := range argv {
					if a == "--" {
						return false
					}
					if i > 0 && (a == "acp" || a == "serve" || a == "web") {
						return true
					}
				}
				return false
			}}
	}
	return o.finder
}

// isOpencodeName reports an opencode executable (npm's opencode-ai copies it to
// bin/opencode.exe on every OS).
func isOpencodeName(name string) bool {
	n := strings.ToLower(filepath.Base(name))
	return n == "opencode" || n == "opencode.exe"
}

// opencodeReadMax caps the messages one Read turns into events.
const opencodeReadMax = 200

// Read implements Source. The offset counts the session's messages already finished
// when read: a finished message never changes, so it is read once; the one in progress
// is read again until it completes, reporting what is new of it.
func (o *OpencodeSource) Read(ctx context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	key := s.Key()
	o.mu.Lock()
	mark, ok := o.reads[key]
	o.mu.Unlock()
	if ok && mark.mod.Equal(s.ModTime) && mark.size == s.Size && (mark.offset == offset || mark.next == offset) {
		return nil, offset, nil
	}
	msgs, err := readOpencodeMessages(ctx, s.Path, s.ID, offset)
	if err != nil {
		return nil, offset, err
	}
	o.mu.Lock()
	st := o.replays[key]
	if st == nil || st.next != offset {
		st = &opencodeReplay{next: offset, model: s.Model}
		if offset == 0 || o.replays[key] == nil {
			if o.replays == nil || len(o.replays) > 1024 {
				o.replays = map[string]*opencodeReplay{}
			}
			o.replays[key] = st
		}
	}
	o.mu.Unlock()
	evs, next := opencodeEvents(s.ID, msgs, offset, st)
	st.next = next
	o.mu.Lock()
	if o.reads == nil || len(o.reads) > agyCacheMax {
		o.reads = map[string]agyReadMark{}
	}
	if len(msgs) < opencodeReadMax {
		o.reads[key] = agyReadMark{mod: s.ModTime, size: s.Size, offset: offset, next: next}
	} else {
		delete(o.reads, key)
	}
	o.mu.Unlock()
	return evs, next, nil
}

// opencodeMessage is one message row with its parts, in order.
type opencodeMessage struct {
	ID      string
	Created int64
	Data    opencodeMessageData
	Parts   []opencodePart
}

type opencodeMessageData struct {
	Role string `json:"role"`
	Time struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Finish  string `json:"finish"`
	ModelID string `json:"modelID"`
	Error   *struct {
		Name string `json:"name"`
	} `json:"error"`
}

type opencodePart struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Text      string `json:"text"`
	Synthetic bool   `json:"synthetic"`
	Ignored   bool   `json:"ignored"`
	Time      *struct {
		End int64 `json:"end"`
	} `json:"time"`
	Tool   string `json:"tool"`
	CallID string `json:"callID"`
	State  *struct {
		Status string         `json:"status"`
		Input  jsontext.Value `json:"input"`
		Output string         `json:"output"`
		Error  string         `json:"error"`
	} `json:"state"`
	Tokens *struct {
		Input  int64 `json:"input"`
		Output int64 `json:"output"`
		Cache  struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
	Cost float64 `json:"cost"`
}

// readOpencodeMessages reads a session's messages from offset (at most opencodeReadMax),
// each with its parts.
func readOpencodeMessages(ctx context.Context, path, id string, offset int64) ([]opencodeMessage, error) {
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT id, time_created, data FROM message WHERE session_id = ? ORDER BY time_created, id LIMIT ? OFFSET ?`,
		id, opencodeReadMax, offset)
	if err != nil {
		return nil, err
	}
	var msgs []opencodeMessage
	for rows.Next() {
		var m opencodeMessage
		var data []byte
		if rows.Scan(&m.ID, &m.Created, &data) != nil || json.Unmarshal(data, &m.Data) != nil {
			continue
		}
		msgs = append(msgs, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range msgs {
		prows, err := db.QueryContext(ctx, `SELECT id, data FROM part WHERE message_id = ? ORDER BY id`, msgs[i].ID)
		if err != nil {
			return nil, err
		}
		for prows.Next() {
			var pid string
			var data []byte
			var p opencodePart
			if prows.Scan(&pid, &data) != nil || json.Unmarshal(data, &p) != nil {
				continue
			}
			p.ID = pid
			msgs[i].Parts = append(msgs[i].Parts, p)
		}
		prows.Close()
	}
	return msgs, nil
}

// opencodeEvents turns messages (in order, from offset) into normalized events and
// returns the offset to read from next: past the last finished message.
//
//   - a user message: its text, user_message, status working;
//   - an assistant message: its text parts once ended (message), its tool calls (running,
//     then completed or failed), its steps' usage; once complete, finish "tool-calls" goes
//     on, anything else ends the turn (turn_end, cancelled on MessageAbortedError, the
//     calls still open failed), status idle.
func opencodeEvents(sessionID string, msgs []opencodeMessage, offset int64, st *opencodeReplay) ([]protocol.AgentChatEvent, int64) {
	var out []protocol.AgentChatEvent
	if st.tools == nil {
		st.tools = map[string]*protocol.AgentToolCall{}
	}
	add := func(ev protocol.AgentChatEvent, at time.Time) {
		ev.At, ev.AgentSessionID = at, sessionID
		if ev.Model == "" {
			ev.Model = st.model
		}
		if ev.Kind == protocol.EventStatus {
			if ev.Status == st.status {
				return
			}
			st.status = ev.Status
		}
		out = append(out, ev)
	}
	status := func(s protocol.ChatStatus, at time.Time) {
		add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s}, at)
	}
	next := offset
	for i, m := range msgs {
		if st.msg != m.ID {
			st.msg, st.seen = m.ID, map[string]string{}
		}
		at := time.UnixMilli(m.Created)
		last := i == len(msgs)-1
		switch m.Data.Role {
		case "user":
			var texts []string
			for _, p := range m.Parts {
				if p.Type == "text" && !p.Synthetic && !p.Ignored && strings.TrimSpace(p.Text) != "" {
					texts = append(texts, p.Text)
				}
			}
			if len(texts) == 0 && last {
				return out, next // its parts are written just after it: read it again
			}
			if text := strings.TrimSpace(strings.Join(texts, "\n")); text != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: m.ID, Text: redactCut(text, claudePromptMax)}, at)
				status(protocol.ChatStatusWorking, at)
			}
		case "assistant":
			st.model = cmpOr(m.Data.ModelID, st.model)
			done := m.Data.Time.Completed > 0
			if done {
				at = time.UnixMilli(m.Data.Time.Completed)
			}
			opencodeParts(m, done, st, add, status, at)
			if !done {
				status(protocol.ChatStatusWorking, at)
				return out, next
			}
			if m.Data.Error == nil && m.Data.Finish == "tool-calls" {
				break
			}
			reason := protocol.StopEndTurn
			switch {
			case m.Data.Error != nil && m.Data.Error.Name == "MessageAbortedError":
				reason = protocol.StopCancelled
			case m.Data.Error != nil:
				reason = protocol.StopError
			case m.Data.Finish == "length":
				reason = protocol.StopMaxTokens
			}
			failed := reason != protocol.StopEndTurn && reason != protocol.StopMaxTokens
			for _, id := range slices.Sorted(maps.Keys(st.tools)) {
				tc := st.tools[id]
				delete(st.tools, id)
				tc.Status = protocol.ToolCompleted
				if failed {
					tc.Status = protocol.ToolFailed
				}
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
			}
			if st.status != protocol.ChatStatusIdle {
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: reason}, at)
			}
			status(protocol.ChatStatusIdle, at)
		}
		next = offset + int64(i) + 1
	}
	return out, next
}

// opencodeParts reports what is new of an assistant message's parts: ended text, tool
// calls as they start and finish, and each finished step's usage.
func opencodeParts(m opencodeMessage, done bool, st *opencodeReplay, add func(protocol.AgentChatEvent, time.Time),
	status func(protocol.ChatStatus, time.Time), at time.Time) {
	for _, p := range m.Parts {
		switch p.Type {
		case "text":
			ended := done || p.Time != nil && p.Time.End > 0
			if !ended || p.Synthetic || strings.TrimSpace(p.Text) == "" || st.seen[p.ID] != "" {
				continue
			}
			st.seen[p.ID] = "text"
			status(protocol.ChatStatusWorking, at)
			add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: p.ID, Text: redactCut(strings.TrimSpace(p.Text), claudeMessageMax)}, at)
		case "tool":
			if p.State == nil || p.CallID == "" {
				continue
			}
			id := p.CallID
			switch p.State.Status {
			case "pending", "running":
				if st.seen[p.ID] != "" {
					continue
				}
				st.seen[p.ID] = "running"
				status(protocol.ChatStatusWorking, at)
				tc := cliToolCall(id, p.Tool, string(p.State.Input))
				st.tools[id] = tc
				cp := *tc
				tc.FullInput, tc.FullInputTruncated = "", false // once, with the call's start
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp}, at)
			case "completed", "error":
				if st.seen[p.ID] == "completed" {
					continue
				}
				tc := st.tools[id]
				if tc == nil {
					if st.seen[p.ID] != "" {
						continue // reported running in a read that didn't continue this one
					}
					tc = cliToolCall(id, p.Tool, string(p.State.Input))
					cp := *tc
					tc.FullInput, tc.FullInputTruncated = "", false
					add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp}, at)
				}
				st.seen[p.ID] = "completed"
				delete(st.tools, id)
				tc.Status = protocol.ToolCompleted
				out := p.State.Output
				if p.State.Status == "error" {
					tc.Status, out = protocol.ToolFailed, cmpOr(p.State.Error, out)
				}
				tc.Output = redactCut(out, chat.ClaudeOutputMax)
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
			}
		case "step-finish":
			if p.Tokens == nil || st.seen[p.ID] != "" || p.Tokens.Input == 0 && p.Tokens.Output == 0 {
				continue
			}
			st.seen[p.ID] = "usage"
			add(protocol.AgentChatEvent{Kind: protocol.EventUsage, MessageID: m.ID + "/" + p.ID, Usage: &protocol.AgentTokenUsage{
				InputTokens: p.Tokens.Input, OutputTokens: p.Tokens.Output, CacheReadTokens: p.Tokens.Cache.Read,
				CacheCreateTokens: p.Tokens.Cache.Write, CostUSD: p.Cost}}, at)
		}
	}
}
