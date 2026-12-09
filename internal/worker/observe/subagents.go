package observe

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

const (
	// subagentTailBytes is how much of a sub-agent's transcript is read to derive its
	// live state and label during polling.
	subagentTailBytes = 64 << 10
	// subagentDetailMaxEvents caps the normalized events returned in SubagentDetail.
	subagentDetailMaxEvents = 200
	// subagentDetailMaxRead caps how many bytes are read from a sub-agent's file for detail.
	subagentDetailMaxRead = 4 << 20
)

// SubagentSnap is the live state of one sub-agent polled from its backing store on disk.
type SubagentSnap struct {
	Found     bool                   // true once the sub-agent's backing store was located
	HasOutput bool                   // true when ReadSubagent can read its prompt/steps
	State     protocol.ActivityState // working, thinking or speaking ("" when unchanged)
	Label     string
	AgentType string
	// Title is the sub-agent's description and Background that it runs on after its
	// call, when its store says (claude's meta.json).
	Title      string
	Background bool
	// Calls are its shell calls in flight (Owner left empty): the shell running one
	// nests under it.
	Calls    []ownership.Call
	Finished bool
	Status   protocol.JobState // done, failed or killed when Finished
	Version  int64             // monotonic size/mtime fingerprint so unchanged files aren't re-parsed
}

// SubagentDetail is a sub-agent's prompt and normalized transcript events (for MsgJobDetail).
type SubagentDetail struct {
	Available bool
	Reason    string
	Prompt    string
	AgentType string
	Events    []protocol.AgentChatEvent
	Truncated bool
}

// SubagentReader reads one agent's on-disk sub-agents for live state polling and
// MsgJobDetail. Both observed sessions and Syre-owned managed chats share it.
type SubagentReader interface {
	PollSubagent(ctx context.Context, sessionPath, sessionID string, j protocol.ActivityNode, prevVersion int64) SubagentSnap
	ReadSubagent(ctx context.Context, sessionPath, sessionID string, j protocol.ActivityNode) SubagentDetail
}

var (
	subagentReadersMu sync.RWMutex
	subagentReaders   = map[string]SubagentReader{}
)

// RegisterSubagentReader registers agent's SubagentReader (from an init function).
func RegisterSubagentReader(agent string, r SubagentReader) {
	subagentReadersMu.Lock()
	defer subagentReadersMu.Unlock()
	subagentReaders[agent] = r
}

// HasSubagentReader reports whether agent registered a SubagentReader.
func HasSubagentReader(agent string) bool {
	subagentReadersMu.RLock()
	defer subagentReadersMu.RUnlock()
	return subagentReaders[agent] != nil
}

// PollSubagent polls one sub-agent job's live state from its agent's on-disk store.
func PollSubagent(ctx context.Context, agent, sessionPath, sessionID string, j protocol.ActivityNode, prevVersion int64) SubagentSnap {
	subagentReadersMu.RLock()
	r := subagentReaders[agent]
	subagentReadersMu.RUnlock()
	if r == nil || sessionPath == "" {
		return SubagentSnap{}
	}
	return r.PollSubagent(ctx, sessionPath, sessionID, j, prevVersion)
}

// ReadSubagent reads one sub-agent job's full detail from its agent's on-disk store.
func ReadSubagent(ctx context.Context, agent, sessionPath, sessionID string, j protocol.ActivityNode) SubagentDetail {
	subagentReadersMu.RLock()
	r := subagentReaders[agent]
	subagentReadersMu.RUnlock()
	if r == nil {
		return SubagentDetail{Reason: "Syre does not read sub-agent transcripts for this agent yet."}
	}
	if sessionPath == "" {
		return SubagentDetail{Reason: "Its transcript hasn't been found yet."}
	}
	return r.ReadSubagent(ctx, sessionPath, sessionID, j)
}

