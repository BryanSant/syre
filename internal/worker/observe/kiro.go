package observe

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// KiroDir is one kiro-cli home (<KIRO_HOME or ~/.kiro>). Account names it; "" for the
// default account.
type KiroDir struct {
	Account string
	Dir     string
}

// KiroSource observes kiro-cli sessions run by its default engine (v3, Kiro's agent
// server: kiro-cli starts a bun TUI, which starts a node agent server). Recorded from
// kiro-cli 3.9.0 on Fedora (2026-12-08), the store under the home is:
//
//   - sessions/<workspace hash>/sess_<uuid>/session.json: id, title, workspacePaths (the
//     cwd), modelId and status, "in_progress" while a turn runs and "idle" once it ended
//     (an interrupt included, within a tenth of a second): the session's live status;
//   - sessions/<workspace hash>/sess_<uuid>/messages.jsonl: its records, one per line,
//     {id, timestamp, payload: {type, ...}}: user (the prompt), turn_start, assistant
//     (operationType Say: the reply; Reasoning: "..." with a signature), tool_call
//     {toolCallId, toolName, args}, tool_result {toolCallId, success, status, content},
//     usage_summary, session_event, session_metadata, and turn_end {stopReason end_turn or
//     cancelled}: every interrupt (Esc or Ctrl-C, while thinking, mid-reply or mid-tool)
//     ends its turn cancelled;
//   - session-leases/sess_<uuid>.lease: {pid, parentPid, ...}, the agent server running
//     the session, there while it runs and deleted when kiro-cli exits.
//
// sessions/cli/ holds only the TUI's prompt history (sess_<uuid>.history). A session is
// alive while its lease names a running process under a kiro-cli; its process is that
// kiro-cli.
type KiroSource struct {
	Dirs  func() []KiroDir
	Procs CodexProcs
	Cwd   func(pid int) string
	// ProcTTL overrides procTableTTL (negative: every time).
	ProcTTL time.Duration

	mu      sync.Mutex
	alive   map[string]string // sessions alive at the last discovery → messages file
	finder  *procFinder
	replays *lru[string, *kiroReplay]
}

// kiroSession is a session.json.
type kiroSession struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	WorkspacePaths []string `json:"workspacePaths"`
	ModelID        string   `json:"modelId"`
	Status         string   `json:"status"`
}

// kiroLease is a session-leases/<id>.lease.
type kiroLease struct {
	PID int `json:"pid"`
}

type kiroReplay struct {
	next   int64
	status protocol.ChatStatus
	model  string
	tools  map[string]*protocol.AgentToolCall
}

const (
	kiroSessionFile  = "session.json"
	kiroMessagesFile = "messages.jsonl"
)

// Agent implements Source.
func (k *KiroSource) Agent() string { return "kiro" }

// Discover implements Source.
func (k *KiroSource) Discover(_ context.Context, since time.Time) ([]Session, error) {
	if k.Dirs == nil {
		return nil, nil
	}
	k.mu.Lock()
	prevAlive := k.alive
	k.mu.Unlock()
	finder := k.procFinder()
	var table map[int]shells.Proc // read once, when a lease needs it
	procTable := func() map[int]shells.Proc {
		if table == nil && k.Procs != nil {
			table = map[int]shells.Proc{}
			if snap, err := k.Procs.Snapshot(); err == nil {
				for _, p := range snap {
					table[p.PID] = p
				}
			}
		}
		return table
	}
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range k.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		logs, _ := filepath.Glob(filepath.Join(d.Dir, "sessions", "*", "sess_*", kiroMessagesFile))
		for _, path := range logs {
			dir := filepath.Dir(path)
			id := filepath.Base(dir)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			size, mod := info.Size(), info.ModTime()
			var meta kiroSession
			if fi, err := os.Stat(filepath.Join(dir, kiroSessionFile)); err == nil {
				if fi.ModTime().After(mod) {
					mod = fi.ModTime() // a status change rewrites session.json alone
				}
				if raw, err := os.ReadFile(filepath.Join(dir, kiroSessionFile)); err == nil {
					_ = unmarshal(raw, &meta)
				}
			}
			key := "kiro/" + d.Account + "/" + id
			var p *agentProc
			if lease, ok := readKiroLease(filepath.Join(d.Dir, "session-leases", id+".lease")); ok {
				p = kiroLeaseHolder(finder.running(), procTable(), lease.PID)
			}
			_, wasAlive := prevAlive[key]
			if mod.Before(since) && p == nil && !wasAlive {
				continue
			}
			s := Session{Agent: "kiro", Account: d.Account, ID: id, Path: path, Model: meta.ModelID,
				Title: textutil.EllipsizeBytes(meta.Title, 200), Size: size, ModTime: mod, Store: StoreKiro}
			if len(meta.WorkspacePaths) > 0 {
				s.Cwd = meta.WorkspacePaths[0]
			}
			switch {
			case p != nil:
				nowAlive[key] = path
				s.Alive, s.PID, s.Ancestors = true, p.pid, p.ancestors
				s.Status = kiroLiveStatus(meta.Status)
			case wasAlive:
				s.Status = protocol.ChatStatusDone
			}
			out = append(out, s)
		}
	}
	k.mu.Lock()
	k.alive = nowAlive
	k.mu.Unlock()
	return out, nil
}

// kiroLiveStatus maps session.json's status to a chat status: "" (the records decide)
// for one not seen.
func kiroLiveStatus(s string) protocol.ChatStatus {
	switch s {
	case "in_progress":
		return protocol.ChatStatusWorking
	case "idle":
		return protocol.ChatStatusIdle
	}
	return ""
}

