package observe

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// Synthetic transcript records (the shapes claude writes, none of a real session).
const (
	pendPrompt    = `{"type":"user","uuid":"u1","timestamp":"2026-11-30T10:00:00Z","message":{"role":"user","content":"clean the build"}}`
	pendBash      = `{"type":"assistant","uuid":"a1","timestamp":"2026-11-30T10:00:01Z","message":{"id":"m1","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"rm -rf dist","description":"Remove the build output"}}]}}`
	pendBashDone  = `{"type":"user","uuid":"u2","timestamp":"2026-11-30T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`
	pendBash2     = `{"type":"assistant","uuid":"a2","timestamp":"2026-11-30T10:00:03Z","message":{"id":"m2","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{"command":"make build"}}]}}`
	pendRead      = `{"type":"assistant","uuid":"a3","timestamp":"2026-11-30T10:00:03Z","message":{"id":"m2","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_3","name":"Read","input":{"file_path":"/work/demo/Makefile"}}]}}`
	pendEdit      = `{"type":"assistant","uuid":"a4","timestamp":"2026-11-30T10:00:04Z","message":{"id":"m3","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_4","name":"Edit","input":{"file_path":"/work/demo/main.go","old_string":"a","new_string":"b"}}]}}`
	pendFetch     = `{"type":"assistant","uuid":"a5","timestamp":"2026-11-30T10:00:05Z","message":{"id":"m4","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_5","name":"WebFetch","input":{"url":"https://example.com/spec","prompt":"read it"}}]}}`
	pendAgent     = `{"type":"assistant","uuid":"a6","timestamp":"2026-11-30T10:00:06Z","message":{"id":"m5","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_6","name":"Agent","input":{"description":"look around","prompt":"..."}}]}}`
	pendSideBash  = `{"type":"assistant","isSidechain":true,"uuid":"a7","timestamp":"2026-11-30T10:00:07Z","message":{"id":"m6","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_7","name":"Bash","input":{"command":"ls"}}]}}`
	pendInterrupt = `{"type":"user","uuid":"u3","timestamp":"2026-11-30T10:00:08Z","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`
	pendNotice    = `{"type":"user","uuid":"u4","timestamp":"2026-11-30T10:00:09Z","origin":{"kind":"task-notification"},"message":{"role":"user","content":"<task-notification><task-id>b1</task-id><status>completed</status><summary>Background command \"x\" completed (exit code 0)</summary></task-notification>"}}`
	pendMCP       = `{"type":"assistant","uuid":"a8","timestamp":"2026-11-30T10:00:10Z","message":{"id":"m7","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_8","name":"mcp__github__create_issue","input":{"title":"x"}}]}}`
)

func pendLines(recs ...string) []byte { return []byte(strings.Join(recs, "\n") + "\n") }

func TestClaudePendingCall(t *testing.T) {
	rmDist := &protocol.ObservedPendingCall{Tool: "Bash", Action: protocol.PermissionActionRun, Command: "rm -rf dist", Summary: "Remove the build output"}
	makeBuild := &protocol.ObservedPendingCall{Tool: "Bash", Action: protocol.PermissionActionRun, Command: "make build"}
	cases := []struct {
		name  string
		lines []byte
		tail  bool // lines are the transcript's end, not all of it
		tool  string
		want  *protocol.ObservedPendingCall
	}{
		{name: "the one call with no result", lines: pendLines(pendPrompt, pendBash), tool: "Bash", want: rmDist},
		{name: "an edit names its file", lines: pendLines(pendPrompt, pendEdit), tool: "Edit",
			want: &protocol.ObservedPendingCall{Tool: "Edit", Action: protocol.PermissionActionEdit, Paths: []string{"/work/demo/main.go"}}},
		{name: "a fetch names its URL", lines: pendLines(pendPrompt, pendFetch), tool: "WebFetch",
			want: &protocol.ObservedPendingCall{Tool: "WebFetch", Action: protocol.PermissionActionFetch, URL: "https://example.com/spec"}},
		{name: "an MCP call is reported by name alone", lines: pendLines(pendPrompt, pendMCP), tool: "mcp__github__create_issue",
			want: &protocol.ObservedPendingCall{Tool: "mcp__github__create_issue", Action: protocol.PermissionActionOther}},
		{name: "the call already has its result", lines: pendLines(pendPrompt, pendBash, pendBashDone), tool: "Bash"},
		{name: "the call after an answered one", lines: pendLines(pendPrompt, pendBash, pendBashDone, pendBash2), tool: "Bash", want: makeBuild},
		{name: "two calls of the tool wait", lines: pendLines(pendPrompt, pendBash, pendBash2), tool: "Bash"},
		{name: "another tool's call also runs", lines: pendLines(pendPrompt, pendRead, pendBash2), tool: "Bash", want: makeBuild},
		{name: "the prompt names another tool", lines: pendLines(pendPrompt, pendBash), tool: "Edit"},
		{name: "a sub-agent runs: the prompt may be its own", lines: pendLines(pendPrompt, pendAgent, pendBash2), tool: "Bash"},
		{name: "a sub-agent's call is not the session's", lines: pendLines(pendPrompt, pendSideBash), tool: "Bash"},
		{name: "an interrupted turn's call is over", lines: pendLines(pendPrompt, pendBash, pendInterrupt, pendPrompt, pendBash2), tool: "Bash", want: makeBuild},
		{name: "a job's notice does not start a turn", lines: pendLines(pendPrompt, pendBash, pendNotice, pendBash2), tool: "Bash"},
		{name: "a tail with no turn start", lines: pendLines(pendBash2), tail: true, tool: "Bash"},
		{name: "a tail with the turn's start", lines: pendLines(pendBashDone, pendPrompt, pendBash2), tail: true, tool: "Bash", want: makeBuild},
		{name: "no records", tool: "Bash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudePendingCall(tc.lines, !tc.tail, tc.tool); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("pending call = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A command too long to carry whole is not reported cut.
func TestClaudePendingCallLongCommand(t *testing.T) {
	long := strings.Repeat("x", protocol.MaxObservedCommandBytes+1)
	rec := `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"` + long + `"}}]}}`
	if got := claudePendingCall(pendLines(pendPrompt, rec), true, "Bash"); got != nil {
		t.Fatalf("pending call = %+v, want none", got)
	}
}

func TestReadTailStartsAtALine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte("first line\nsecond\nthird\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tail, whole, err := readTail(path, 10)
	if err != nil || whole || string(tail) != "third\n" {
		t.Fatalf("tail = %q whole %v err %v", tail, whole, err)
	}
	tail, whole, err = readTail(path, 1<<20)
	if err != nil || !whole || string(tail) != "first line\nsecond\nthird\n" {
		t.Fatalf("whole file = %q whole %v err %v", tail, whole, err)
	}
}
