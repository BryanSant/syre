package observe

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// copilotJobLines is each job step of evs: ids, kind, status, exit code, and the start's
// title, command, agent type and background flag.
func copilotJobLines(evs []protocol.AgentChatEvent) []string {
	var got []string
	for _, ev := range evs {
		if ev.Kind != protocol.EventJob {
			continue
		}
		j := ev.Job
		s := j.ToolCallID + "/" + j.TaskID + " " + string(j.Kind) + " " + string(j.Status)
		if j.ExitCode != nil {
			s += fmt.Sprintf(" exit=%d", *j.ExitCode)
		}
		if j.Title != "" || j.Command != "" || j.AgentType != "" {
			s += fmt.Sprintf(" %q %q %q bg=%v", j.Title, j.Command, j.AgentType, j.Background)
		}
		got = append(got, s)
	}
	return got
}

// testdata/copilot-jobs.jsonl is copilot 1.0.117 sessions (redacted, ids replaced, joined
// into one): an async shell stopped with stop_bash, one read to its end with read_bash
// (exit 3), one ended by a shell_completed notification (exit 4) with the read_bash
// copilot adds after it, a sync shell, a background sub-agent and a sync one. The sync
// sub-agent's subagent.failed is written in the shape of subagent.completed (copilot's
// own failure wasn't captured).
func TestCopilotEventsJobs(t *testing.T) {
	raw, err := os.ReadFile("testdata/copilot-jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	evs := CopilotEvents("c1", raw)
	got := copilotJobLines(evs)
	const bgAgent, fgAgent = "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"
	want := []string{
		`call_sh0/ shell running "Run requested delay" "sleep 60" "" bg=true`,
		`call_sh0/0  `,
		`/0  killed`,
		`call_sh1/ shell running "Run second requested delay" "sleep 4; exit 3" "" bg=true`,
		`call_sh1/1  `,
		`call_task_bg/` + bgAgent + ` agent running "Reply ok" "" "general-purpose" bg=true`,
		`call_task_bg/  done`,
		`/1  failed exit=3`,
		`call_sh2/ shell running "Start short async shell" "sleep 2; exit 4" "" bg=true`,
		`call_sh2/2  `,
		`/2  failed exit=4`,
		`call_task_fg/` + fgAgent + ` agent running "Reply ok" "" "general-purpose" bg=false`,
		`call_task_fg/  failed`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("job events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The sub-agents' prompts, replies and turn ends are not the session's: one user
	// message, one reply, one turn end at the very end.
	var users, msgs, ends int
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventUserMessage:
			users++
		case protocol.EventMessage:
			msgs++
		case protocol.EventTurnEnd:
			ends++
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
			protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
			protocol.EventJob, protocol.EventError, protocol.EventTitle, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	if users != 1 || msgs != 1 || ends != 1 || evs[len(evs)-1].Status != protocol.ChatStatusIdle {
		t.Fatalf("sub-agent records leaked into the session: %d user messages, %d replies, %d turn ends, last %+v",
			users, msgs, ends, evs[len(evs)-1])
	}
}

// A cancelled sub-agent is killed; a record of another shape is no job.
func TestCopilotJobsCancelledAndOther(t *testing.T) {
	lines := []byte(`{"type":"subagent.failed","data":{"toolCallId":"c9","agentName":"explore","cancelled":true},"timestamp":"2026-11-30T00:58:39.500Z","agentId":"a9"}
{"type":"system.notification","data":{"content":"x","kind":{"type":"shell_detached_completed","shellId":"5"}},"timestamp":"2026-11-30T00:58:40.000Z"}
{"type":"system.notification","data":{"content":"x","kind":{"type":"something_else","shellId":"6"}},"timestamp":"2026-11-30T00:58:40.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c10","toolName":"bash","arguments":{"command":"ls","mode":"sync"}},"timestamp":"2026-11-30T00:58:41.000Z"}
{"type":"tool.execution_start","data":{"toolCallId":"c11","toolName":"powershell","arguments":{"command":"Start-Sleep 5","description":"Wait","mode":"async"}},"timestamp":"2026-11-30T00:58:42.000Z"}
`)
	got := copilotJobLines(CopilotEvents("c1", lines))
	want := []string{
		`c9/  killed`,
		`/5  done`,
		`c11/ shell running "Wait" "Start-Sleep 5" "" bg=true`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("job events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
