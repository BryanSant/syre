package worker

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// A claude session stopped at a tool permission prompt is reported with the call the
// prompt asks about, read from its transcript; the call goes with the prompt, and a
// prompt that is not a tool approval carries none.
func TestObservedClaudeReportsThePendingCall(t *testing.T) {
	const (
		prompt = `{"type":"user","uuid":"u1","timestamp":"2026-11-30T10:00:00Z","cwd":"/work/demo","message":{"role":"user","content":"clean the build"}}` + "\n"
		bash   = `{"type":"assistant","uuid":"a1","timestamp":"2026-11-30T10:00:01Z","message":{"id":"m1","role":"assistant","model":"claude-fable-5-2","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"rm -rf dist","description":"Remove the build output"}}]}}` + "\n"
		result = `{"type":"user","uuid":"u2","timestamp":"2026-11-30T10:00:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}` + "\n"
	)
	h := newObsHarness(t, nil)
	h.procs.procs = []shells.Proc{{PID: 4242, PPID: 1, Start: h.now.Add(-time.Hour)}}

	// The pid file says "waiting" before the call is in the transcript: no call yet.
	h.write("projects/-work-demo/s1.jsonl", prompt, h.now.Add(-time.Minute))
	h.pidFile(4242, "s1", "waiting", "approve Bash")
	got := h.poll()
	if len(got) != 1 || got[0].Status != protocol.ChatStatusAwaitingDecision || got[0].PendingCall != nil {
		t.Fatalf("before the call is written: %+v", got)
	}

	// The call is written: the row is reported again, with it.
	h.write("projects/-work-demo/s1.jsonl", prompt+bash, h.now)
	got = h.poll()
	want := &protocol.ObservedPendingCall{Tool: "Bash", Action: protocol.PermissionActionRun, Command: "rm -rf dist", Summary: "Remove the build output"}
	if len(got) != 1 || got[0].Waiting != "approve Bash" || !got[0].PendingCall.Equal(want) {
		t.Fatalf("at the prompt: %+v (call %+v)", got, got[0].PendingCall)
	}
	// Nothing changed: nothing reported.
	if got = h.poll(); len(got) != 0 {
		t.Fatalf("unchanged poll: %+v", got)
	}

	// Approved in the terminal: working, and the call is gone from the report.
	h.pidFile(4242, "s1", "busy", "")
	got = h.poll()
	if len(got) != 1 || got[0].Status != protocol.ChatStatusWorking || got[0].PendingCall != nil {
		t.Fatalf("after approval: %+v", got)
	}

	// Waiting for something that is no tool approval: no call, whatever the transcript holds.
	h.write("projects/-work-demo/s1.jsonl", prompt+bash+result+bash, h.now.Add(time.Second))
	h.pidFile(4242, "s1", "waiting", "dialog open")
	got = h.poll()
	if len(got) != 1 || got[0].Status != protocol.ChatStatusAwaitingDecision || got[0].PendingCall != nil {
		t.Fatalf("at a dialog: %+v", got)
	}
}
