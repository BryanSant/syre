package chat

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func noRedact(s string) string { return s }

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runEdit plays a Claude edit call: the start read, the tool writing after, the snapshot.
func runEdit(t *testing.T, name, input, path string, before *string, after string) []protocol.AgentToolFile {
	t.Helper()
	if before != nil {
		writeFile(t, path, *before)
	}
	e := claudeEditStart(name, jsontext.Value(input), filepath.Dir(path))
	if e == nil {
		t.Fatalf("%s: no edit", name)
	}
	writeFile(t, path, after)
	return e.files(noRedact)
}

func ptr(s string) *string { return &s }

// jsonQuote encodes s as a JSON string literal (escaping Windows backslashes).
func jsonQuote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestClaudeEditSnapshots(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")

	// Forward-validated: the start read with the edit applied is the file after.
	fs := runEdit(t, "Edit", `{"file_path":"f.txt","old_string":"b","new_string":"B"}`, path, ptr("a\nb\nc\n"), "a\nB\nc\n")
	if len(fs) != 1 || !fs[0].HasBefore || fs[0].Before != "a\nb\nc\n" || fs[0].After != "a\nB\nc\n" || fs[0].Path != path || fs[0].Created {
		t.Fatalf("forward = %+v", fs)
	}

	// The start read raced the tool (it already saw the edit): reverse-applied.
	writeFile(t, path, "x\nNEW\ny\n")
	e := claudeEditStart("Edit", jsontext.Value(`{"file_path":`+jsonQuote(t, path)+`,"old_string":"old","new_string":"NEW"}`), "")
	fs = e.files(noRedact)
	if len(fs) != 1 || !fs[0].HasBefore || fs[0].Before != "x\nold\ny\n" {
		t.Fatalf("reverse = %+v", fs)
	}

	// Ambiguous reverse (the new text occurs twice) with a raced read: unknown.
	writeFile(t, path, "NEW NEW")
	e = claudeEditStart("Edit", jsontext.Value(`{"file_path":`+jsonQuote(t, path)+`,"old_string":"old","new_string":"NEW"}`), "")
	if fs = e.files(noRedact); len(fs) != 1 || fs[0].HasBefore || !fs[0].HasAfter {
		t.Fatalf("ambiguous = %+v", fs)
	}

	// MultiEdit with replace_all, validated forward.
	fs = runEdit(t, "MultiEdit", `{"file_path":"f.txt","edits":[{"old_string":"a","new_string":"b","replace_all":true},{"old_string":"c","new_string":"d"}]}`,
		path, ptr("a a c"), "b b d")
	if len(fs) != 1 || fs[0].Before != "a a c" || !fs[0].HasBefore {
		t.Fatalf("multiedit = %+v", fs)
	}
	// MultiEdit reversed in order when the read raced.
	writeFile(t, path, "one TWO three")
	e = claudeEditStart("MultiEdit", jsontext.Value(`{"file_path":`+jsonQuote(t, path)+`,"edits":[{"old_string":"1","new_string":"one"},{"old_string":"one 2","new_string":"one TWO"}]}`), "")
	if fs = e.files(noRedact); fs[0].Before != "1 2 three" || !fs[0].HasBefore {
		t.Fatalf("multiedit reverse = %+v", fs)
	}
}

func TestClaudeWriteSnapshots(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "w.txt")
	in := `{"file_path":` + jsonQuote(t, path) + `,"content":"new"}`

	fs := runEdit(t, "Write", in, path, nil, "new")
	if len(fs) != 1 || !fs[0].Created || !fs[0].HasBefore || fs[0].Before != "" || fs[0].After != "new" {
		t.Fatalf("created = %+v", fs)
	}
	fs = runEdit(t, "Write", in, path, ptr("old"), "new")
	if fs[0].Created || !fs[0].HasBefore || fs[0].Before != "old" {
		t.Fatalf("overwrite = %+v", fs)
	}
	// The start read already shows the new content: the before is unknown.
	fs = runEdit(t, "Write", in, path, ptr("new"), "new")
	if fs[0].HasBefore || fs[0].Created || !fs[0].HasAfter {
		t.Fatalf("unknown = %+v", fs)
	}
}

func TestSnapshotLimits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.txt")
	in := `{"file_path":` + jsonQuote(t, path) + `,"content":"x"}`
	big := strings.Repeat("x", protocol.ToolSnapshotMax+1)

	fs := runEdit(t, "Write", in, path, ptr("small"), big)
	if !fs[0].Truncated || fs[0].HasAfter || fs[0].After != "" || fs[0].Before != "" {
		t.Fatalf("big after = %+v", fs)
	}
	fs = runEdit(t, "Write", in, path, ptr(big), "small")
	if !fs[0].Truncated || fs[0].HasBefore || !fs[0].HasAfter || fs[0].After != "small" {
		t.Fatalf("big before = %+v", fs)
	}
	fs = runEdit(t, "Write", in, path, ptr("text"), "bin\x00ary")
	if !fs[0].Binary || fs[0].HasAfter || fs[0].HasBefore || fs[0].After != "" {
		t.Fatalf("binary = %+v", fs)
	}
	// Content is redacted.
	tok := "sk-ant-api03-" + strings.Repeat("a", 40)
	writeFile(t, path, "old")
	e := claudeEditStart("Write", jsontext.Value(in), "")
	writeFile(t, path, "key="+tok)
	if fs = e.files(Redact); strings.Contains(fs[0].After, tok) || !strings.Contains(fs[0].After, "[redacted]") {
		t.Fatalf("not redacted: %q", fs[0].After)
	}
	if e := claudeEditStart("Read", jsontext.Value(in), ""); e != nil {
		t.Fatal("Read is not snapshotted")
	}
}

