package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/login"
)

// Live sign-in flow tests against the real agent CLIs, run through login.Engine and a
// real PTY in a throwaway home directory. Each test runs only up to the sign-in URL /
// code (or paste-code prompt) event and then cancels immediately; no browser is opened
// and no real login or home directory is touched.
//
// Opt-in per agent (or SYRE_LIVE_LOGIN=1 for all):
//
//	SYRE_LIVE_AGY=1     go test ./internal/worker -run TestLiveLoginAgy -v
//	SYRE_LIVE_CLAUDE=1  go test ./internal/worker -run TestLiveLoginClaude -v
//	SYRE_LIVE_CODEX=1   go test ./internal/worker -run TestLiveLoginCodex -v
//	SYRE_LIVE_COPILOT=1 go test ./internal/worker -run TestLiveLoginCopilot -v
//	SYRE_LIVE_CURSOR=1  go test ./internal/worker -run TestLiveLoginCursor -v
//	SYRE_LIVE_GROK=1    go test ./internal/worker -run TestLiveLoginGrok -v

func liveLoginGate(t *testing.T, envVar, binary string) string {
	t.Helper()
	if os.Getenv(envVar) != "1" && os.Getenv("SYRE_LIVE_LOGIN") != "1" {
		t.Skipf("set %s=1 (or SYRE_LIVE_LOGIN=1) to run live %s login test", envVar, binary)
	}
	bin, err := exec.LookPath(binary)
	if err != nil {
		t.Skipf("%s CLI not installed", binary)
	}
	return bin
}

// throwawayLoginEnv builds an isolated environment pointing HOME and every agent's
// config/state directory inside a fresh temporary directory so no real login is touched.
func throwawayLoginEnv(t *testing.T) map[string]string {
	t.Helper()
	tmp := t.TempDir()
	for _, sub := range []string{
		".config", ".local/share", ".local/state", ".cache",
		".claude", ".codex", ".copilot", ".config/gh", ".cursor", ".gemini", ".grok",
	} {
		if err := os.MkdirAll(filepath.Join(tmp, sub), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	return map[string]string{
		"HOME":                             tmp,
		"XDG_CONFIG_HOME":                  filepath.Join(tmp, ".config"),
		"XDG_DATA_HOME":                    filepath.Join(tmp, ".local", "share"),
		"XDG_STATE_HOME":                   filepath.Join(tmp, ".local", "state"),
		"XDG_CACHE_HOME":                   filepath.Join(tmp, ".cache"),
		"CLAUDE_CONFIG_DIR":                filepath.Join(tmp, ".claude"),
		"CLAUDE_SECURESTORAGE_CONFIG_DIR":  filepath.Join(tmp, ".claude"),
		"CODEX_HOME":                       filepath.Join(tmp, ".codex"),
		"COPILOT_HOME":                     filepath.Join(tmp, ".copilot"),
		"GH_CONFIG_DIR":                    filepath.Join(tmp, ".config", "gh"),
		"CURSOR_CONFIG_DIR":                filepath.Join(tmp, ".cursor"),
		"AGENT_CLI_CREDENTIAL_STORE":       "file", // as syred sets on macOS (no Keychain)
		"GROK_HOME":                        filepath.Join(tmp, ".grok"),
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "1",
		"DBUS_SESSION_BUS_ADDRESS":         "",
		"GNOME_KEYRING_CONTROL":            "",
		"GEMINI_API_KEY":                   "",
		"AGY_ADC_AUTH":                     "",
		"CLAUDE_CODE_OAUTH_TOKEN":          "",
		"ANTHROPIC_API_KEY":                "",
		"COPILOT_GITHUB_TOKEN":             "",
		"GH_TOKEN":                         "",
		"GITHUB_TOKEN":                     "",
		"CURSOR_API_KEY":                   "",
		"OPENAI_API_KEY":                   "",
		"XAI_API_KEY":                      "",
		"DISPLAY":                          "",
		"WAYLAND_DISPLAY":                  "",
	}
}

type liveLoginExpect struct {
	agent         string
	binary        string
	urlPrefix     string
	wantCode      bool
	wantNeedsCode bool
}

func runLiveLoginTest(t *testing.T, envVar string, want liveLoginExpect) {
	t.Helper()
	bin := liveLoginGate(t, envVar, want.binary)
	env := throwawayLoginEnv(t)

	events := make(chan protocol.AgentLoginEvent, 32)
	eng := login.NewEngine(login.Options{
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{
				ID:     id,
				Agent:  want.agent,
				Binary: bin,
				Env:    env,
			}, nil
		},
		StartPty: func(ctx context.Context, spec login.LaunchSpec) (login.Pty, error) {
			return StartPty(ctx, PtyStartOptions{
				Binary: spec.Binary,
				Args:   spec.Args,
				Env:    spec.Env,
				Cols:   spec.Cols,
				Rows:   spec.Rows,
			})
		},
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthLoggedOut}}
		},
		OnEvent:        func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:          login.BuiltinFlows(),
		SessionTimeout: 45 * time.Second,
	})
	defer eng.Shutdown()

	loginID, err := eng.Start(protocol.AgentLoginStart{AccountID: want.agent})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Cancel(protocol.AgentLoginCancel{LoginID: loginID})

	var (
		gotURL       bool
		gotCode      bool
		gotNeedsCode bool
	)
	deadline := time.After(30 * time.Second)
	for {
		if gotURL && (!want.wantCode || gotCode) && (!want.wantNeedsCode || gotNeedsCode) {
			eng.Cancel(protocol.AgentLoginCancel{LoginID: loginID})
			return
		}
		select {
		case ev := <-events:
			switch ev.Kind {
			case protocol.LoginEventURL:
				if !strings.HasPrefix(ev.URL, want.urlPrefix) {
					t.Fatalf("emitted URL did not have expected prefix %q (len=%d)", want.urlPrefix, len(ev.URL))
				}
				gotURL = true
			case protocol.LoginEventUserCode:
				if ev.UserCode == "" {
					t.Fatal("emitted empty user_code")
				}
				gotCode = true
			case protocol.LoginEventNeedsCode:
				if ev.NeedsCode {
					gotNeedsCode = true
				}
			case protocol.LoginEventHandover:
				t.Fatalf("unexpected handover before reaching sign-in prompt: %s", ev.Message)
			case protocol.LoginEventError:
				t.Fatalf("unexpected error before reaching sign-in prompt: %s", ev.Message)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s login events (url=%v code=%v needs_code=%v)",
				want.agent, gotURL, gotCode, gotNeedsCode)
		}
	}
}

