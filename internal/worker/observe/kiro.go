package observe

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// KiroDir is one kiro-cli sessions folder (<KIRO_HOME or ~/.kiro>/sessions/cli). Account
// names it; "" for the default account.
type KiroDir struct {
	Account string
	Dir     string
}

// KiroSource observes kiro-cli sessions in its sessions/cli folder (kiro-cli 3.9.0). No
// kiro turn was ever recorded (no account: kiro-cli asks to log in before any session
// exists, and its ACP session/new fails "Authentication required"), so this reads the
// layout the 3.9.0 binary names, unverified against a real session:
//
//   - <id>.json, the session's metadata: session_id, cwd, created_at, updated_at,
//     session_state (rts_model_state.model_info.model_id, conversation_metadata);
//   - <id>.jsonl, its log, one LogEntryV1 per line, adjacently tagged {version, kind,
//     data}: Prompt {message_id, content}, AssistantMessage {message_id, content: text and
//     toolUse {toolUseId, name, input} items}, ToolResults {message_id, results by
//     toolUseId}, CancelledPrompt (the turn the user interrupted), Compaction, ResetTo and
//     Clear. A content item is {kind, data}.
//
// The 3.9.0 default engine (v3, Kiro's agent server) keeps its sessions elsewhere, in a
// store not seen: those sessions are not observed. kiro publishes no live status here,
// so status comes from the records, and the session a kiro-cli process runs is the one
// last written in its cwd (cwdHolders).
type KiroSource struct {
	Dirs  func() []KiroDir
	Procs CodexProcs
	Cwd   func(pid int) string
	// ProcTTL overrides procTableTTL (negative: every time).
	ProcTTL time.Duration

	mu      sync.Mutex
	meta    map[string]kiroMeta // metadata file → its cwd and model, by mtime
	alive   map[string]string   // sessions alive at the last discovery → log file
	finder  *procFinder
	replays map[string]*kiroReplay
}

type kiroMeta struct {
	mod        time.Time
	cwd, model string
}

