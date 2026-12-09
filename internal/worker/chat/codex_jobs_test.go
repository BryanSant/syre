package chat

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// codexJobSteps renders the job, sub-agent and tool events of evs.
func codexJobSteps(evs []protocol.AgentChatEvent) []string {
	var out []string
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventJob:
			j := ev.Job
			s := "job " + j.ToolCallID + "/" + j.TaskID + " " + string(j.Kind) + " " + string(j.Status)
			if j.ExitCode != nil {
				s += fmt.Sprintf(" exit=%d", *j.ExitCode)
			}
			if j.Command != "" {
				s += fmt.Sprintf(" %q bg=%v", j.Command, j.Background)
			}
			out = append(out, s)
		case protocol.EventSubagent:
			sa := ev.Subagent
			out = append(out, fmt.Sprintf("sub %s %s %q bg=%v %q", sa.ID, sa.Status, sa.Title, sa.Background, sa.Label))
		case protocol.EventToolCall:
			out = append(out, fmt.Sprintf("tool %s %s %s %q parent=%s", ev.TurnID, ev.ToolCall.ID, ev.ToolCall.Status, ev.ToolCall.Title, ev.ParentToolCallID))
		case protocol.EventMessage:
			out = append(out, fmt.Sprintf("message %q parent=%s", ev.Text, ev.ParentToolCallID))
		case protocol.EventTurnEnd:
			out = append(out, "turn_end "+ev.TurnID+" "+string(ev.StopReason))
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
			protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventError,
			protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
			protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	return out
}

func sameCodexSteps(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func runCodexTurn(t *testing.T, lines []string, wait func(protocol.AgentChatEvent) bool) []protocol.AgentChatEvent {
	t.Helper()
	e, f, _ := newTestCodex(t, true)
	f.onTurn = func(p *ccFakeProc, _ int) {
		for _, l := range lines {
			p.send(l)
		}
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/work"})
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "go"}); err != nil {
		t.Fatal(err)
	}
	_, seen := rec.wait(t, wait)
	return seen
}

const (
	codexSleepItem = "exec-id_3"
	codexEchoItem  = "exec-id_4"
)

// A unified exec command the model moved on from (another command starts while it
// runs) is a background shell job until its item completes; one that ends inside its
// call is none.
func TestCodexBackgroundExecJob(t *testing.T) {
	lines := readFixtureLines(t, "testdata/codex/turn_background_exec.jsonl")
	seen := runCodexTurn(t, lines, isKind(protocol.EventTurnEnd))
	sameCodexSteps(t, codexJobSteps(seen), []string{
		`tool t1 ` + codexSleepItem + ` running "Run: /bin/zsh -lc 'sleep 15; exit 3'" parent=`,
		`job ` + codexSleepItem + `/65683 shell running "sleep 15; exit 3" bg=true`,
		`tool t1 ` + codexEchoItem + ` running "Run: /bin/zsh -lc 'echo hi'" parent=`,
		`tool t1 ` + codexEchoItem + ` completed "Run: /bin/zsh -lc 'echo hi'" parent=`,
		`job ` + codexSleepItem + `/65683  failed exit=3`,
		`tool t1 ` + codexSleepItem + ` failed "Run: /bin/zsh -lc 'sleep 15; exit 3'" parent=`,
		`message "` + "`echo hi` printed `hi` and exited with status 0. The first command then finished with status 3 and no output." + `" parent=`,
		`turn_end t1 end_turn`,
	})
}

