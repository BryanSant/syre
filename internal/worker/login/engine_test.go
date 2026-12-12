package login

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// fakePty is an in-memory PTY for driving the login engine against recorded screen fixtures.
type fakePty struct {
	outR *io.PipeReader
	outW *io.PipeWriter

	mu         sync.Mutex
	written    bytes.Buffer
	writeCh    chan string
	terminated atomic.Bool
	closed     atomic.Bool
	cols, rows uint16
	exitCh     chan struct{}
	exitOnce   sync.Once
}

func newFakePty() *fakePty {
	r, w := io.Pipe()
	return &fakePty{
		outR:    r,
		outW:    w,
		writeCh: make(chan string, 32),
		exitCh:  make(chan struct{}),
	}
}

func (p *fakePty) Emit(data []byte) {
	_, _ = p.outW.Write(data)
}

func (p *fakePty) EmitFixture(t *testing.T, name string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	p.Emit(raw)
}

func (p *fakePty) Exit() {
	p.exitOnce.Do(func() {
		_ = p.outW.Close()
		close(p.exitCh)
	})
}

func (p *fakePty) Read(buf []byte) (int, error) {
	return p.outR.Read(buf)
}

func (p *fakePty) Write(buf []byte) (int, error) {
	p.mu.Lock()
	p.written.Write(buf)
	p.mu.Unlock()
	select {
	case p.writeCh <- string(buf):
	default:
	}
	return len(buf), nil
}

func (p *fakePty) Written() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.written.String()
}

func (p *fakePty) WaitWrittenContains(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if strings.Contains(p.Written(), substr) {
			return
		}
		select {
		case <-p.writeCh:
		case <-deadline:
			t.Fatalf("timed out waiting for PTY input %q; got %q", substr, p.Written())
		}
	}
}

func (p *fakePty) Resize(cols, rows uint16) error {
	p.mu.Lock()
	p.cols, p.rows = cols, rows
	p.mu.Unlock()
	return nil
}

func (p *fakePty) Terminate() error {
	p.terminated.Store(true)
	p.Exit()
	return nil
}

func (p *fakePty) Wait() (int, error) {
	<-p.exitCh
	return 0, nil
}

func (p *fakePty) Close() error {
	p.closed.Store(true)
	p.Exit()
	_ = p.outR.Close()
	return nil
}

func loadExampleFlow(t *testing.T) *CompiledFlow {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "example_flow.json"))
	if err != nil {
		t.Fatalf("read example_flow.json: %v", err)
	}
	cf, err := ParseFlow(raw)
	if err != nil {
		t.Fatalf("ParseFlow: %v", err)
	}
	return cf
}

// waitTerminated waits for the engine to Terminate the PTY. Terminate runs in the
// session's cleanup, which can trail the final login event on a loaded machine.
func waitTerminated(t *testing.T, p *fakePty, why string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !p.terminated.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("expected PTY Terminate() to be called on %s", why)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func expectEvent(t *testing.T, ch <-chan protocol.AgentLoginEvent, kind protocol.LoginEventKind, timeout time.Duration) protocol.AgentLoginEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-ch:
			if ev.Kind == kind {
				return ev
			}
			t.Logf("skipping event kind=%s msg=%q", ev.Kind, ev.Message)
		case <-deadline:
			t.Fatalf("timed out waiting for login event %q", kind)
		}
	}
}

