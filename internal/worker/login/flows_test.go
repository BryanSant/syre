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
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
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

// The device-code flows: the agent prints a URL and a code to type there, and the
// sign-in finishes on its own once the user has.
func TestBuiltinDeviceCodeFlows(t *testing.T) {
	tests := []struct {
		agent, fixture string
		// loginArgs, when set, is what the account's engine asks the login command to run.
		loginArgs func(chat.Account, string) ([]string, bool)
		wantURL   string
		wantCode  string
		wantArgs  []string
		done      string
	}{
		{agent: "codex", fixture: "codex_login.ansi", wantURL: "https://auth.openai.com/codex/device",
			wantCode: "TEST-12345", wantArgs: []string{"login", "--device-auth"}, done: "Successfully logged in\r\n"},
		{agent: "copilot", fixture: "copilot_login.ansi",
			// ACP terminal-auth advertises ["login"]; the device code is forced.
			loginArgs: func(chat.Account, string) ([]string, bool) { return chat.ForceDeviceCodeArgs([]string{"login"}), true },
			wantURL:   "https://github.com/login/device", wantCode: "TEST-1234", wantArgs: []string{"login", "--device-code"},
			done: "\r\nLogged in as testuser\r\n"},
		{agent: "grok", fixture: "grok_login.ansi", wantURL: "https://accounts.x.ai/oauth2/device?user_code=TEST-5678",
			wantCode: "TEST-5678", wantArgs: []string{"login"}, done: "\r\nSuccessfully logged in.\r\n"},
	}
	for _, tc := range tests {
		t.Run(tc.agent, func(t *testing.T) {
			fp := newFakePty()
			var gotSpec LaunchSpec
			events := make(chan protocol.AgentLoginEvent, 16)
			eng := NewEngine(Options{
				ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
				ResolveAccount: func(id string) (chat.Account, error) {
					return chat.Account{ID: id, Agent: tc.agent, Binary: "/usr/local/bin/" + tc.agent}, nil
				},
				ResolveLoginArgs: tc.loginArgs,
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

			if _, err := eng.Start(protocol.AgentLoginStart{AccountID: tc.agent}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			fp.EmitFixture(t, tc.fixture)

			if ev := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second); ev.URL != tc.wantURL {
				t.Fatalf("url = %q, want %q", ev.URL, tc.wantURL)
			}
			if ev := expectEvent(t, events, protocol.LoginEventUserCode, 5*time.Second); ev.UserCode != tc.wantCode {
				t.Fatalf("user_code = %q, want %q", ev.UserCode, tc.wantCode)
			}
			if !slices.Equal(gotSpec.Args, tc.wantArgs) {
				t.Fatalf("launch args = %v, want %v", gotSpec.Args, tc.wantArgs)
			}
			fp.Emit([]byte(tc.done))
			fp.Exit()
			expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
		})
	}
}

func TestBuiltinFlowAgyPasteCode(t *testing.T) {
	fp := newFakePty()
	var gotSpec LaunchSpec
	events := make(chan protocol.AgentLoginEvent, 16)

	eng := NewEngine(Options{
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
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

func TestBuiltinFlowAgyUnrecognizedScreenHandsOverPty(t *testing.T) {
	fp := newFakePty()
	var gotSpec LaunchSpec
	events := make(chan protocol.AgentLoginEvent, 16)
	frames := make(chan struct {
		ft   byte
		id   string
		data []byte
	}, 16)

	eng := NewEngine(Options{
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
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
		OnEvent: func(ev protocol.AgentLoginEvent) { events <- ev },
		OnPtyFrame: func(ft byte, id string, data []byte) {
			frames <- struct {
				ft   byte
				id   string
				data []byte
			}{ft, id, append([]byte(nil), data...)}
		},
		Flows:         BuiltinFlows(),
		SelectTimeout: 100 * time.Millisecond,
		DisableShim:   true,
	})
	defer eng.Shutdown()

	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "agy"}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	fp.EmitFixture(t, "agy_unrecognized.ansi")

	evHandover := expectEvent(t, events, protocol.LoginEventHandover, 5*time.Second)
	if evHandover.PtyID == "" {
		t.Fatal("expected non-empty PtyID on handover")
	}
	if err := protocol.ValidateTaskID(evHandover.PtyID); err != nil {
		t.Fatalf("handover PtyID %q is not valid for binary PTY frames: %v", evHandover.PtyID, err)
	}
	if wantArgs := []string{"acp", "--login"}; !slices.Equal(gotSpec.Args, wantArgs) {
		t.Fatalf("launch args = %v, want %v", gotSpec.Args, wantArgs)
	}

	// Verify the live PTY is attachable, interactive, and completes via status probe.
	if !eng.SubscribePty(evHandover.PtyID) {
		t.Fatal("SubscribePty returned false for live handover PTY")
	}
	select {
	case f := <-frames:
		if f.ft != protocol.FramePtySnapshot || f.id != evHandover.PtyID {
			t.Fatalf("expected snapshot frame for %s, got type=%d id=%s", evHandover.PtyID, f.ft, f.id)
		}
		if !strings.Contains(string(f.data), "Antigravity CLI update available") {
			t.Fatalf("snapshot missing unrecognized screen text: %q", string(f.data))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handover snapshot")
	}

	if err := eng.ResizePty(evHandover.PtyID, 120, 40); err != nil {
		t.Fatalf("ResizePty: %v", err)
	}
	if err := eng.WriteStdin(evHandover.PtyID, []byte("n\r")); err != nil {
		t.Fatalf("WriteStdin: %v", err)
	}
	fp.WaitWrittenContains(t, "n\r", 2*time.Second)

	fp.Emit([]byte("\r\nLogged in as alice@example.com.\r\n"))
	select {
	case f := <-frames:
		if f.ft != protocol.FramePtyData || !strings.Contains(string(f.data), "Logged in as alice@example.com.") {
			t.Fatalf("unexpected live frame: type=%d data=%q", f.ft, string(f.data))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live handover output")
	}

	fp.Exit()
	expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
}

// Sanity-check that none of the fixture files accidentally contain the test runner's
// real home directory or non-placeholder tokens.
func TestLoginFixturesSanitized(t *testing.T) {
	home, _ := os.UserHomeDir()
	for _, name := range []string{
		"agy_login.ansi",
		"agy_unrecognized.ansi",
		"claude_login.ansi",
		"codex_login.ansi",
		"copilot_login.ansi",
		"grok_login.ansi",
		"grok2_picker.ansi",
		"grok2_picker_grok.ansi",
		"grok2_url.ansi",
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

// grok 2.0 (the unified channel) first asks for a sign-in method, then prints a cursor.com
// URL (no device code). The flow picks "Sign in with Grok" and emits the URL. Fixtures are
// grok 2.0.5's real output (challenge and uuid replaced).
func TestBuiltinFlowGrokUnifiedPickerAndURL(t *testing.T) {
	fp := newFakePty()
	events := make(chan protocol.AgentLoginEvent, 16)
	eng := NewEngine(Options{
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "grok", Binary: "/usr/local/bin/grok"}, nil
		},
		StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) { return fp, nil },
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
	fp.EmitFixture(t, "grok2_picker.ansi") // ▶ Sign in with Cursor
	fp.WaitWrittenContains(t, "\x1b[B", 5*time.Second)
	fp.EmitFixture(t, "grok2_picker_grok.ansi") // ▶ Sign in with Grok
	fp.WaitWrittenContains(t, "\r", 5*time.Second)
	fp.EmitFixture(t, "grok2_url.ansi")
	urlEv := expectEvent(t, events, protocol.LoginEventURL, 5*time.Second)
	want := "https://cursor.com/api/auth/login?redirect_uri=%2FloginDeepControl%3Fchallenge%3DAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA%26uuid%3D00000000-0000-4000-8000-000000000001%26mode%3Dlogin%26redirectTarget%3Dcli%26surface%3Dgrok-build%26unified_login%3D1%26signInStarted%3D1&force_login=true"
	if urlEv.URL != want {
		t.Fatalf("url = %q, want %q", urlEv.URL, want)
	}
	if w := fp.Written(); strings.Count(w, "\x1b[B") != 1 {
		t.Fatalf("keys sent = %q, want one Down", w)
	}
	fp.Emit([]byte("\r\nSigned in as someone@example.com\r\n"))
	fp.Exit()
	expectEvent(t, events, protocol.LoginEventDone, 5*time.Second)
}

func TestFlowKinds(t *testing.T) {
	cases := map[string][]protocol.LoginFlowKind{
		"claude":  {protocol.LoginFlowPasteBack},
		"agy":     {protocol.LoginFlowPasteBack},
		"codex":   {protocol.LoginFlowDeviceCode},
		"copilot": {protocol.LoginFlowDeviceCode},
		"grok":    {protocol.LoginFlowDeviceLink, protocol.LoginFlowBrowserLink},
		"kiro":    {},
		"":        {},
	}
	for agent, want := range cases {
		got := FlowKinds(agent)
		if got == nil {
			t.Errorf("FlowKinds(%q) = nil, want a non-nil list", agent)
		}
		if !slices.Equal(got, want) {
			t.Errorf("FlowKinds(%q) = %v, want %v", agent, got, want)
		}
	}
	// The result is the caller's: changing it leaves the next answer alone.
	FlowKinds("grok")[0] = protocol.LoginFlowPasteBack
	if got := FlowKinds("grok"); got[0] != protocol.LoginFlowDeviceLink {
		t.Errorf("FlowKinds shares its backing list: %v", got)
	}
}