// SubagentNowFromEvents derives a sub-agent's live state (working/speaking/thinking) and
// current tool label from the tail of its normalized events.
func SubagentNowFromEvents(evs []protocol.AgentChatEvent) (state protocol.ActivityState, label string) {
	running := map[string]*protocol.AgentToolCall{}
	var order []string
	last := ""
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventToolCall:
			if ev.ToolCall == nil {
				continue
			}
			if ev.ToolCall.Status == protocol.ToolRunning || ev.ToolCall.Status == protocol.ToolPending || ev.ToolCall.Status == "" {
				running[ev.ToolCall.ID] = ev.ToolCall
				order = append(order, ev.ToolCall.ID)
			} else {
				delete(running, ev.ToolCall.ID)
			}
			last = "tool"
		case protocol.EventMessage, protocol.EventMessageDelta:
			last = "message"
		case protocol.EventThoughtDelta:
			last = "thought"
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
			protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventUserMessage,
			protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	for i := len(order) - 1; i >= 0; i-- {
		if tc := running[order[i]]; tc != nil {
			return protocol.ActivityWorking, textutil.EllipsizeBytes(cmp.Or(tc.Title, tc.Name), 160)
		}
	}
	if last == "message" {
		return protocol.ActivitySpeaking, ""
	}
	return protocol.ActivityThinking, ""
}

// SubagentCallsFromEvents lists the shell calls still running at the end of a
// sub-agent's events.
func SubagentCallsFromEvents(evs []protocol.AgentChatEvent) []ownership.Call {
	running := map[string]ownership.Call{}
	var order []string
	for _, ev := range evs {
		if ev.Kind != protocol.EventToolCall || ev.ToolCall == nil {
			continue
		}
		tc := ev.ToolCall
		switch tc.Status {
		case protocol.ToolRunning, protocol.ToolPending, "":
			if cmd, ok := activity.ShellCommand(tc); ok {
				if _, seen := running[tc.ID]; !seen {
					order = append(order, tc.ID)
				}
				running[tc.ID] = ownership.Call{ID: tc.ID, Command: cmd, At: ev.At}
			}
		case protocol.ToolCompleted, protocol.ToolFailed:
			delete(running, tc.ID)
		}
	}
	var out []ownership.Call
	for _, id := range order {
		if c, ok := running[id]; ok {
			out = append(out, c)
		}
	}
	return out
}

// SubagentEntry is one sub-agent an agent's store lists for a session (claude's
// <session>/subagents/agent-<id>.meta.json).
type SubagentEntry struct {
	AgentID, ToolUseID string
	// ParentAgentID is the sub-agent that started it ("" for the session's).
	ParentAgentID    string
	Title, AgentType string
	Background       bool
	Finished         bool
	StartedAt        time.Time // zero: unknown
}

// ListSubagents lists the sub-agents agent's store keeps for the session at
// sessionPath (claude only: the others name a sub-agent's parent in its own events).
func ListSubagents(agent, sessionPath string) []SubagentEntry {
	if agent != "claude" || sessionPath == "" {
		return nil
	}
	metas, _ := filepath.Glob(filepath.Join(claudeSubagentsDir(sessionPath), "agent-*.meta.json"))
	var out []SubagentEntry
	for _, m := range metas {
		tr := strings.TrimSuffix(m, ".meta.json") + ".jsonl"
		meta := readClaudeSubagentMeta(tr)
		if meta.ToolUseID == "" {
			continue
		}
		e := SubagentEntry{AgentID: strings.TrimPrefix(filepath.Base(strings.TrimSuffix(tr, ".jsonl")), "agent-"),
			ToolUseID: meta.ToolUseID, ParentAgentID: meta.ParentAgentID, Title: textutil.EllipsizeBytes(textutil.FirstLine(meta.Description), 160),
			AgentType: meta.AgentType, Background: meta.background(), Finished: meta.Finished}
		out = append(out, e)
	}
	return out
}