func TestEngineFixtureFlowEmitsEventsProbesSuccessAndNeverLogsSecrets(t *testing.T) {
	flow := loadExampleFlow(t)
	fp := newFakePty()

	var (
		logBuf      bytes.Buffer
		gotSpec     LaunchSpec
		probeCalled atomic.Int32
	)
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	events := make(chan protocol.AgentLoginEvent, 16)
	eng := NewEngine(Options{
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{
				ID:     id,
				Agent:  "claude",
				Binary: "/usr/local/bin/claude",
				Env:    map[string]string{"CLAUDE_CONFIG_DIR": "/tmp/fake-claude-profile"},
			}, nil
		},
		StartPty: func(_ context.Context, spec LaunchSpec) (Pty, error) {
			gotSpec = spec
			return fp, nil
		},
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			probeCalled.Add(1)
			return protocol.AgentAccount{
				ID:    acct.ID,
				Agent: acct.Agent,
				Auth:  protocol.AgentAuthStatus{State: protocol.AuthOK},
			}
		},
		Version: func(_ context.Context, _ chat.Account) string {
			return "2.1.0 (Claude Code)"
		},
		OnEvent: func(ev protocol.AgentLoginEvent) {
			events <- ev
		},
		Flows:       []*CompiledFlow{flow},
		DisableShim: true,
		Logger:      logger,
	})
	defer eng.Shutdown()

	loginID, err := eng.Start(protocol.AgentLoginStart{AccountID: "claude-work"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Step 1: First-run terms screen -> flow sends "y" + Enter.
	fp.EmitFixture(t, "screen_first_run.ansi")
	fp.WaitWrittenContains(t, "y\r", 2*time.Second)

	// Step 2: Continue screen -> flow sends Enter.
	fp.EmitFixture(t, "screen_continue.ansi")
	fp.WaitWrittenContains(t, "y\r\r", 2*time.Second)

	// Step 3: Long URL (>80 cols) + device code + paste prompt.
	fp.EmitFixture(t, "screen_long_url_device.ansi")

	wantURL := "https://auth.example.test/oauth/authorize?response_type=code&client_id=syre-test-client-id-0123456789&redirect_uri=https%3A%2F%2Fauth.example.test%2Fcallback&scope=openid+profile+offline_access&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=secret-state-token-9876543210"
	evURL := expectEvent(t, events, protocol.LoginEventURL, 2*time.Second)
	if evURL.URL != wantURL {
		t.Fatalf("url mismatch:\n got: %q\nwant: %q", evURL.URL, wantURL)
	}
	evCode := expectEvent(t, events, protocol.LoginEventUserCode, 2*time.Second)
	if evCode.UserCode != "WXYZ-9876" {
		t.Fatalf("user_code = %q, want %q", evCode.UserCode, "WXYZ-9876")
	}
	evNeeds := expectEvent(t, events, protocol.LoginEventNeedsCode, 2*time.Second)
	if !evNeeds.NeedsCode {
		t.Fatal("expected NeedsCode=true")
	}
	for _, ev := range []protocol.AgentLoginEvent{evURL, evCode, evNeeds} {
		if ev.Flow != protocol.LoginFlowPasteBack {
			t.Fatalf("%s event flow = %q, want %q", ev.Kind, ev.Flow, protocol.LoginFlowPasteBack)
		}
	}

	// Step 4: Submit pasted authorization code.
	secretPastedCode := "AUTH-PASTE-SECRET-7777"
	if err := eng.SubmitCode(protocol.AgentLoginCode{LoginID: loginID, Code: secretPastedCode}); err != nil {
		t.Fatalf("SubmitCode: %v", err)
	}
	fp.WaitWrittenContains(t, secretPastedCode+"\r", 2*time.Second)

	// Step 5: Done screen -> engine runs status probe and refreshes capabilities.
	fp.EmitFixture(t, "screen_done.ansi")
	if evDone := expectEvent(t, events, protocol.LoginEventDone, 2*time.Second); evDone.Flow != protocol.LoginFlowPasteBack {
		t.Fatalf("done event flow = %q, want %q", evDone.Flow, protocol.LoginFlowPasteBack)
	}

	if probeCalled.Load() != 1 {
		t.Fatalf("expected StatusProbe called once, got %d", probeCalled.Load())
	}

	// Verify PTY launch spec: account env + TERM + SSH_CONNECTION + SSH_TTY + wide cols.
	if gotSpec.Cols < 400 {
		t.Fatalf("expected wide PTY columns, got %d", gotSpec.Cols)
	}
	envMap := map[string]string{}
	for _, kv := range gotSpec.Env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap["TERM"] != "xterm-256color" {
		t.Fatalf("TERM = %q, want xterm-256color", envMap["TERM"])
	}
	if envMap["SSH_CONNECTION"] == "" || envMap["SSH_TTY"] == "" {
		t.Fatalf("expected SSH_CONNECTION and SSH_TTY set, got %q / %q", envMap["SSH_CONNECTION"], envMap["SSH_TTY"])
	}
	if envMap["CLAUDE_CONFIG_DIR"] != "/tmp/fake-claude-profile" {
		t.Fatalf("expected account profile env preserved, got %q", envMap["CLAUDE_CONFIG_DIR"])
	}

	// Acceptance 5: URL, device code, and pasted code must NEVER appear in logs.
	logs := logBuf.String()
	for _, secret := range []string{wantURL, "secret-state-token-9876543210", "WXYZ-9876", secretPastedCode} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log output leaked secret %q:\n%s", secret, logs)
		}
	}
}

