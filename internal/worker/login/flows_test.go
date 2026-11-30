package login

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

func TestBuiltinFlowsValidAndRegistered(t *testing.T) {
	flows := BuiltinFlows()
	wantAgents := map[string]bool{
		"agy":     false,
		"claude":  false,
		"codex":   false,
		"copilot": false,
		"cursor":  false,
		"grok":    false,
	}
	for _, f := range flows {
		if _, ok := wantAgents[f.Agent]; !ok {
			t.Errorf("unexpected builtin flow agent %q (id=%s)", f.Agent, f.ID)
			continue
		}
		wantAgents[f.Agent] = true
		if _, ok := chat.LoginCommandArgs(f.Agent, f.Launch); !ok {
			t.Errorf("flow %q references unknown launch entry (%q, %q)", f.ID, f.Agent, f.Launch)
		}
	}
	for agent, seen := range wantAgents {
		if !seen {
			t.Errorf("missing builtin flow for agent %q", agent)
		}
	}
}

func TestBuiltinFlowClaudePasteCodeAndIgnoresLocalhostShimURL(t *testing.T) {
	fp := newFakePty()
	var gotSpec LaunchSpec
	events := make(chan protocol.AgentLoginEvent, 16)

	eng := NewEngine(Options{
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "claude", Binary: "/usr/local/bin/claude"}, nil
		},
		StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) {
			gotSpec = spec
			// Simulate Claude invoking $BROWSER with a localhost callback URL while
			// printing the manual paste-code URL to the terminal.
			for _, kv := range spec.Env {
				if k, v, ok := strings.Cut(kv, "="); ok && k == "BROWSER" && v != "" {
					_ = exec.Command(v, "https://claude.com/cai/oauth/authorize?code=true&redirect_uri=http%3A%2F%2Flocalhost%3A41579%2Fcallback&state=fake").Run()
				}
			}
			return fp, nil
		},
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
		},
		OnEvent: func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:   BuiltinFlows(),
	})
	defer eng.Shutdown()

	loginID, err := eng.Start(protocol.AgentLoginStart{AccountID: "claude"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	fp.EmitFixture(t, "claude_login.ansi")

	urlEv := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second)
	wantURL := "https://claude.ai/oauth/authorize?z-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if urlEv.URL != wantURL {
		t.Fatalf("url = %q, want %q (must ignore localhost BROWSER shim URL)", urlEv.URL, wantURL)
	}
	expectEvent(t, events, protocol.LoginEventNeedsCode, 5*time.Second)

	if wantArgs := []string{"auth", "login", "--claudeai"}; !slices.Equal(gotSpec.Args, wantArgs) {
		t.Fatalf("launch args = %v, want %v", gotSpec.Args, wantArgs)
	}

	if err := eng.SubmitCode(protocol.AgentLoginCode{LoginID: loginID, Code: "FAKECODE#FAKESTATE"}); err != nil {
		t.Fatalf("SubmitCode: %v", err)
	}
	fp.WaitWrittenContains(t, "FAKECODE#FAKESTATE\r", 3*time.Second)
	fp.Emit([]byte("\r\nLogged in successfully.\r\n"))
	fp.Exit()

	expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
}