func readKiroLease(path string) (kiroLease, bool) {
	var l kiroLease
	raw, err := os.ReadFile(path)
	if err != nil || unmarshal(raw, &l) != nil || l.PID <= 0 {
		return l, false
	}
	return l, true
}

// kiroLeaseHolder is the kiro-cli a lease's process runs under (the lease names kiro's
// agent server, two levels down), when it runs; nil otherwise. A lease left behind by a
// crash names a pid that is gone, or no longer under a kiro-cli.
func kiroLeaseHolder(procs []agentProc, table map[int]shells.Proc, pid int) *agentProc {
	for _, c := range append([]int{pid}, ancestors(table, pid)...) {
		for i := range procs {
			if procs[i].pid == c {
				return &procs[i]
			}
		}
	}
	return nil
}

func (k *KiroSource) procFinder() *procFinder {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.finder == nil {
		k.finder = &procFinder{procs: k.Procs, cwd: k.Cwd, ttl: k.ProcTTL, isAgent: isKiroName,
			isServer: func(argv []string) bool {
				for i, a := range argv {
					if a == "--" {
						return false
					}
					if i > 0 && a == "acp" { // Syre's kiro chats
						return true
					}
				}
				return false
			}}
	}
	return k.finder
}

// isKiroName reports a kiro-cli executable.
func isKiroName(name string) bool {
	n := strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")
	return n == "kiro-cli"
}

// Read implements Source.
func (k *KiroSource) Read(_ context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	chunk, next, err := readRecords(s.Path, offset, claudeReadMax)
	if err != nil || len(chunk) == 0 {
		return nil, next, err
	}
	k.mu.Lock()
	st := k.replays.value(s.Path)
	if st == nil || st.next != offset {
		st = &kiroReplay{next: offset, model: s.Model}
		if offset == 0 || k.replays.value(s.Path) == nil {
			if k.replays == nil {
				k.replays = newLRU[string, *kiroReplay](1024)
			}
			k.replays.put(s.Path, st)
		}
	}
	k.mu.Unlock()
	evs := kiroEvents(s.ID, chunk, st)
	st.next = next
	return evs, next, nil
}

// kiroRecord is one messages.jsonl line.
type kiroRecord struct {
	Timestamp time.Time `json:"timestamp"`
	Payload   struct {
		Type          string         `json:"type"`
		Content       jsontext.Value `json:"content"`
		OperationType string         `json:"operationType"`
		ToolCallID    string         `json:"toolCallId"`
		ToolName      string         `json:"toolName"`
		Args          jsontext.Value `json:"args"`
		Success       *bool          `json:"success"`
		Status        string         `json:"status"`
		StopReason    string         `json:"stopReason"`
		ExecutionID   string         `json:"executionId"`
	} `json:"payload"`
}

// KiroEvents turns messages.jsonl lines into normalized events (a fresh read state; see
// kiroEvents).
func KiroEvents(sessionID string, lines []byte) []protocol.AgentChatEvent {
	return kiroEvents(sessionID, lines, &kiroReplay{})
}

// kiroEvents turns messages.jsonl lines into normalized events:
//
//   - user: user_message, status working (turn_start: status working);
//   - assistant Say: message (a Reasoning record carries no text);
//   - tool_call: the call running; tool_result: completed, or failed when unsuccessful;
//   - turn_end: the calls still open failed, turn_end with its stop reason, status idle.
func kiroEvents(sessionID string, lines []byte, st *kiroReplay) []protocol.AgentChatEvent {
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
	for line := range bytes.Lines(lines) {
		var r kiroRecord
		if unmarshal(line, &r) != nil {
			continue
		}
		p, at := r.Payload, r.Timestamp
		switch p.Type {
		case "user":
			if text := kiroText(p.Content); text != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: redactCut(text, claudePromptMax)}, at)
				status(protocol.ChatStatusWorking, at)
			}
		case "turn_start":
			status(protocol.ChatStatusWorking, at)
		case "assistant":
			if p.OperationType != "Say" {
				continue
			}
			if text := kiroText(p.Content); text != "" {
				status(protocol.ChatStatusWorking, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: redactCut(text, claudeMessageMax)}, at)
			}
		case "tool_call":
			if p.ToolCallID == "" || p.ToolName == "" {
				continue
			}
			status(protocol.ChatStatusWorking, at)
			tc := cliToolCall(p.ToolCallID, p.ToolName, string(p.Args))
			st.tools[p.ToolCallID] = tc
			cp := *tc
			tc.FullInput, tc.FullInputTruncated = "", false // once, with the call's start
			add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp}, at)
		case "tool_result":
			tc := st.tools[p.ToolCallID]
			if tc == nil {
				continue
			}
			delete(st.tools, p.ToolCallID)
			tc.Status = protocol.ToolCompleted
			if p.Success != nil && !*p.Success || p.Status == "failed" {
				tc.Status = protocol.ToolFailed
			}
			tc.Output = redactCut(kiroText(p.Content), chat.ClaudeOutputMax)
			add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
		case "turn_end":
			for _, id := range slices.Sorted(maps.Keys(st.tools)) {
				tc := st.tools[id]
				delete(st.tools, id)
				tc.Status = protocol.ToolFailed
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
			}
			if st.status != protocol.ChatStatusIdle {
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: chat.StopReasonOf(p.StopReason)}, at)
			}
			status(protocol.ChatStatusIdle, at)
		}
	}
	return out
}

// kiroText is a record's content as text: a string, or the text of a list of
// {type: text, text} items.
func kiroText(raw jsontext.Value) string {
	var s string
	if unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if unmarshal(raw, &items) != nil {
		return ""
	}
	var parts []string
	for _, it := range items {
		if it.Type == "text" && strings.TrimSpace(it.Text) != "" {
			parts = append(parts, it.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
