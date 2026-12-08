package worker

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// idleRig is one live observed row with an injected clock and fake process facts: the
// row's tree (as the shell tracker reports it) and its agent's own CPU.
type idleRig struct {
	t     *testing.T
	o     *observedSessions
	s     observe.Session
	now   time.Time
	use   shells.AgentUse
	alive bool
	got   []protocol.ExternalSessionPayload
	sent  []protocol.ObservedEvents
}

func newIdleRig(t *testing.T, s observe.Session) *idleRig {
	t.Helper()
	r := &idleRig{t: t, s: s, now: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC), alive: true,
		use: shells.AgentUse{CPU: 0.01, Known: true}}
	r.o = newObservedSessions(observedConfig{Now: func() time.Time { return r.now }, Logger: slog.New(slog.DiscardHandler)}, func(p protocol.ExternalSessionPayload) {
		r.got = append(r.got, p)
	})
	return r
}

func (r *idleRig) handle(evs ...protocol.AgentChatEvent) {
	handleRow(r.o, observe.Update{Session: r.s, Events: evs})
}

// key is the row's key.
func (r *idleRig) key() string {
	r.t.Helper()
	for k := range r.o.pids() {
		return k
	}
	r.t.Fatal("no row with a process")
	return ""
}

// procs sets the row's tree as the shell tracker would, and builds it (tickJobs).
func (r *idleRig) procs(p activity.Procs) {
	r.o.setProcs(r.key(), p)
	r.o.tickJobs(func(protocol.ExternalSessionNodes) {})
}

// run takes n observations a second apart.
func (r *idleRig) run(n int) {
	for range n {
		r.now = r.now.Add(time.Second)
		r.o.inferIdle(func(string) (shells.AgentUse, bool) { return r.use, r.alive },
			func(m protocol.ObservedEvents) { r.sent = append(r.sent, m) })
	}
}

func (r *idleRig) status() protocol.ChatStatus {
	r.t.Helper()
	if len(r.got) == 0 {
		r.t.Fatal("no row reported")
	}
	return r.got[len(r.got)-1].Status
}

func evAt(kind protocol.ChatEventKind, status protocol.ChatStatus, text string) protocol.AgentChatEvent {
	return protocol.AgentChatEvent{Kind: kind, Status: status, Text: text}
}

func toolEv(id, name string, status protocol.ToolCallStatus) protocol.AgentChatEvent {
	return protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: id, Name: name, Status: status}}
}

func node(pid int, kind protocol.NodeKind, cmd string, busy bool) ownership.Proc {
	return ownership.Proc{ProcNode: ownership.ProcNode{PID: pid, Kind: kind}, Command: cmd, Busy: busy}
}

// win is the inferred-idle window in observations (the rig observes once a second).
const win = int(inferIdleQuiet / time.Second)

// An agent whose store records every interrupt keeps an open turn working however long
// the model is silent, the agent idle on the CPU and nothing under it: a long model
// request is no interrupt. Its records end the turn.
func TestRecordedStoreNeverInfersIdle(t *testing.T) {
	for _, store := range observe.Stores {
		if store.Interrupts() != observe.InterruptsRecorded {
			continue
		}
		t.Run(string(store), func(t *testing.T) {
			r := newIdleRig(t, observe.Session{Agent: string(store), Store: store, ID: "s1", Cwd: "/w", PID: 4242, Alive: true})
			r.handle(evAt(protocol.EventUserMessage, "", "think hard"), evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
			r.run(6 * win) // an hour of a quiet model request
			if r.status() != protocol.ChatStatusWorking || len(r.sent) != 0 {
				t.Fatalf("a long model request went %q (%+v)", r.status(), r.sent)
			}
			r.handle(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: protocol.StopCancelled},
				evAt(protocol.EventStatus, protocol.ChatStatusIdle, ""))
			if r.status() != protocol.ChatStatusIdle {
				t.Fatalf("the recorded interrupt: %q, want idle", r.status())
			}
		})
	}
}