// SubagentDetailFromEvents normalizes a sub-agent's events for MsgJobDetail: extracts the
// initial prompt, deduplicates tool calls by ID (keeping each call's latest state), caps
// the tail at subagentDetailMaxEvents, and numbers each event by its place in the whole run
// (1-based), so the numbers stay put when the cut moves.
func SubagentDetailFromEvents(evs []protocol.AgentChatEvent, agentType string, truncated bool) SubagentDetail {
	res := SubagentDetail{
		Available: true,
		AgentType: agentType,
		Truncated: truncated,
	}
	var steps []protocol.AgentChatEvent
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventUserMessage:
			if res.Prompt == "" && !res.Truncated {
				res.Prompt = ev.Text
				continue
			}
		case protocol.EventMessage, protocol.EventToolCall:
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
			protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
			protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventTitle,
			protocol.EventSyreNote, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
			continue
		}
		steps = append(steps, ev)
	}
	at := map[string]int{}
	var out []protocol.AgentChatEvent
	for _, ev := range steps {
		if ev.Kind == protocol.EventToolCall && ev.ToolCall != nil {
			if i, ok := at[ev.ToolCall.ID]; ok {
				out[i] = ev
				continue
			}
			at[ev.ToolCall.ID] = len(out)
		}
		out = append(out, ev)
	}
	seqOffset := 0
	if len(out) > subagentDetailMaxEvents {
		seqOffset = len(out) - subagentDetailMaxEvents
		out, res.Truncated = out[seqOffset:], true
	}
	for i := range out {
		out[i].Seq = int64(seqOffset + i + 1)
	}
	res.Events = out
	return res
}