func TestEngineSuccessIsDecidedByProbeNeverByScreen(t *testing.T) {
	flow := loadExampleFlow(t)
	fp := newFakePty()
	events := make(chan protocol.AgentLoginEvent, 16)

	eng := NewEngine(Options{
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "claude", Binary: "/bin/claude"}, nil
		},
		StartPty: func(_ context.Context, _ LaunchSpec) (Pty, error) { return fp, nil },
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			// Screen said "Successfully logged in!", but probe says still logged out!
			return protocol.AgentAccount{
				ID:    acct.ID,
				Agent: acct.Agent,
				Auth:  protocol.AgentAuthStatus{State: protocol.AuthLoggedOut},
			}
		},
		Version:     func(context.Context, chat.Account) string { return "2.0.0" },
		OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:       []*CompiledFlow{flow},
		DisableShim: true,
	})
	defer eng.Shutdown()

	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "claude"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fp.EmitFixture(t, "screen_first_run.ansi")
	fp.WaitWrittenContains(t, "y\r", 2*time.Second)
	fp.EmitFixture(t, "screen_continue.ansi")
	fp.WaitWrittenContains(t, "y\r\r", 2*time.Second)
	fp.EmitFixture(t, "screen_osc8.ansi")
	evURL := expectEvent(t, events, protocol.LoginEventURL, 2*time.Second)
	if !strings.Contains(evURL.URL, "osc8-state-token") {
		t.Fatalf("expected OSC 8 URL, got %q", evURL.URL)
	}
	evCode := expectEvent(t, events, protocol.LoginEventUserCode, 2*time.Second)
	if evCode.UserCode != "OSC8-4242" {
		t.Fatalf("expected OSC8-4242, got %q", evCode.UserCode)
	}
	fp.EmitFixture(t, "screen_done.ansi")

	evErr := expectEvent(t, events, protocol.LoginEventError, 2*time.Second)
	if !strings.Contains(evErr.Message, "still reports it is signed out") {
		t.Fatalf("expected probe failure message, got %q", evErr.Message)
	}
}