// The recorded codex session (Esc mid-reply, observe/testdata/interrupt), read up to its
// interrupt: the model had been answering, the rollout quiet. However long that lasts
// the row stays working; the interrupt's turn_aborted ends it at once.
func TestRecordedCodexSlowRequestThenInterrupt(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("observe", "testdata", "interrupt", "codex-mid-reply.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.Index(raw, []byte(`"type":"turn_aborted"`))
	cut = bytes.LastIndexByte(raw[:cut], '\n') + 1
	r := newIdleRig(t, observe.Session{Agent: "codex", Store: observe.StoreCodex, ID: "s1", Cwd: "/w", PID: 4242, Alive: true})
	r.handle(observe.CodexEvents("s1", raw[:cut])...)
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("before the interrupt: %q, want working", r.status())
	}
	r.run(3 * win)
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("a slow request inferred idle: %q", r.status())
	}
	r.handle(observe.CodexEvents("s1", raw[cut:])...)
	if r.status() != protocol.ChatStatusIdle {
		t.Fatalf("after the interrupt: %q, want idle", r.status())
	}
}

// An agent whose interrupts can go unrecorded, working by its records alone: a model
// request quiet for most of the window stays working, and only a full window of quiet
// ends the turn.
func TestUnrecordedStoreWaitsTheWindow(t *testing.T) {
	r := newIdleRig(t, observe.Session{Agent: "agy", Store: observe.StoreAgy, ID: "s1", Cwd: "/w", PID: 4242, Alive: true})
	r.handle(evAt(protocol.EventUserMessage, "", "think hard"), evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
	r.run(9 * 60) // nine minutes of a quiet model request
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("a nine-minute request inferred idle: %q", r.status())
	}
	r.run(win - 9*60 + 1)
	if r.status() != protocol.ChatStatusIdle {
		t.Fatalf("a full window of quiet: %q, want idle", r.status())
	}
}

