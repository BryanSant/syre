package shells

import (
	"testing"
	"time"
)

// AgentUse is the CPU of the agent process and the helpers Walk looks through, never of
// its shells or servers, and nothing once the agent is gone.
func TestTrackerAgentUse(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(101, 100, 100, "claude-helper", 1) // looked through: the agent's own
	src.add(110, 100, 100, "bash", 2, "bash", "-c", "make")
	src.add(120, 100, 100, "node", 3, "node", "npx", "@playwright/mcp")
	for _, pid := range []int{100, 101, 110, 120} {
		src.setCPU(pid, time.Second)
	}
	tr, c, _, _ := newTracker(src)
	roots := map[string]int{"chat:a": 100}
	if _, ok := tr.AgentUse("chat:a"); ok {
		t.Fatal("use before any tick")
	}
	tr.Tick(roots)
	if u, ok := tr.AgentUse("chat:a"); !ok || u.Known {
		t.Fatalf("first tick: %+v %v, want alive with no baseline", u, ok)
	}
	c.add(time.Second)
	src.setCPU(100, 1100*time.Millisecond) // 10%
	src.setCPU(101, 1050*time.Millisecond) // 5%
	src.setCPU(110, 2*time.Second)         // the shell's: not the agent's
	src.setCPU(120, 2*time.Second)         // the server's: not the agent's
	tr.Tick(roots)
	if u, ok := tr.AgentUse("chat:a"); !ok || !u.Known || u.CPU < 0.149 || u.CPU > 0.151 {
		t.Fatalf("busy agent: %+v %v, want 15%%", u, ok)
	}
	c.add(time.Second)
	tr.Tick(roots)
	if u, ok := tr.AgentUse("chat:a"); !ok || !u.Known || u.CPU != 0 {
		t.Fatalf("idle agent: %+v %v", u, ok)
	}
	// A helper that joins counts all its CPU: it ran in this tick.
	c.add(time.Second)
	src.add(102, 100, 100, "claude-helper", 3600)
	src.setCPU(102, 500*time.Millisecond)
	tr.Tick(roots)
	if u, ok := tr.AgentUse("chat:a"); !ok || !u.Known || u.CPU < 0.499 || u.CPU > 0.501 {
		t.Fatalf("new helper: %+v %v, want 50%%", u, ok)
	}
	// Unknown CPU for any of them: unknown.
	c.add(time.Second)
	src.mu.Lock()
	p := src.procs[101]
	p.CPUKnown = false
	src.procs[101] = p
	src.mu.Unlock()
	tr.Tick(roots)
	if u, ok := tr.AgentUse("chat:a"); !ok || u.Known {
		t.Fatalf("unknown CPU: %+v %v", u, ok)
	}
	c.add(time.Second)
	src.rm(100, 101, 102)
	tr.Tick(roots)
	if u, ok := tr.AgentUse("chat:a"); ok {
		t.Fatalf("gone agent: %+v", u)
	}
}
