package worker

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
)

// TestObservedClaudeAsyncSubagent is a real claude 2.1.332 session (trimmed): its Agent
// call didn't ask for run_in_background, yet claude launched it in the background (the
// result's toolUseResult isAsync, meta.json requestShape "background"). The sub-agent
// stays listed after its call's result and the turn, titled from meta.json, its current
// step read from its own transcript, until claude's task notification ends it.
func TestObservedClaudeAsyncSubagent(t *testing.T) {
	const id = "c261b6f7-9392-4fc2-b3fb-b567273871f4"
	path := filepath.Join("testdata", "claude-async", id+".jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f := newJobsFixture(t)
	f.now = time.Date(2026, 12, 6, 23, 23, 0, 0, time.UTC)
	f.s = observe.Session{Agent: "claude", ID: id, Path: path, Status: protocol.ChatStatusIdle}
	f.o.st = map[string]*observedState{f.s.Key(): {conv: id, p: protocol.ExternalSessionPayload{ExternalID: id}, live: true}}
	evs := observe.ClaudeEvents(id, raw)
	f.o.mu.Lock()
	f.o.applyJobEvents(f.s, evs)
	f.o.mu.Unlock()

	// The sub-agent's PowerShell call runs in a shell directly under claude.exe (claude on
	// Windows hides the command in an environment variable): it nests under the
	// sub-agent, by the call's time.
	f.o.setProcs(id, shellProcs([]sh{{PID: 26184, Command: "chcp.com 65001 >nul & pwsh.exe …", StartedAt: time.Date(2026, 12, 6, 23, 22, 10, 300e6, time.UTC), Busy: true}}))
	jobs := f.tick()
	if len(jobs) != 2 || jobs[1].PID != 26184 || jobs[1].ParentID != "toolu_01Hus19yCLqJZa5ERH2UyPSc" {
		t.Fatalf("the sub-agent's shell: %+v", jobs)
	}
	f.o.setProcs(id, nil)
	jobs = f.tick()
	if len(jobs) != 1 {
		t.Fatalf("jobs after the launch and the turn: %+v", jobs)
	}
	j := jobs[0]
	if j.ID != "toolu_01Hus19yCLqJZa5ERH2UyPSc" || j.Kind != protocol.NodeSubagent || !j.Background || j.Finished() ||
		j.AgentTaskID != "a4573f8dcd131ad21" || j.Title != "Ownership tree for sessions" || j.AgentType != "general-purpose" {
		t.Fatalf("sub-agent job %+v", j)
	}
	if j.State != protocol.NodeWorking || j.Label == "" {
		t.Errorf("current step: %s %q, want working on its PowerShell call", j.State, j.Label)
	}

	f.now = f.now.Add(time.Minute)
	f.events(notification("a4573f8dcd131ad21", "toolu_01Hus19yCLqJZa5ERH2UyPSc", "completed", "Agent finished"))
	jobs = f.tick()
	if len(f.sent) == 0 || len(jobs) == 1 && jobs[0].State != protocol.NodeDone || len(jobs) > 1 {
		// (The notification's record is old: done, it may have lingered out already.)
		t.Fatalf("after its notification: %+v", jobs)
	}
}