func TestInferIdle(t *testing.T) {
	working := []protocol.AgentChatEvent{
		evAt(protocol.EventUserMessage, "", "fix the build"),
		evAt(protocol.EventMessage, "", "Looking.\n\nRunning the tests now."),
		evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""),
	}
	cases := []struct {
		name string
		// published is the status the agent publishes (Session.Status), "" none.
		published protocol.ChatStatus
		evs       []protocol.AgentChatEvent
		procs     activity.Procs
		use       shells.AgentUse
		gone      bool // the tracker found no agent process
		ticks     int
		want      protocol.ChatStatus
	}{
		{name: "quiet, no children, idle CPU", evs: working, ticks: win + 1, want: protocol.ChatStatusIdle},
		{name: "a tick short of the window", evs: working, ticks: win, want: protocol.ChatStatusWorking},
		{name: "silent tool run: a busy shell, idle agent", evs: working, ticks: 3 * win,
			procs: activity.Procs{node(10, protocol.NodeShell, "go test ./...", true)}, want: protocol.ChatStatusWorking},
		{name: "an idle shell is no work", evs: working, ticks: win + 1,
			procs: activity.Procs{node(10, protocol.NodeShell, "bash", false)}, want: protocol.ChatStatusIdle},
		{name: "a dangling busy shell is no work", evs: working, ticks: win + 1,
			procs: activity.Procs{func() ownership.Proc {
				p := node(10, protocol.NodeShell, "npm run dev", true)
				p.Dangling = true
				return p
			}()},
			want: protocol.ChatStatusIdle},
		{name: "MCP servers only, agent busy on the CPU", evs: working, ticks: 3 * win, use: shells.AgentUse{CPU: 0.3, Known: true},
			procs: activity.Procs{node(20, protocol.NodeServer, "npx @playwright/mcp", true), node(21, protocol.NodeServer, "gopls", true)},
			want:  protocol.ChatStatusWorking},
		{name: "MCP servers only, agent idle", evs: working, ticks: win + 1,
			procs: activity.Procs{node(20, protocol.NodeServer, "npx @playwright/mcp", true)}, want: protocol.ChatStatusIdle},
		{name: "a nested agent at work", evs: working, ticks: 3 * win,
			procs: activity.Procs{node(30, protocol.NodeAgent, "grok -p hi", true)}, want: protocol.ChatStatusWorking},
		{name: "CPU at the threshold", evs: working, ticks: 3 * win, use: shells.AgentUse{CPU: inferIdleCPU, Known: true},
			want: protocol.ChatStatusWorking},
		{name: "CPU just under the threshold", evs: working, ticks: win + 1, use: shells.AgentUse{CPU: inferIdleCPU - 0.001, Known: true},
			want: protocol.ChatStatusIdle},
		{name: "CPU unknown", evs: working, ticks: 3 * win, use: shells.AgentUse{}, want: protocol.ChatStatusWorking},
		{name: "process gone", evs: working, ticks: 3 * win, gone: true, want: protocol.ChatStatusWorking},
		{name: "awaiting a decision in the records", ticks: 3 * win, want: protocol.ChatStatusAwaitingDecision,
			evs: append(append([]protocol.AgentChatEvent(nil), working...), evAt(protocol.EventStatus, protocol.ChatStatusAwaitingDecision, "approve Bash"))},
		{name: "published waiting", published: protocol.ChatStatusAwaitingDecision, evs: working, ticks: 3 * win,
			want: protocol.ChatStatusAwaitingDecision},
		// The agent's own word (claude's status file, agy's run status): a long model
		// request at idle CPU stays working.
		{name: "published working", published: protocol.ChatStatusWorking, evs: working, ticks: 3 * win, want: protocol.ChatStatusWorking},
		{name: "published working over idle records", published: protocol.ChatStatusWorking, ticks: 3 * win, want: protocol.ChatStatusWorking,
			evs: append(append([]protocol.AgentChatEvent(nil), working...), evAt(protocol.EventStatus, protocol.ChatStatusIdle, ""))},
		{name: "a permission prompt open", ticks: 3 * win, want: protocol.ChatStatusWorking,
			evs: append(append([]protocol.AgentChatEvent(nil), working...), protocol.AgentChatEvent{Kind: protocol.EventToolCall,
				ToolCall: &protocol.AgentToolCall{ID: "call-1", Name: "bash", Status: protocol.ToolPending}})},
		{name: "a question open", ticks: 3 * win, want: protocol.ChatStatusWorking,
			evs: append(append([]protocol.AgentChatEvent(nil), working...), protocol.AgentChatEvent{Kind: protocol.EventElicitation,
				Elicitation: &protocol.AgentElicitation{ID: "q1", Kind: protocol.ElicitPermission}})},
		{name: "a permission prompt answered, the tool still running", ticks: 3 * win, want: protocol.ChatStatusWorking,
			evs: append(append([]protocol.AgentChatEvent(nil), working...),
				toolEv("call-1", "bash", protocol.ToolPending), toolEv("call-1", "bash", protocol.ToolRunning))},
		{name: "a long MCP call, idle agent and server", ticks: 3 * win, want: protocol.ChatStatusWorking,
			procs: activity.Procs{node(20, protocol.NodeServer, "npx @playwright/mcp", true)},
			evs:   append(append([]protocol.AgentChatEvent(nil), working...), toolEv("call-2", "mcp__playwright__browser_navigate", protocol.ToolRunning))},
		{name: "a sub-agent call open", ticks: 3 * win, want: protocol.ChatStatusWorking,
			evs: append(append([]protocol.AgentChatEvent(nil), working...), toolEv("call-3", "Task", protocol.ToolRunning))},
		{name: "a web fetch with no status yet", ticks: 3 * win, want: protocol.ChatStatusWorking,
			evs: append(append([]protocol.AgentChatEvent(nil), working...), toolEv("call-4", "WebFetch", ""))},
		{name: "a tool call with its result", ticks: win + 1, want: protocol.ChatStatusIdle,
			evs: append(append([]protocol.AgentChatEvent(nil), working...),
				toolEv("call-5", "mcp__x__y", protocol.ToolRunning), toolEv("call-5", "mcp__x__y", protocol.ToolCompleted))},
		{name: "a failed tool call", ticks: win + 1, want: protocol.ChatStatusIdle,
			evs: append(append([]protocol.AgentChatEvent(nil), working...),
				toolEv("call-6", "WebFetch", protocol.ToolRunning), toolEv("call-6", "WebFetch", protocol.ToolFailed))},
		{name: "a question resolved", ticks: win + 1, want: protocol.ChatStatusIdle,
			evs: append(append([]protocol.AgentChatEvent(nil), working...),
				protocol.AgentChatEvent{Kind: protocol.EventElicitation, Elicitation: &protocol.AgentElicitation{ID: "q1", Kind: protocol.ElicitPermission}},
				protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, Elicitation: &protocol.AgentElicitation{ID: "q1", Kind: protocol.ElicitPermission}})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newIdleRig(t, observe.Session{Agent: "agy", Store: observe.StoreAgy, ID: "s1", Cwd: "/w", PID: 4242, Alive: true, Status: c.published})
			if c.use != (shells.AgentUse{}) || c.name == "CPU unknown" {
				r.use = c.use
			}
			r.alive = !c.gone
			r.handle(c.evs...)
			if c.procs != nil {
				r.procs(c.procs)
			}
			r.run(c.ticks)
			if got := r.status(); got != c.want {
				t.Fatalf("status %q, want %q", got, c.want)
			}
		})
	}
}

