package worker

import (
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// Inferred idle (docs/design/activity.md, "Inferred idle"): an observed row stuck in
// working goes idle once its agent has clearly stopped working, though its records hold
// no end of turn syred recognises (an interrupt the agent's reader doesn't know yet). It
// applies only to a working status derived from the records: never to one the agent
// published itself (Session.Status: claude's status file, agy's run status, grok 2.0's
// run file, kiro's session.json), nor while the records hold an open tool call (of any
// tool) or an open question, nor ever to an agent whose store records every interrupt
// (observe.InterruptsRecorded: codex, grok 1.0, copilot, muse, pi, opencode and kiro,
// as their recordings show). Such an agent's open turn is open: a model may think for
// many minutes with the agent quiet, and only an end in its records, or its process
// exiting, ends the turn. Otherwise it needs all three, held together for
// inferIdleQuiet:
//
//   - the records are quiet: nothing new from the conversation's records or published
//     status;
//   - no live work in the row's tree: no shell running a command in the foreground, no
//     unfinished sub-agent, no nested agent at work (servers never count);
//   - the agent's own processes are near idle on the CPU at every observation.
//
// A silent ten-minute build keeps its shell busy and a long reply keeps the agent on the
// CPU, so neither trips it. A long model request can: the agent waits on the network,
// as quiet on the CPU and in its records as an interrupted one at its prompt. Nothing
// the process table offers without elevation tells the two apart: the agent keeps its
// provider connection open (pooled) at its prompt too, per-connection traffic counters
// need elevation on Windows and private APIs on macOS, and a process's I/O counters
// miss sockets on macOS and see only a trickle while the model reasons. So the net
// waits longer than a model request runs.

const (
	// inferIdleQuiet is how long the three must hold. A model may reason for minutes
	// before its first word with the agent quiet; ten minutes with no record, nothing
	// running under the agent and an idle agent process is outside any single model
	// request, while a row stuck in working is still corrected within the session. It
	// only ever applies to an agent whose interrupts can go unrecorded, and only while
	// it publishes no status (its own status ends its turns at once).
	inferIdleQuiet = 10 * time.Minute
	// inferIdleCPU is the share of one core under which the agent's own processes count
	// as idle at an observation (the shell tracker samples every DefaultShellInterval).
	// It is the share the passive scan (passiveActiveCPUThreshold) and the shell tracker
	// (shells' busyCPU) already take for busy: an agent CLI waiting at its prompt uses
	// next to none, one streaming, rendering or animating a spinner uses more.
	inferIdleCPU = 0.05
)

// inferStep is what one observation of a row found.
type inferStep int

const (
	// inferNone: the net doesn't apply (an agent that records every interrupt, not
	// working, working as the agent published, a tool call or question open, already
	// inferred, no live process).
	inferNone inferStep = iota
	// inferBusy: something shows work (the tree, the CPU, or nothing to tell by).
	inferBusy
	// inferCalm: all quiet, not yet for inferIdleQuiet.
	inferCalm
	// inferFire: all quiet for inferIdleQuiet: the turn ended.
	inferFire
)

// idleNet is one conversation's inferred-idle state (o.mu held for all of it).
type idleNet struct {
	// trace says whether the conversation's store records every interrupt: if it does,
	// the net never applies.
	trace observe.InterruptTrace
	// heardAt is the last update its records or published status brought; pub the
	// published status then.
	heardAt time.Time
	pub     protocol.ChatStatus
	// calmSince is since when the tree and the CPU have been quiet at every observation.
	calmSince time.Time
	// inferred: the net ended the turn at firedAt, and nothing new came since.
	inferred bool
	firedAt  time.Time
	// open are the tool calls and questions the records started and never ended
	// (openKey): the agent runs a tool or waits for the user, whatever the CPU says.
	open map[openKey]bool
}

// idleFacts is what the process side knows of a row at one observation.
type idleFacts struct {
	// alive: the shell tracker found the row's agent process at its last tick; use is its
	// own CPU then.
	alive bool
	use   shells.AgentUse
	// work names the live work in the row's tree ("" none).
	work string
}

// openKind is what an open item of the records is.
type openKind int

const (
	openTool     openKind = iota // a tool call with no result yet
	openQuestion                 // an elicitation (question, permission) not resolved
)

// openKey names an open item: its kind and the agent's id for it.
type openKey struct {
	kind openKind
	id   string
}

// heard notes an update of the conversation: new records or a change of its published
// status end an inferred idle, and the derivation takes over again.
func (n *idleNet) heard(u observe.Update, now time.Time) {
	if len(u.Events) > 0 || u.Session.Status != n.pub {
		n.inferred = false
	}
	n.heardAt, n.pub, n.trace = now, u.Session.Status, u.Session.Store.Interrupts()
	for _, ev := range u.Events {
		n.note(ev)
	}
}

// note follows the tool calls and questions an event opens or closes, from the
// normalized events every reader emits: a tool call is open from its call (pending,
// running, or no status) until its result (completed, failed), whatever the tool (a
// shell, an MCP tool, a sub-agent, a web fetch). A prompt or a turn end closes them all.
func (n *idleNet) note(ev protocol.AgentChatEvent) {
	switch ev.Kind {
	case protocol.EventElicitation:
		if ev.Elicitation != nil {
			n.mark(openKey{openQuestion, ev.Elicitation.ID}, true)
		}
	case protocol.EventElicitationOK:
		if ev.Elicitation != nil {
			n.mark(openKey{openQuestion, ev.Elicitation.ID}, false)
		}
	case protocol.EventToolCall:
		if ev.ToolCall == nil || ev.ToolCall.ID == "" {
			return
		}
		open := true
		switch ev.ToolCall.Status {
		case protocol.ToolCompleted, protocol.ToolFailed:
			open = false
		case protocol.ToolPending, protocol.ToolRunning:
		}
		n.mark(openKey{openTool, ev.ToolCall.ID}, open)
	case protocol.EventUserMessage, protocol.EventTurnEnd:
		clear(n.open)
	case protocol.EventSessionReady, protocol.EventMessage, protocol.EventMessageDelta, protocol.EventThoughtDelta,
		protocol.EventStatus, protocol.EventPlan, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTitle,
		protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventNotice, protocol.EventSteerHeard,
		protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

func (n *idleNet) mark(k openKey, open bool) {
	if !open {
		delete(n.open, k)
		return
	}
	if n.open == nil {
		n.open = map[openKey]bool{}
	}
	n.open[k] = true
}

// status is the row's status with an inferred idle applied.
func (n *idleNet) status(s protocol.ChatStatus) protocol.ChatStatus {
	if n.inferred && s == protocol.ChatStatusWorking {
		return protocol.ChatStatusIdle
	}
	return s
}

// step takes one observation of a row showing status. A working status the agent
// published (Session.Status: only an agent's own status file or store sets one other
// than done, observe.Session) is the agent's word, never overridden; so is an open turn
// in the records of an agent that records every interrupt.
func (n *idleNet) step(now time.Time, status protocol.ChatStatus, f idleFacts) inferStep {
	if n.trace == observe.InterruptsRecorded || n.inferred || status != protocol.ChatStatusWorking || n.pub == protocol.ChatStatusWorking || !f.alive || len(n.open) > 0 {
		n.calmSince = time.Time{}
		return inferNone
	}
	if f.work != "" || !f.use.Known || f.use.CPU >= inferIdleCPU {
		n.calmSince = time.Time{}
		return inferBusy
	}
	if n.calmSince.IsZero() {
		n.calmSince = now
	}
	if now.Sub(n.calmSince) < inferIdleQuiet || now.Sub(n.heardAt) < inferIdleQuiet {
		return inferCalm
	}
	n.inferred, n.firedAt, n.calmSince = true, now, time.Time{}
	return inferFire
}

// liveWork names the first node of a row's tree that is work its turn waits on ("" none):
// a shell running a command in the foreground, an unfinished sub-agent (its progress goes
// to its own transcript, not the main one), a nested agent CLI not idle at its prompt.
// Servers (MCP, language servers) live as long as the agent and never count; nor does a
// shell the agent sent to the background (a dev server, a watcher) or one that outlived
// its place under the agent.
func liveWork(nodes []protocol.ActivityNode) string {
	for _, n := range nodes {
		if n.Finished() || n.Dangling {
			continue
		}
		switch n.Kind {
		case protocol.NodeShell:
			if !n.Background && n.State == protocol.NodeRunning {
				return "shell " + n.Command
			}
		case protocol.NodeSubagent:
			return "sub-agent " + n.Title
		case protocol.NodeAgent:
			if n.State != protocol.NodeIdle {
				return "agent " + n.Agent
			}
		case protocol.NodeServer:
		}
	}
	return ""
}

// servers counts the live servers of a row's tree (for the log: present, not work).
func servers(rj *rowJobs) int {
	if rj == nil {
		return 0
	}
	n := 0
	for _, node := range rj.sent.Nodes {
		if node.Kind == protocol.NodeServer && !node.Finished() {
			n++
		}
	}
	return n
}

// inferredTurnEnd is the turn end the net reports in a transcript.
func inferredTurnEnd(seq int64, turn string, at time.Time) protocol.AgentChatEvent {
	return protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: protocol.StopInferredIdle, Seq: seq, TurnID: turn, At: at}
}

// inferIdle takes one observation of every row (after the shell tracker's tick and
// tickJobs, which leave each row's tree in rowJobs): a row whose agent clearly stopped
// working ends its turn, as a real turn end would: a turn_end (StopInferredIdle) to the
// transcripts being viewed, then the row idle. use reads the shell tracker; it is called
// without o.mu held. Called with the discovery pass lock held (as Run's passes), so it
// never races resolveRows or pollWatches.
func (o *observedSessions) inferIdle(use func(row string) (shells.AgentUse, bool), send func(protocol.ObservedEvents)) {
	type sample struct {
		use   shells.AgentUse
		alive bool
	}
	samples := map[string]sample{}
	for key := range o.pids() {
		u, ok := use(key)
		samples[key] = sample{u, ok}
	}
	now := o.now()
	type fired struct {
		key, agent, conv string
		pid, servers     int
		quiet, calm      time.Duration
		cpu              float64
	}
	var fires []fired
	var turnEnds []protocol.ObservedEvents
	o.mu.Lock()
	stOf := make(map[string]*observedState, len(o.st))
	for _, st := range o.st {
		stOf[st.conv] = st
	}
	for key, rs := range o.out {
		st := stOf[rs.current]
		if st == nil {
			continue
		}
		smp := samples[key]
		f := idleFacts{alive: smp.alive && st.live, use: smp.use}
		if rj := o.rowJobs[key]; rj != nil {
			f.work = liveWork(rj.sent.Nodes)
		}
		heard, calm := st.idle.heardAt, st.idle.calmSince
		switch st.idle.step(now, st.p.Status, f) {
		case inferNone, inferBusy, inferCalm:
			continue
		case inferFire:
		}
		p := &st.p
		p.Status, p.Tool, p.Waiting, p.PendingCall = st.idle.status(p.Status), "", "", nil
		p.Settlement = protocol.ExtractLastParagraph(st.lastMessage, protocol.MaxSettlementRunes)
		fires = append(fires, fired{key: key, agent: p.Agent, conv: st.conv, pid: rs.proc.PID, quiet: now.Sub(heard),
			calm: now.Sub(calm), cpu: f.use.CPU, servers: servers(o.rowJobs[key])})
		if w := o.watches[key]; w != nil && w.s.ID == st.conv {
			w.seq++
			turnEnds = append(turnEnds, protocol.ObservedEvents{ExternalID: key, Events: []protocol.AgentChatEvent{inferredTurnEnd(w.seq, w.turn, now)}})
		}
	}
	o.mu.Unlock()
	if len(fires) == 0 {
		return
	}
	for _, f := range fires {
		// A firing means this agent's interrupt (or other end of turn) has no reader yet.
		o.logger.Info("observed agent stopped without an end of turn in its records: idle inferred",
			"agent", f.agent, "session", f.conv, "row", f.key, "pid", f.pid,
			"quiet", f.quiet.Round(time.Second), "calm", f.calm.Round(time.Second), "agent_cpu", f.cpu,
			"live_work", "none", "servers", f.servers)
	}
	if send != nil {
		for _, m := range turnEnds {
			send(m)
		}
	}
	o.resolveRows()
}
