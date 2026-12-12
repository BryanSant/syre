package observe

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// claudePendingTailMax bounds how much of a transcript's end is read for the call a
// permission prompt asks about. A turn that began further back gives none.
const claudePendingTailMax = 8 << 20

// claudeApprovePrefix starts the waitingFor of a tool permission prompt in claude's
// sessions/<pid>.json ("approve Bash"): what follows is the tool's name.
const claudeApprovePrefix = "approve "

// claudePendingRead is the pending call read for one waiting transcript, and what it was
// read from: the same file, sub-agent transcripts and prompt give the same answer without
// another read.
type claudePendingRead struct {
	size       int64
	mod        time.Time
	subVersion int64
	waiting    string
	call       *protocol.ObservedPendingCall
}

// pendingCall is the tool call live session s's permission prompt asks about (nil when
// it shows none, or the call cannot be told with certainty), kept in now for the next
// discovery.
func (c *ClaudeSource) pendingCall(s Session, now map[string]claudePendingRead) *protocol.ObservedPendingCall {
	tool, ok := strings.CutPrefix(s.Waiting, claudeApprovePrefix)
	if !ok || s.Status != protocol.ChatStatusAwaitingDecision || s.Path == "" || strings.TrimSpace(tool) == "" {
		return nil
	}
	subVer := claudeSubagentPendingVersion(s.Path)
	c.mu.Lock()
	prev, had := c.pending[s.Path]
	c.mu.Unlock()
	if !had || prev.size != s.Size || !prev.mod.Equal(s.ModTime) || prev.subVersion != subVer || prev.waiting != s.Waiting {
		prev = claudePendingRead{size: s.Size, mod: s.ModTime, subVersion: subVer, waiting: s.Waiting}
		if tail, whole, err := readTail(s.Path, claudePendingTailMax); err == nil {
			prev.call = claudePendingCallForSession(s.Path, tail, whole, tool)
		}
	}
	now[s.Path] = prev
	return prev.call
}

// claudeSubagentPendingVersion combines the file versions of unfinished sub-agent
// transcripts under sessionPath so pendingCall re-reads when a sub-agent writes a new
// tool_use even while the parent transcript is unchanged.
func claudeSubagentPendingVersion(sessionPath string) int64 {
	if sessionPath == "" {
		return 0
	}
	files, _ := filepath.Glob(filepath.Join(claudeSubagentsDir(sessionPath), "agent-*.jsonl"))
	var ver int64
	for _, tr := range files {
		if readClaudeSubagentMeta(tr).Finished {
			continue
		}
		info, err := os.Stat(tr)
		if err != nil {
			continue
		}
		ver ^= fileVersion(info)
	}
	return ver
}

// readTail reads the last limit bytes of path from the start of a line; whole says they
// are the whole file.
func readTail(path string, limit int64) (tail []byte, whole bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	start := max(0, info.Size()-limit)
	buf, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return nil, false, err
	}
	if start == 0 {
		return buf, true, nil
	}
	// The cut falls inside a record: start after it.
	i := bytes.IndexByte(buf, '\n')
	if i < 0 {
		return nil, false, nil
	}
	return buf[i+1:], false, nil
}

type claudeOpenCall struct {
	id, name string
	input    []byte
	note     string
}

// claudeOpenToolCalls scans transcript records lines (the whole file when whole, else
// its end) and returns the tool_use calls of the latest turn that have no tool_result
// yet, along with whether the turn's start was seen inside lines. includeSidechain is
// false for a parent transcript and true for a sub-agent transcript (whose records are
// all marked isSidechain).
func claudeOpenToolCalls(lines []byte, whole, includeSidechain bool) (open []claudeOpenCall, turnSeen bool) {
	turnSeen = whole
	newTurn := func() { open, turnSeen = open[:0], true }
	for line := range bytes.Lines(lines) {
		var r claudeRecord
		if unmarshal(line, &r) != nil || (!includeSidechain && r.IsSidechain) {
			continue
		}
		switch r.Type {
		case "system":
			if r.Subtype == "turn_duration" || r.Subtype == "stop_hook_summary" {
				newTurn()
			}
		case "user":
			if r.IsMeta || r.IsCompactSummary {
				continue
			}
			var m claudeRecMessage
			if unmarshal(r.Message, &m) != nil {
				continue
			}
			var text []string
			for _, b := range m.blocks() {
				switch b.Type {
				case "tool_result":
					for i, o := range open {
						if o.id == b.ToolUseID {
							open = append(open[:i], open[i+1:]...)
							break
						}
					}
				case "text":
					text = append(text, b.Text)
				}
			}
			prompt := strings.TrimSpace(strings.Join(text, "\n"))
			switch {
			case prompt == "", strings.HasPrefix(prompt, "<command-name>"), strings.HasPrefix(prompt, "<local-command"):
			case r.Origin.Kind == "task-notification" || isClaudeTaskNotification(prompt):
				// A background job's end, told to the agent in the turn it is in.
			default:
				newTurn() // a typed prompt, or the interruption that ended the turn
			}
		case "assistant":
			var m claudeRecMessage
			if r.IsAPIError || unmarshal(r.Message, &m) != nil {
				continue
			}
			for _, b := range m.blocks() {
				if b.Type == "tool_use" && b.ID != "" {
					open = append(open, claudeOpenCall{id: b.ID, name: b.Name, input: b.Input})
				}
			}
		}
	}
	return open, turnSeen
}