// A command still running when the turn ends goes on in the background: its card says
// so, and its job ends when its item completes after the turn.
func TestCodexExecOutlivesTurn(t *testing.T) {
	all := readFixtureLines(t, "testdata/codex/turn_background_exec.jsonl")
	// The turn up to the sleep's start, its end, then the sleep's completion.
	var lines []string
	var sleepDone, turnDone string
	before := true
	for _, l := range all {
		switch {
		case strings.Contains(l, `"item/completed"`) && strings.Contains(l, codexSleepItem):
			sleepDone = l
		case strings.Contains(l, `"turn/completed"`):
			turnDone = l
		case strings.Contains(l, `"item/started"`) && strings.Contains(l, codexEchoItem):
			before = false
		}
		if before {
			lines = append(lines, l)
		}
	}
	lines = append(lines, turnDone, sleepDone)
	seen := runCodexTurn(t, lines, func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventJob && ev.Job.Status == protocol.JobFailed
	})
	sameCodexSteps(t, codexJobSteps(seen), []string{
		`tool t1 ` + codexSleepItem + ` running "Run: /bin/zsh -lc 'sleep 15; exit 3'" parent=`,
		`job ` + codexSleepItem + `/65683 shell running "sleep 15; exit 3" bg=true`,
		`tool t1 ` + codexSleepItem + ` completed "Run: /bin/zsh -lc 'sleep 15; exit 3'" parent=`,
		`turn_end t1 end_turn`,
		`job ` + codexSleepItem + `/65683  failed exit=3`,
	})
}

// spawn_agent's sub-agent runs in the background under its task name until it
// completes. Its own thread's notifications are the sub-agent's, and its turn's end
// does not end the chat's turn.
func TestCodexSubagent(t *testing.T) {
	lines := readFixtureLines(t, "testdata/codex/turn_subagent.jsonl")
	seen := runCodexTurn(t, lines, isKind(protocol.EventTurnEnd))
	spawn := "call_11d8fcdfe3e34360ab7e1913e03aff7c"
	wait := "call_56c517c6a4bf4427a0ce17112ac77ae8"
	sameCodexSteps(t, codexJobSteps(seen), []string{
		`tool t1 ` + spawn + ` running "Sub-agent: pong_only" parent=`,
		`sub ` + spawn + ` running "pong_only" bg=true ""`,
		`tool t1 ` + spawn + ` completed "Sub-agent: pong_only" parent=`,
		`tool t1 ` + wait + ` running "Wait for sub-agents" parent=`,
		`message "pong" parent=` + spawn,
		`sub ` + spawn + ` done "" bg=false ""`,
		`tool t1 ` + wait + ` completed "Wait for sub-agents" parent=`,
		`message "pong" parent=`,
		`turn_end t1 end_turn`,
	})
}

// app-server's end ends its background commands and sub-agents: its own exit, and a
// kill of Syre's (after which its exit is a stale generation's and reports nothing).
func TestCodexExitKillsJobs(t *testing.T) {
	for _, how := range []string{"exit", "kill"} {
		t.Run(how, func(t *testing.T) {
			var mu sync.Mutex
			var got []protocol.AgentChatEvent
			s := &codexSession{pending: map[string]*codexPending{}, emit: func(ev protocol.AgentChatEvent) {
				mu.Lock()
				got = append(got, ev)
				mu.Unlock()
			}}
			proc := newCCFakeProc(ccSpec{}, func(*ccFakeProc, map[string]any) {})
			s.proc, s.procGen = proc, 1
			pid := "42"
			s.execItem(&codexTurn{id: "t1"}, codexItem{Type: "commandExecution", ID: "e1", ProcessID: &pid, Source: "unifiedExecStartup", Command: "npm run dev"}, false)
			s.backgroundExecs("t1", "", pid)
			s.subagentActivity("t1", codexItem{Type: "subAgentActivity", ID: "sp", Kind: "started", AgentThreadID: "thr_sub", AgentPath: "/root/scan"})
			if how == "exit" {
				s.handleExit(1, 0, "")
			} else {
				s.killProc(1)
				s.handleExit(1, -1, "")
			}
			mu.Lock()
			defer mu.Unlock()
			sameCodexSteps(t, codexJobSteps(got), []string{
				`job e1/42 shell running "npm run dev" bg=true`,
				`sub sp running "scan" bg=true ""`,
				`job e1/42  killed`,
				`sub sp done "" bg=false ""`,
			})
		})
	}
}
