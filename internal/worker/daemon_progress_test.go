package worker

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// A chat's heartbeat progress joins the manager's stream (its running command), the
// shells tracker's CPU and I/O, and the job list: the command's shell is the newest one
// started with its tool call and not a background job's; the jobs exclude it.
func TestBuildProgress(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cp := chat.ChatProgress{StreamAt: t0, TurnActive: true,
		Foreground: &chat.CommandCall{ToolCallID: "t1", Command: "npm test", StartedAt: t0.Add(time.Minute)}}
	sp := shells.Progress{Shells: []shells.ProcProgress{
		{PID: 10, StartedAt: t0, Command: "npm run dev", Busy: true, CPUAt: t0.Add(5 * time.Minute), CPUKnown: true, IOKnown: true},
		{PID: 20, StartedAt: t0.Add(time.Minute), Command: "npm test", Busy: true, IOAt: t0.Add(4 * time.Minute), CPUKnown: true, IOKnown: true},
	}}
	jobs := []protocol.ActivityNode{
		{ID: "dev", Kind: protocol.NodeShell, State: protocol.NodeRunning, Command: "npm run dev", PID: 10, Background: true, Since: t0},
		{ID: "pid:20", Kind: protocol.NodeShell, State: protocol.NodeRunning, Command: "npm test", PID: 20, Since: t0.Add(time.Minute)},
		{ID: "old", Kind: protocol.NodeShell, State: protocol.NodeDone, EndedAt: t0.Add(2 * time.Minute)},
	}
	p := buildProgress("c1", cp, sp, jobs)
	if p.Foreground == nil || p.Foreground.PID != 20 || !p.Foreground.IOAt.Equal(t0.Add(4*time.Minute)) || !p.Foreground.CPUAt.IsZero() {
		t.Fatalf("foreground = %+v", p.Foreground)
	}
	if len(p.Jobs) != 1 || p.Jobs[0].ID != "dev" || !p.Jobs[0].CPUAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("jobs = %+v", p.Jobs)
	}
	if !p.CPUAt.Equal(t0.Add(5*time.Minute)) || !p.IOAt.Equal(t0.Add(4*time.Minute)) || !p.CPUKnown || !p.IOKnown {
		t.Fatalf("session signals = %+v", p)
	}
	if !p.JobAt.Equal(t0.Add(2 * time.Minute)) {
		t.Fatalf("job_at = %v", p.JobAt)
	}

	// A polling loop's shell sampled idle between two probes and running again: its node
	// changed state twice and nothing happened, so the job clock stays where it was. A
	// sub-agent the agent reports changing state, and a job starting, do move it.
	flip := []protocol.ActivityNode{
		{ID: "pid:20", Kind: protocol.NodeShell, State: protocol.NodeRunning, PID: 20, StartedAt: t0.Add(time.Minute), Since: t0.Add(9 * time.Minute)},
		{ID: "srv", Kind: protocol.NodeServer, State: protocol.NodeIdle, PID: 30, StartedAt: t0, Since: t0.Add(8 * time.Minute)},
	}
	if p = buildProgress("c1", cp, sp, flip); !p.JobAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("job_at after a process went idle and busy = %v, want its start", p.JobAt)
	}
	flip = append(flip, protocol.ActivityNode{ID: "sub", Kind: protocol.NodeAgent, State: protocol.NodeThinking, StartedAt: t0, Since: t0.Add(7 * time.Minute)})
	if p = buildProgress("c1", cp, sp, flip); !p.JobAt.Equal(t0.Add(7 * time.Minute)) {
		t.Fatalf("job_at after a reported sub-agent changed state = %v", p.JobAt)
	}

	// The command's shell already exited while its tool call runs.
	sp = shells.Progress{Exited: []shells.ExitedShell{{PID: 20, StartedAt: t0.Add(time.Minute), At: t0.Add(3 * time.Minute)}}}
	p = buildProgress("c1", cp, sp, nil)
	if p.Foreground.ExitedAt != t0.Add(3*time.Minute) {
		t.Fatalf("exited = %+v", p.Foreground)
	}
}
