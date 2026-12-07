package worker

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// TestNestedAgentsAreNeverRows: agents started under another agent, of any kind and
// however they are seen (hooks, transcripts), are nodes of the root's tree, never rows:
// claude(100) runs claude -p (200, hooks only), grok (300, a transcript) and grok runs
// codex (400). Only the root claude is reported.
func TestNestedAgentsAreNeverRows(t *testing.T) {
	home := t.TempDir()
	var emitted []protocol.ExternalSessionPayload
	disc := NewSessionDiscovery(home, nil, func(p protocol.ExternalSessionPayload) { emitted = append(emitted, p) })
	t0 := time.Now().Add(-time.Hour)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	procs := &obsProcs{procs: []shells.Proc{
		{PID: 1, Start: t0.Add(-time.Hour), Name: "init"},
		{PID: 20, PPID: 1, Start: at(0), Name: "bash"},
		{PID: 100, PPID: 20, Start: at(1), Name: "claude"},
		{PID: 150, PPID: 100, Start: at(2), Name: "bash"},
		{PID: 200, PPID: 150, Start: at(3), Name: "claude"},
		{PID: 160, PPID: 100, Start: at(4), Name: "bash"},
		{PID: 300, PPID: 160, Start: at(5), Name: "grok"},
		{PID: 400, PPID: 300, Start: at(6), Name: "codex"},
	}}
	disc.observed = newObservedSessions(observedConfig{Procs: procs, Fresh: true}, disc.emitIfChanged)
	conv := func(agent, id string, pid int, anc ...int) observe.Session {
		s := observe.Session{Agent: agent, ID: id, Path: "/x/" + id, Cwd: "/srv/app", PID: pid, Ancestors: anc, Alive: true}
		if agent == "claude" {
			s.Alive, s.Status = false, protocol.ChatStatusWorking
		}
		return s
	}
	handleRow(disc.observed, observe.Update{Session: conv("claude", "parent-claude", 100, 20, 1)})
	handleRow(disc.observed, observe.Update{Session: conv("grok", "child-grok", 300, 160, 100, 20, 1)})
	handleRow(disc.observed, observe.Update{Session: conv("codex", "grandchild-codex", 400, 300, 160, 100, 20, 1)})
	if err := RecordHookEvent(home, HookEvent{SessionID: "child-claude-p", Agent: "claude", Event: "PreToolUse", Tool: "Bash",
		Cwd: "/srv/app", PID: 200, Ancestors: []int{150, 100, 20, 1}}); err != nil {
		t.Fatal(err)
	}
	disc.PollHookEvents(context.Background())
	if len(emitted) != 1 || emitted[0].ExternalID != "parent-claude" {
		t.Fatalf("rows: %+v", emitted)
	}
	// Their conversations describe their nodes.
	for pid, want := range map[int]string{300: "child-grok", 400: "grandchild-codex"} {
		var ref = procs.procs
		for _, p := range ref {
			if p.PID == pid {
				if info, ok := disc.observed.describe(refOf(p)); !ok || info.Conversation != want {
					t.Errorf("node %d: %+v %v", pid, info, ok)
				}
			}
		}
	}
}

func refOf(p shells.Proc) ownership.ProcRef { return ownership.Ref(p.PID, p.Start) }

// TestTickJobsWithNestedAgentDoesNotDeadlock verifies tickJobs does not re-acquire o.mu
// when activity.Tree invokes the describe callback for a nested agent process.
func TestTickJobsWithNestedAgentDoesNotDeadlock(t *testing.T) {
	home := t.TempDir()
	disc := NewSessionDiscovery(home, nil, func(protocol.ExternalSessionPayload) {})
	t0 := time.Now().Add(-time.Hour)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	parentProc := shells.Proc{PID: 100, PPID: 20, Start: at(1), Name: "claude"}
	childProc := shells.Proc{PID: 300, PPID: 100, Start: at(5), Name: "grok"}
	procs := &obsProcs{procs: []shells.Proc{
		{PID: 1, Start: t0.Add(-time.Hour), Name: "init"},
		{PID: 20, PPID: 1, Start: at(0), Name: "bash"},
		parentProc,
		childProc,
	}}
	disc.observed = newObservedSessions(observedConfig{Procs: procs, Fresh: true}, disc.emitIfChanged)
	handleRow(disc.observed, observe.Update{Session: observe.Session{
		Agent: "claude", ID: "parent-claude", Path: "/x/parent", Cwd: "/srv/app",
		PID: 100, Ancestors: []int{20, 1}, Status: protocol.ChatStatusWorking,
	}})
	handleRow(disc.observed, observe.Update{Session: observe.Session{
		Agent: "grok", ID: "child-grok", Path: "/x/child", Cwd: "/srv/app",
		PID: 300, Ancestors: []int{100, 20, 1}, Alive: true, Title: "Nested worker",
	}})
	disc.observed.setProcs("parent-claude", activity.Procs{
		{ProcNode: ownership.ProcNode{PID: childProc.PID, Parent: 0, Kind: protocol.NodeAgent, Agent: "grok"}, Start: childProc.Start, Command: "grok"},
	})

	done := make(chan []protocol.ExternalSessionNodes, 1)
	go func() {
		var sent []protocol.ExternalSessionNodes
		disc.observed.tickJobs(func(m protocol.ExternalSessionNodes) { sent = append(sent, m) })
		done <- sent
	}()

	select {
	case sent := <-done:
		if len(sent) != 1 || len(sent[0].Nodes) != 1 {
			t.Fatalf("expected 1 nodes message with 1 nested agent node, got %+v", sent)
		}
		if got := sent[0].Nodes[0]; got.Kind != protocol.NodeAgent || got.ConversationID != "child-grok" || got.Title != "Nested worker" {
			t.Fatalf("unexpected nested agent node: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tickJobs deadlocked when describing a nested agent process")
	}
}