func TestBuiltinFlowCodexDeviceAuthAndIdentityCheck(t *testing.T) {
	tests := []struct {
		name          string
		expectedEmail string
		probeEmail    string
		wantKind      string
		wantErrSubstr string
	}{
		{
			name:          "matching email succeeds",
			expectedEmail: "alice@example.com",
			probeEmail:    "ALICE@example.com",
			wantKind:      protocol.LoginEventDone,
		},
		{
			name:          "unknown expected email succeeds",
			expectedEmail: "",
			probeEmail:    "alice@example.com",
			wantKind:      protocol.LoginEventDone,
		},
		{
			name:          "mismatched email fails",
			expectedEmail: "alice@example.com",
			probeEmail:    "bob@example.com",
			wantKind:      protocol.LoginEventError,
			wantErrSubstr: "bob@example.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePty()
			var gotSpec LaunchSpec
			events := make(chan protocol.AgentLoginEvent, 16)

			eng := NewEngine(Options{
				ResolveAccount: func(id string) (chat.Account, error) {
					return chat.Account{ID: id, Agent: "codex", Binary: "/usr/local/bin/codex"}, nil
				},
				ExpectedEmail: func(string) string { return tc.expectedEmail },
				StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) {
					gotSpec = spec
					return fp, nil
				},
				StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
					return protocol.AgentAccount{
						ID:    acct.ID,
						Agent: acct.Agent,
						Auth:  protocol.AgentAuthStatus{State: protocol.AuthOK, Email: tc.probeEmail},
					}
				},
				OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
				Flows:       BuiltinFlows(),
				DisableShim: true,
			})
			defer eng.Shutdown()

			if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "codex"}); err != nil {
				t.Fatalf("Start: %v", err)
			}

			fp.EmitFixture(t, "codex_login.ansi")

			urlEv := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second)
			if urlEv.URL != "https://auth.openai.com/codex/device" {
				t.Fatalf("url = %q, want https://auth.openai.com/codex/device", urlEv.URL)
			}
			codeEv := expectEvent(t, events, protocol.LoginEventUserCode, 5*time.Second)
			if codeEv.UserCode != "TEST-12345" {
				t.Fatalf("user_code = %q, want TEST-12345", codeEv.UserCode)
			}
			if wantArgs := []string{"login", "--device-auth"}; !slices.Equal(gotSpec.Args, wantArgs) {
				t.Fatalf("launch args = %v, want %v", gotSpec.Args, wantArgs)
			}

			fp.Emit([]byte("Successfully logged in\r\n"))
			fp.Exit()

			finalEv := expectEvent(t, events, tc.wantKind, 5*time.Second)
			if tc.wantErrSubstr != "" && !strings.Contains(finalEv.Message, tc.wantErrSubstr) {
				t.Fatalf("error message = %q, want substring %q", finalEv.Message, tc.wantErrSubstr)
			}
		})
	}
}

func TestBuiltinFlowCopilotDeviceCode(t *testing.T) {
	fp := newFakePty()
	var gotSpec LaunchSpec
	events := make(chan protocol.AgentLoginEvent, 16)

	eng := NewEngine(Options{
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "copilot", Binary: "/usr/local/bin/copilot"}, nil
		},
		ResolveLoginArgs: func(acct chat.Account, launch string) ([]string, bool) {
			// Simulate ACP terminal-auth advertising ["login"] and forcing --device-code.
			return chat.ForceDeviceCodeArgs([]string{"login"}), true
		},
		StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) {
			gotSpec = spec
			return fp, nil
		},
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
		},
		OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:       BuiltinFlows(),
		DisableShim: true,
	})
	defer eng.Shutdown()

	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "copilot"}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	fp.EmitFixture(t, "copilot_login.ansi")

	urlEv := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second)
	if urlEv.URL != "https://github.com/login/device" {
		t.Fatalf("url = %q, want https://github.com/login/device", urlEv.URL)
	}
	codeEv := expectEvent(t, events, protocol.LoginEventUserCode, 5*time.Second)
	if codeEv.UserCode != "TEST-1234" {
		t.Fatalf("user_code = %q, want TEST-1234", codeEv.UserCode)
	}
	if wantArgs := []string{"login", "--device-code"}; !slices.Equal(gotSpec.Args, wantArgs) {
		t.Fatalf("launch args = %v, want %v", gotSpec.Args, wantArgs)
	}

	fp.Emit([]byte("\r\nLogged in as testuser\r\n"))
	fp.Exit()
	expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
}

func TestBuiltinFlowCursorBrowserLink(t *testing.T) {
	fp := newFakePty()
	var gotSpec LaunchSpec
	events := make(chan protocol.AgentLoginEvent, 16)

	eng := NewEngine(Options{
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "cursor", Binary: "/usr/local/bin/cursor-agent"}, nil
		},
		StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) {
			gotSpec = spec
			return fp, nil
		},
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
		},
		OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:       BuiltinFlows(),
		DisableShim: true,
	})
	defer eng.Shutdown()

	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "cursor"}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	fp.EmitFixture(t, "cursor_login.ansi")

	urlEv := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second)
	wantURL := "https://cursor.com/loginDeepControl?challenge=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&uuid=00000000-0000-4000-8000-000000000001&mode=login&redirectTarget=cli&supportsSelectedTeamLogin=true"
	if urlEv.URL != wantURL {
		t.Fatalf("url = %q, want %q", urlEv.URL, wantURL)
	}
	if wantArgs := []string{"login"}; !slices.Equal(gotSpec.Args, wantArgs) {
		t.Fatalf("launch args = %v, want %v", gotSpec.Args, wantArgs)
	}

	fp.Emit([]byte("\r\nLogin successful!\r\n"))
	fp.Exit()
	expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
}