func TestEngineUnmatchedScreenYieldsAttachableHandoverPty(t *testing.T) {
	flow := loadExampleFlow(t)
	fp := newFakePty()
	events := make(chan protocol.AgentLoginEvent, 16)
	frames := make(chan struct {
		ft   byte
		id   string
		data []byte
	}, 16)

	eng := NewEngine(Options{
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "claude", Binary: "/bin/claude"}, nil
		},
		StartPty: func(_ context.Context, _ LaunchSpec) (Pty, error) { return fp, nil },
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
		},
		Version: func(context.Context, chat.Account) string { return "2.0.0" },
		OnEvent: func(ev protocol.AgentLoginEvent) { events <- ev },
		OnPtyFrame: func(ft byte, id string, data []byte) {
			frames <- struct {
				ft   byte
				id   string
				data []byte
			}{ft, id, append([]byte(nil), data...)}
		},
		Flows:         []*CompiledFlow{flow},
		SelectTimeout: 100 * time.Millisecond,
		DisableShim:   true,
	})
	defer eng.Shutdown()

	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "claude"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fp.EmitFixture(t, "screen_unmatched.ansi")

	evHandover := expectEvent(t, events, protocol.LoginEventHandover, 2*time.Second)
	if evHandover.PtyID == "" {
		t.Fatal("expected non-empty PtyID on handover")
	}
	if err := protocol.ValidateTaskID(evHandover.PtyID); err != nil {
		t.Fatalf("handover PtyID %q is not valid for binary PTY frames: %v", evHandover.PtyID, err)
	}

	// UI attaches to handover PTY.
	if !eng.SubscribePty(evHandover.PtyID) {
		t.Fatal("SubscribePty returned false for live handover PTY")
	}
	// Snapshot should arrive immediately.
	select {
	case f := <-frames:
		if f.ft != protocol.FramePtySnapshot || f.id != evHandover.PtyID {
			t.Fatalf("expected snapshot frame for %s, got type=%d id=%s", evHandover.PtyID, f.ft, f.id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handover snapshot")
	}

	// UI resizes and types into the handed-over PTY.
	if err := eng.ResizePty(evHandover.PtyID, 120, 40); err != nil {
		t.Fatalf("ResizePty: %v", err)
	}
	if err := eng.WriteStdin(evHandover.PtyID, []byte("manual-input\r")); err != nil {
		t.Fatalf("WriteStdin: %v", err)
	}
	fp.WaitWrittenContains(t, "manual-input\r", 2*time.Second)

	// Live PTY output streams to the attached UI.
	fp.Emit([]byte("interactive-reply\r\n"))
	select {
	case f := <-frames:
		if f.ft != protocol.FramePtyData || !strings.Contains(string(f.data), "interactive-reply") {
			t.Fatalf("unexpected live frame: type=%d data=%q", f.ft, string(f.data))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live handover output")
	}

	// User completes login and process exits -> probe runs and emits done.
	fp.Exit()
	expectEvent(t, events, protocol.LoginEventDone, 2*time.Second)
}

func TestEngineStepTimeoutYieldsHandover(t *testing.T) {
	flow, err := ParseFlow([]byte(`{
		"id": "fast-timeout",
		"agent": "codex",
		"launch": "login",
		"kind": "device_code",
		"initial_state": "s1",
		"states": {
			"s1": {
				"timeout_ms": 80,
				"transitions": [{"match": "NeverAppears", "done": true}]
			}
		}
	}`))
	if err != nil {
		t.Fatalf("ParseFlow: %v", err)
	}
	fp := newFakePty()
	events := make(chan protocol.AgentLoginEvent, 8)
	eng := NewEngine(Options{
		ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "codex", Binary: "/bin/codex"}, nil
		},
		StartPty: func(context.Context, LaunchSpec) (Pty, error) { return fp, nil },
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
		},
		OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:       []*CompiledFlow{flow},
		DisableShim: true,
	})
	defer eng.Shutdown()

	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "codex"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fp.Emit([]byte("Some other text\r\n"))
	ev := expectEvent(t, events, protocol.LoginEventHandover, 2*time.Second)
	if ev.PtyID == "" {
		t.Fatal("expected live PtyID on step timeout handover")
	}
}