type kiroReplay struct {
	next   int64
	status protocol.ChatStatus
	model  string
	tools  map[string]*protocol.AgentToolCall
}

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
	procs := k.procFinder().running()
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range k.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		logs, _ := filepath.Glob(filepath.Join(d.Dir, "*.jsonl"))
		var sessions []Session
		var weigh []cwdSession
		for _, path := range logs {
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
			m := k.metaOf(strings.TrimSuffix(path, ".jsonl") + ".json")
			s := Session{Agent: "kiro", Account: d.Account, ID: id, Path: path, Cwd: m.cwd, Model: m.model,
				Size: info.Size(), ModTime: info.ModTime()}
			sessions = append(sessions, s)
			weigh = append(weigh, cwdSession{key: s.Key(), cwd: m.cwd, mod: info.ModTime()})
		}
		held := cwdHolders(procs, weigh)
		for _, s := range sessions {
			key := s.Key()
			h := held[key]
			_, wasAlive := prevAlive[key]
			if s.ModTime.Before(since) && h == nil && !wasAlive {
				continue
			}
			switch {
			case h != nil:
				nowAlive[key] = s.Path
				s.Alive, s.PID, s.Ancestors = true, h.pid, h.ancestors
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

// metaOf reads a session's metadata file (again when it changed).
func (k *KiroSource) metaOf(path string) kiroMeta {
	info, err := os.Stat(path)
	if err != nil {
		return kiroMeta{}
	}
	k.mu.Lock()
	m, ok := k.meta[path]
	k.mu.Unlock()
	if ok && m.mod.Equal(info.ModTime()) {
		return m
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return kiroMeta{}
	}
	var f struct {
		Cwd          string `json:"cwd"`
		SessionState struct {
			RTSModelState struct {
				ModelInfo struct {
					ModelID string `json:"model_id"`
				} `json:"model_info"`
			} `json:"rts_model_state"`
		} `json:"session_state"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return kiroMeta{}
	}
	m = kiroMeta{mod: info.ModTime(), cwd: f.Cwd, model: f.SessionState.RTSModelState.ModelInfo.ModelID}
	k.mu.Lock()
	if k.meta == nil || len(k.meta) > 4096 {
		k.meta = map[string]kiroMeta{}
	}
	k.meta[path] = m
	k.mu.Unlock()
	return m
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
	st := k.replays[s.Path]
	if st == nil || st.next != offset {
		st = &kiroReplay{next: offset, model: s.Model}
		if offset == 0 || k.replays[s.Path] == nil {
			if k.replays == nil || len(k.replays) > 1024 {
				k.replays = map[string]*kiroReplay{}
			}
			k.replays[s.Path] = st
		}
	}
	k.mu.Unlock()
	at := s.ModTime
	evs := kiroEvents(s.ID, chunk, st, at)
	st.next = next
	return evs, next, nil
}

// kiroEntry is one log line (LogEntryV1).
type kiroEntry struct {
	Kind string `json:"kind"`
	Data struct {
		MessageID string                    `json:"message_id"`
		Content   []kiroItem                `json:"content"`
		Results   map[string]jsontext.Value `json:"results"`
		Meta      *struct {
			Timestamp int64 `json:"timestamp"`
		} `json:"meta"`
	} `json:"data"`
}

// kiroItem is one content item ({kind, data}): text, or a toolUse.
type kiroItem struct {
	Kind string         `json:"kind"`
	Data jsontext.Value `json:"data"`
}

// KiroEvents turns log lines into normalized events (a fresh read state; see kiroEvents).
func KiroEvents(sessionID string, lines []byte, at time.Time) []protocol.AgentChatEvent {
	return kiroEvents(sessionID, lines, &kiroReplay{}, at)
}

// kiroEvents turns log lines into normalized events:
//
//   - Prompt: user_message, status working;
//   - AssistantMessage: its text (message) and tool calls (running); one with no tool
//     call ends the turn (turn_end, status idle);
//   - ToolResults: the calls it answers completed (failed when a result says so);
//   - CancelledPrompt: the calls still open failed, turn_end cancelled, status idle.
//
// Events carry the entry's timestamp when it has one, else at (the log's mtime).
func kiroEvents(sessionID string, lines []byte, st *kiroReplay, at time.Time) []protocol.AgentChatEvent {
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
	endTurn := func(reason protocol.StopReason, at time.Time) {
		for _, id := range slices.Sorted(maps.Keys(st.tools)) {
			tc := st.tools[id]
			delete(st.tools, id)
			tc.Status = protocol.ToolFailed
			add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
		}
		if st.status != protocol.ChatStatusIdle {
			add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: reason}, at)
		}
		status(protocol.ChatStatusIdle, at)
	}
	for line := range bytes.Lines(lines) {
		var r kiroEntry
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		when := at
		if r.Data.Meta != nil && r.Data.Meta.Timestamp > 0 {
			when = time.Unix(r.Data.Meta.Timestamp, 0)
		}
		switch r.Kind {
		case "Prompt":
			if text := kiroText(r.Data.Content); text != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: r.Data.MessageID, Text: redactCut(text, claudePromptMax)}, when)
				status(protocol.ChatStatusWorking, when)
			}
		case "AssistantMessage":
			if text := kiroText(r.Data.Content); text != "" {
				status(protocol.ChatStatusWorking, when)
				add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: r.Data.MessageID, Text: redactCut(text, claudeMessageMax)}, when)
			}
			calls := 0
			for _, it := range r.Data.Content {
				if it.Kind != "toolUse" {
					continue
				}
				var u struct {
					ToolUseID string         `json:"toolUseId"`
					Name      string         `json:"name"`
					Input     jsontext.Value `json:"input"`
				}
				if json.Unmarshal(it.Data, &u) != nil || u.ToolUseID == "" || u.Name == "" {
					continue
				}
				calls++
				status(protocol.ChatStatusWorking, when)
				tc := cliToolCall(u.ToolUseID, u.Name, string(u.Input))
				st.tools[u.ToolUseID] = tc
				cp := *tc
				tc.FullInput, tc.FullInputTruncated = "", false // once, with the call's start
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp}, when)
			}
			if calls == 0 {
				endTurn(protocol.StopEndTurn, when)
			}
		case "ToolResults":
			for _, id := range slices.Sorted(maps.Keys(r.Data.Results)) {
				tc := st.tools[id]
				if tc == nil {
					continue
				}
				delete(st.tools, id)
				res := string(r.Data.Results[id])
				tc.Status = protocol.ToolCompleted
				if strings.Contains(res, `"status":"error"`) || strings.Contains(res, `"isError":true`) {
					tc.Status = protocol.ToolFailed
				}
				tc.Output = redactCut(kiroResultText(r.Data.Results[id]), chat.ClaudeOutputMax)
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, when)
			}
		case "CancelledPrompt":
			endTurn(protocol.StopCancelled, when)
		}
	}
	return out
}

// kiroText joins the text items of a content list.
func kiroText(items []kiroItem) string {
	var parts []string
	for _, it := range items {
		if it.Kind != "text" {
			continue
		}
		var s string
		if json.Unmarshal(it.Data, &s) == nil && strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// kiroResultText is a tool result's text: its output, or its content's text items.
func kiroResultText(raw jsontext.Value) string {
	var r struct {
		Output  jsontext.Value `json:"output"`
		Content []kiroItem     `json:"content"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	if t := kiroText(r.Content); t != "" {
		return t
	}
	var s string
	if json.Unmarshal(r.Output, &s) == nil {
		return s
	}
	if len(r.Output) > 0 && string(r.Output) != "null" {
		return string(r.Output)
	}
	return ""
}