// A firing ends the turn as a real end does: a turn_end (inferred_idle) to the viewed
// transcript, the row idle with its settlement, once; a transcript read afterwards ends
// with it too.
func TestInferIdleEndsTheTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-s1.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := newIdleRig(t, observe.Session{Agent: "agy", Store: observe.StoreAgy, ID: "s1", Path: path, Cwd: "/w", PID: 4242, Alive: true})
	r.handle(evAt(protocol.EventUserMessage, "", "fix it"), evAt(protocol.EventMessage, "", "Looked.\n\nThe fix is in."),
		evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
	key := r.key()
	r.o.mu.Lock()
	r.o.watches = map[string]*transcriptWatch{key: {s: r.s, seq: 7, turn: "t1", renewed: r.now}}
	r.o.mu.Unlock()
	reported := len(r.got)
	r.run(win + 1)
	if len(r.got) != reported+1 {
		t.Fatalf("reports after firing: %+v", r.got[reported:])
	}
	if last := r.got[len(r.got)-1]; last.Status != protocol.ChatStatusIdle || last.Tool != "" || last.Settlement != "The fix is in." {
		t.Fatalf("row = %+v", last)
	}
	if len(r.sent) != 1 || len(r.sent[0].Events) != 1 {
		t.Fatalf("watch got %+v", r.sent)
	}
	if ev := r.sent[0].Events[0]; ev.Kind != protocol.EventTurnEnd || ev.StopReason != protocol.StopInferredIdle || ev.Seq != 8 || ev.TurnID != "t1" {
		t.Fatalf("turn end = %+v", ev)
	}
	r.run(3 * win) // fires once
	if len(r.got) != reported+1 || len(r.sent) != 1 {
		t.Fatalf("fired again: %+v %+v", r.got[reported:], r.sent)
	}
	tr := r.o.Transcript(context.Background(), protocol.ObservedTranscriptRequest{ExternalID: key})
	if n := len(tr.Events); !tr.Available || n == 0 || tr.Events[n-1].StopReason != protocol.StopInferredIdle {
		t.Fatalf("transcript = %+v", tr)
	}
}

// New records after a firing hand the row back to the records (the agent was thinking
// slowly); a title alone does not. Quiet again, the net fires again.
func TestInferIdleRecovers(t *testing.T) {
	r := newIdleRig(t, observe.Session{Agent: "agy", Store: observe.StoreAgy, ID: "s1", Cwd: "/w", PID: 4242, Alive: true})
	r.handle(evAt(protocol.EventUserMessage, "", "fix it"), evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
	r.run(win + 1)
	if r.status() != protocol.ChatStatusIdle {
		t.Fatalf("not inferred: %q", r.status())
	}
	s := r.s
	s.Title = "Fix it"
	handleRow(r.o, observe.Update{Session: s})
	if r.status() != protocol.ChatStatusIdle {
		t.Fatalf("a title undid the inferred idle: %q", r.status())
	}
	r.handle(evAt(protocol.EventMessage, "", "Still on it."))
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("new records: %q, want working", r.status())
	}
	r.run(win / 2)
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("fired before a new quiet window: %q", r.status())
	}
	r.run(win/2 + 1)
	if r.status() != protocol.ChatStatusIdle {
		t.Fatalf("quiet again: %q, want idle", r.status())
	}
	r.handle(evAt(protocol.EventTurnEnd, "", ""), evAt(protocol.EventStatus, protocol.ChatStatusIdle, ""),
		evAt(protocol.EventUserMessage, "", "next"), evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("next prompt: %q, want working", r.status())
	}
}

