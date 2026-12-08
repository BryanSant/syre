package chat

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// testdata/copilot/acp-jobs.jsonl is copilot --acp 1.0.117's tool-call updates (redacted,
// ids replaced): an async shell that exits 4, read by the read_bash copilot runs by itself
// when it exits; one stopped with stop_bash; a sync shell (no job); a background sub-agent, a
// read_agent of a wrong id, then of the right one (its result text as the CLI writes
// it); and a sync sub-agent.
func TestCopilotACPJobs(t *testing.T) {
	raw, err := os.ReadFile("testdata/copilot/acp-jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	// No turn is running: job steps go out between turns too.
	s := &acpSession{ad: copilotAdapter, emit: func(ev protocol.AgentChatEvent) {
		switch ev.Kind {
		case protocol.EventJob:
			j := ev.Job
			line := "job " + j.ToolCallID + "/" + j.TaskID + " " + string(j.Kind) + " " + string(j.Status)
			if j.ExitCode != nil {
				line += fmt.Sprintf(" exit=%d", *j.ExitCode)
			}
			if j.Command != "" {
				line += fmt.Sprintf(" %q %q bg=%v", j.Title, j.Command, j.Background)
			}
			got = append(got, line)
		case protocol.EventSubagent:
			sa := ev.Subagent
			line := fmt.Sprintf("sub %s %s %q bg=%v", sa.ID, sa.Status, sa.Title, sa.Background)
			if sa.TaskID != "" {
				line += " task=" + sa.TaskID
			}
			got = append(got, line)
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
			protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
			protocol.EventError, protocol.EventUserMessage, protocol.EventTitle, protocol.EventSyreNote,
			protocol.EventNotice, protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
			got = append(got, "other "+string(ev.Kind))
		}
	}}
	for line := range bytes.Lines(raw) {
		var u acpUpdate
		if err := unmarshal(line, &u); err != nil {
			t.Fatal(err)
		}
		s.onUpdate("", &u) // the chat's own session
	}
	want := []string{
		`job call_sh0/ shell running "Run the requested short sleep command" "sleep 2; exit 4" bg=true`,
		`job call_sh0/0  `,
		`job call_sh1/ shell running "Run the requested one-minute sleep" "sleep 60" bg=true`,
		`job call_sh1/1  `,
		`job /1  killed`,
		`job /0  failed exit=4`,
		`sub call_task_bg running "Reply with one word" bg=true`,
		`sub call_task_bg running "" bg=true task=aaaaaaaa-0000-4000-8000-000000000001`,
		`sub call_task_bg done "" bg=false`,
		`sub call_task_fg running "Reply ok" bg=false`,
		`sub call_task_fg done "" bg=false`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Other ACP agents have no job tracker; a session/load replay tracks nothing.
func TestACPJobsOnlyForCopilotLive(t *testing.T) {
	u := &acpUpdate{SessionUpdate: "tool_call", ToolCallID: "c1", RawInput: []byte(`{"command":"sleep 9","mode":"async"}`)}
	if evs := (&acpSession{ad: grokAdapter}).trackJobs(u); evs != nil {
		t.Fatalf("grok: %+v", evs)
	}
	if evs := (&acpSession{ad: copilotAdapter, loading: true}).trackJobs(u); evs != nil {
		t.Fatalf("replay: %+v", evs)
	}
	if evs := (&acpSession{ad: copilotAdapter}).trackJobs(u); len(evs) != 1 || evs[0].Job.Kind != protocol.JobShell {
		t.Fatalf("copilot: %+v", evs)
	}
}

// A replayed history (session/load on resume) starts no jobs: they ended long ago.
func TestCopilotACPJobsNotFromReplay(t *testing.T) {
	raw, err := os.ReadFile("testdata/copilot/acp-jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	s := &acpSession{ad: copilotAdapter, loading: true, emit: func(ev protocol.AgentChatEvent) {
		if ev.Kind == protocol.EventJob || ev.Kind == protocol.EventSubagent {
			n++
		}
	}}
	for line := range bytes.Lines(raw) {
		var u acpUpdate
		if err := unmarshal(line, &u); err != nil {
			t.Fatal(err)
		}
		s.onUpdate("", &u)
	}
	if n != 0 {
		t.Fatalf("%d job events from a replayed history", n)
	}
}
