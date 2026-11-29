package chat

import (
	"testing"
	"time"
)

// Probe runs tell the observed sessions' registry when Syre probed an agent's CLI.
func TestProbeRuns(t *testing.T) {
	c := NewCapabilities(CapabilitiesOptions{})
	before := time.Now().Add(-time.Second)
	c.mu.Lock()
	start := c.beginRun("agy")
	c.mu.Unlock()
	if !c.ProbingAgent("agy") || c.ProbingAgent("claude") || !c.ProbedAt("agy", time.Now()) || c.ProbedAt("agy", before) {
		t.Fatalf("while probing: probing=%v claude=%v now=%v before=%v",
			c.ProbingAgent("agy"), c.ProbingAgent("claude"), c.ProbedAt("agy", time.Now()), c.ProbedAt("agy", before))
	}
	c.mu.Lock()
	c.endRun("agy", start)
	c.mu.Unlock()
	if c.ProbingAgent("agy") || !c.ProbedAt("agy", time.Now().Add(probeRunSlack/2)) || c.ProbedAt("agy", time.Now().Add(2*probeRunSlack)) {
		t.Fatalf("after the probe: probing=%v", c.ProbingAgent("agy"))
	}
	for range maxProbeRuns + 10 {
		c.mu.Lock()
		c.endRun("x", c.beginRun("x"))
		c.mu.Unlock()
	}
	if len(c.runs) > maxProbeRuns {
		t.Fatalf("%d runs kept", len(c.runs))
	}
}
