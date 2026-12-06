package observe

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// jobSteps renders the job events of evs.
func jobSteps(evs []protocol.AgentChatEvent) []string {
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
		if j.Title != "" || j.Command != "" {
			s += fmt.Sprintf(" %q %q bg=%v", j.Title, j.Command, j.Background)
		}
		got = append(got, s)
	}
	return got
}

func sameSteps(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s: job events:\n%s\nwant:\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A command still running when its exec call returns (its process id in the output, its
// CommandExecution item after it) is a background job that its item ends; one that ends
// inside its call (item before output) is none. The rollout's chunks may split anywhere.
func TestCodexEventsJobs(t *testing.T) {
	raw, err := os.ReadFile("testdata/codex-rollout-jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`call_5b34c8f0c4d74976b06f79a0b94905ed/65683 shell running "" "sleep 15; exit 3" bg=true`,
		`call_5b34c8f0c4d74976b06f79a0b94905ed/65683  failed exit=3`,
	}
	sameSteps(t, "whole", jobSteps(CodexEvents("s", raw)), want)
	lines := strings.SplitAfter(string(raw), "\n")
	for cut := 1; cut < len(lines); cut++ {
		st := &codexJobState{}
		evs := codexEvents("s", []byte(strings.Join(lines[:cut], "")), st)
		evs = append(evs, codexEvents("s", []byte(strings.Join(lines[cut:], "")), st)...)
		sameSteps(t, fmt.Sprintf("split at %d", cut), jobSteps(evs), want)
	}
}

// The cell prints only the command's output: the job is matched by its command.
// exec_command's own text output names the session. A kill has no exit code.
func TestCodexEventsJobsWithoutSessionID(t *testing.T) {
	lines := strings.Join([]string{
		`{"timestamp":"2026-11-28T03:14:00Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c1","name":"exec","input":"const r = await tools.exec_command({cmd:\"make build\"}); text(r.output);"}}`,
		`{"timestamp":"2026-11-28T03:14:10Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_text","text":"Script completed\nOutput:\n"},{"type":"input_text","text":"compiling\n"}]}}`,
		`{"timestamp":"2026-11-28T03:14:11Z","type":"response_item","payload":{"type":"function_call","call_id":"c2","name":"exec_command","arguments":"{\"cmd\":\"npm run dev\",\"yield_time_ms\":1000}"}}`,
		`{"timestamp":"2026-11-28T03:14:12Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c2","output":"Chunk ID: 1\nProcess running with session ID 77\nOutput:\n"}}`,
		`{"timestamp":"2026-11-28T03:14:13Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c3","name":"exec","input":"const r = await tools.write_stdin({session_id:77,chars:\"\"}); text(JSON.stringify(r));"}}`,
		`{"timestamp":"2026-11-28T03:14:14Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c3","output":"{\"session_id\":77,\"output\":\"ready\"}"}}`,
		`{"timestamp":"2026-11-28T03:14:30Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-1","process_id":"76","command":["/bin/bash","-lc","make build"],"source":"unified_exec_startup","status":"completed","exit_code":0}}}`,
		`{"timestamp":"2026-11-28T03:14:31Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-2","process_id":"77","command":["/bin/bash","-lc","npm run dev"],"source":"unified_exec_startup","status":"failed","exit_code":null}}}`,
	}, "\n") + "\n"
	sameSteps(t, "rollout", jobSteps(CodexEvents("s", []byte(lines))), []string{
		`c1/ shell running "" "make build" bg=true`,
		`c2/77 shell running "" "npm run dev" bg=true`,
		`c1/76  done exit=0`,
		`c2/77  killed`,
	})
}

// A sub-agent spawned with spawn_agent is a background agent job from its
// SubAgentActivity "started" item to its "completed" one.
func TestCodexEventsSubagentJob(t *testing.T) {
	raw, err := os.ReadFile("testdata/codex-rollout-subagent.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	thread := "00000004-0000-7000-8000-000000000004"
	if !strings.Contains(string(raw), `"agent_thread_id":"`+thread+`"`) {
		t.Fatalf("fixture's sub-agent thread is not %s", thread)
	}
	sameSteps(t, "rollout", jobSteps(CodexEvents("s", raw)), []string{
		`call_5cacc7bd248c4af592630bf326f58f5e/` + thread + ` agent running "pong_only" "" bg=true`,
		`/` + thread + `  done`,
	})
}
