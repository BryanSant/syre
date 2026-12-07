package activity

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

func shellsN(n, busy int) Procs {
	var s Procs
	for i := range n {
		s = append(s, ownership.Proc{ProcNode: ownership.ProcNode{PID: 100 + i, Kind: protocol.NodeShell}, Command: "sleep 300",
			Start: time.Unix(1_800_000_000+int64(i), 0), Busy: i < busy})
	}
	return s
}

func TestPublisherTreeGoesOutWithinASecond(t *testing.T) {
	p, clk, out := newTestPublisher()
	// Processes known before the session's first activity wait for it.
	p.SetProcs("chat:c1", shellsN(1, 1))
	if len(*out) != 0 {
		t.Fatal("published processes without an activity")
	}
	p.Update(act(protocol.ActivityThinking, ""))
	if n, busy := (*out)[0].a.ShellCount(); len(*out) != 1 || n != 1 || busy != 1 {
		t.Fatalf("first publish %+v", *out)
	}
	clk.advance(2 * time.Second)
	// A background shell starts while the agent keeps thinking.
	setAt := clk.Now()
	p.SetProcs("chat:c1", shellsN(2, 1))
	clk.advance(DefaultMaxWait)
	if n, _ := (*out)[1].a.ShellCount(); len(*out) != 2 || n != 2 || (*out)[1].a.State != protocol.ActivityThinking {
		t.Fatalf("tree change: %+v", *out)
	}
	if lag := (*out)[1].at.Sub(setAt); lag != DefaultDebounce {
		t.Fatalf("tree change took %v, want the debounce", lag)
	}
	// Later activity keeps the processes.
	clk.advance(time.Second)
	p.Update(act(protocol.ActivityDone, ""))
	if last := (*out)[len(*out)-1].a; last.State != protocol.ActivityDone || len(last.Nodes) != 2 {
		t.Fatalf("done lost the shells: %+v", last)
	}
	// Dangling shells after the end: changes still go out; the session is not pruned
	// while a process runs.
	clk.advance(2 * time.Hour)
	p.Prune(time.Hour)
	if len(p.Snapshot()) != 1 {
		t.Fatal("a done session with running shells was pruned")
	}
	p.SetProcs("chat:c1", nil)
	clk.advance(DefaultMaxWait)
	if last := (*out)[len(*out)-1].a; len(last.Nodes) != 0 || last.State != protocol.ActivityDone {
		t.Fatalf("shells gone: %+v", last)
	}
	clk.advance(2 * time.Hour)
	p.Prune(time.Hour)
	if len(p.Snapshot()) != 0 {
		t.Fatal("finished session kept after its shells exited")
	}
	// No entry, no processes: nothing is created.
	p.SetProcs("task:none", nil)
	if len(p.Snapshot()) != 0 {
		t.Fatal("empty processes created an entry")
	}
}

// TestPublisherNestsTheCallersShell: a shell the main loop didn't start but a sub-agent's
// call did hangs under that sub-agent; a sub-agent whose parent isn't known is held back
// (never sent at the top) and reported as overdue once.
func TestPublisherNestsTheCallersShell(t *testing.T) {
	var overdue []string
	clk := &fakeClock{now: time.Unix(1_800_000_000, 0)}
	var out []protocol.SessionActivity
	p := NewPublisher(PublisherOptions{Now: clk.Now, AfterFunc: clk.AfterFunc,
		Overdue: func(_ string, nodes []protocol.ActivityNode) {
			for _, n := range nodes {
				overdue = append(overdue, n.ID)
			}
		}}, func(a protocol.SessionActivity) { out = append(out, a) })
	start := clk.Now()
	p.SetProcs("chat:c1", Procs{{ProcNode: ownership.ProcNode{PID: 300, Kind: protocol.NodeShell}, Start: start.Add(200 * time.Millisecond), Busy: true}})
	a := act(protocol.ActivityWorking, "Agent")
	a.Nodes = []protocol.ActivityNode{
		{ID: "sub1", Kind: protocol.NodeSubagent, State: protocol.NodeWorking},
		{ID: "sub2", ParentID: "gone", Kind: protocol.NodeSubagent, State: protocol.NodeWorking},
	}
	p.UpdateWith(a, []ownership.Call{{Owner: "sub1", ID: "c1", At: start}})
	clk.advance(time.Second)
	last := out[len(out)-1]
	if err := ownership.Check(last.Nodes); err != nil {
		t.Fatal(err)
	}
	if len(last.Nodes) != 2 || last.Nodes[1].ParentID != "sub1" || last.Nodes[1].PID != 300 {
		t.Fatalf("nodes %+v", last.Nodes)
	}
	clk.advance(ownership.HoldFor)
	p.UpdateWith(a, []ownership.Call{{Owner: "sub1", ID: "c1", At: start}})
	if len(overdue) != 1 || overdue[0] != "sub2" {
		t.Fatalf("overdue %v", overdue)
	}
}

func TestPublisherBoundsAShellAndSubagentFlood(t *testing.T) {
	p, clk, out := newTestPublisher()
	p.Update(act(protocol.ActivityThinking, ""))
	// 2000 changes over 2 s: shells coming and going every millisecond, busy flags
	// flipping and sub-agents changing state.
	for i := range 2000 {
		if i%2 == 0 {
			p.SetProcs("chat:c1", shellsN(i%7, i%3))
		} else {
			a := act(protocol.ActivityWorking, "Task")
			a.Waiting = true
			a.Nodes = []protocol.ActivityNode{{ID: "A", Kind: protocol.NodeSubagent, State: []protocol.NodeState{protocol.NodeThinking, protocol.NodeWorking, protocol.NodeSpeaking}[i%3]}}
			p.Update(a)
		}
		clk.advance(time.Millisecond)
	}
	clk.advance(2 * time.Second)
	if n := len(*out); n > 10 || n < 3 {
		t.Fatalf("2000 changes in 2 s published %d times, want a few per second", n)
	}
	for i := 1; i < len(*out); i++ {
		if gap := (*out)[i].at.Sub((*out)[i-1].at); gap < DefaultMinInterval {
			t.Fatalf("publishes %d and %d only %v apart", i-1, i, gap)
		}
	}
	// The latest of both lands: i=1998 set shells (1998%7=3, 1998%3=0); i=1999 the
	// sub-agent (1999%3=1 → working).
	last := (*out)[len(*out)-1].a
	subs := last.ActiveAgents()
	if n, busy := last.ShellCount(); n != 3 || busy != 0 || len(subs) != 1 || subs[0].State != protocol.NodeWorking || !last.Waiting {
		t.Fatalf("last published %+v", last)
	}
}
