package observe

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// PiDir is one pi sessions folder (<agent dir>/sessions, or PI_CODING_AGENT_SESSION_DIR).
// Account names it; "" for the default account.
type PiDir struct {
	Account string
	Dir     string
}

// PiSource observes pi sessions, verified against pi 1.8.0. Each session is one file,
// <sessions>/--<cwd>--/<time>_<session id>.jsonl (pi's session-format.md), its entries a
// tree by id/parentId, appended as they happen:
//
//   - the session header ({"type":"session", id, cwd}), model_change (provider, modelId)
//     and thinking_level_change;
//   - message entries: role user (the prompt, and a steer taken into a running turn),
//     assistant (written once its response finished: thinking, text and toolCall blocks,
//     usage, stopReason) and toolResult (toolCallId, isError, content);
//   - compaction, branch_summary, custom and label entries, which change no status.
//
// An assistant message's stopReason ends the turn unless it is "toolUse": "stop", or
// "aborted" when the user pressed Esc (thinking, replying or mid-tool alike: pi writes the
// aborted command's toolResult, isError "Command aborted", then an empty assistant message
// stopped "aborted"), or "error". Ctrl-C only clears pi's editor. pi publishes no live
// status and holds nothing of the session open, so status comes from the records and the
// session a pi process runs is the one last written in its cwd (cwdHolders).
type PiSource struct {
	Dirs  func() []PiDir
	Procs CodexProcs
	Cwd   func(pid int) string
	// ListEvery overrides piListEvery and ProcTTL procTableTTL (negative: every time).
	ListEvery, ProcTTL time.Duration

	mu      sync.Mutex
	meta    *lru[string, piMeta] // session file → its header's cwd and model
	listed  map[string]*claudeListing
	alive   map[string]string // sessions alive at the last discovery → session file
	finder  *procFinder
	replays *lru[string, *piReplay]
}

type piMeta struct{ id, cwd, model string }

// piReplay carries a session's read state across chunks, while they continue each other.
type piReplay struct {
	next   int64
	status protocol.ChatStatus
	model  string
	tools  map[string]*protocol.AgentToolCall // calls without a result yet
}

const piListEvery = 15 * time.Second

// Agent implements Source.
func (p *PiSource) Agent() string { return "pi" }

// piCwdDirName is the folder pi files a cwd's sessions under: the path without its
// leading separator, every /, \ and : made -, between -- and --.
func piCwdDirName(cwd string) string {
	s := strings.TrimLeft(filepath.ToSlash(cwd), "/")
	return "--" + strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(s) + "--"
}

// piSessionID is the session id in a session file's name (<time>_<id>.jsonl).
func piSessionID(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if _, id, ok := strings.Cut(name, "_"); ok && id != "" {
		return id
	}
	return name
}

// Discover implements Source.
func (p *PiSource) Discover(_ context.Context, since time.Time) ([]Session, error) {
	if p.Dirs == nil {
		return nil, nil
	}
	p.mu.Lock()
	prevAlive := p.alive
	p.mu.Unlock()
	procs := p.procFinder().running()
	// Without a process to hold a session by cwd, history not alive at the last poll is
	// skipped before its head is read.
	byCwd := hasCwdProc(procs)
	wasAlivePath := make(map[string]bool, len(prevAlive))
	for _, path := range prevAlive {
		wasAlivePath[path] = true
	}
	nowAlive := map[string]string{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range p.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		type cand struct {
			s     Session
			key   string
			alive bool
		}
		var cands []cand
		var weigh []cwdSession
		for _, path := range p.candidates(d, prevAlive, procs) {
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if !byCwd && info.ModTime().Before(since) && !wasAlivePath[path] {
				continue
			}
			m := p.metaOf(path)
			id := cmpOr(m.id, piSessionID(path))
			key := "pi/" + d.Account + "/" + id
			_, wasAlive := prevAlive[key]
			s := Session{Agent: "pi", Store: StorePi, Account: d.Account, ID: id, Path: path, Cwd: m.cwd, Model: m.model,
				Size: info.Size(), ModTime: info.ModTime()}
			cands = append(cands, cand{s: s, key: key, alive: wasAlive})
			weigh = append(weigh, cwdSession{key: key, cwd: m.cwd, mod: info.ModTime()})
		}
		held := cwdHolders(procs, weigh)
		for _, c := range cands {
			h := held[c.key]
			if c.s.ModTime.Before(since) && h == nil && !c.alive {
				continue
			}
			switch {
			case h != nil:
				nowAlive[c.key] = c.s.Path
				c.s.Alive, c.s.PID, c.s.Ancestors = true, h.pid, h.ancestors
			case c.alive:
				c.s.Status = protocol.ChatStatusDone // its pi exited, or runs another session now
			}
			out = append(out, c.s)
		}
	}
	p.mu.Lock()
	p.alive = nowAlive
	p.mu.Unlock()
	return out, nil
}