func TestLiveLoginAgy(t *testing.T) {
	runLiveLoginTest(t, "SYRE_LIVE_AGY", liveLoginExpect{
		agent:         "agy",
		binary:        "agy",
		urlPrefix:     "https://accounts.google.com/o/oauth2/auth?",
		wantNeedsCode: true,
	})
}

func TestLiveLoginClaude(t *testing.T) {
	runLiveLoginTest(t, "SYRE_LIVE_CLAUDE", liveLoginExpect{
		agent:         "claude",
		binary:        "claude",
		urlPrefix:     "https://claude.ai/oauth/authorize?",
		wantNeedsCode: true,
	})
}

func TestLiveLoginCodex(t *testing.T) {
	runLiveLoginTest(t, "SYRE_LIVE_CODEX", liveLoginExpect{
		agent:     "codex",
		binary:    "codex",
		urlPrefix: "https://auth.openai.com/codex/device",
		wantCode:  true,
	})
}

func TestLiveLoginCopilot(t *testing.T) {
	runLiveLoginTest(t, "SYRE_LIVE_COPILOT", liveLoginExpect{
		agent:     "copilot",
		binary:    "copilot",
		urlPrefix: "https://github.com/login/device",
		wantCode:  true,
	})
}

func TestLiveLoginCursor(t *testing.T) {
	runLiveLoginTest(t, "SYRE_LIVE_CURSOR", liveLoginExpect{
		agent:     "cursor",
		binary:    "cursor-agent",
		urlPrefix: "https://cursor.com/loginDeepControl?",
	})
}

func TestLiveLoginGrok(t *testing.T) {
	// grok 1.x signs in with an x.ai device code; grok 2.0 (the unified channel) through
	// a cursor.com link with no code, after picking "Sign in with Grok".
	want := liveLoginExpect{agent: "grok", binary: "grok", urlPrefix: "https://accounts.x.ai/oauth2/device", wantCode: true}
	if out, _ := exec.Command("grok", "--version").Output(); strings.Contains(string(out), "[unified]") {
		want = liveLoginExpect{agent: "grok", binary: "grok", urlPrefix: "https://cursor.com/api/auth/login?"}
	}
	runLiveLoginTest(t, "SYRE_LIVE_GROK", want)
}