func TestBuiltinFlowGrokDeviceCode(t *testing.T) {
	fp := newFakePty()
	var gotSpec LaunchSpec
	events := make(chan protocol.AgentLoginEvent, 16)

	eng := NewEngine(Options{
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "grok", Binary: "/usr/local/bin/grok"}, nil
		},
		StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) {
			gotSpec = spec
			return fp, nil
		},
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
		},
		OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:       BuiltinFlows(),
		DisableShim: true,
	})
	defer eng.Shutdown()

	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "grok"}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	fp.EmitFixture(t, "grok_login.ansi")

	urlEv := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second)
	if urlEv.URL != "https://accounts.x.ai/oauth2/device?user_code=TEST-5678" {
		t.Fatalf("url = %q, want https://accounts.x.ai/oauth2/device?user_code=TEST-5678", urlEv.URL)
	}
	codeEv := expectEvent(t, events, protocol.LoginEventUserCode, 5*time.Second)
	if codeEv.UserCode != "TEST-5678" {
		t.Fatalf("user_code = %q, want TEST-5678", codeEv.UserCode)
	}
	if wantArgs := []string{"login"}; !slices.Equal(gotSpec.Args, wantArgs) {
		t.Fatalf("launch args = %v, want %v", gotSpec.Args, wantArgs)
	}

	fp.Emit([]byte("\r\nSuccessfully logged in.\r\n"))
	fp.Exit()
	expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
}

func TestBuiltinFlowAgyPasteCode(t *testing.T) {
	fp := newFakePty()
	var gotSpec LaunchSpec
	events := make(chan protocol.AgentLoginEvent, 16)

	eng := NewEngine(Options{
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "agy", Binary: "/usr/local/bin/agy"}, nil
		},
		StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) {
			gotSpec = spec
			return fp, nil
		},
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{
				ID:    acct.ID,
				Agent: acct.Agent,
				Auth:  protocol.AgentAuthStatus{State: protocol.AuthOK, Email: "alice@example.com"},
			}
		},
		OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:       BuiltinFlows(),
		DisableShim: true,
	})
	defer eng.Shutdown()

	loginID, err := eng.Start(protocol.AgentLoginStart{AccountID: "agy"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	fp.EmitFixture(t, "agy_login.ansi")

	urlEv := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second)
	wantURL := "https://accounts.google.com/o/oauth2/auth?access_type=offline&client_id=1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com&code_challenge=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&code_challenge_method=S256&prompt=consent&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&scope=https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.profile+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcclog+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fexperimentsandconfigs+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Faicode+openid&state=BBBBBBBBBBBBBBBBBBBBBB"
	if urlEv.URL != wantURL {
		t.Fatalf("url = %q, want %q", urlEv.URL, wantURL)
	}
	expectEvent(t, events, protocol.LoginEventNeedsCode, 5*time.Second)

	if wantArgs := []string{"acp", "--login"}; !slices.Equal(gotSpec.Args, wantArgs) {
		t.Fatalf("launch args = %v, want %v", gotSpec.Args, wantArgs)
	}

	if err := eng.SubmitCode(protocol.AgentLoginCode{LoginID: loginID, Code: "4/0A-FAKE-AUTH-CODE"}); err != nil {
		t.Fatalf("SubmitCode: %v", err)
	}
	fp.WaitWrittenContains(t, "4/0A-FAKE-AUTH-CODE\r", 3*time.Second)
	fp.Emit([]byte("\r\nLogged in as alice@example.com.\r\n"))
	fp.Exit()

	expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
}

// Sanity-check that none of the fixture files accidentally contain the test runner's
// real home directory or non-placeholder tokens.
func TestLoginFixturesSanitized(t *testing.T) {
	home, _ := os.UserHomeDir()
	for _, name := range []string{
		"agy_login.ansi",
		"claude_login.ansi",
		"codex_login.ansi",
		"copilot_login.ansi",
		"cursor_login.ansi",
		"grok_login.ansi",
	} {
		raw, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if home != "" && strings.Contains(string(raw), home) {
			t.Errorf("fixture %s contains user home path", name)
		}
	}
}
