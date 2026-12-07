package chat

import (
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestACPMergeToolCallDiffContent(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	t.Run("diff block with empty rawInput carries unified diff in input, output and paths", func(t *testing.T) {
		tc := &protocol.AgentToolCall{ID: "d1", Status: "running"}
		mergeToolCall(tc, &acpUpdate{
			ToolCallID: "d1",
			Kind:       strPtr("edit"),
			Title:      strPtr("Edit calc.go"),
			Status:     strPtr("completed"),
			Content: jsontext.Value(`[
				{"type":"diff","path":"/work/calc.go","oldText":"package calc\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n","newText":"package calc\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"}
			]`),
		})
		if strings.Contains(tc.Output, "edited ") {
			t.Fatalf("got summary instead of diff: %q", tc.Output)
		}
		for _, want := range []string{"--- /work/calc.go", "+++ /work/calc.go", "@@ ", "-\treturn a - b", "+\treturn a + b"} {
			if !strings.Contains(tc.Output, want) {
				t.Errorf("Output missing %q:\n%s", want, tc.Output)
			}
			if !strings.Contains(tc.Input, want) {
				t.Errorf("Input missing %q:\n%s", want, tc.Input)
			}
		}
		if len(tc.Paths) != 1 || tc.Paths[0] != "/work/calc.go" {
			t.Errorf("Paths = %v, want [/work/calc.go]", tc.Paths)
		}
	})

	t.Run("grok SearchReplace keeps JSON rawInput and emits unified diff in output", func(t *testing.T) {
		tc := &protocol.AgentToolCall{ID: "d2", Status: "running"}
		mergeToolCall(tc, &acpUpdate{
			ToolCallID: "d2",
			Kind:       strPtr("edit"),
			Status:     strPtr("completed"),
			RawInput:   jsontext.Value(`{"variant":"SearchReplace","file_path":"/work/a.go","old_string":"old","new_string":"new"}`),
			Content:    jsontext.Value(`[{"type":"diff","path":"/work/a.go","oldText":"old\n","newText":"new\n"}]`),
		})
		if !strings.Contains(tc.Input, `"old_string":"old"`) {
			t.Errorf("Input was overwritten: %q", tc.Input)
		}
		if !strings.Contains(tc.Output, "-old\n+new") {
			t.Errorf("Output = %q, want unified diff with -old/+new", tc.Output)
		}
	})

	t.Run("diff block for created file uses /dev/null header", func(t *testing.T) {
		tc := &protocol.AgentToolCall{ID: "d3", Status: "running"}
		mergeToolCall(tc, &acpUpdate{
			ToolCallID: "d3",
			Kind:       strPtr("edit"),
			Status:     strPtr("completed"),
			Content:    jsontext.Value(`[{"type":"diff","path":"/work/ok.txt","oldText":"","newText":"OK\n"}]`),
		})
		want := "--- /dev/null\n+++ /work/ok.txt\n@@ -0,0 +1,1 @@\n+OK"
		if tc.Output != want {
			t.Errorf("Output =\n%s\nwant:\n%s", tc.Output, want)
		}
		if tc.Input != want {
			t.Errorf("Input =\n%s\nwant:\n%s", tc.Input, want)
		}
	})

	t.Run("small edit in large file keeps only 3 lines of context and fits under cap", func(t *testing.T) {
		var oldLines, newLines []string
		for i := 1; i <= 200; i++ {
			line := fmt.Sprintf("line %d", i)
			oldLines = append(oldLines, line)
			if i == 100 {
				newLines = append(newLines, "line 100 UPDATED")
			} else {
				newLines = append(newLines, line)
			}
		}
		oldStr := strings.Join(oldLines, "\n") + "\n"
		newStr := strings.Join(newLines, "\n") + "\n"
		diff := formatACPDiff(acpContentBlock{
			Type:    "diff",
			Path:    "src/big.go",
			OldText: &oldStr,
			NewText: newStr,
		})
		for _, want := range []string{
			"--- a/src/big.go",
			"+++ b/src/big.go",
			"@@ -97,7 +97,7 @@",
			" line 97",
			"-line 100",
			"+line 100 UPDATED",
			" line 103",
		} {
			if !strings.Contains(diff, want) {
				t.Errorf("diff missing %q:\n%s", want, diff)
			}
		}
		if strings.Contains(diff, "line 96") || strings.Contains(diff, "line 104") {
			t.Errorf("diff leaked extra context:\n%s", diff)
		}
	})
}

func TestACPMergeToolCallTerminalAndRawOutput(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	cases := []struct {
		name       string
		kind       protocol.ToolCallKind
		status     string
		priorOut   string
		content    string
		rawOutput  string
		wantOutput string
		wantStatus protocol.ToolCallStatus
	}{
		{
			name:       "terminal block with inline output",
			kind:       "execute",
			status:     "completed",
			content:    `[{"type":"terminal","terminalId":"t1","output":"hello\nworld\n"}]`,
			wantOutput: "hello\nworld\n",
			wantStatus: "completed",
		},
		{
			name:       "terminal block with only terminalId falls through to Grok Bash rawOutput bytes",
			kind:       "execute",
			status:     "completed",
			content:    `[{"type":"terminal","terminalId":"t1"}]`,
			rawOutput:  `{"type":"Bash","output":[104,105,10],"output_for_prompt":"exit: 0\nhi\n","exit_code":0}`,
			wantOutput: "hi\n",
			wantStatus: "completed",
		},
		{
			name:       "Grok Bash rawOutput with empty byte array becomes empty, not JSON",
			kind:       "execute",
			status:     "completed",
			content:    `[{"type":"terminal","terminalId":"t1"}]`,
			rawOutput:  `{"type":"Bash","output":[],"output_for_prompt":"exit: 0\n","exit_code":0,"command":"true"}`,
			wantOutput: "",
			wantStatus: "completed",
		},
		{
			name:       "Grok Bash rawOutput with output_for_prompt fallback strips exit header",
			kind:       "execute",
			status:     "completed",
			rawOutput:  `{"type":"Bash","output_for_prompt":"exit: 1\npermission denied\n","exit_code":1}`,
			wantOutput: "permission denied\n",
			wantStatus: "failed",
		},
		{
			name:       "Cursor ACP shell empty stdout and stderr clears prior permission text",
			kind:       "execute",
			status:     "completed",
			priorOut:   "Not in allowlist: ls",
			rawOutput:  `{"exitCode":0,"stdout":"","stderr":""}`,
			wantOutput: "",
			wantStatus: "completed",
		},
		{
			name:       "Cursor ACP shell stderr only",
			kind:       "execute",
			status:     "completed",
			rawOutput:  `{"exitCode":2,"stdout":"","stderr":"ls: nope\n"}`,
			wantOutput: "ls: nope\n",
			wantStatus: "failed",
		},
		{
			name:       "Cursor ACP shell stdout and stderr combined",
			kind:       "execute",
			status:     "completed",
			rawOutput:  `{"exitCode":1,"stdout":"out","stderr":"err"}`,
			wantOutput: "out\nerr",
			wantStatus: "failed",
		},
		{
			name:       "Cursor ACP task metadata-only envelope produces empty output",
			kind:       "other",
			status:     "completed",
			rawOutput:  `{"durationMs":5514,"isBackground":false}`,
			wantOutput: "",
			wantStatus: "completed",
		},
		{
			name:       "Cursor ACP task metadata-only envelope preserves prior output",
			kind:       "other",
			status:     "completed",
			priorOut:   "sub-agent report",
			rawOutput:  `{"durationMs":5514,"isBackground":false}`,
			wantOutput: "sub-agent report",
			wantStatus: "completed",
		},
		{
			name:       "Grok TaskOutput with Result.output",
			kind:       "other",
			status:     "completed",
			rawOutput:  `{"type":"TaskOutput","Result":{"task_id":"t1","status":"completed","exit_code":0,"output":"all passed\n"}}`,
			wantOutput: "all passed\n",
			wantStatus: "completed",
		},
		{
			name:       "Grok TaskOutput with empty Result.output",
			kind:       "other",
			status:     "completed",
			rawOutput:  `{"type":"TaskOutput","Result":{"task_id":"t1","status":"completed","exit_code":0,"output":""}}`,
			wantOutput: "",
			wantStatus: "completed",
		},
		{
			name:       "Grok Todo unwraps TodosUpdated.summary_for_prompt",
			kind:       "think",
			status:     "completed",
			rawOutput:  `{"type":"Todo","TodosUpdated":{"summary_for_prompt":"- [completed] 1: Done\n- [pending] 2: Next\n","todos":[]}}`,
			wantOutput: "- [completed] 1: Done\n- [pending] 2: Next",
			wantStatus: "completed",
		},
		{
			name:       "Grok ListDir unwraps entries",
			kind:       "other",
			status:     "completed",
			rawOutput:  `{"type":"ListDir","entries":[{"name":"cmd","is_dir":true},{"name":"go.mod","is_dir":false}]}`,
			wantOutput: "cmd/\ngo.mod",
			wantStatus: "completed",
		},
		{
			name:       "Grok SearchReplace rawOutput fallback unwraps concise message",
			kind:       "edit",
			status:     "completed",
			rawOutput:  `{"type":"SearchReplace","EditsApplied":{"tool_output_for_prompt_concise":"The file /work/ok.txt has been created."}}`,
			wantOutput: "The file /work/ok.txt has been created.",
			wantStatus: "completed",
		},
		{
			name:       "unknown JSON rawOutput stays compact JSON",
			kind:       "other",
			status:     "completed",
			rawOutput:  `{"custom":1,"items":["a","b"]}`,
			wantOutput: `{"custom":1,"items":["a","b"]}`,
			wantStatus: "completed",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := &protocol.AgentToolCall{ID: "tc1", Kind: c.kind, Status: "running", Output: c.priorOut}
			mergeToolCall(tc, &acpUpdate{
				ToolCallID: "tc1",
				Kind:       strPtr(string(c.kind)),
				Status:     strPtr(c.status),
				Content:    jsontext.Value(c.content),
				RawOutput:  jsontext.Value(c.rawOutput),
			})
			if tc.Output != c.wantOutput {
				t.Errorf("Output = %q, want %q", tc.Output, c.wantOutput)
			}
			if tc.Status != c.wantStatus {
				t.Errorf("Status = %q, want %q", tc.Status, c.wantStatus)
			}
			if strings.Contains(tc.Output, "[terminal output]") {
				t.Errorf("Output contains placeholder: %q", tc.Output)
			}
		})
	}
}