// claudePendingCall finds, in the transcript records lines (the whole file when whole,
// else its end), the tool call a permission prompt for tool asks about. claude writes an
// assistant message's tool_use to the transcript before it asks, and the call's
// tool_result only once the call ran or was refused, so the call asked about is one of
// the turn's calls with no result yet. It is told with certainty only when:
//
//   - the turn's start is in lines (a typed prompt, an interruption or a turn's end
//     before the call, or the file's start): a call from before the cut is not missed;
//   - exactly one call of the turn with no result is a call of tool;
//   - no Agent (Task) call of the turn is still running (claudePendingCallForSession
//     also inspects unfinished sub-agent transcripts when sessionPath is given).
//
// Anything else gives nil.
func claudePendingCall(lines []byte, whole bool, tool string) *protocol.ObservedPendingCall {
	return claudePendingCallForSession("", lines, whole, tool)
}

// claudePendingCallForSession finds the pending tool call for tool across the parent
// transcript (lines) and, when sessionPath is non-empty, any unfinished sub-agent
// transcripts under <session>/subagents/agent-*.jsonl (including background sub-agents
// whose parent Agent call has already returned). Only an unambiguous single match across
// the parent and all unfinished sub-agents is returned; sub-agent calls carry provenance
// in ObservedPendingCall.Note.
func claudePendingCallForSession(sessionPath string, lines []byte, whole bool, tool string) *protocol.ObservedPendingCall {
	open, turnSeen := claudeOpenToolCalls(lines, whole, false)
	if !turnSeen {
		return nil
	}
	hasOpenAgent := false
	var matches []claudeOpenCall
	for _, o := range open {
		switch o.name {
		case "Agent", "Task":
			hasOpenAgent = true
		case tool:
			matches = append(matches, o)
		}
	}
	subFiles := claudeUnfinishedSubagents(sessionPath)
	if hasOpenAgent && len(subFiles) == 0 {
		// An Agent/Task call is open in the parent, but no sub-agent transcript is
		// available to check: do not guess that a parent call is the one prompting.
		return nil
	}
	for _, tr := range subFiles {
		subTail, subWhole, err := readTail(tr, claudePendingTailMax)
		if err != nil {
			continue
		}
		subOpen, subTurnSeen := claudeOpenToolCalls(subTail, subWhole, true)
		if !subTurnSeen {
			continue
		}
		note := claudeSubagentNote(readClaudeSubagentMeta(tr))
		for _, o := range subOpen {
			if o.name == tool {
				o.note = note
				matches = append(matches, o)
			}
		}
	}
	if len(matches) != 1 {
		return nil
	}
	match := matches[0]
	tc := chat.ClaudeToolCall(match.id, match.name, match.input)
	// The whole input, not the cut one a transcript shows: the command is carried whole
	// or not at all.
	tc.Input = chat.Redact(string(match.input))
	call := protocol.ObservedPendingCallOf(tc, "")
	if call != nil && match.note != "" {
		if call.Note == "" {
			call.Note = match.note
		} else {
			call.Note = match.note + " · " + call.Note
		}
	}
	return call
}

// claudeUnfinishedSubagents returns the transcript paths of unfinished sub-agents for
// sessionPath (nil when sessionPath is empty or has no subagents directory).
func claudeUnfinishedSubagents(sessionPath string) []string {
	if sessionPath == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(claudeSubagentsDir(sessionPath), "agent-*.jsonl"))
	var out []string
	for _, tr := range files {
		if !readClaudeSubagentMeta(tr).Finished {
			out = append(out, tr)
		}
	}
	return out
}

// claudeSubagentNote describes the sub-agent that requested a permission prompt.
func claudeSubagentNote(meta claudeSubagentMeta) string {
	desc := textutil.Clip(textutil.FirstLine(strings.TrimSpace(meta.Description)), 80)
	kind := strings.TrimSpace(meta.AgentType)
	switch {
	case desc != "" && kind != "":
		return "From " + kind + " subagent: " + desc
	case desc != "":
		return "From subagent: " + desc
	case kind != "":
		return "From " + kind + " subagent"
	default:
		return "From subagent"
	}
}