// candidates lists the session files of d worth a stat on this poll: all at each full
// listing; between them those written recently, those alive at the last poll and those
// in the folders of the cwds pi runs in.
func (p *PiSource) candidates(d PiDir, prevAlive map[string]string, procs []agentProc) []string {
	now := time.Now()
	p.mu.Lock()
	ls := p.listed[d.Dir]
	p.mu.Unlock()
	every := p.ListEvery
	if every == 0 {
		every = piListEvery
	}
	if ls == nil || now.Sub(ls.at) >= every {
		files, _ := filepath.Glob(filepath.Join(d.Dir, "*", "*.jsonl"))
		flat, _ := filepath.Glob(filepath.Join(d.Dir, "*.jsonl")) // a session dir set by hand
		files = append(files, flat...)
		ls = &claudeListing{at: now}
		for _, f := range files {
			if info, err := os.Stat(f); err == nil && now.Sub(info.ModTime()) < claudeRecentKeep {
				ls.recent = append(ls.recent, f)
			}
		}
		p.mu.Lock()
		if p.listed == nil {
			p.listed = map[string]*claudeListing{}
		}
		p.listed[d.Dir] = ls
		p.mu.Unlock()
		return files
	}
	out := append([]string(nil), ls.recent...)
	has := map[string]bool{}
	for _, f := range out {
		has[f] = true
	}
	add := func(f string) {
		if !has[f] {
			has[f] = true
			out = append(out, f)
		}
	}
	prefix := "pi/" + d.Account + "/"
	for key, path := range prevAlive {
		if strings.HasPrefix(key, prefix) {
			add(path)
		}
	}
	for _, pr := range procs {
		if pr.cwd == "" || pr.server {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(d.Dir, piCwdDirName(pr.cwd), "*.jsonl"))
		for _, f := range files {
			add(f)
		}
	}
	return out
}

func (p *PiSource) procFinder() *procFinder {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finder == nil {
		p.finder = &procFinder{procs: p.Procs, cwd: p.Cwd, ttl: p.ProcTTL,
			isAgentArgv: func(name string, argv func() []string) bool {
				return ownership.AgentOf(name, argv) == "pi"
			},
			// pi names its process "pi" (its argv too): Syre's own pi --mode rpc chats can't
			// be told by their command line, but run under syred, so they are managed.
		}
	}
	return p.finder
}

// metaOf reads a session file's head for its id, cwd and model (cached once known).
func (p *PiSource) metaOf(path string) piMeta {
	p.mu.Lock()
	meta, ok := p.meta.get(path)
	p.mu.Unlock()
	if ok {
		return meta
	}
	f, err := os.Open(path)
	if err != nil {
		return piMeta{}
	}
	defer f.Close()
	head, _ := io.ReadAll(io.LimitReader(f, cwdHeadMax))
	for line := range bytes.Lines(head) {
		var r piEntry
		if unmarshal(line, &r) != nil {
			continue
		}
		switch r.Type {
		case "session":
			meta.id, meta.cwd = r.ID, r.Cwd
		case "model_change":
			meta.model = cmpOr(meta.model, r.ModelID)
		}
		if meta.cwd != "" && meta.model != "" {
			break
		}
	}
	if meta.cwd == "" {
		return meta
	}
	p.mu.Lock()
	if p.meta == nil {
		p.meta = newLRU[string, piMeta](4096)
	}
	p.meta.put(path, meta)
	p.mu.Unlock()
	return meta
}

// Read implements Source.
func (p *PiSource) Read(_ context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	chunk, next, err := readRecords(s.Path, offset, claudeReadMax)
	if err != nil || len(chunk) == 0 {
		return nil, next, err
	}
	p.mu.Lock()
	st := p.replays.value(s.Path)
	if st == nil || st.next != offset {
		st = &piReplay{next: offset, model: s.Model}
		if offset == 0 || p.replays.value(s.Path) == nil {
			if p.replays == nil {
				p.replays = newLRU[string, *piReplay](1024)
			}
			p.replays.put(s.Path, st)
		}
	}
	p.mu.Unlock()
	evs := piEvents(s.ID, chunk, st)
	st.next = next
	return evs, next, nil
}