func TestSetFullInput(t *testing.T) {
	long := `{"file_path":"/a","content":"` + strings.Repeat("x", 3000) + `"}`
	tc := &protocol.AgentToolCall{Kind: "edit"}
	SetFullInput(tc, long, claudeInputMax, Redact)
	if tc.FullInput != long || tc.FullInputTruncated {
		t.Fatalf("full input = %d bytes, truncated %v", len(tc.FullInput), tc.FullInputTruncated)
	}
	tc = &protocol.AgentToolCall{Kind: "execute"}
	if SetFullInput(tc, long, claudeInputMax, Redact); tc.FullInput != "" {
		t.Fatal("non-edit call kept its input")
	}
	tc = &protocol.AgentToolCall{Kind: "edit"}
	if SetFullInput(tc, `{"a":1}`, claudeInputMax, Redact); tc.FullInput != "" {
		t.Fatal("short input kept twice")
	}
	huge := strings.Repeat("é", protocol.ToolFullInputMax)
	tc = &protocol.AgentToolCall{Kind: "edit"}
	SetFullInput(tc, huge, claudeInputMax, Redact)
	if !tc.FullInputTruncated || len(tc.FullInput) > protocol.ToolFullInputMax || !strings.HasPrefix(huge, tc.FullInput) {
		t.Fatalf("huge: %d bytes, truncated %v", len(tc.FullInput), tc.FullInputTruncated)
	}
}

func TestCodexChangeFiles(t *testing.T) {
	dir := t.TempDir()
	s := &codexSession{opts: protocol.AgentChatOpen{Cwd: dir}}
	upd := filepath.Join(dir, "u.go")
	writeFile(t, upd, "old")
	it := codexItem{Type: "fileChange", Changes: []codexChange{{Path: "u.go"}, {Path: "n.go"}}}
	it.Changes[1].Kind.Type = "add"
	starts := s.readChangeStarts(it)
	writeFile(t, upd, "new")
	writeFile(t, filepath.Join(dir, "n.go"), "created")
	fs := s.changeFiles(it, starts)
	if len(fs) != 2 || fs[0].Before != "old" || fs[0].After != "new" || !fs[0].HasBefore || !fs[1].Created || fs[1].After != "created" {
		t.Fatalf("files = %+v", fs)
	}
	// No start read (the item was first seen completed): unknown before, added = created.
	fs = s.changeFiles(it, nil)
	if fs[0].HasBefore || !fs[1].Created {
		t.Fatalf("no starts = %+v", fs)
	}
}

// TestClaudeSessionToolDetail drives a Write through the engine: the full input goes once
// with the call's start, the snapshot with its result.
func TestClaudeSessionToolDetail(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "a.txt")
	writeFile(t, path, "before")
	content := strings.Repeat("y", 3000)
	procs := make(chan *ccFakeProc, 1)
	e, _ := newTestClaude(t, fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, _ int) { procs <- p }})
	rec := newCCRecorder()
	s, err := e.Open(t.Context(), Account{ID: "claude"}, protocol.AgentChatOpen{Cwd: cwd}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	rec.wait(t, isKind(protocol.EventSessionReady))
	if err := s.Prompt(t.Context(), protocol.AgentChatPrompt{TurnID: "t1", Text: "go"}); err != nil {
		t.Fatal(err)
	}
	p := <-procs
	input := `{"file_path":"a.txt","content":"` + content + `"}`
	p.send(`{"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"Write","input":` + input + `}]},"parent_tool_use_id":null}`)
	start, _ := rec.wait(t, isKind(protocol.EventToolCall))
	if start.ToolCall.FullInput != input || len(start.ToolCall.Input) > claudeInputMax+4 || len(start.ToolCall.Files) != 0 {
		t.Fatalf("start = full %d bytes, input %d, files %v", len(start.ToolCall.FullInput), len(start.ToolCall.Input), start.ToolCall.Files)
	}
	writeFile(t, path, content) // the CLI runs the tool
	p.send(`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"tu1","type":"tool_result","content":"ok"}]},"parent_tool_use_id":null}`)
	done, _ := rec.wait(t, isKind(protocol.EventToolCall))
	tc := done.ToolCall
	if tc.Status != "completed" || tc.FullInput != "" || len(tc.Files) != 1 || tc.Files[0].Before != "before" || tc.Files[0].After != content || tc.Files[0].Path != path {
		t.Fatalf("done = %+v", tc)
	}
}
