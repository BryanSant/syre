package observe

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// AgyDir is one agy account's data dir (~/.gemini/antigravity-cli). Account names it;
// "" for the default account.
type AgyDir struct {
	Account string
	Dir     string
}

// AgySource observes agy (Google Antigravity CLI) conversations (SYR-EE2KX). agy keeps
// each one in <dir>/conversations/<conversation id>.db, SQLite (WAL), written as the
// conversation goes (checked on agy 1.5.19):
//
//   - trajectory_metadata_blob: protobuf; field 7 the workspace as a file URI;
//   - steps(idx, step_type, status, step_payload, error_details, ...), one row per step,
//     updated in place as it runs. status: 2 running (a tool), 8 generating (the model),
//     3 done, 6 cancelled, 7 failed (error_details field 2 the message);
//   - step_payload is protobuf: 5.1 created (seconds, nanos), 5.9 token counts (2 in,
//     3 out); then by step_type:
//     14 user input (19.2 the prompt);
//     15 model response (20.1 its text, 20.3 a thinking summary, 20.7 the tool calls
//     it asks for); one with no tool calls ends the turn;
//     132 a tool call (5.4: 1 id, 2 name, 3 JSON args; 140.1 key/value args with
//     toolSummary, 140.2.1 the result);
//     101 reminders agy injects, 17 engine errors it retries, 23 unknown: skipped;
//   - gen_metadata: per model call, naming the model ("gemini-4-neon").
//
// Chats Syre runs itself (`agy acp`) are stored here too, under their ACP session id:
// the registry's managed set leaves them out. The agy process holding the database open
// (or the only one in its cwd) marks a conversation alive.
type AgySource struct {
	Dirs      func() []AgyDir
	Procs     CodexProcs
	Cwd       func(pid int) string
	OpenFiles func(pid int) []string
	// ProcTTL overrides procTableTTL (negative: every time).
	ProcTTL time.Duration

	mu     sync.Mutex
	alive  map[string]string // conversations alive at the last discovery → .db
	cwds   map[string]string // .db → cwd
	finder *procFinder
}

// agyReadMax caps the steps one Read turns into events.
const agyReadMax = 500

// Agent implements Source.
func (a *AgySource) Agent() string { return "agy" }

// Discover implements Source. A conversation's change time is the later of its
// database's and its WAL's; its size is their sum.
func (a *AgySource) Discover(ctx context.Context, since time.Time) ([]Session, error) {
	if a.Dirs == nil {
		return nil, nil
	}
	a.mu.Lock()
	prevAlive := a.alive
	a.mu.Unlock()
	finder := a.procFinder()
	procs := finder.running()
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range a.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		files, _ := filepath.Glob(filepath.Join(d.Dir, "conversations", "*.db"))
		for _, path := range files {
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			mod, size := info.ModTime(), info.Size()
			// An empty WAL holds no writes (a reader can leave one behind): only one with
			// data counts as a change.
			if w, err := os.Stat(path + "-wal"); err == nil && w.Size() > 0 {
				size += w.Size()
				if w.ModTime().After(mod) {
					mod = w.ModTime()
				}
			}
			id := strings.TrimSuffix(filepath.Base(path), ".db")
			key := "agy/" + d.Account + "/" + id
			_, wasAlive := prevAlive[key]
			var cwd string
			if !mod.Before(since) || wasAlive || len(procs) > 0 {
				cwd = a.cwdOf(ctx, path)
			}
			p := finder.holder(procs, func(f string) bool { return strings.HasPrefix(f, path) }, cwd)
			if mod.Before(since) && p == nil && !wasAlive {
				continue
			}
			s := Session{Agent: "agy", Account: d.Account, ID: id, Path: path, Cwd: cwd, Size: size, ModTime: mod}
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
	a.mu.Lock()
	a.alive = nowAlive
	a.mu.Unlock()
	return out, nil
}

func (a *AgySource) procFinder() *procFinder {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finder == nil {
		a.finder = &procFinder{procs: a.Procs, cwd: a.Cwd, openFiles: a.OpenFiles, ttl: a.ProcTTL, isAgent: isAgyName,
			isServer: func(argv []string) bool {
				// Syre's own agy chats: agy acp [--dangerously-skip-permissions].
				return len(argv) > 1 && argv[1] == "acp"
			}}
	}
	return a.finder
}

// isAgyName reports an agy executable.
func isAgyName(name string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(filepath.ToSlash(name))), ".exe") == "agy"
}