func TestEngineCancelTimeoutAndSupersedeKillPty(t *testing.T) {
	t.Run("cancel kills PTY", func(t *testing.T) {
		fp := newFakePty()
		events := make(chan protocol.AgentLoginEvent, 8)
		eng := NewEngine(Options{
			ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
			ResolveAccount: func(id string) (chat.Account, error) {
				return chat.Account{ID: id, Agent: "codex", Binary: "/bin/codex"}, nil
			},
			StartPty: func(context.Context, LaunchSpec) (Pty, error) { return fp, nil },
			StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
				return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthLoggedOut}}
			},
			OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
			DisableShim: true,
		})
		defer eng.Shutdown()

		loginID, err := eng.Start(protocol.AgentLoginStart{AccountID: "codex"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		expectEvent(t, events, protocol.LoginEventHandover, 10*time.Second)

		if !eng.Cancel(protocol.AgentLoginCancel{LoginID: loginID}) {
			t.Fatal("Cancel returned false")
		}
		expectEvent(t, events, protocol.LoginEventError, 10*time.Second)
		waitTerminated(t, fp, "Cancel")
	})

	t.Run("session timeout kills PTY", func(t *testing.T) {
		fp := newFakePty()
		events := make(chan protocol.AgentLoginEvent, 8)
		eng := NewEngine(Options{
			ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
			ResolveAccount: func(id string) (chat.Account, error) {
				return chat.Account{ID: id, Agent: "codex", Binary: "/bin/codex"}, nil
			},
			StartPty: func(context.Context, LaunchSpec) (Pty, error) { return fp, nil },
			StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
				return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthLoggedOut}}
			},
			OnEvent:        func(ev protocol.AgentLoginEvent) { events <- ev },
			SessionTimeout: 100 * time.Millisecond,
			DisableShim:    true,
		})
		defer eng.Shutdown()

		if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "codex"}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		ev := expectEvent(t, events, protocol.LoginEventError, 10*time.Second)
		if !strings.Contains(ev.Message, "timed out") {
			t.Fatalf("expected timeout error, got %q", ev.Message)
		}
		// The error event is emitted before the session's deferred cleanup kills the PTY.
		waitTerminated(t, fp, "session timeout")
	})

	t.Run("new start supersedes pending login for same account", func(t *testing.T) {
		fp1, fp2 := newFakePty(), newFakePty()
		var n atomic.Int32
		events := make(chan protocol.AgentLoginEvent, 16)
		eng := NewEngine(Options{
			ExitGrace: time.Millisecond, ProbeGap: time.Millisecond,
			ResolveAccount: func(id string) (chat.Account, error) {
				return chat.Account{ID: id, Agent: "codex", Binary: "/bin/codex"}, nil
			},
			StartPty: func(context.Context, LaunchSpec) (Pty, error) {
				if n.Add(1) == 1 {
					return fp1, nil
				}
				return fp2, nil
			},
			StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
				return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
			},
			OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
			DisableShim: true,
		})
		defer eng.Shutdown()

		id1, err := eng.Start(protocol.AgentLoginStart{AccountID: "codex"})
		if err != nil {
			t.Fatalf("Start 1: %v", err)
		}
		expectEvent(t, events, protocol.LoginEventHandover, 10*time.Second)

		id2, err := eng.Start(protocol.AgentLoginStart{AccountID: "codex"})
		if err != nil {
			t.Fatalf("Start 2: %v", err)
		}
		if id1 == id2 {
			t.Fatal("expected distinct login IDs")
		}

		// First session must be killed and receive superseded error.
		deadline := time.After(10 * time.Second)
		gotSuperseded := false
		for !gotSuperseded {
			select {
			case ev := <-events:
				if ev.LoginID == id1 && ev.Kind == protocol.LoginEventError && strings.Contains(ev.Message, "superseded") {
					gotSuperseded = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for superseded error on first login")
			}
		}
		waitTerminated(t, fp1, "superseded")
		if fp2.terminated.Load() {
			t.Fatal("second PTY should still be alive")
		}
	})
}

func TestValidUserCodeRefusesControlCharacters(t *testing.T) {
	for _, ok := range []string{"ABCD-1234", "a1b2c3#state-xyz_0", strings.Repeat("x", maxUserCodeLen)} {
		if err := validUserCode(ok); err != nil {
			t.Errorf("validUserCode(%q) = %v, want ok", ok, err)
		}
	}
	for _, bad := range []string{"ABCD\r/logout", "a\nb", "x\x1b[A", "x\x03", "x\x7f", "x\u0085", strings.Repeat("x", maxUserCodeLen+1)} {
		if err := validUserCode(bad); err == nil {
			t.Errorf("validUserCode(%q) = nil, want an error", bad)
		}
	}
}

