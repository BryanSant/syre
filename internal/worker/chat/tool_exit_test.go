package chat

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestClaudeToolExitCode(t *testing.T) {
	cases := []struct {
		text string
		code int
		ok   bool
	}{
		{"Exit code 1\nboom", 1, true},
		{"Exit code 127", 127, true},
		{"<tool_use_error>Exit code 2\nerr</tool_use_error>", 2, true},
		{"Exit code 0\nok", 0, true},
		{"ok\nExit code 1", 0, false},
		{"Command running in background with ID: b1", 0, false},
	}
	for _, tc := range cases {
		got, ok := claudeToolExitCode(tc.text)
		if ok != tc.ok || got != tc.code {
			t.Errorf("claudeToolExitCode(%q) = (%d, %v), want (%d, %v)", tc.text, got, ok, tc.code, tc.ok)
		}
	}
}

func TestCodexToolCallExitCode(t *testing.T) {
	intPtr := func(n int) *int { return &n }
	strPtr := func(s string) *string { return &s }

	t.Run("non-zero with output preserves output and sets exit_code and failed", func(t *testing.T) {
		tc := codexToolCall(codexItem{
			Type:             "commandExecution",
			ID:               "c1",
			Command:          "go test ./...",
			Status:           "completed",
			AggregatedOutput: strPtr("FAIL\tpkg\n"),
			ExitCode:         intPtr(1),
		})
		if tc.Status != "failed" || tc.ExitCode == nil || *tc.ExitCode != 1 || tc.Output != "FAIL\tpkg\n" {
			t.Fatalf("got %+v (exit=%v)", tc, tc.ExitCode)
		}
	})

	t.Run("zero with output sets exit_code 0 and completed", func(t *testing.T) {
		tc := codexToolCall(codexItem{
			Type:             "commandExecution",
			ID:               "c2",
			Command:          "echo ok",
			Status:           "completed",
			AggregatedOutput: strPtr("ok\n"),
			ExitCode:         intPtr(0),
		})
		if tc.Status != "completed" || tc.ExitCode == nil || *tc.ExitCode != 0 || tc.Output != "ok\n" {
			t.Fatalf("got %+v (exit=%v)", tc, tc.ExitCode)
		}
	})

	t.Run("non-zero without output sets exit_code and failed", func(t *testing.T) {
		tc := codexToolCall(codexItem{
			Type:     "commandExecution",
			ID:       "c3",
			Command:  "false",
			Status:   "failed",
			ExitCode: intPtr(3),
		})
		if tc.Status != "failed" || tc.ExitCode == nil || *tc.ExitCode != 3 {
			t.Fatalf("got %+v (exit=%v)", tc, tc.ExitCode)
		}
	})
}

func TestACPMergeToolCallExitCode(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	cases := []struct {
		name       string
		kind       protocol.ToolCallKind
		status     string
		content    string
		rawOutput  string
		wantStatus protocol.ToolCallStatus
		wantCode   *int
	}{
		{
			name:       "cursor ACP non-zero exitCode",
			kind:       "execute",
			status:     "completed",
			rawOutput:  `{"exitCode":2,"stdout":"","stderr":"boom"}`,
			wantStatus: "failed",
			wantCode:   new(2),
		},
		{
			name:       "cursor ACP zero exitCode",
			kind:       "execute",
			status:     "completed",
			rawOutput:  `{"exitCode":0,"stdout":"ok","stderr":""}`,
			wantStatus: "completed",
			wantCode:   new(0),
		},
		{
			name:       "grok ACP Bash non-zero exit_code",
			kind:       "execute",
			status:     "completed",
			content:    `[{"type":"content","content":{"type":"text","text":"nope"}}]`,
			rawOutput:  `{"type":"Bash","exit_code":1,"command":"false"}`,
			wantStatus: "failed",
			wantCode:   new(1),
		},
		{
			name:       "copilot ACP shell_exit non-zero",
			kind:       "execute",
			status:     "completed",
			content:    `[{"type":"content","content":{"type":"text","text":"\n<shellId: 0 completed with exit code 4>"}}]`,
			rawOutput:  `{"contents":[{"type":"shell_exit","shellId":"0","exitCode":4}]}`,
			wantStatus: "failed",
			wantCode:   new(4),
		},
		{
			name:       "antigravity ACP content header non-zero",
			kind:       "execute",
			status:     "completed",
			content:    `[{"type":"content","content":{"type":"text","text":"Created At: 2026-11-30T00:00:00Z\nCompleted At: 2026-11-30T00:00:01Z\nCommand exited with code 3.\n\nCommand output:\nfail"}}]`,
			wantStatus: "failed",
			wantCode:   new(3),
		},
		{
			name:       "non-execute tool without exit code stays completed",
			kind:       "read",
			status:     "completed",
			content:    `[{"type":"content","content":{"type":"text","text":"Exit code: 2"}}]`,
			wantStatus: "completed",
			wantCode:   nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tc := &protocol.AgentToolCall{ID: "tc1", Kind: c.kind, Status: "running"}
			mergeToolCall(tc, &acpUpdate{
				ToolCallID: "tc1",
				Kind:       strPtr(string(c.kind)),
				Status:     strPtr(c.status),
				Content:    jsontext.Value(c.content),
				RawOutput:  jsontext.Value(c.rawOutput),
			})
			if tc.Status != c.wantStatus {
				t.Errorf("Status = %q, want %q", tc.Status, c.wantStatus)
			}
			if (tc.ExitCode == nil) != (c.wantCode == nil) || (tc.ExitCode != nil && *tc.ExitCode != *c.wantCode) {
				t.Errorf("ExitCode = %v, want %v", tc.ExitCode, c.wantCode)
			}
		})
	}
}

func TestCodexWebSearchCarriesItsAction(t *testing.T) {
	var it codexItem
	if err := unmarshal([]byte(`{"type":"webSearch","id":"w1","status":"completed","query":"q","action":{"type":"openPage","url":"https://example.com/a"}}`), &it); err != nil {
		t.Fatal(err)
	}
	tc := codexToolCall(it)
	if want := `{"action":{"type":"openPage","url":"https://example.com/a"}}`; tc.Output != want {
		t.Fatalf("output = %q, want %q", tc.Output, want)
	}
	it.Action = nil
	if tc := codexToolCall(it); tc.Output != "" {
		t.Fatalf("output without an action = %q", tc.Output)
	}
}
