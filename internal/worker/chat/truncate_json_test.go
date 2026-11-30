package chat

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestTruncateJSONWrite50KB(t *testing.T) {
	// 50 KB file write with content both after and before file_path.
	var sb strings.Builder
	for i := 1; sb.Len() < 50*1024; i++ {
		fmt.Fprintf(&sb, "line %04d: package main // some code here\n", i)
	}
	content := sb.String()

	for _, order := range []string{"path-first", "content-first"} {
		t.Run(order, func(t *testing.T) {
			var raw string
			encContent, err := json.Marshal(content)
			if err != nil {
				t.Fatal(err)
			}
			if order == "path-first" {
				raw = `{"file_path":"/work/big.go","content":` + string(encContent) + `}`
			} else {
				raw = `{"content":` + string(encContent) + `,"file_path":"/work/big.go"}`
			}

			got := TruncateJSON(raw, claudeInputMax)
			if len(got) > claudeInputMax {
				t.Fatalf("len=%d > max=%d", len(got), claudeInputMax)
			}
			if !jsontext.Value(got).IsValid() {
				t.Fatalf("cut input is not valid JSON: %s", got)
			}
			var parsed struct {
				FilePath string `json:"file_path"`
				Content  string `json:"content"`
			}
			if err := json.Unmarshal([]byte(got), &parsed); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if parsed.FilePath != "/work/big.go" {
				t.Fatalf("file_path = %q, want /work/big.go", parsed.FilePath)
			}
			if !strings.HasPrefix(parsed.Content, "line 0001: package main") {
				t.Fatalf("content prefix lost: %q", parsed.Content[:min(len(parsed.Content), 60)])
			}
			if !strings.HasSuffix(parsed.Content, "…") {
				t.Fatalf("content should end with cut marker: %q", parsed.Content[max(0, len(parsed.Content)-20):])
			}
		})
	}
}

