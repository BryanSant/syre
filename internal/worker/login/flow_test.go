package login

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestParseExampleFlowFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "example_flow.json"))
	if err != nil {
		t.Fatalf("read example_flow.json: %v", err)
	}
	cf, err := ParseFlow(raw)
	if err != nil {
		t.Fatalf("ParseFlow(example_flow.json): %v", err)
	}
	if cf.ID != "example-device-paste" || cf.Agent != "claude" || cf.Launch != "login" || cf.Kind != protocol.LoginFlowPasteBack {
		t.Fatalf("unexpected header: %+v", cf.Flow)
	}
	if !cf.MatchesVersion("2.1.0 (Claude Code)") {
		t.Fatalf("expected 2.1.0 to match %q", cf.VersionRange)
	}
	if cf.MatchesVersion("3.0.0") {
		t.Fatalf("expected 3.0.0 not to match %q", cf.VersionRange)
	}
	if cf.MatchesVersion("0.9.9") {
		t.Fatalf("expected 0.9.9 not to match %q", cf.VersionRange)
	}
}

func TestFlowValidationRejectsUnsafeAndInvalidDefinitions(t *testing.T) {
	cases := []struct {
		name    string
		json    string
		wantErr string
	}{
		{
			name:    "unknown field rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"device_code","initial_state":"s","exec":"sh","states":{"s":{"transitions":[{"match":"x","done":true}]}}}`,
			wantErr: "unknown",
		},
		{
			name:    "missing kind rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","initial_state":"s","states":{"s":{"transitions":[{"match":"x","done":true}]}}}`,
			wantErr: "must declare kind",
		},
		{
			name:    "unknown kind rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"magic_link","initial_state":"s","states":{"s":{"transitions":[{"match":"x","done":true}]}}}`,
			wantErr: "invalid flow kind",
		},
		{
			name:    "arbitrary prompt text in send rejected",
			json:    `{"id":"f1","agent":"agy","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"transitions":[{"match":"x","send":["run rm -rf /"],"done":true}]}}}`,
			wantErr: "disallowed send token",
		},
		{
			name:    "file path in send rejected",
			json:    `{"id":"f1","agent":"agy","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"transitions":[{"match":"x","send":["/etc/passwd"],"done":true}]}}}`,
			wantErr: "disallowed send token",
		},
		{
			name:    "env variable in send rejected",
			json:    `{"id":"f1","agent":"agy","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"transitions":[{"match":"x","send":["$HOME"],"done":true}]}}}`,
			wantErr: "disallowed send token",
		},
		{
			name:    "user_code outside wait_for_code rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"transitions":[{"match":"x","send":["{user_code}"],"done":true}]}}}`,
			wantErr: "wait_for_code",
		},
		{
			name:    "unsupported emit rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"transitions":[{"match":"x","emit":["env"],"done":true}]}}}`,
			wantErr: "unsupported emit",
		},
		{
			name:    "unknown next state rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"transitions":[{"match":"x","next":"missing"}]}}}`,
			wantErr: "unknown next state",
		},
		{
			name:    "invalid version range rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"device_code","version_range":">=bad","initial_state":"s","states":{"s":{"transitions":[{"match":"x","done":true}]}}}`,
			wantErr: "version_range",
		},
		{
			name:    "both done and handover rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"transitions":[{"match":"x","done":true,"handover":true}]}}}`,
			wantErr: "exactly one",
		},
		{
			name:    "timeout above 10 minutes rejected",
			json:    `{"id":"f1","agent":"claude","launch":"login","kind":"device_code","initial_state":"s","states":{"s":{"timeout_ms":9999999,"transitions":[{"match":"x","done":true}]}}}`,
			wantErr: "timeout_ms",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseFlow([]byte(tc.json))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestFlowValidationAllowsNamedKeysAndStrictShortLiterals(t *testing.T) {
	raw := `{
		"id": "agy-ui",
		"agent": "agy",
		"launch": "login",
		"kind": "device_code",
		"initial_state": "prompt",
		"states": {
			"prompt": {
				"transitions": [
					{
						"match": "Sign in",
						"send": ["/login", "Enter", "Down", "Up", "Tab", "Esc", "Ctrl-C", "y", "1"],
						"next": "code"
					}
				]
			},
			"code": {
				"wait_for_code": true,
				"send": ["{user_code}", "Enter"],
				"done": true
			}
		}
	}`
	if _, err := ParseFlow([]byte(raw)); err != nil {
		t.Fatalf("expected valid flow, got: %v", err)
	}
}

func TestBuiltinFlowsDeclareKind(t *testing.T) {
	want := map[string]protocol.LoginFlowKind{
		"codex.json":   protocol.LoginFlowDeviceCode,
		"copilot.json": protocol.LoginFlowDeviceCode,
		"grok.json":    protocol.LoginFlowDeviceLink,
		"grok2.json":   protocol.LoginFlowBrowserLink,
		"claude.json":  protocol.LoginFlowPasteBack,
		"agy.json":     protocol.LoginFlowPasteBack,
	}
	entries, err := os.ReadDir("flows")
	if err != nil {
		t.Fatalf("read flows: %v", err)
	}
	if len(entries) != len(want) {
		t.Fatalf("flows/ has %d files, the table covers %d: add the new flow's kind here", len(entries), len(want))
	}
	for name, kind := range want {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("flows", name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			cf, err := ParseFlow(raw)
			if err != nil {
				t.Fatalf("ParseFlow(%s): %v", name, err)
			}
			if cf.Kind != kind {
				t.Fatalf("%s kind = %q, want %q", name, cf.Kind, kind)
			}
		})
	}
}