// grokSignIn starts a Grok device-code sign-in on fp with probe as its status check, and
// takes it to the screen where the CLI says it is signed in.
func grokSignIn(t *testing.T, fp *fakePty, grace time.Duration, probe func() protocol.AuthState) chan protocol.AgentLoginEvent {
	t.Helper()
	events := make(chan protocol.AgentLoginEvent, 16)
	eng := NewEngine(Options{
		ExitGrace: grace, ProbeGap: time.Millisecond,
		ResolveAccount: func(id string) (chat.Account, error) {
			return chat.Account{ID: id, Agent: "grok", Label: "Grok", Binary: "/bin/grok"}, nil
		},
		StartPty: func(context.Context, LaunchSpec) (Pty, error) { return fp, nil },
		StatusProbe: func(_ context.Context, acct chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: acct.ID, Agent: acct.Agent, Auth: protocol.AgentAuthStatus{State: probe()}}
		},
		Version:     func(context.Context, chat.Account) string { return "1.0.106" },
		OnEvent:     func(ev protocol.AgentLoginEvent) { events <- ev },
		Flows:       BuiltinFlows(),
		DisableShim: true,
	})
	t.Cleanup(eng.Shutdown)
	if _, err := eng.Start(protocol.AgentLoginStart{AccountID: "grok"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fp.Emit([]byte("Confirm this code in your browser: ABCD-EFGH\r\nhttps://accounts.x.ai/oauth2/device?user_code=ABCD-EFGH\r\n"))
	expectEvent(t, events, protocol.LoginEventUserCode, 2*time.Second)
	fp.Emit([]byte("Signed in as someone\r\n"))
	return events
}

// The CLI prints that it signed in before it has saved the sign-in. It is left to end by
// itself, and its status is asked only then: stopped in between, it left files its own
// status command could not read, and the sign-in failed as "unknown".
func TestEngineLetsASignedInCLIFinishBeforeItChecks(t *testing.T) {
	t.Parallel()
	fp := newFakePty()
	var probed atomic.Bool
	events := grokSignIn(t, fp, time.Minute, func() protocol.AuthState {
		probed.Store(true)
		return protocol.AuthOK
	})
	time.Sleep(150 * time.Millisecond)
	if fp.terminated.Load() || probed.Load() {
		t.Fatalf("the CLI was stopped (%v) or its status asked (%v) while it was still saving the sign-in", fp.terminated.Load(), probed.Load())
	}
	fp.Exit()
	expectEvent(t, events, protocol.LoginEventDone, 2*time.Second)
}

// A CLI that never ends by itself is stopped after the grace, and the sign-in is checked.
func TestEngineStopsASignedInCLIThatStays(t *testing.T) {
	t.Parallel()
	fp := newFakePty()
	events := grokSignIn(t, fp, 20*time.Millisecond, func() protocol.AuthState { return protocol.AuthOK })
	expectEvent(t, events, protocol.LoginEventDone, 2*time.Second)
	if !fp.terminated.Load() {
		t.Fatal("the CLI was not stopped")
	}
}

// A status check that cannot tell is asked again, and the sign-in succeeds once it can.
func TestEngineAsksAnUndecidedStatusAgain(t *testing.T) {
	t.Parallel()
	fp := newFakePty()
	var asked atomic.Int32
	events := grokSignIn(t, fp, time.Millisecond, func() protocol.AuthState {
		if asked.Add(1) < 3 {
			return protocol.AuthUnknown
		}
		return protocol.AuthOK
	})
	expectEvent(t, events, protocol.LoginEventDone, 2*time.Second)
	if n := asked.Load(); n != 3 {
		t.Fatalf("status asked %d times, want 3", n)
	}
}

// One that never can tell fails in words a person can act on, after the retries.
func TestEngineUndecidedStatusFailsInPlainWords(t *testing.T) {
	t.Parallel()
	fp := newFakePty()
	var asked atomic.Int32
	events := grokSignIn(t, fp, time.Millisecond, func() protocol.AuthState {
		asked.Add(1)
		return protocol.AuthUnknown
	})
	ev := expectEvent(t, events, protocol.LoginEventError, 2*time.Second)
	if want := "The sign-in could not be checked: Grok's status command gave no answer. Try again."; ev.Message != want {
		t.Fatalf("message %q, want %q", ev.Message, want)
	}
	if n := asked.Load(); n != 4 {
		t.Fatalf("status asked %d times, want 4 (once and three retries)", n)
	}
}