// readTailBytes reads up to limit bytes from the end of path, starting on a line boundary.
func readTailBytes(path string, size, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	from := max(size-limit, 0)
	b := make([]byte, size-from)
	n, err := f.ReadAt(b, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	b = b[:n]
	if from > 0 {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b, nil
}

// fileVersion combines file size and mtime into a change-detection fingerprint.
func fileVersion(info os.FileInfo) int64 {
	return info.Size() ^ (info.ModTime().UnixNano() << 1)
}

func init() {
	RegisterSubagentReader("claude", claudeSubagentReader{})
	RegisterSubagentReader("codex", codexSubagentReader{})
	RegisterSubagentReader("copilot", copilotSubagentReader{})
	RegisterSubagentReader("grok", grokSubagentReader{})
	RegisterSubagentReader("agy", agySubagentReader{})
}

// --- Claude ------------------------------------------------------------------------------

// claudeSubagentMeta is claude's <session>/subagents/agent-<id>.meta.json: the source of
// a sub-agent's type, description, how it was launched and whether it finished.
type claudeSubagentMeta struct {
	AgentType   string `json:"agentType"`
	Description string `json:"description"`
	ToolUseID   string `json:"toolUseId"`
	// ParentAgentID is the sub-agent that started this one (a sub-agent of a sub-agent).
	ParentAgentID string `json:"parentAgentId"`
	// RequestShape "background": it runs on after its Agent call returned.
	RequestShape string `json:"requestShape"`
	Finished     bool   `json:"finished"`
}

func (m claudeSubagentMeta) background() bool { return m.RequestShape == "background" }

func claudeSubagentsDir(sessionPath string) string {
	return filepath.Join(strings.TrimSuffix(sessionPath, ".jsonl"), "subagents")
}

func readClaudeSubagentMeta(transcript string) claudeSubagentMeta {
	var m claudeSubagentMeta
	if b, err := os.ReadFile(strings.TrimSuffix(transcript, ".jsonl") + ".meta.json"); err == nil {
		_ = unmarshal(b, &m) // a meta file claude is still writing reads as unknown: found again on the next poll
	}
	return m
}

func findClaudeSubagentTranscript(sessionPath string, j protocol.ActivityNode) string {
	if sessionPath == "" {
		return ""
	}
	dir := claudeSubagentsDir(sessionPath)
	if j.AgentTaskID != "" {
		p := filepath.Join(dir, "agent-"+j.AgentTaskID+".jsonl")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if j.ToolCallID == "" {
		return ""
	}
	metas, _ := filepath.Glob(filepath.Join(dir, "agent-*.meta.json"))
	for _, m := range metas {
		tr := strings.TrimSuffix(m, ".meta.json") + ".jsonl"
		if readClaudeSubagentMeta(tr).ToolUseID == j.ToolCallID {
			if _, err := os.Stat(tr); err == nil {
				return tr
			}
		}
	}
	return ""
}

type claudeSubagentReader struct{}

func (claudeSubagentReader) PollSubagent(_ context.Context, sessionPath, _ string, j protocol.ActivityNode, prevVersion int64) SubagentSnap {
	tr := findClaudeSubagentTranscript(sessionPath, j)
	if tr == "" {
		return SubagentSnap{}
	}
	snap := SubagentSnap{Found: true, HasOutput: true}
	meta := readClaudeSubagentMeta(tr)
	snap.AgentType, snap.Title, snap.Background = meta.AgentType, textutil.EllipsizeBytes(textutil.FirstLine(meta.Description), 160), meta.background()
	if meta.Finished && (j.Background || meta.background()) {
		// A foreground sub-agent ends with its call; a background one when claude says.
		snap.Finished, snap.Status = true, protocol.JobDone
		return snap
	}
	info, err := os.Stat(tr)
	if err != nil {
		return snap
	}
	snap.Version = fileVersion(info)
	if snap.Version == prevVersion {
		return snap
	}
	b, err := readTailBytes(tr, info.Size(), subagentTailBytes)
	if err != nil {
		return snap
	}
	evs := ClaudeSidechainEvents("", b)
	snap.State, snap.Label = SubagentNowFromEvents(evs)
	snap.Calls = SubagentCallsFromEvents(evs)
	return snap
}

func (claudeSubagentReader) ReadSubagent(_ context.Context, sessionPath, _ string, j protocol.ActivityNode) SubagentDetail {
	tr := findClaudeSubagentTranscript(sessionPath, j)
	if tr == "" {
		return SubagentDetail{Reason: "Its transcript hasn't been found yet."}
	}
	info, err := os.Stat(tr)
	if err != nil {
		return SubagentDetail{Reason: "Its transcript can't be read: " + err.Error()}
	}
	b, err := readTailBytes(tr, info.Size(), subagentDetailMaxRead)
	if err != nil {
		return SubagentDetail{Reason: "Its transcript can't be read: " + err.Error()}
	}
	agentType := cmp.Or(j.AgentType, readClaudeSubagentMeta(tr).AgentType)
	return SubagentDetailFromEvents(ClaudeSidechainEvents("", b), agentType, info.Size() > int64(len(b)))
}

// --- Codex -------------------------------------------------------------------------------

// findCodexSubagentRollout locates the rollout JSONL for a Codex sub-agent thread beside
// its parent's sessions tree (<codex-home>/sessions/YYYY/MM/DD/rollout-*-<threadId>.jsonl).
func findCodexSubagentRollout(sessionPath, threadID string) string {
	if sessionPath == "" || threadID == "" || strings.ContainsAny(threadID, `/\`) {
		return ""
	}
	// The thread starts during its parent's session: nearly always in the parent's day
	// directory, so that is looked in first (every poll asks; the whole tree is years).
	name := "rollout-*-" + threadID + ".jsonl"
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(sessionPath), name)); len(matches) > 0 {
		return matches[0]
	}
	// A session running past midnight: the next days' directories
	// (sessionPath = <home>/sessions/YYYY/MM/DD/rollout-...jsonl).
	dayDir := filepath.Dir(sessionPath)
	monthDir := filepath.Dir(dayDir)
	yearDir := filepath.Dir(monthDir)
	sessionsDir := filepath.Dir(yearDir)
	if filepath.Base(sessionsDir) != "sessions" {
		return ""
	}
	day, err := time.Parse("2006/01/02", filepath.Base(yearDir)+"/"+filepath.Base(monthDir)+"/"+filepath.Base(dayDir))
	if err != nil {
		return ""
	}
	for n := 1; n <= codexSubagentLaterDays; n++ {
		d := day.AddDate(0, 0, n)
		if matches, _ := filepath.Glob(filepath.Join(sessionsDir, d.Format("2006"), d.Format("01"), d.Format("02"), name)); len(matches) > 0 {
			return matches[0]
		}
	}
	return ""
}

// codexSubagentLaterDays is how many days after its parent's a sub-agent's rollout is
// looked for.
const codexSubagentLaterDays = 2

type codexSubagentReader struct{}

func (codexSubagentReader) PollSubagent(_ context.Context, sessionPath, _ string, j protocol.ActivityNode, prevVersion int64) SubagentSnap {
	tr := findCodexSubagentRollout(sessionPath, j.AgentTaskID)
	if tr == "" {
		return SubagentSnap{}
	}
	snap := SubagentSnap{Found: true, HasOutput: true}
	info, err := os.Stat(tr)
	if err != nil {
		return snap
	}
	snap.Version = fileVersion(info)
	if snap.Version == prevVersion {
		return snap
	}
	b, err := readTailBytes(tr, info.Size(), subagentTailBytes)
	if err != nil {
		return snap
	}
	snap.State, snap.Label = SubagentNowFromEvents(CodexEvents(j.AgentTaskID, b))
	return snap
}

func (codexSubagentReader) ReadSubagent(_ context.Context, sessionPath, _ string, j protocol.ActivityNode) SubagentDetail {
	tr := findCodexSubagentRollout(sessionPath, j.AgentTaskID)
	if tr == "" {
		return SubagentDetail{Reason: "Its rollout transcript hasn't been found yet."}
	}
	info, err := os.Stat(tr)
	if err != nil {
		return SubagentDetail{Reason: "Its rollout transcript can't be read: " + err.Error()}
	}
	b, err := readTailBytes(tr, info.Size(), subagentDetailMaxRead)
	if err != nil {
		return SubagentDetail{Reason: "Its rollout transcript can't be read: " + err.Error()}
	}
	return SubagentDetailFromEvents(CodexEvents(j.AgentTaskID, b), j.AgentType, info.Size() > int64(len(b)))
}

// --- Copilot -----------------------------------------------------------------------------

// copilotSubagentEvents extracts normalized events for one sub-agent from a Copilot
// events.jsonl slice, matching records by agentId (or parentToolCallId when agentId is empty).
func copilotSubagentEvents(lines []byte, agentID, parentToolCallID string) []protocol.AgentChatEvent {
	if agentID == "" && parentToolCallID == "" {
		return nil
	}
	tools := map[string]*protocol.AgentToolCall{}
	var out []protocol.AgentChatEvent
	for line := range bytes.Lines(lines) {
		var e copilotEvent
		if unmarshal(line, &e) != nil {
			continue
		}
		var d copilotData
		if unmarshal(e.Data, &d) != nil {
			continue
		}
		belongs := (agentID != "" && e.AgentID == agentID) ||
			(parentToolCallID != "" && d.ParentToolCallID == parentToolCallID)
		if !belongs {
			continue
		}
		at := e.Timestamp
		switch e.Type {
		case "user.message":
			var text string
			if unmarshal(d.Content, &text) == nil && strings.TrimSpace(text) != "" {
				out = append(out, protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: e.ID, Text: redactCut(text, claudePromptMax), At: at})
			}
		case "assistant.message":
			var text string
			if unmarshal(d.Content, &text) == nil && strings.TrimSpace(text) != "" {
				out = append(out, protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: cmp.Or(d.MessageID, e.ID), Text: redactCut(text, claudeMessageMax), At: at})
			}
		case "tool.execution_start":
			tc := copilotToolCall(d.ToolCallID, d.ToolName, d.ToolTitle, d.Arguments)
			tools[d.ToolCallID] = tc
			cp := *tc
			out = append(out, protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp, At: at})
		case "tool.execution_complete":
			tc := tools[d.ToolCallID]
			if tc == nil {
				tc = &protocol.AgentToolCall{ID: d.ToolCallID}
			}
			delete(tools, d.ToolCallID)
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
			cp := *tc
			out = append(out, protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp, At: at})
		}
	}
	return out
}

type copilotSubagentReader struct{}

func (copilotSubagentReader) PollSubagent(_ context.Context, sessionPath, _ string, j protocol.ActivityNode, prevVersion int64) SubagentSnap {
	if sessionPath == "" || (j.AgentTaskID == "" && j.ToolCallID == "") {
		return SubagentSnap{}
	}
	info, err := os.Stat(sessionPath)
	if err != nil {
		return SubagentSnap{}
	}
	snap := SubagentSnap{Found: true, HasOutput: true, Version: fileVersion(info)}
	if snap.Version == prevVersion {
		return snap
	}
	b, err := readTailBytes(sessionPath, info.Size(), subagentTailBytes)
	if err != nil {
		return snap
	}
	evs := copilotSubagentEvents(b, j.AgentTaskID, j.ToolCallID)
	if len(evs) > 0 {
		snap.State, snap.Label = SubagentNowFromEvents(evs)
	}
	return snap
}

func (copilotSubagentReader) ReadSubagent(_ context.Context, sessionPath, _ string, j protocol.ActivityNode) SubagentDetail {
	if sessionPath == "" || (j.AgentTaskID == "" && j.ToolCallID == "") {
		return SubagentDetail{Reason: "Its transcript hasn't been found yet."}
	}
	info, err := os.Stat(sessionPath)
	if err != nil {
		return SubagentDetail{Reason: "Its transcript can't be read: " + err.Error()}
	}
	b, err := readTailBytes(sessionPath, info.Size(), subagentDetailMaxRead)
	if err != nil {
		return SubagentDetail{Reason: "Its transcript can't be read: " + err.Error()}
	}
	return SubagentDetailFromEvents(copilotSubagentEvents(b, j.AgentTaskID, j.ToolCallID), j.AgentType, info.Size() > int64(len(b)))
}

// --- Grok --------------------------------------------------------------------------------

func grokSubagentFiles(sessionPath, sessionID, childID string) (sqlitePath, updatesPath, jsonlPath string) {
	if sessionPath == "" || childID == "" || strings.ContainsAny(childID, `/\`) {
		return "", "", ""
	}
	if filepath.Base(sessionPath) == "session.sqlite" {
		// Grok 2.0 agent-host: <host>/sessions/<parent>/session.sqlite
		host := filepath.Dir(filepath.Dir(filepath.Dir(sessionPath)))
		sp := filepath.Join(host, "sessions", childID, "session.sqlite")
		if _, err := os.Stat(sp); err == nil {
			sqlitePath = sp
		}
		if tdir := grokHostTranscript(host, sessionID); tdir != "" {
			jp := filepath.Join(tdir, "subagents", childID, childID+".jsonl")
			if _, err := os.Stat(jp); err == nil {
				jsonlPath = jp
			}
		}
		return sqlitePath, "", jsonlPath
	}
	// Grok 1.x: <home>/sessions/<cwd>/<parent>/updates.jsonl -> sibling <childID>/updates.jsonl
	up := filepath.Join(filepath.Dir(filepath.Dir(sessionPath)), childID, "updates.jsonl")
	if _, err := os.Stat(up); err == nil {
		updatesPath = up
	}
	return "", updatesPath, ""
}

type grokSubagentReader struct{}

func (grokSubagentReader) PollSubagent(ctx context.Context, sessionPath, sessionID string, j protocol.ActivityNode, prevVersion int64) SubagentSnap {
	sp, up, jp := grokSubagentFiles(sessionPath, sessionID, j.AgentTaskID)
	if sp == "" && up == "" && jp == "" {
		return SubagentSnap{}
	}
	snap := SubagentSnap{Found: true, HasOutput: sp != "" || up != ""}
	if jp != "" {
		if raw, err := os.ReadFile(jp); err == nil && bytes.Contains(raw, []byte(`"type":"turn_ended"`)) {
			snap.Finished, snap.Status = true, protocol.JobDone
			return snap
		}
	}
	if sp != "" {
		var ver int64
		for _, p := range []string{sp, sp + "-wal"} {
			if fi, err := os.Stat(p); err == nil {
				ver ^= fileVersion(fi)
			}
		}
		snap.Version = ver
		if ver == prevVersion {
			return snap
		}
		if evs := readGrokHostSubagentEvents(ctx, sp, j.AgentTaskID); len(evs) > 0 {
			snap.State, snap.Label = SubagentNowFromEvents(evs)
		}
		return snap
	}
	if up != "" {
		info, err := os.Stat(up)
		if err != nil {
			return snap
		}
		snap.Version = fileVersion(info)
		if snap.Version == prevVersion {
			return snap
		}
		if b, err := readTailBytes(up, info.Size(), subagentTailBytes); err == nil {
			snap.State, snap.Label = SubagentNowFromEvents(GrokEvents(j.AgentTaskID, b))
		}
	}
	return snap
}

func (grokSubagentReader) ReadSubagent(ctx context.Context, sessionPath, sessionID string, j protocol.ActivityNode) SubagentDetail {
	sp, up, _ := grokSubagentFiles(sessionPath, sessionID, j.AgentTaskID)
	if sp != "" {
		evs := readGrokHostSubagentEvents(ctx, sp, j.AgentTaskID)
		return SubagentDetailFromEvents(evs, j.AgentType, false)
	}
	if up != "" {
		info, err := os.Stat(up)
		if err != nil {
			return SubagentDetail{Reason: "Its transcript can't be read: " + err.Error()}
		}
		b, err := readTailBytes(up, info.Size(), subagentDetailMaxRead)
		if err != nil {
			return SubagentDetail{Reason: "Its transcript can't be read: " + err.Error()}
		}
		return SubagentDetailFromEvents(GrokEvents(j.AgentTaskID, b), j.AgentType, info.Size() > int64(len(b)))
	}
	return SubagentDetail{Reason: "Its transcript hasn't been found yet."}
}

func readGrokHostSubagentEvents(ctx context.Context, sqlitePath, childID string) []protocol.AgentChatEvent {
	m, _ := readGrokHostMeta(filepath.Dir(sqlitePath))
	db, err := openReadOnlySQLite(sqlitePath)
	if err != nil {
		return nil
	}
	defer db.Close()
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conv, err := readCursorBlobs(rctx, db, m.Root, 0, cursorReadMax)
	if err != nil {
		return nil
	}
	return CursorEvents(childID, "", conv.messages, time.Now().UTC())
}

// --- Agy ---------------------------------------------------------------------------------

func agySubagentDB(sessionPath, childID string) string {
	if sessionPath == "" || childID == "" || strings.ContainsAny(childID, `/\`) {
		return ""
	}
	p := filepath.Join(filepath.Dir(sessionPath), childID+".db")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func readAgySubagentEvents(ctx context.Context, dbPath, childID string) ([]protocol.AgentChatEvent, error) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(rctx, `SELECT idx, step_type, status, step_payload, error_details FROM steps ORDER BY idx LIMIT ?`, agyReadMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var steps []agyStep
	for rows.Next() {
		var st agyStep
		if rows.Scan(&st.Idx, &st.Type, &st.Status, &st.Payload, &st.Error) == nil {
			steps = append(steps, st)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	evs, _ := AgyEvents(childID, steps, 0)
	return evs, nil
}

type agySubagentReader struct{}

func (agySubagentReader) PollSubagent(ctx context.Context, sessionPath, _ string, j protocol.ActivityNode, prevVersion int64) SubagentSnap {
	dbPath := agySubagentDB(sessionPath, j.AgentTaskID)
	if dbPath == "" {
		return SubagentSnap{}
	}
	var ver int64
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			ver ^= fileVersion(fi)
		}
	}
	snap := SubagentSnap{Found: true, HasOutput: true, Version: ver}
	if ver == prevVersion {
		return snap
	}
	if evs, err := readAgySubagentEvents(ctx, dbPath, j.AgentTaskID); err == nil && len(evs) > 0 {
		snap.State, snap.Label = SubagentNowFromEvents(evs)
	}
	return snap
}

func (agySubagentReader) ReadSubagent(ctx context.Context, sessionPath, _ string, j protocol.ActivityNode) SubagentDetail {
	dbPath := agySubagentDB(sessionPath, j.AgentTaskID)
	if dbPath == "" {
		return SubagentDetail{Reason: "Its conversation database hasn't been found yet."}
	}
	evs, err := readAgySubagentEvents(ctx, dbPath, j.AgentTaskID)
	if err != nil {
		return SubagentDetail{Reason: "Its conversation database can't be read: " + err.Error()}
	}
	return SubagentDetailFromEvents(evs, j.AgentType, false)
}