// cwdOf reads the conversation's workspace (trajectory_metadata_blob field 7, a file
// URI), cached once found.
func (a *AgySource) cwdOf(ctx context.Context, path string) string {
	a.mu.Lock()
	cwd, ok := a.cwds[path]
	a.mu.Unlock()
	if ok {
		return cwd
	}
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return ""
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var blob []byte
	if db.QueryRowContext(ctx, `SELECT data FROM trajectory_metadata_blob LIMIT 1`).Scan(&blob) != nil {
		return ""
	}
	cwd = fileURIPath(pbString(blob, 7))
	if cwd == "" {
		cwd = fileURIPath(pbString(blob, 1, 1))
	}
	if cwd == "" {
		return ""
	}
	a.mu.Lock()
	if a.cwds == nil || len(a.cwds) > 4096 {
		a.cwds = map[string]string{}
	}
	a.cwds[path] = cwd
	a.mu.Unlock()
	return cwd
}

// fileURIPath is a file:// URI's local path ("" for anything else).
func fileURIPath(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return ""
	}
	p := u.Path
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:] // /C:/Users/... on Windows
	}
	return filepath.FromSlash(p)
}

// agyStep is one row of a conversation's steps table.
type agyStep struct {
	Idx     int64
	Type    int
	Status  int
	Payload []byte
	Error   []byte
}

// agy step statuses.
const (
	agyRunning    = 2
	agyDone       = 3
	agyCancelled  = 6
	agyFailed     = 7
	agyGenerating = 8
)

func agyFinished(status int) bool {
	return status == agyDone || status == agyCancelled || status == agyFailed
}

