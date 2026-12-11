package protocol

import "testing"

func TestPermissionCallKey(t *testing.T) {
	key := func(p AgentPermission) string {
		t.Helper()
		k, ok := PermissionCallKey(&p)
		if !ok {
			t.Fatalf("no key for %+v", p)
		}
		return k
	}
	run := AgentPermission{Tool: "Bash", Action: PermissionActionRun, Command: "rm -rf dist"}

	same := []AgentPermission{
		{Tool: "bash", Action: PermissionActionRun, Command: "  rm -rf dist\r\n"},
		{Tool: "Bash", Action: PermissionActionRun, Command: "rm -rf dist", Summary: "another description", Cwd: "/elsewhere", Note: "x", Raw: "{}"},
	}
	for _, p := range same {
		if key(p) != key(run) {
			t.Errorf("%+v is not the same call as %+v", p, run)
		}
	}
	different := []AgentPermission{
		{Tool: "Bash", Action: PermissionActionRun, Command: "rm -rf  dist"}, // inner whitespace is the command's
		{Tool: "Bash", Action: PermissionActionRun, Command: "rm -rf dist/"},
		{Tool: "Bash", Action: PermissionActionRun, Command: "rm -rf dist && rm -rf /"},
		{Tool: "PowerShell", Action: PermissionActionRun, Command: "rm -rf dist"},
		{Tool: "Bash", Action: PermissionActionOther, Command: "rm -rf dist"},
		{Tool: "Bash", Action: PermissionActionRun, Command: "rm -rf dist", Paths: []string{"/work/x"}},
		{Tool: "Bash", Action: PermissionActionRun, Command: "rm -rf dist", URL: "https://example.com"},
	}
	for _, p := range different {
		if key(p) == key(run) {
			t.Errorf("%+v is the same call as %+v", p, run)
		}
	}

	edit := AgentPermission{Tool: "Edit", Action: PermissionActionEdit, Paths: []string{"/work/demo/a.go", "/work/demo/b.go"}}
	if key(AgentPermission{Tool: "Edit", Action: PermissionActionEdit, Paths: []string{`\work\demo\b.go`, "/work/demo/./a.go", "/work/demo/a.go"}}) != key(edit) {
		t.Error("the same paths, written otherwise, are another call")
	}
	if key(AgentPermission{Tool: "Edit", Action: PermissionActionEdit, Paths: []string{"/work/demo/a.go"}}) == key(edit) {
		t.Error("fewer paths are the same call")
	}
	if key(AgentPermission{Tool: "Edit", Action: PermissionActionEdit, Paths: []string{"/work/demo/A.go", "/work/demo/b.go"}}) == key(edit) {
		t.Error("a path in another case is the same call")
	}

	// Nothing to compare, or a value that was cut: the same as no other call.
	for _, p := range []*AgentPermission{
		nil,
		{Tool: "mcp__github__create_issue", Action: PermissionActionOther, Summary: "Create an issue"},
		{Action: PermissionActionRun, Command: "ls"},
		{Tool: "Bash", Action: PermissionActionRun, Command: "cat <<EOF\nlong…"},
		{Tool: "Edit", Action: PermissionActionEdit, Paths: []string{"/work/demo/very-long…"}},
		{Tool: "WebFetch", Action: PermissionActionFetch, URL: "https://example.com/…"},
	} {
		if k, ok := PermissionCallKey(p); ok {
			t.Errorf("%+v has key %q, want none", p, k)
		}
	}
}

func TestObservedPendingCallOf(t *testing.T) {
	tc := &AgentToolCall{ID: "t1", Name: "Bash", Kind: ToolExecute, Title: "Run: go test ./...", Input: `{"command":"go test ./...","description":"Run the tests"}`}
	got := ObservedPendingCallOf(tc, "")
	want := &ObservedPendingCall{Tool: "Bash", Action: PermissionActionRun, Command: "go test ./...", Summary: "Run the tests"}
	if !got.Equal(want) {
		t.Fatalf("pending call = %+v, want %+v", got, want)
	}
	if tc.Title != "Run: go test ./..." {
		t.Fatalf("the tool call was changed: %+v", tc)
	}
	// The summary is the agent's, never a title Syre composed for the transcript.
	read := ObservedPendingCallOf(&AgentToolCall{Name: "Read", Kind: ToolRead, Title: "Read: /work/a.go", Paths: []string{"/work/a.go"}, Input: `{"file_path":"/work/a.go"}`}, "")
	if read == nil || read.Summary != "" || read.Action != PermissionActionRead || len(read.Paths) != 1 || read.Paths[0] != "/work/a.go" {
		t.Fatalf("read call = %+v", read)
	}
	if p := got.Permission(); p.Tool != "Bash" || p.Command != "go test ./..." || p.Raw != "" || PermissionHeadline(p) != "go test ./..." {
		t.Fatalf("permission = %+v", p)
	}
	for name, tc := range map[string]*AgentToolCall{
		"no tool":       {Kind: ToolExecute, Input: `{"command":"ls"}`},
		"a cut command": {Name: "Bash", Kind: ToolExecute, Input: `{"command":"cat <<EOF…"}`},
		"nil":           nil,
	} {
		if got := ObservedPendingCallOf(tc, ""); got != nil {
			t.Errorf("%s: pending call = %+v, want none", name, got)
		}
	}
	var none *ObservedPendingCall
	if !none.Equal(nil) || none.Equal(want) || want.Equal(none) || none.Permission() != nil {
		t.Error("nil pending calls compare wrongly")
	}
}