// piEntry is one session file line.
type piEntry struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	Cwd       string    `json:"cwd"`
	ModelID   string    `json:"modelId"`
	Timestamp time.Time `json:"timestamp"`
	Message   *struct {
		Role       string         `json:"role"`
		Content    jsontext.Value `json:"content"`
		Model      string         `json:"model"`
		StopReason string         `json:"stopReason"`
		ToolCallID string         `json:"toolCallId"`
		IsError    bool           `json:"isError"`
		Usage      *struct {
			Input      int64 `json:"input"`
			Output     int64 `json:"output"`
			CacheRead  int64 `json:"cacheRead"`
			CacheWrite int64 `json:"cacheWrite"`
			Cost       *struct {
				Total float64 `json:"total"`
			} `json:"cost"`
		} `json:"usage"`
	} `json:"message"`
}

// piBlock is one content block of a message.
type piBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments"`
}

// piBlocks reads a message's content: a string (a user prompt) or an array of blocks.
func piBlocks(raw jsontext.Value) []piBlock {
	var text string
	if unmarshal(raw, &text) == nil {
		return []piBlock{{Type: "text", Text: text}}
	}
	var out []piBlock
	_ = unmarshal(raw, &out)
	return out
}

// piText joins a message's text blocks.
func piText(blocks []piBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// PiEvents turns session file lines into normalized events (a fresh read state; see
// piEvents).
func PiEvents(sessionID string, lines []byte) []protocol.AgentChatEvent {
	return piEvents(sessionID, lines, &piReplay{})
}

// piEvents turns session file lines into normalized events:
//
//   - a user message: user_message, status working;
//   - an assistant message: its text (message), its tool calls (tool_call running), its
//     usage; a stopReason other than toolUse ends the turn (turn_end with its outcome,
//     the calls still open failed when aborted), status idle;
//   - a tool result: its call completed (failed when isError).
//
// Events carry the entry's time and the session id.
func piEvents(sessionID string, lines []byte, st *piReplay) []protocol.AgentChatEvent {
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
		var r piEntry
		if unmarshal(line, &r) != nil {
			continue
		}
		at := r.Timestamp
		switch r.Type {
		case "model_change":
			st.model = cmpOr(r.ModelID, st.model)
			continue
		case "message":
		default:
			continue
		}
		m := r.Message
		if m == nil {
			continue
		}
		blocks := piBlocks(m.Content)
		switch m.Role {
		case "user":
			if text := piText(blocks); text != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: redactCut(text, claudePromptMax)}, at)
				status(protocol.ChatStatusWorking, at)
			}
		case "assistant":
			st.model = cmpOr(m.Model, st.model)
			if text := piText(blocks); text != "" {
				status(protocol.ChatStatusWorking, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: r.ID, Text: redactCut(text, claudeMessageMax)}, at)
			}
			for _, b := range blocks {
				if b.Type != "toolCall" || b.ID == "" || b.Name == "" {
					continue
				}
				status(protocol.ChatStatusWorking, at)
				tc := cliToolCall(b.ID, b.Name, string(b.Arguments))
				st.tools[b.ID] = tc
				cp := *tc
				tc.FullInput, tc.FullInputTruncated = "", false // once, with the call's start
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp}, at)
			}
			if u := m.Usage; u != nil && (u.Input > 0 || u.Output > 0) {
				usage := &protocol.AgentTokenUsage{InputTokens: u.Input, OutputTokens: u.Output,
					CacheReadTokens: u.CacheRead, CacheCreateTokens: u.CacheWrite}
				if u.Cost != nil {
					usage.CostUSD = u.Cost.Total
				}
				add(protocol.AgentChatEvent{Kind: protocol.EventUsage, MessageID: sessionID + "/" + r.ID, Usage: usage}, at)
			}
			if m.StopReason == "toolUse" || m.StopReason == "" {
				continue
			}
			reason := piStopReason(m.StopReason)
			failed := reason == protocol.StopCancelled || reason == protocol.StopError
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
		case "toolResult":
			tc := st.tools[m.ToolCallID]
			if tc == nil {
				continue // a call read in an earlier pass
			}
			delete(st.tools, m.ToolCallID)
			tc.Status = protocol.ToolCompleted
			if m.IsError {
				tc.Status = protocol.ToolFailed
			}
			tc.Output = redactCut(piText(blocks), chat.ClaudeOutputMax)
			add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
		}
	}
	return out
}

// piStopReason maps an assistant message's stopReason (pi-ai's StopReason).
func piStopReason(r string) protocol.StopReason {
	switch r {
	case "length":
		return protocol.StopMaxTokens
	case "aborted":
		return protocol.StopCancelled
	case "error":
		return protocol.StopError
	}
	return protocol.StopEndTurn // "stop"
}
