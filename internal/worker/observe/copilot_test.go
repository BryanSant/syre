package observe

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// copilotStatuses is the status line of a copilot session (with what a awaiting_decision
// status waits for), its turn ends and its finished tool calls.
func copilotStatuses(evs []protocol.AgentChatEvent) []string {
	var got []string
	for _, ev := range evs {
		switch {
		case ev.Kind == protocol.EventStatus && ev.Text != "":
			got = append(got, string(ev.Status)+": "+ev.Text)
		case ev.Kind == protocol.EventStatus:
			got = append(got, string(ev.Status))
		case ev.Kind == protocol.EventTurnEnd:
			got = append(got, "turn_end:"+string(ev.StopReason))
		case ev.Kind == protocol.EventToolCall && ev.ToolCall.Status != "running":
			got = append(got, "tool:"+string(ev.ToolCall.Status))
		}
	}
	return got
}

// copilotSequence cuts testdata/copilot-permission.jsonl (one live copilot 1.0.117
// session, redacted) down to the lines of one prompt: the user.message containing
// marker up to the next user.message.
func copilotSequence(t *testing.T, marker string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/copilot-permission.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	in := false
	for line := range bytes.Lines(raw) {
		if bytes.Contains(line, []byte(`"type":"user.message"`)) {
			in = bytes.Contains(line, []byte(marker))
		}
		if in {
			out = append(out, line...)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no prompt with %q", marker)
	}
	return out
}

func checkCopilotStatuses(t *testing.T, lines []byte, want ...string) {
	t.Helper()
	got := copilotStatuses(CopilotEvents("c1", lines))
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("statuses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A command rules allow (sleep; echo) asks nothing: no permission events at all.
func TestCopilotAllowedCommandNeverWaits(t *testing.T) {
	checkCopilotStatuses(t, copilotSequence(t, "syre-perm-a"),
		"working", "tool:completed", "turn_end:end_turn", "idle")
}

// The user approves the command after 16 s: awaiting_decision for the wait, then working.
func TestCopilotPermissionApproved(t *testing.T) {
	checkCopilotStatuses(t, copilotSequence(t, "syre-perm-b"),
		"working",
		"awaiting_decision: approve shell: touch syre-perm-b.txt && echo made-b",
		"working", "tool:completed", "turn_end:end_turn", "idle")
}

// The user picks "No" at the prompt: the tool fails as rejected and copilot aborts.
func TestCopilotPermissionDenied(t *testing.T) {
	checkCopilotStatuses(t, copilotSequence(t, "syre-perm-d"),
		"working",
		"awaiting_decision: approve shell: touch syre-perm-d.txt && echo made-d",
		"working", "tool:failed", "turn_end:canceled", "idle")
}

// Esc at the prompt aborts first; the cancelled completion after it must not bring the
// session back to working. The tool call it asked about never completes: the abort
// fails it.
func TestCopilotPermissionCancelled(t *testing.T) {
	checkCopilotStatuses(t, copilotSequence(t, "syre-perm-c"),
		"working",
		"awaiting_decision: approve shell: touch syre-perm-c.txt && echo made-c",
		"tool:failed", "turn_end:canceled", "idle")
}

// ask_user waits on the user from its start to the answer.
func TestCopilotAskUserWaits(t *testing.T) {
	checkCopilotStatuses(t, copilotSequence(t, "which color"),
		"working",
		"awaiting_decision: answer: Which color do you prefer?",
		"working", "tool:completed", "turn_end:end_turn", "idle")
}

// exit_plan_mode waits for the plan's approval.
func TestCopilotPlanApprovalWaits(t *testing.T) {
	checkCopilotStatuses(t, copilotSequence(t, "Plan adding"),
		"working", "tool:completed", "tool:completed", "tool:completed",
		"awaiting_decision: approve plan: Create `hello.txt` in the repository root containing exactly `hi`.",
		"working", "tool:completed", "turn_end:end_turn", "idle")
}

// A wait read in one poll and its answer in the next: the second read starts with no
// status and still goes back to working.
func TestCopilotPermissionAcrossReads(t *testing.T) {
	lines := copilotSequence(t, "syre-perm-b")
	i := bytes.Index(lines, []byte(`{"type":"permission.completed"`))
	checkCopilotStatuses(t, lines[:i], "working", "awaiting_decision: approve shell: touch syre-perm-b.txt && echo made-b")
	checkCopilotStatuses(t, lines[i:], "working", "tool:completed", "turn_end:end_turn", "idle")

	lines = copilotSequence(t, "which color")
	i = bytes.Index(lines, []byte(`{"type":"human_response.recorded"`))
	checkCopilotStatuses(t, lines[i:], "working", "tool:completed", "turn_end:end_turn", "idle")
}

// Two prompts open at once: the session waits until both are answered, on the older.
func TestCopilotPermissionsInParallel(t *testing.T) {
	lines := []byte(`{"type":"assistant.turn_start","data":{},"timestamp":"2026-11-28T17:34:09.000Z"}
{"type":"permission.requested","data":{"requestId":"r1","permissionRequest":{"kind":"shell","fullCommandText":"make a"}},"timestamp":"2026-11-28T17:34:09.100Z"}
{"type":"permission.requested","data":{"requestId":"r2","permissionRequest":{"kind":"write","fileName":"/work/demo/b.txt","intention":"Write b"}},"timestamp":"2026-11-28T17:34:09.200Z"}
{"type":"permission.completed","data":{"requestId":"r1","result":{"kind":"approved"}},"timestamp":"2026-11-28T17:34:10.000Z"}
{"type":"permission.completed","data":{"requestId":"r2","result":{"kind":"approved"}},"timestamp":"2026-11-28T17:34:11.000Z"}
{"type":"permission.requested","data":{"requestId":"r3","permissionRequest":{"kind":"mcp","serverName":"github","toolName":"create_issue","toolTitle":"Create issue"}},"timestamp":"2026-11-28T17:34:12.000Z"}
{"type":"permission.completed","data":{"requestId":"r3","result":{"kind":"denied-interactively-by-user"}},"timestamp":"2026-11-28T17:34:13.000Z"}
`)
	checkCopilotStatuses(t, lines,
		"working", "awaiting_decision: approve shell: make a", "awaiting_decision: approve write: /work/demo/b.txt", "working",
		"awaiting_decision: approve mcp: github/Create issue", "working")
}

// A permission prompt shows a read-only card with the tool and its command, resolved by
// the answer; one cut short by Esc is resolved too.
func TestCopilotPermissionShowsACard(t *testing.T) {
	for _, tc := range []struct{ marker, outcome string }{
		{"syre-perm-b", "approved"}, {"syre-perm-d", ""}, {"syre-perm-c", "cancelled"},
	} {
		var asked, resolved []protocol.AgentChatEvent
		for _, ev := range CopilotEvents("c1", copilotSequence(t, tc.marker)) {
			switch ev.Kind {
			case protocol.EventElicitation:
				asked = append(asked, ev)
			case protocol.EventElicitationOK:
				resolved = append(resolved, ev)
			case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
				protocol.EventMessage, protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan,
				protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent,
				protocol.EventJob, protocol.EventError, protocol.EventUserMessage, protocol.EventTitle,
				protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
			}
		}
		if len(asked) != 1 || len(resolved) != 1 {
			t.Fatalf("%s: asked %d, resolved %d", tc.marker, len(asked), len(resolved))
		}
		el, call := asked[0].Elicitation, asked[0].Elicitation.ToolCall
		cmd := "touch " + tc.marker + ".txt && echo made-" + tc.marker[len(tc.marker)-1:]
		if el.Kind != protocol.ElicitPermission || el.ID == "" || len(el.Options) != 0 || el.AllowText {
			t.Fatalf("%s: elicitation = %+v", tc.marker, el)
		}
		if el.Permission == nil || el.Permission.Summary != "Create the requested file and print confirmation" {
			t.Fatalf("%s: permission = %+v", tc.marker, el.Permission)
		}
		if call == nil || call.Kind != "execute" || call.Title != "Run: "+cmd || !strings.Contains(call.Input, cmd) {
			t.Fatalf("%s: tool call = %+v", tc.marker, call)
		}
		if resolved[0].Elicitation.ID != el.ID {
			t.Fatalf("%s: resolved %q, asked %q", tc.marker, resolved[0].Elicitation.ID, el.ID)
		}
		if tc.outcome != "" && resolved[0].Text != tc.outcome {
			t.Fatalf("%s: outcome %q", tc.marker, resolved[0].Text)
		}
	}
}

// A prompt left open when the session aborts or ends is resolved with it.
func TestCopilotOpenPromptResolvesOnAbort(t *testing.T) {
	lines := []byte(`{"type":"permission.requested","data":{"requestId":"r1","permissionRequest":{"kind":"write","fileName":"/work/demo/b.txt","intention":"Write b"}},"timestamp":"2026-11-28T17:34:09.200Z"}
{"type":"abort","data":{},"timestamp":"2026-11-28T17:34:10.000Z"}
`)
	var kinds []string
	for _, ev := range CopilotEvents("c1", lines) {
		if ev.Kind == protocol.EventElicitation || ev.Kind == protocol.EventElicitationOK {
			kinds = append(kinds, string(ev.Kind)+":"+ev.Elicitation.ID)
		}
	}
	if strings.Join(kinds, " ") != "elicitation:r1 elicitation_resolved:r1" {
		t.Fatalf("kinds = %v", kinds)
	}
}

// copilotPendingCalls lists the pending call of each awaiting_decision status, "-" for none.
func copilotPendingCalls(evs []protocol.AgentChatEvent) []string {
	var out []string
	for _, ev := range evs {
		if ev.Kind != protocol.EventStatus || ev.Status != protocol.ChatStatusAwaitingDecision {
			continue
		}
		c := ev.PendingCall
		if c == nil {
			out = append(out, "-")
			continue
		}
		out = append(out, strings.Join([]string{c.Tool, string(c.Action), c.Command, strings.Join(c.Paths, ","), c.URL, c.Summary}, "|"))
	}
	return out
}

// A permission request names what it asks to run, write, read or fetch: the status that
// waits on it carries that call. A request that does not say (an MCP tool) and a
// prompting tool call (ask_user) carry none.
func TestCopilotPendingCall(t *testing.T) {
	lines := []byte(`{"type":"assistant.turn_start","data":{},"timestamp":"2026-11-28T17:34:09.000Z"}
{"type":"permission.requested","data":{"requestId":"r1","permissionRequest":{"kind":"shell","fullCommandText":"make a","intention":"Build a"}},"timestamp":"2026-11-28T17:34:09.100Z"}
{"type":"permission.completed","data":{"requestId":"r1","result":{"kind":"approved"}},"timestamp":"2026-11-28T17:34:10.000Z"}
{"type":"permission.requested","data":{"requestId":"r2","permissionRequest":{"kind":"write","fileName":"/work/demo/b.txt","intention":"Write b"}},"timestamp":"2026-11-28T17:34:10.200Z"}
{"type":"permission.completed","data":{"requestId":"r2","result":{"kind":"approved"}},"timestamp":"2026-11-28T17:34:11.000Z"}
{"type":"permission.requested","data":{"requestId":"r3","permissionRequest":{"kind":"url","url":"https://example.com/spec"}},"timestamp":"2026-11-28T17:34:11.200Z"}
{"type":"permission.completed","data":{"requestId":"r3","result":{"kind":"approved"}},"timestamp":"2026-11-28T17:34:12.000Z"}
{"type":"permission.requested","data":{"requestId":"r4","permissionRequest":{"kind":"mcp","serverName":"github","toolName":"create_issue","toolTitle":"Create issue"}},"timestamp":"2026-11-28T17:34:12.200Z"}
{"type":"permission.completed","data":{"requestId":"r4","result":{"kind":"approved"}},"timestamp":"2026-11-28T17:34:13.000Z"}
{"type":"permission.requested","data":{"requestId":"r5","permissionRequest":{"kind":"shell","fullCommandText":""}},"timestamp":"2026-11-28T17:34:13.200Z"}
`)
	got := copilotPendingCalls(CopilotEvents("c1", lines))
	want := []string{
		"bash|run|make a|||Build a",
		"edit|edit||/work/demo/b.txt||Write b",
		"web_fetch|fetch|||https://example.com/spec|",
		"-",
		"-",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("pending calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The recorded session's prompt, and a question the agent asks.
	if got := copilotPendingCalls(CopilotEvents("c1", copilotSequence(t, "syre-perm-b"))); len(got) != 1 ||
		got[0] != "bash|run|touch syre-perm-b.txt && echo made-b|||Create the requested file and print confirmation" {
		t.Fatalf("recorded prompt's call = %q", got)
	}
	if got := copilotPendingCalls(CopilotEvents("c1", copilotSequence(t, "which color"))); len(got) != 1 || got[0] != "-" {
		t.Fatalf("ask_user's call = %q", got)
	}
}