// Read implements Source. The offset is the idx of the first step not yet finished
// when last read: finished steps never change, so they are read once; an unfinished
// one is reported as in progress and read again until it finishes.
func (a *AgySource) Read(ctx context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	db, err := openReadOnlySQLite(s.Path)
	if err != nil {
		return nil, offset, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT idx, step_type, status, step_payload, error_details FROM steps WHERE idx >= ? ORDER BY idx LIMIT ?`, offset, agyReadMax)
	if err != nil {
		return nil, offset, err
	}
	var steps []agyStep
	for rows.Next() {
		var st agyStep
		if rows.Scan(&st.Idx, &st.Type, &st.Status, &st.Payload, &st.Error) == nil {
			steps = append(steps, st)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, offset, err
	}
	model := ""
	var gen []byte
	if db.QueryRowContext(ctx, `SELECT data FROM gen_metadata ORDER BY idx DESC LIMIT 1`).Scan(&gen) == nil {
		model = agyModel(gen)
	}
	evs, next := AgyEvents(s.ID, steps, offset)
	for i := range evs {
		if evs[i].Model == "" {
			evs[i].Model = model
		}
	}
	return evs, next, nil
}

// agyModel finds the model name in a gen_metadata record: the first string field (at
// any depth) that names one.
func agyModel(b []byte) string {
	var found string
	var walk func(b []byte, depth int)
	walk = func(b []byte, depth int) {
		pbEach(b, func(_ uint64, v pbValue) {
			if found != "" || !v.isLen {
				return
			}
			s := string(v.Bytes)
			for _, p := range []string{"gemini-", "claude-", "gpt-"} {
				if strings.HasPrefix(s, p) && len(s) < 80 && !strings.ContainsAny(s, " \n/") {
					found = s
					return
				}
			}
			if depth < 4 {
				walk(v.Bytes, depth+1)
			}
		})
	}
	walk(b, 0)
	return found
}

// AgyEvents turns steps (in idx order, from offset) into normalized events and returns
// the offset to read from next: past the last step of the finished prefix.
//
//   - 14 user input: user_message, status working;
//   - 15 model response: its text as a message; one asking for no tool calls ends the
//     turn (turn_end, status idle), cancelled ends it cancelled; still generating:
//     status working;
//   - 132 tool call: tool_call running, then completed (with the result), failed (with
//     the error) or cancelled;
//   - everything else is skipped.
//
// Reading stops at the first unfinished step: the steps after it are read once it
// finishes, so nothing is reported twice.
func AgyEvents(sessionID string, steps []agyStep, offset int64) ([]protocol.AgentChatEvent, int64) {
	var out []protocol.AgentChatEvent
	status := ""
	next := offset
	add := func(ev protocol.AgentChatEvent, at time.Time) {
		ev.At, ev.AgentSessionID = at, sessionID
		if ev.Kind == protocol.EventStatus {
			if ev.Status == status {
				return
			}
			status = ev.Status
		}
		out = append(out, ev)
	}
	for _, st := range steps {
		at := agyStepTime(st.Payload)
		done := agyFinished(st.Status)
		switch st.Type {
		case 14:
			if !done {
				break
			}
			if prompt := strings.TrimSpace(pbString(st.Payload, 19, 2)); prompt != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: agyStepID(sessionID, st.Idx), Text: redactCut(prompt, claudePromptMax)}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
			}
		case 15:
			if !done {
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
				break
			}
			resp := pbBytes(st.Payload, 20)
			if text := strings.TrimSpace(pbString(resp, 1)); text != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: agyStepID(sessionID, st.Idx), Text: redactCut(text, claudeMessageMax)}, at)
			}
			if u := agyUsage(st.Payload); u != nil {
				add(protocol.AgentChatEvent{Kind: protocol.EventUsage, Usage: u}, at)
			}
			switch {
			case st.Status == agyCancelled:
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "cancelled"}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle}, at)
			case len(pbAll(resp, 7)) == 0:
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "end_turn"}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle}, at)
			}
		case 132:
			tc := agyToolCall(st.Payload)
			switch st.Status {
			case agyDone:
				tc.Status = "completed"
				tc.Output = chat.Redact(chat.Truncate(pbString(st.Payload, 140, 2, 1), 4000))
			case agyFailed:
				tc.Status = "failed"
				tc.Output = chat.Redact(chat.Truncate(pbString(st.Error, 2), 4000))
			case agyCancelled:
				tc.Status = "failed"
				tc.Output = "cancelled"
			default:
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
			}
			add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
		}
		if !done {
			return out, next
		}
		next = st.Idx + 1
	}
	return out, next
}

func agyStepID(sessionID string, idx int64) string {
	return "agy:" + sessionID + ":" + strconv.FormatInt(idx, 10)
}

// agyStepTime is the step's creation time (5.1: seconds, nanos); zero when absent.
func agyStepTime(p []byte) time.Time {
	ts := pbBytes(p, 5, 1)
	if ts == nil {
		return time.Time{}
	}
	return time.Unix(int64(pbInt(ts, 1)), int64(pbInt(ts, 2))).UTC()
}

// agyUsage is the step's token counts (5.9: 2 input, 3 output), nil when absent.
func agyUsage(p []byte) *protocol.AgentTokenUsage {
	u := pbBytes(p, 5, 9)
	in, out := pbInt(u, 2), pbInt(u, 3)
	if in == 0 && out == 0 {
		return nil
	}
	return &protocol.AgentTokenUsage{InputTokens: int64(in), OutputTokens: int64(out)}
}

// agyToolCall describes a type-132 step's tool call (status running).
func agyToolCall(p []byte) *protocol.AgentToolCall {
	call := pbBytes(p, 5, 4)
	id, name, args := pbString(call, 1), pbString(call, 2), pbBytes(call, 3)
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: "running", Kind: "other", Title: name,
		Input: chat.Redact(chat.Truncate(string(args), 4000))}
	var a struct {
		CommandLine string `json:"CommandLine"`
		Path        string `json:"Path"`
		Query       string `json:"query"`
		Summary     string `json:"toolSummary"`
	}
	_ = json.Unmarshal(jsontext.Value(args), &a)
	if a.Summary != "" {
		tc.Title = chat.Truncate(a.Summary, 200)
	}
	switch name {
	case "run_command":
		tc.Kind = "execute"
		if a.CommandLine != "" {
			tc.Title = "Run: " + chat.Redact(chat.Truncate(a.CommandLine, 200))
		}
	case "edit_file", "write_file", "replace_file_content", "multi_replace_file_content":
		tc.Kind = "edit"
		if a.Path != "" {
			tc.Paths, tc.Title = []string{a.Path}, "Edit: "+a.Path
		}
	case "read_file", "view_file":
		tc.Kind = "read"
		if a.Path != "" {
			tc.Paths, tc.Title = []string{a.Path}, "Read: "+a.Path
		}
	case "grep_search", "find_by_name", "list_dir", "codebase_search":
		tc.Kind = "search"
	case "search_web", "read_url_content":
		tc.Kind = "fetch"
		if a.Query != "" {
			tc.Title = "Search: " + chat.Truncate(a.Query, 160)
		}
	case "update_steps":
		tc.Kind = "think"
	}
	return tc
}
