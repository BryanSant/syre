package observe

import (
	"bytes"
	"io"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// claudePendingTailMax bounds how much of a transcript's end is read for the call a
// permission prompt asks about. A turn that began further back gives none.
const claudePendingTailMax = 8 << 20

// claudeApprovePrefix starts the waitingFor of a tool permission prompt in claude's
// sessions/<pid>.json ("approve Bash"): what follows is the tool's name.
const claudeApprovePrefix = "approve "

// claudePendingRead is the pending call read for one waiting transcript, and what it was
// read from: the same file and prompt give the same answer without another read.
type claudePendingRead struct {
	size    int64
	mod     time.Time
	waiting string
	call    *protocol.ObservedPendingCall
}

// pendingCall is the tool call live session s's permission prompt asks about (nil when
// it shows none, or the call cannot be told with certainty), kept in now for the next
// discovery.
func (c *ClaudeSource) pendingCall(s Session, now map[string]claudePendingRead) *protocol.ObservedPendingCall {
	tool, ok := strings.CutPrefix(s.Waiting, claudeApprovePrefix)
	if !ok || s.Status != protocol.ChatStatusAwaitingDecision || s.Path == "" || strings.TrimSpace(tool) == "" {
		return nil
	}
	c.mu.Lock()
	prev, had := c.pending[s.Path]
	c.mu.Unlock()
	if !had || prev.size != s.Size || !prev.mod.Equal(s.ModTime) || prev.waiting != s.Waiting {
		prev = claudePendingRead{size: s.Size, mod: s.ModTime, waiting: s.Waiting}
		if tail, whole, err := readTail(s.Path, claudePendingTailMax); err == nil {
			prev.call = claudePendingCall(tail, whole, tool)
		}
	}
	now[s.Path] = prev
	return prev.call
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

// claudePendingCall finds, in the transcript records lines (the whole file when whole,
// else its end), the tool call a permission prompt for tool asks about. claude writes an
// assistant message's tool_use to the transcript before it asks, and the call's
// tool_result only once the call ran or was refused, so the call asked about is one of
// the turn's calls with no result yet. It is told with certainty only when:
//
//   - the turn's start is in lines (a typed prompt, an interruption or a turn's end
//     before the call, or the file's start): a call from before the cut is not missed;
//   - exactly one call of the turn with no result is a call of tool;
//   - no Agent (Task) call of the turn is still running: a sub-agent's prompt shows as
//     the session's, and its call is in the sub-agent's own transcript.
//
// Anything else gives nil.
func claudePendingCall(lines []byte, whole bool, tool string) *protocol.ObservedPendingCall {
	type openCall struct {
		id, name string
		input    []byte
	}
	var open []openCall
	turnSeen := whole
	newTurn := func() { open, turnSeen = open[:0], true }
	for line := range bytes.Lines(lines) {
		var r claudeRecord
		if unmarshal(line, &r) != nil || r.IsSidechain {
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
					open = append(open, openCall{id: b.ID, name: b.Name, input: b.Input})
				}
			}
		}
	}
	if !turnSeen {
		return nil
	}
	var match *openCall
	for i := range open {
		switch o := &open[i]; {
		case o.name == "Agent" || o.name == "Task":
			return nil
		case o.name == tool && match != nil:
			return nil
		case o.name == tool:
			match = o
		}
	}
	if match == nil {
		return nil
	}
	tc := chat.ClaudeToolCall(match.id, match.name, match.input)
	// The whole input, not the cut one a transcript shows: the command is carried whole
	// or not at all.
	tc.Input = chat.Redact(string(match.input))
	return protocol.ObservedPendingCallOf(tc, "")
}
