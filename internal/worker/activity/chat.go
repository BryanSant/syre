// Package activity derives a session's live activity (thinking, working, speaking, asking,
// blocked, queued, done, error) from what syred already sees of it, and publishes it to
// the hub at a bounded rate. See docs/design/activity.md.
package activity

import (
	"cmp"
	"encoding/json/v2"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/nowline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// maxLabel caps Label (runes).
const maxLabel = 120

// maxJoined caps how many concurrently running tool calls one label lists.
const maxJoined = 4

// rateWindow is the span over which the speaking output rate is measured.
const rateWindow = 2 * time.Second

// charsPerToken estimates tokens from streamed text (no engine reports per-delta tokens).
const charsPerToken = 4.0

// userToolRe matches tools whose call means the agent is waiting for the user: Syre's
// own MCP tools, however the agent names them (mcp__syre__ask_user, syre.ask_user,
// "syre: ask_user").
var userToolRe = regexp.MustCompile(`(^|[^a-z0-9])(ask_user|request_user_action)($|[^a-z0-9_])`)

// IsUserTool reports whether a tool call (by name or title) waits for the user.
func IsUserTool(name string) bool {
	return name != "" && userToolRe.MatchString(strings.ToLower(name))
}

// IsSubagentTool reports whether a tool call starts a sub-agent (claude's Task, renamed
// Agent in newer versions).
func IsSubagentTool(name string) bool {
	return name == "Task" || name == "Agent"
}

type runningTool struct {
	id, name, label string
	asks            bool
	subagent        bool
	// command is a shell call's command ("" for other tools) and at when it started: the
	// shell process running it nests under the caller (ownership.Call).
	command string
	at      time.Time
}

// newRunningTool is the running state of tool call tc, started at now.
func newRunningTool(tc *protocol.AgentToolCall, now time.Time) runningTool {
	rt := runningTool{id: tc.ID, name: tc.Name, label: firstNonEmpty(tc.Title, tc.Name), asks: IsUserTool(tc.Name) || IsUserTool(tc.Title),
		subagent: IsSubagentTool(tc.Name), at: now}
	rt.command, _ = ShellCommand(tc)
	return rt
}

// ShellCommand is the command a shell tool call runs (claude's Bash and PowerShell,
// any agent's execute kind): from its input's "command", else its title ("Run: …").
func ShellCommand(tc *protocol.AgentToolCall) (string, bool) {
	if tc == nil || tc.Kind != "execute" && tc.Name != "Bash" && tc.Name != "PowerShell" {
		return "", false
	}
	var in struct {
		Command string `json:"command"`
	}
	if json.Unmarshal([]byte(tc.Input), &in) == nil && in.Command != "" {
		return in.Command, true
	}
	return strings.TrimPrefix(tc.Title, "Run: "), true
}

// subagent is the live state of one sub-agent, keyed by the parent's tool call id.
type subagent struct {
	id, title string
	// parent is the sub-agent whose tool call started this one ("" for the session's).
	parent    string
	taskID    string
	agentType string
	state     protocol.ActivityState
	label     string
	startedAt time.Time
	since     time.Time
	tools     []runningTool
	pending   map[string]string // open elicitations: id → question
	// background: it runs on after its Task call returns and after the turn, until the
	// agent reports it done (EventSubagent).
	background bool
}

type rateSample struct {
	at    time.Time
	chars int
}

// maxTurnMsgBuf caps the buffered tail of streamed assistant text used to extract the
// settlement paragraph when a turn ends without a final EventMessage.
const maxTurnMsgBuf = 16 * 1024

// Chat derives the activity of one agent chat from its normalized event stream
// (protocol.AgentChatEvent), the same for every engine. It is not safe for concurrent use;
// the chat manager calls it under the chat's lock.
type Chat struct {
	chatID string

	state                   protocol.ActivityState
	tool, label, settlement string
	since                   time.Time

	turnLastMsg string
	turnMsgBuf  strings.Builder

	tools     []runningTool // running tool calls, in start order
	pending   map[string]string
	subs      []*subagent       // running sub-agents, in start order
	elicitSub map[string]string // elicitation id → sub-agent id
	suspended bool
	// jobs are the background shells the agent reported (EventJob), in start order;
	// finished ones stay jobLinger with their result.
	jobs    []protocol.ActivityNode
	samples []rateSample
	tps     float64
	seen    bool
}

// NewChat returns a deriver for chatID.
func NewChat(chatID string) *Chat {
	return &Chat{chatID: chatID, pending: map[string]string{}, elicitSub: map[string]string{}}
}

// Observe folds one event in and reports whether the activity changed (state, tool,
// label or output rate).
func (c *Chat) Observe(ev protocol.AgentChatEvent, now time.Time) bool {
	before := c.view()
	beforeTPS := c.tps
	beforeSubs := c.subsSig()
	if ev.Kind == protocol.EventSubagent {
		c.onSubagentEvent(ev.Subagent, now)
		return c.state != "" && c.subsSig() != beforeSubs
	}
	if ev.Kind == protocol.EventJob {
		return c.onJob(ev.Job, now) && c.state != ""
	}
	c.pruneJobs(now)
	if ev.ParentToolCallID != "" && c.onSubagent(ev, now) {
		subsChanged := c.subsSig() != beforeSubs
		if c.view() != before {
			c.since = now
			return c.state != ""
		}
		return subsChanged && c.state != ""
	}
	switch ev.Kind {
	case protocol.EventStatus:
		c.onStatus(ev)
	case protocol.EventThoughtDelta:
		c.tools = nil // the model generates again: earlier tool calls are over
		c.set(protocol.ActivityThinking, "", "")
	case protocol.EventMessageDelta:
		c.tools = nil
		c.set(protocol.ActivitySpeaking, "", "")
		c.addChars(utf8.RuneCountInString(ev.Text), now)
		c.appendTurnDelta(ev.Text)
	case protocol.EventMessage:
		if strings.TrimSpace(ev.Text) != "" {
			c.turnLastMsg = ev.Text
			c.turnMsgBuf.Reset()
		}
		// The reply (or this part of it) is complete; the model may go on with tools.
		if c.state == protocol.ActivitySpeaking {
			c.set(protocol.ActivityThinking, "", "")
		}
	case protocol.EventToolCall:
		c.onTool(ev.ToolCall, now)
	case protocol.EventElicitation:
		if el := ev.Elicitation; el != nil {
			c.pending[el.ID] = firstNonEmpty(el.Title, el.Detail, string(el.Kind))
		}
		c.settle()
	case protocol.EventElicitationOK:
		if el := ev.Elicitation; el != nil {
			delete(c.pending, el.ID)
			if sid, ok := c.elicitSub[el.ID]; ok {
				delete(c.elicitSub, el.ID)
				for _, s := range c.subs {
					if s.id == sid {
						delete(s.pending, el.ID)
						s.settle(now)
					}
				}
			}
		}
		c.settle()
	case protocol.EventTurnEnd:
		settlement := c.consumeSettlement()
		c.endTurn()
		switch ev.StopReason {
		case protocol.StopError:
			c.set(protocol.ActivityError, "", "The turn failed")
		case protocol.StopCancelled:
			c.set(protocol.ActivityDone, "", "Cancelled")
			c.settlement = settlement
		case protocol.StopMaxTokens:
			c.set(protocol.ActivityDone, "", "Stopped at the output limit")
			c.settlement = settlement
		case protocol.StopRefusal:
			c.set(protocol.ActivityDone, "", "The model declined")
			c.settlement = settlement
		case protocol.StopEndTurn, protocol.StopMaxTurns, protocol.StopInferredIdle, "":
			c.set(protocol.ActivityDone, "", "")
			c.settlement = settlement
		}
	case protocol.EventError:
		label := "Failed"
		if ev.Error != nil && ev.Error.Message != "" {
			label = ev.Error.Message
		}
		c.clearTurnText()
		c.endTurn()
		c.set(protocol.ActivityError, "", label)
	case protocol.EventSessionReady, protocol.EventPlan, protocol.EventUsage, protocol.EventRateLimit,
		protocol.EventSubagent, protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle,
		protocol.EventSyreNote, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
		return false
	}
	if c.state == "" {
		return false
	}
	if c.state != protocol.ActivityDone {
		c.settlement = ""
	}
	if c.state == protocol.ActivitySpeaking {
		c.tps = c.rate(now)
	} else {
		c.tps, c.samples = 0, nil
	}
	if !c.seen || c.view() != before {
		c.seen = true
		c.since = now
		return true
	}
	return c.tps != beforeTPS || c.subsSig() != beforeSubs
}

// onSubagentEvent folds the agent's own report of a sub-agent's lifecycle.
func (c *Chat) onSubagentEvent(sa *protocol.AgentSubagent, now time.Time) {
	if sa == nil || sa.ID == "" {
		return
	}
	if sa.Status == protocol.SubagentDone {
		c.dropSub(sa.ID)
		return
	}
	s := c.sub(sa.ID, now)
	if t := oneLine(sa.Title); t != "" {
		s.title = t
	}
	if sa.TaskID != "" {
		s.taskID = sa.TaskID
	}
	if sa.AgentType != "" {
		s.agentType = sa.AgentType
	}
	if sa.Background {
		s.background = true
	}
	if sa.Label != "" && len(s.tools) == 0 && len(s.pending) == 0 {
		s.set(protocol.ActivityWorking, sa.Label, now)
	}
}

// onSubagent folds an event of a sub-agent into its state. It reports false for events
// that are not about a sub-agent's live state (they take the normal path).
func (c *Chat) onSubagent(ev protocol.AgentChatEvent, now time.Time) bool {
	switch ev.Kind {
	case protocol.EventThoughtDelta, protocol.EventMessageDelta, protocol.EventMessage, protocol.EventToolCall,
		protocol.EventElicitation:
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventPlan, protocol.EventElicitationOK,
		protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent,
		protocol.EventJob, protocol.EventError, protocol.EventUserMessage, protocol.EventTitle,
		protocol.EventSyreNote, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
		return false
	}
	s := c.sub(ev.ParentToolCallID, now)
	switch ev.Kind {
	case protocol.EventThoughtDelta:
		s.tools = nil
		s.set(protocol.ActivityThinking, "", now)
	case protocol.EventMessageDelta:
		s.tools = nil
		s.set(protocol.ActivitySpeaking, "", now)
	case protocol.EventMessage:
		if s.state == protocol.ActivitySpeaking {
			s.set(protocol.ActivityThinking, "", now)
		}
	case protocol.EventToolCall:
		tc := ev.ToolCall
		if tc == nil {
			return true
		}
		idx := -1
		for i, t := range s.tools {
			if t.id == tc.ID {
				idx = i
			}
		}
		switch tc.Status {
		case protocol.ToolCompleted, protocol.ToolFailed:
			if idx >= 0 {
				s.tools = append(s.tools[:idx], s.tools[idx+1:]...)
			}
		case protocol.ToolPending, protocol.ToolRunning, "":
			rt := newRunningTool(tc, now)
			rt.asks = false
			if idx >= 0 {
				rt.at = s.tools[idx].at
				s.tools[idx] = rt
			} else {
				s.tools = append(s.tools, rt)
			}
			if rt.subagent {
				// A sub-agent of this sub-agent: it hangs under it.
				c.sub(tc.ID, now).parent = s.id
			}
		}
		s.settle(now)
	case protocol.EventElicitation:
		el := ev.Elicitation
		if el == nil {
			return true
		}
		q := firstNonEmpty(el.Title, el.Detail, string(el.Kind))
		main := q
		if _, rest, named := strings.Cut(q, subagentAsks); named && strings.HasPrefix(q, "Sub-agent") {
			q = rest // already named (SubagentQuestion)
		} else {
			main = SubagentQuestion(s.title, q)
		}
		s.pending[el.ID] = q
		c.elicitSub[el.ID] = s.id
		// The whole session waits for the user: the main state asks too, naming the
		// sub-agent (the Needs-you item shows it).
		c.pending[el.ID] = main
		s.settle(now)
		c.settle()
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventPlan, protocol.EventElicitationOK,
		protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent,
		protocol.EventJob, protocol.EventError, protocol.EventUserMessage, protocol.EventTitle,
		protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	return true
}

const subagentAsks = " asks: "

// SubagentQuestion names the sub-agent that asks q: "Sub-agent “Docs” asks: Allow …?".
func SubagentQuestion(title, q string) string {
	if title == "" {
		return "Sub-agent" + subagentAsks + q
	}
	return "Sub-agent “" + title + "”" + subagentAsks + q
}

// SubagentTitle is the title of the sub-agent started by tool call id ("" if unknown).
func (c *Chat) SubagentTitle(id string) string {
	for _, s := range c.subs {
		if s.id == id {
			return s.title
		}
	}
	for _, t := range c.tools {
		if t.id == id {
			return subagentTitle(t.label)
		}
	}
	return ""
}

// sub returns the sub-agent started by tool call id (created on its first event).
func (c *Chat) sub(id string, now time.Time) *subagent {
	for _, s := range c.subs {
		if s.id == id {
			return s
		}
	}
	title := ""
	for _, t := range c.tools {
		if t.id == id {
			title = subagentTitle(t.label)
		}
	}
	s := &subagent{id: id, title: title, state: protocol.ActivityThinking, startedAt: now, since: now, pending: map[string]string{}}
	c.subs = append(c.subs, s)
	return s
}

// subagentTitle turns the parent's tool label ("Agent: Docs for cache flags") into the
// sub-agent's title.
func subagentTitle(label string) string {
	label = strings.TrimSpace(label)
	for _, p := range []string{"Agent:", "Task:"} {
		if strings.HasPrefix(label, p) {
			return oneLine(strings.TrimSpace(label[len(p):]))
		}
	}
	return oneLine(label)
}

func (c *Chat) findSub(id string) *subagent {
	for _, s := range c.subs {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (c *Chat) dropSub(id string) {
	for i, s := range c.subs {
		if s.id == id {
			for el := range s.pending {
				delete(c.pending, el)
				delete(c.elicitSub, el)
			}
			c.subs = append(c.subs[:i], c.subs[i+1:]...)
			return
		}
	}
}

func (s *subagent) set(state protocol.ActivityState, label string, now time.Time) {
	label = oneLine(label)
	if s.state != state {
		s.since = now
	}
	s.state, s.label = state, label
}

func (s *subagent) settle(now time.Time) {
	for _, q := range s.pending {
		s.set(protocol.ActivityAsking, q, now)
		return
	}
	if n := len(s.tools); n > 0 {
		s.set(protocol.ActivityWorking, s.tools[n-1].label, now)
		return
	}
	if s.state == protocol.ActivityWorking || s.state == protocol.ActivityAsking {
		s.set(protocol.ActivityThinking, "", now)
	}
}

// subsSig is a comparable summary of the sub-agents' visible state.
func (c *Chat) subsSig() string {
	if len(c.subs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range c.subs {
		b.WriteString(s.id)
		b.WriteByte(0)
		b.WriteString(s.title)
		b.WriteByte(0)
		b.WriteString(string(s.state))
		b.WriteByte(0)
		b.WriteString(s.label)
		b.WriteByte(1)
	}
	return b.String()
}

func (c *Chat) onStatus(ev protocol.AgentChatEvent) {
	switch ev.Status {
	case protocol.ChatStatusStarting:
		c.clearTurnText()
		c.set(protocol.ActivityQueued, "", firstNonEmpty(ev.Text, "Starting the agent"))
	case protocol.ChatStatusWorking:
		c.suspended = false
		switch c.state {
		case protocol.ActivityThinking, protocol.ActivityWorking, protocol.ActivitySpeaking, protocol.ActivityAsking:
			// Already in the turn: a status note ("compacting", a restart) changes nothing.
			if ev.Text != "" && c.state == protocol.ActivityThinking {
				c.label = oneLine(ev.Text)
			}
		case protocol.ActivityBlocked, protocol.ActivityQueued, protocol.ActivityDone, protocol.ActivityError, "":
			c.clearTurnText()
			c.tools = nil
			c.pending = map[string]string{}
			c.set(protocol.ActivityThinking, "", "")
		}
	case protocol.ChatStatusAwaitingDecision:
		c.suspended = false
		if len(c.pending) == 0 && !c.toolAsks() {
			c.set(protocol.ActivityAsking, "", firstNonEmpty(ev.Text, "Waiting for you"))
		} else {
			c.settle()
		}
	case protocol.ChatStatusSuspended:
		c.suspended = true
		c.set(protocol.ActivityBlocked, "", "Suspended")
	case protocol.ChatStatusDone, protocol.ChatStatusIdle:
		if c.state == protocol.ActivityQueued || c.state == "" {
			// The engine came up with no turn running (or was closed before one).
			c.clearTurnText()
			c.endTurn()
			c.set(protocol.ActivityDone, "", protocol.ActivityReadyLabel)
		} else if !protocol.ActivityTerminal(c.state) {
			settlement := c.consumeSettlement()
			c.endTurn()
			c.set(protocol.ActivityDone, "", "")
			c.settlement = settlement
		}
	case protocol.ChatStatusFailed:
		c.clearTurnText()
		c.endTurn()
		c.set(protocol.ActivityError, "", firstNonEmpty(ev.Text, "Failed"))
	case protocol.ChatStatusCancelled:
		settlement := c.consumeSettlement()
		c.endTurn()
		c.set(protocol.ActivityDone, "", "Cancelled")
		c.settlement = settlement
	case protocol.ChatStatusReady, protocol.ChatStatusDormant, protocol.ChatStatusReleased, "":
		// The hub's own statuses, never an engine's: ready before the chat's first
		// message, dormant and released after syred closed its engine.
	}
}

func (c *Chat) onTool(tc *protocol.AgentToolCall, now time.Time) {
	if tc == nil {
		return
	}
	idx := -1
	for i, t := range c.tools {
		if t.id == tc.ID {
			idx = i
		}
	}
	switch tc.Status {
	case protocol.ToolCompleted, protocol.ToolFailed:
		if idx >= 0 {
			c.tools = append(c.tools[:idx], c.tools[idx+1:]...)
		}
		// A sub-agent ends with its parent's tool result, unless it runs in the background.
		if s := c.findSub(tc.ID); s != nil && !s.background {
			c.dropSub(tc.ID)
		}
		if len(c.tools) == 0 && len(c.pending) == 0 {
			// The result goes back to the model.
			c.set(protocol.ActivityThinking, "", "")
			return
		}
	case protocol.ToolPending, protocol.ToolRunning, "":
		rt := newRunningTool(tc, now)
		if idx >= 0 {
			rt.at = c.tools[idx].at
			c.tools[idx] = rt
		} else {
			c.tools = append(c.tools, rt)
		}
		if rt.subagent {
			// The sub-agent shows from its start, thinking, titled by its description.
			s := c.sub(tc.ID, now)
			if t := subagentTitle(rt.label); t != "" && t != tc.Name {
				s.title = t
			}
		}
	}
	c.settle()
}

// settle picks the state implied by open elicitations and running tools.
func (c *Chat) settle() {
	if c.suspended {
		return
	}
	for _, t := range c.pending {
		c.set(protocol.ActivityAsking, "", t)
		return
	}
	for i := len(c.tools) - 1; i >= 0; i-- {
		if c.tools[i].asks {
			c.set(protocol.ActivityAsking, c.tools[i].name, "")
			return
		}
	}
	if n := len(c.tools); n > 0 {
		t := c.tools[n-1]
		if n == 1 {
			c.set(protocol.ActivityWorking, t.name, t.label)
			return
		}
		// Calls running at once (three Reads): every label, so the now line can say
		// "reading 3 files". Each part is one short line; the latest is last.
		from := max(0, n-maxJoined)
		parts := make([]string, 0, n-from)
		for _, rt := range c.tools[from:] {
			parts = append(parts, oneLine(rt.label))
		}
		c.state, c.tool, c.label = protocol.ActivityWorking, t.name, strings.Join(parts, nowline.Separator)
		return
	}
	if c.state == protocol.ActivityAsking || c.state == protocol.ActivityWorking {
		c.set(protocol.ActivityThinking, "", "")
	}
}

func (c *Chat) toolAsks() bool {
	for _, t := range c.tools {
		if t.asks {
			return true
		}
	}
	return false
}

func (c *Chat) endTurn() {
	c.tools = nil
	c.pending = map[string]string{}
	c.elicitSub = map[string]string{}
	c.suspended = false
	// Background sub-agents outlive the turn; the others ended with it.
	var keep []*subagent
	for _, s := range c.subs {
		if s.background {
			s.tools, s.pending = nil, map[string]string{}
			keep = append(keep, s)
		}
	}
	c.subs = keep
}

// waiting reports a parent whose running tool calls all start sub-agents.
func (c *Chat) waiting() bool {
	if c.state != protocol.ActivityWorking || len(c.tools) == 0 {
		return false
	}
	for _, t := range c.tools {
		if !t.subagent {
			return false
		}
	}
	return true
}

func (c *Chat) set(state protocol.ActivityState, tool, label string) {
	c.state, c.tool, c.label = state, tool, oneLine(label)
	if state != protocol.ActivityDone {
		c.settlement = ""
	}
}

func (c *Chat) appendTurnDelta(text string) {
	if text == "" {
		return
	}
	c.turnMsgBuf.WriteString(text)
	if c.turnMsgBuf.Len() > maxTurnMsgBuf {
		s := c.turnMsgBuf.String()
		keep := s[len(s)-maxTurnMsgBuf/2:]
		// Advance to a valid UTF-8 rune boundary.
		for len(keep) > 0 && !utf8.RuneStart(keep[0]) {
			keep = keep[1:]
		}
		c.turnMsgBuf.Reset()
		c.turnMsgBuf.WriteString(keep)
	}
}

func (c *Chat) clearTurnText() {
	c.turnLastMsg = ""
	c.turnMsgBuf.Reset()
}

func (c *Chat) consumeSettlement() string {
	// Prefer turnMsgBuf when non-empty (deltas arrived after any earlier EventMessage);
	// EventMessage clears turnMsgBuf and stores the finalized text in turnLastMsg.
	raw := firstNonEmpty(c.turnMsgBuf.String(), c.turnLastMsg)
	c.clearTurnText()
	return protocol.ExtractLastParagraph(raw, protocol.MaxSettlementRunes)
}

func (c *Chat) addChars(n int, now time.Time) {
	if n <= 0 {
		return
	}
	c.samples = append(c.samples, rateSample{at: now, chars: n})
}

// rate is the output rate over the last rateWindow (tokens/s, one decimal).
func (c *Chat) rate(now time.Time) float64 {
	cut := now.Add(-rateWindow)
	i := 0
	for i < len(c.samples) && c.samples[i].at.Before(cut) {
		i++
	}
	c.samples = c.samples[i:]
	if len(c.samples) == 0 {
		return 0
	}
	chars := 0
	for _, s := range c.samples {
		chars += s.chars
	}
	span := now.Sub(c.samples[0].at)
	if span < 250*time.Millisecond {
		// Too little to measure: one chunk over a nominal quarter second.
		span = 250 * time.Millisecond
	}
	tps := float64(chars) / charsPerToken / span.Seconds()
	return float64(int(tps*10+0.5)) / 10
}

type view struct {
	state                   protocol.ActivityState
	tool, label, settlement string
}

func (c *Chat) view() view { return view{c.state, c.tool, c.label, c.settlement} }

// Activity returns the current activity ("" State before the first meaningful event).
func (c *Chat) Activity(now time.Time) protocol.SessionActivity {
	a := protocol.SessionActivity{
		ChatID:       c.chatID,
		State:        c.state,
		Tool:         c.tool,
		Label:        c.label,
		Settlement:   c.settlement,
		TokensPerSec: c.tps,
		Waiting:      c.waiting(),
		Source:       protocol.ActivitySourceStream,
		Since:        c.since.UTC(),
		At:           now.UTC(),
	}
	if len(c.jobs) == 0 && len(c.subs) == 0 {
		return a
	}
	// The reported jobs and sub-agents as one tree: the publisher merges it with the
	// process tree (ownership.Build).
	at := make(map[string]int, len(c.jobs))
	a.Nodes = make([]protocol.ActivityNode, 0, len(c.jobs)+len(c.subs))
	for _, j := range c.jobs {
		at[j.ID] = len(a.Nodes)
		if j.ToolCallID != "" {
			at[j.ToolCallID] = len(a.Nodes)
		}
		a.Nodes = append(a.Nodes, j)
	}
	for _, s := range c.subs {
		if i, ok := at[s.id]; ok {
			// The agent reported the sub-agent as a job too (a background Agent call):
			// one node, which shows what the sub-agent does now while it runs.
			n := &a.Nodes[i]
			if st := AgentNodeState(s.state); !n.Finished() && st != "" {
				n.State, n.Label, n.Since = st, s.label, s.since.UTC()
			}
			n.ParentID = cmp.Or(n.ParentID, s.parent)
			n.Title = cmp.Or(n.Title, s.title)
			n.AgentType = cmp.Or(n.AgentType, s.agentType)
			n.AgentTaskID = cmp.Or(n.AgentTaskID, s.taskID)
			n.HasOutput = true
			continue
		}
		startedAt := cmp.Or(s.startedAt, s.since)
		a.Nodes = append(a.Nodes, protocol.ActivityNode{
			ID:          s.id,
			ParentID:    s.parent,
			Kind:        protocol.NodeSubagent,
			Title:       s.title,
			AgentType:   s.agentType,
			Background:  s.background,
			State:       cmp.Or(AgentNodeState(s.state), protocol.NodeThinking),
			Label:       s.label,
			StartedAt:   startedAt.UTC(),
			Since:       s.since.UTC(),
			ToolCallID:  s.id,
			AgentTaskID: s.taskID,
			HasOutput:   true,
			Source:      protocol.NodeSourceAgent,
		})
	}
	return a
}

// Calls are the shell calls in flight, the main loop's and its sub-agents': the shell
// process running one nests under its caller (ownership.Build).
func (c *Chat) Calls() []ownership.Call {
	var out []ownership.Call
	for _, t := range c.tools {
		if t.command != "" {
			out = append(out, ownership.Call{ID: t.id, Command: t.command, At: t.at})
		}
	}
	for _, s := range c.subs {
		for _, t := range s.tools {
			if t.command != "" {
				out = append(out, ownership.Call{Owner: s.id, ID: t.id, Command: t.command, At: t.at})
			}
		}
	}
	return out
}

// onJob folds one step of a background job in (SYR-5N1G2); it reports a change.
func (c *Chat) onJob(e *protocol.AgentJob, now time.Time) bool {
	if e == nil {
		return false
	}
	c.pruneJobs(now)
	i := -1
	for k, j := range c.jobs {
		if e.ToolCallID != "" && j.ToolCallID == e.ToolCallID || e.TaskID != "" && j.AgentTaskID == e.TaskID {
			i = k
			break
		}
	}
	if i < 0 {
		if e.Kind == "" || len(c.jobs) >= protocol.MaxNodes {
			return false // a step of a job whose start we never saw
		}
		c.jobs = append(c.jobs, JobNode(e, now))
		i = len(c.jobs) - 1
	}
	ApplyJob(&c.jobs[i], e, now)
	return true
}

// pruneJobs drops finished jobs that lingered.
func (c *Chat) pruneJobs(now time.Time) {
	keep := c.jobs[:0]
	for _, j := range c.jobs {
		if !j.Finished() || now.Sub(j.EndedAt) < JobLinger {
			keep = append(keep, j)
		}
	}
	c.jobs = keep
}

// oneLine collapses whitespace and caps s at maxLabel runes.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxLabel {
		return s
	}
	r := []rune(s)
	return string(r[:maxLabel-1]) + "…"
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