func TestTruncateJSONPreservesOtherFields(t *testing.T) {
	// Bash call with long command, description, timeout number and background bool.
	cmd := "echo start\n" + strings.Repeat("echo a very long line of shell script\n", 120)
	raw, err := json.Marshal(map[string]any{
		"command":           cmd,
		"description":       "Run the build",
		"timeout":           60000,
		"run_in_background": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := TruncateJSON(string(raw), 500)
	if len(got) > 500 {
		t.Fatalf("len=%d > 500", len(got))
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, got)
	}
	if m["description"] != "Run the build" {
		t.Fatalf("description = %v", m["description"])
	}
	if m["timeout"] != float64(60000) {
		t.Fatalf("timeout = %v", m["timeout"])
	}
	if m["run_in_background"] != true {
		t.Fatalf("run_in_background = %v", m["run_in_background"])
	}
	gotCmd, _ := m["command"].(string)
	if !strings.HasPrefix(gotCmd, "echo start\n") || !strings.HasSuffix(gotCmd, "…") {
		t.Fatalf("command = %q", gotCmd)
	}
}

func TestTruncateJSONWaterFillsMultipleStrings(t *testing.T) {
	// Edit with short file_path, medium old_string, huge new_string.
	oldStr := strings.Repeat("a", 150)
	newStr := strings.Repeat("b", 4000)
	raw := `{"file_path":"/w/x.go","old_string":"` + oldStr + `","new_string":"` + newStr + `"}`
	got := TruncateJSON(raw, 500)
	if len(got) > 500 {
		t.Fatalf("len=%d > 500", len(got))
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if m["file_path"] != "/w/x.go" {
		t.Fatalf("file_path = %q", m["file_path"])
	}
	if m["old_string"] != oldStr {
		t.Fatalf("old_string should be untouched, got len=%d", len(m["old_string"]))
	}
	if !strings.HasPrefix(m["new_string"], "bbbb") || !strings.HasSuffix(m["new_string"], "…") {
		t.Fatalf("new_string = %q", m["new_string"])
	}
}

func TestTruncateJSONEscapesAndUnicode(t *testing.T) {
	// Quotes, backslashes, newlines, control chars and multi-byte runes near the cut.
	s := strings.Repeat("héllo \"world\" \\ \n\t\x01 🚀 ", 200)
	enc, err := json.Marshal(map[string]string{"text": s})
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{40, 41, 42, 43, 44, 45, 100, 250} {
		got := TruncateJSON(string(enc), limit)
		if len(got) > limit {
			t.Fatalf("limit=%d: len=%d > limit", limit, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("limit=%d: invalid UTF-8", limit)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(got), &m); err != nil {
			t.Fatalf("limit=%d: invalid JSON: %v\n%s", limit, err, got)
		}
		if !strings.HasSuffix(m["text"], "…") {
			t.Fatalf("limit=%d: missing cut marker: %q", limit, m["text"])
		}
	}
}

func TestTruncateJSONAlwaysValid(t *testing.T) {
	// Stress cases: top-level JSON string (Copilot apply_patch), huge number array,
	// huge array of edit objects, object with hundreds of keys, pretty-printed JSON.
	nums := make([]int, 2000)
	for i := range nums {
		nums[i] = i
	}
	numsJSON, _ := json.Marshal(map[string]any{"file_path": "/w/a.go", "nums": nums})

	edits := make([]map[string]string, 100)
	for i := range edits {
		edits[i] = map[string]string{"old_string": strings.Repeat("x", 100), "new_string": strings.Repeat("y", 100)}
	}
	editsJSON, _ := json.Marshal(map[string]any{"file_path": "/w/a.go", "edits": edits})

	manyKeys := map[string]int{}
	for i := range 300 {
		manyKeys[fmt.Sprintf("key_%04d", i)] = i
	}
	manyKeysJSON, _ := json.Marshal(manyKeys)

	patchJSON, _ := json.Marshal("*** Begin Patch\n*** Add File: /w/big.go\n" + strings.Repeat("+line\n", 1000))

	prettyJSON := "{\n  \"file_path\": \"/w/a.go\",\n  \"x\": 1\n" + strings.Repeat(" ", 300) + "}"

	cases := []struct {
		name  string
		input string
		max   int
	}{
		{"nums-array", string(numsJSON), 500},
		{"edits-array", string(editsJSON), 500},
		{"many-keys", string(manyKeysJSON), 500},
		{"top-level-string", string(patchJSON), 500},
		{"pretty-compacts-under-max", prettyJSON, 100},
		{"giant-number", strings.Repeat("9", 500), 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateJSON(tc.input, tc.max)
			if len(got) > tc.max {
				t.Fatalf("len=%d > max=%d", len(got), tc.max)
			}
			if !jsontext.Value(got).IsValid() {
				t.Fatalf("not valid JSON: %s", got)
			}
		})
	}

	// Verify file_path survived in nums-array and edits-array.
	var nm map[string]any
	_ = json.Unmarshal([]byte(TruncateJSON(string(numsJSON), 500)), &nm)
	if nm["file_path"] != "/w/a.go" {
		t.Fatalf("nums-array lost file_path: %v", nm)
	}
	var em map[string]any
	_ = json.Unmarshal([]byte(TruncateJSON(string(editsJSON), 500)), &em)
	if em["file_path"] != "/w/a.go" {
		t.Fatalf("edits-array lost file_path: %v", em)
	}
}

func TestTruncateJSONNonJSONFallback(t *testing.T) {
	raw := "*** Begin Patch\n*** Update File: a.go\n" + strings.Repeat("+hello\n", 200)
	got := TruncateJSON(raw, 100)
	if !strings.HasSuffix(got, "…") || len(got) > 100+len("…") {
		t.Fatalf("fallback = %q (len=%d)", got, len(got))
	}
	// Short input unchanged.
	short := `{"a": 1}`
	if got := TruncateJSON(short, 100); got != short {
		t.Fatalf("short changed: %q", got)
	}
}

func TestClaudeAndACPToolCallLongInputValidJSON(t *testing.T) {
	content := strings.Repeat("func f() { return }\n", 2600) // ~52 KB
	raw, err := json.Marshal(map[string]any{
		"content":   content,
		"file_path": "/work/big.go",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Claude Write
	tc := claudeToolCall("c1", "Write", jsontext.Value(raw))
	if len(tc.Input) > claudeInputMax {
		t.Fatalf("claude len=%d > %d", len(tc.Input), claudeInputMax)
	}
	var got struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal([]byte(tc.Input), &got); err != nil {
		t.Fatalf("claude input invalid JSON: %v", err)
	}
	if got.FilePath != "/work/big.go" || !strings.HasPrefix(got.Content, "func f()") || !strings.HasSuffix(got.Content, "…") {
		t.Fatalf("claude parsed = %+v", got)
	}

	// ACP tool_call update
	var acpTC struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	title, kind := "Write", "edit"
	u := &acpUpdate{
		ToolCallID: "a1",
		Title:      &title,
		Kind:       &kind,
		RawInput:   jsontext.Value(raw),
	}
	out := &protocol.AgentToolCall{ID: "a1"}
	mergeToolCall(out, u)
	if len(out.Input) > acpToolTextMax {
		t.Fatalf("acp len=%d > %d", len(out.Input), acpToolTextMax)
	}
	if err := json.Unmarshal([]byte(out.Input), &acpTC); err != nil {
		t.Fatalf("acp input invalid JSON: %v", err)
	}
	if acpTC.FilePath != "/work/big.go" || !strings.HasPrefix(acpTC.Content, "func f()") || !strings.HasSuffix(acpTC.Content, "…") {
		t.Fatalf("acp parsed = %+v", acpTC)
	}
	if out.FullInput == "" {
		t.Fatal("acp FullInput should still be populated for edit calls")
	}
}