// The quiet window counts from the later of the last record and the start of calm: a
// shell that ran for ten silent minutes and ended leaves a full window to wait.
func TestInferIdleWindowAfterWork(t *testing.T) {
	r := newIdleRig(t, observe.Session{Agent: "agy", Store: observe.StoreAgy, ID: "s1", Cwd: "/w", PID: 4242, Alive: true})
	r.handle(evAt(protocol.EventUserMessage, "", "build"), evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
	r.procs(activity.Procs{node(10, protocol.NodeShell, "make", true)})
	r.run(3 * win)
	r.procs(nil)
	r.run(win) // the first calm observation starts the window
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("fired within a window of the shell: %q", r.status())
	}
	r.run(1)
	if r.status() != protocol.ChatStatusIdle {
		t.Fatalf("a window after the shell: %q, want idle", r.status())
	}
	// A CPU spike in the window starts it again.
	r = newIdleRig(t, observe.Session{Agent: "agy", Store: observe.StoreAgy, ID: "s1", Cwd: "/w", PID: 4242, Alive: true})
	r.handle(evAt(protocol.EventUserMessage, "", "think"), evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
	r.run(win - 10)
	r.use.CPU = 0.4
	r.run(1)
	r.use.CPU = 0.01
	r.run(win)
	if r.status() != protocol.ChatStatusWorking {
		t.Fatalf("fired across a busy observation: %q", r.status())
	}
	r.run(1)
	if r.status() != protocol.ChatStatusIdle {
		t.Fatalf("a full window after the spike: %q, want idle", r.status())
	}
}

// A conversation no live process holds is no row: Done, never inferred.
func TestInferIdleDeadProcess(t *testing.T) {
	r := newIdleRig(t, observe.Session{Agent: "agy", Store: observe.StoreAgy, ID: "s1", Cwd: "/w", PID: 4242, Alive: true})
	r.handle(evAt(protocol.EventUserMessage, "", "go"), evAt(protocol.EventStatus, protocol.ChatStatusWorking, ""))
	r.s.Alive = false
	r.handle()
	if r.status() != protocol.ChatStatusDone {
		t.Fatalf("gone: %q, want done", r.status())
	}
	reported := len(r.got)
	r.run(3 * win)
	if len(r.got) != reported || len(r.sent) != 0 {
		t.Fatalf("reported after the process ended: %+v %+v", r.got[reported:], r.sent)
	}
}

func TestLiveWork(t *testing.T) {
	cases := []struct {
		name string
		n    protocol.ActivityNode
		work bool
	}{
		{"running foreground shell", protocol.ActivityNode{Kind: protocol.NodeShell, State: protocol.NodeRunning}, true},
		{"idle shell", protocol.ActivityNode{Kind: protocol.NodeShell, State: protocol.NodeIdle}, false},
		{"background shell", protocol.ActivityNode{Kind: protocol.NodeShell, State: protocol.NodeRunning, Background: true}, false},
		{"dangling shell", protocol.ActivityNode{Kind: protocol.NodeShell, State: protocol.NodeRunning, Dangling: true}, false},
		{"finished shell", protocol.ActivityNode{Kind: protocol.NodeShell, State: protocol.NodeDone}, false},
		{"server", protocol.ActivityNode{Kind: protocol.NodeServer, State: protocol.NodeRunning}, false},
		{"sub-agent thinking", protocol.ActivityNode{Kind: protocol.NodeSubagent, State: protocol.NodeThinking}, true},
		{"background sub-agent", protocol.ActivityNode{Kind: protocol.NodeSubagent, State: protocol.NodeWorking, Background: true}, true},
		{"finished sub-agent", protocol.ActivityNode{Kind: protocol.NodeSubagent, State: protocol.NodeDone}, false},
		{"nested agent working", protocol.ActivityNode{Kind: protocol.NodeAgent, State: protocol.NodeRunning}, true},
		{"nested agent at its prompt", protocol.ActivityNode{Kind: protocol.NodeAgent, State: protocol.NodeIdle}, false},
	}
	for _, c := range cases {
		if got := liveWork([]protocol.ActivityNode{c.n}) != ""; got != c.work {
			t.Errorf("%s: work %v, want %v", c.name, got, c.work)
		}
	}
}
