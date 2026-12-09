package chat

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// TestHelperPiRPC acts as a fake `pi --mode rpc` binary when invoked by tests.
func TestHelperPiRPC(t *testing.T) {
	if os.Getenv("SYRE_FAKE_PI_RPC") != "1" {
		return
	}
	for _, a := range os.Args {
		if a == "--version" {
			fmt.Println("1.8.0-fake")
			os.Exit(0)
		}
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var cmd struct {
			ID                string `json:"id"`
			Type              string `json:"type"`
			Message           string `json:"message"`
			StreamingBehavior string `json:"streamingBehavior"`
			Provider          string `json:"provider"`
			ModelID           string `json:"modelId"`
			Level             string `json:"level"`
			Confirmed         *bool  `json:"confirmed"`
			Value             string `json:"value"`
			Cancelled         bool   `json:"cancelled"`
		}
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			continue
		}
		switch cmd.Type {
		case "get_available_models":
			fmt.Printf(`{"id":%q,"type":"response","command":"get_available_models","success":true,"data":{"models":[{"id":"claude-sonnet-5","name":"Claude Sonnet 5","provider":"anthropic","reasoning":true,"contextWindow":200000}]}}`+"\n", cmd.ID)
		case "get_state":
			if os.Getenv("FAKE_PI_FAIL_START") == "1" {
				fmt.Fprintln(os.Stderr, "fatal: no start")
				os.Exit(2)
			}
			fmt.Printf(`{"id":%q,"type":"response","command":"get_state","success":true,"data":{"sessionId":"pi-sess-1","model":{"id":"claude-sonnet-5","provider":"anthropic"},"thinkingLevel":"medium"}}`+"\n", cmd.ID)
		case "prompt":
			if cmd.StreamingBehavior == "steer" {
				// As Pi 1.8.0 does: queued at once, taken in once the running command ends,
				// as a user message of the same run.
				fmt.Printf(`{"type":"queue_update","steering":[%q],"followUp":[]}`+"\n", cmd.Message)
				fmt.Printf(`{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"queued"}}`+"\n", cmd.ID)
				fmt.Println(`{"type":"tool_execution_end","toolCallId":"tc-s","toolName":"bash","isError":false,"result":{"content":[{"type":"text","text":"slept"}]}}`)
				fmt.Println(`{"type":"queue_update","steering":[],"followUp":[]}`)
				fmt.Printf(`{"type":"message_start","message":{"role":"user","content":[{"type":"text","text":%q}]}}`+"\n", cmd.Message)
				fmt.Printf(`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":%q}]}}`+"\n", cmd.Message)
				fmt.Println(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"banana"}}`)
				fmt.Println(`{"type":"agent_settled","aborted":false}`)
				continue
			}
			fmt.Printf(`{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
			switch cmd.Message {
			case "sleep":
				fmt.Printf(`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":%q}]}}`+"\n", cmd.Message)
				fmt.Println(`{"type":"tool_execution_start","toolCallId":"tc-s","toolName":"bash","args":{"command":"sleep 6"}}`)
				continue // runs until a steer arrives
			case "ask":
				fmt.Println(`{"type":"extension_ui_request","id":"st-1","method":"setStatus","statusKey":"k","statusText":"busy"}`)
				fmt.Println(`{"type":"extension_ui_request","id":"n-1","method":"notify","message":"heads up"}`)
				fmt.Println(`{"type":"extension_ui_request","id":"ui-1","method":"confirm","title":"Deploy?","message":"to prod"}`)
				continue // answered by the extension_ui_response below
			case "crash":
				fmt.Fprintln(os.Stderr, "fatal: boom")
				os.Exit(3)
			}
			fmt.Println(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"hmm"}}`)
			fmt.Println(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello from pi"}}`)
			fmt.Println(`{"type":"tool_execution_start","toolCallId":"tc-1","toolName":"read","args":{"path":"README.md"}}`)
			fmt.Println(`{"type":"tool_execution_end","toolCallId":"tc-1","toolName":"read","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`)
			fmt.Println(`{"type":"message_end","message":{"role":"assistant","usage":{"input":10,"output":5,"cost":{"total":0.001}}}}`)
			fmt.Println(`{"type":"agent_settled","aborted":false}`)
		case "extension_ui_response":
			got := fmt.Sprintf("value=%s cancelled=%v", cmd.Value, cmd.Cancelled)
			if cmd.Confirmed != nil {
				got = fmt.Sprintf("confirmed=%v", *cmd.Confirmed)
			}
			fmt.Printf(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":%q}}`+"\n", got)
			fmt.Println(`{"type":"agent_settled","aborted":false}`)
		case "set_thinking_level":
			if cmd.Level == "hang" {
				continue // never answered
			}
			fmt.Printf(`{"id":%q,"type":"response","command":%q,"success":true}`+"\n", cmd.ID, cmd.Type)
		case "set_model", "abort", "clear_queue":
			fmt.Printf(`{"id":%q,"type":"response","command":%q,"success":true}`+"\n", cmd.ID, cmd.Type)
		}
	}
	os.Exit(0)
}

func fakePiAccount(t *testing.T) Account {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Account{
		ID:         "pi-test",
		Agent:      "pi",
		Label:      "Pi Test",
		Binary:     exe,
		ArgsPrefix: []string{"-test.run=^TestHelperPiRPC$", "--"},
		Env:        map[string]string{"SYRE_FAKE_PI_RPC": "1"},
	}
}

func TestPiEngine_ProbeAndSession(t *testing.T) {
	eng := NewPiEngine()
	acct := fakePiAccount(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	rep := eng.Probe(ctx, acct)
	if rep.Auth.State != protocol.AuthOK {
		t.Fatalf("Probe Auth.State = %q, want ok (detail=%q)", rep.Auth.State, rep.Auth.Detail)
	}
	if rep.Auth.Method != protocol.AuthAPIKey {
		t.Fatalf("Probe Auth.Method = %q, want api_key", rep.Auth.Method)
	}
	if len(rep.Models) != 1 || rep.Models[0].ID != "anthropic/claude-sonnet-5" {
		t.Fatalf("Probe Models = %+v, want anthropic/claude-sonnet-5", rep.Models)
	}
	if len(rep.Approvals) != 2 {
		t.Fatalf("Probe Approvals len = %d, want 2 (plan, full-access)", len(rep.Approvals))
	}

	// Ask and Auto must be rejected natively.
	for _, disallowed := range []protocol.ApprovalMode{protocol.ApprovalModeAsk, protocol.ApprovalModeAuto} {
		if _, err := eng.Open(ctx, acct, protocol.AgentChatOpen{
			ChatID: "c1", Agent: "pi", Cwd: t.TempDir(), ApprovalMode: disallowed,
		}, func(protocol.AgentChatEvent) {}); err == nil {
			t.Fatalf("Open(%q) succeeded, want error", disallowed)
		}
	}

	var mu sync.Mutex
	var events []protocol.AgentChatEvent
	done := make(chan struct{}, 1)
	sess, err := eng.Open(ctx, acct, protocol.AgentChatOpen{
		ChatID: "c1", Agent: "pi", Cwd: t.TempDir(), ApprovalMode: protocol.ApprovalModeFullAccess,
	}, func(ev protocol.AgentChatEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if ev.Kind == protocol.EventTurnEnd {
			select {
			case done <- struct{}{}:
			default:
			}
		}
	})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer sess.Close()

	if sess.AgentSessionID() != "pi-sess-1" {
		t.Fatalf("AgentSessionID = %q, want pi-sess-1", sess.AgentSessionID())
	}
	if err := sess.Control(ctx, protocol.AgentChatControl{Model: "anthropic/claude-sonnet-5", Effort: "high"}); err != nil {
		t.Fatalf("Control failed: %v", err)
	}
	if err := sess.Prompt(ctx, protocol.AgentChatPrompt{TurnID: "t1", Text: "hi"}); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for EventTurnEnd")
	}
	mu.Lock()
	defer mu.Unlock()
	var sawText, sawThought, sawTool, sawUsage bool
	for _, ev := range events {
		sawText = sawText || (ev.Kind == protocol.EventMessageDelta && ev.Text == "hello from pi")
		sawThought = sawThought || (ev.Kind == protocol.EventThoughtDelta && ev.Text == "hmm")
		sawTool = sawTool || (ev.Kind == protocol.EventToolCall && ev.ToolCall != nil && ev.ToolCall.ID == "tc-1" && ev.ToolCall.Status == protocol.ToolCompleted)
		sawUsage = sawUsage || (ev.Kind == protocol.EventUsage && ev.Usage != nil && ev.Usage.InputTokens == 10 && ev.Usage.OutputTokens == 5)
	}
	if !sawText || !sawThought || !sawTool || !sawUsage {
		t.Fatalf("missing events: text=%v thought=%v tool=%v usage=%v", sawText, sawThought, sawTool, sawUsage)
	}
}

// A steer is heard when Pi takes it into the running turn (its user message), not when Pi
// queues it; the turn goes on and ends once.
func TestPiSteerHeardWhenTakenIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var mu sync.Mutex
	var events []protocol.AgentChatEvent
	ended := make(chan struct{}, 1)
	sess, err := NewPiEngine().Open(ctx, fakePiAccount(t), protocol.AgentChatOpen{
		ChatID: "c1", Agent: "pi", Cwd: t.TempDir(), ApprovalMode: protocol.ApprovalModeFullAccess,
	}, func(ev protocol.AgentChatEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if ev.Kind == protocol.EventTurnEnd {
			ended <- struct{}{}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.Prompt(ctx, protocol.AgentChatPrompt{TurnID: "t1", Text: "sleep"}); err != nil {
		t.Fatal(err)
	}
	if err := sess.(Steerer).Steer(ctx, protocol.AgentChatPrompt{SteerID: "st-1", Text: "Also say banana."}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-ctx.Done():
		t.Fatal("turn never ended")
	}
	mu.Lock()
	defer mu.Unlock()
	var kinds []string
	for _, ev := range events {
		switch ev.Kind {
		case protocol.EventSteerHeard:
			if ev.MessageID != "st-1" || ev.TurnID != "t1" {
				t.Fatalf("steer heard: %+v", ev)
			}
			kinds = append(kinds, "steer_heard")
		case protocol.EventToolCall:
			kinds = append(kinds, "tool:"+string(ev.ToolCall.Status))
		case protocol.EventMessageDelta, protocol.EventTurnEnd:
			kinds = append(kinds, string(ev.Kind))
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessage, protocol.EventThoughtDelta,
			protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
			protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob, protocol.EventError,
			protocol.EventUserMessage, protocol.EventTitle, protocol.EventSyreNote, protocol.EventNotice,
			protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	want := "tool:running tool:completed steer_heard message_delta turn_end"
	if got := strings.Join(kinds, " "); got != want {
		t.Fatalf("events: %s, want %s", got, want)
	}
}

func TestOpenCodeAndKiroStatusParsers(t *testing.T) {
	if st, _, _ := parseOpenCodeStatus("0 credentials"); st != protocol.AuthLoggedOut {
		t.Fatalf("parseOpenCodeStatus(0 credentials) = %q, want logged_out", st)
	}
	if st, _, _ := parseOpenCodeStatus("2 credentials"); st != protocol.AuthOK {
		t.Fatalf("parseOpenCodeStatus(2 credentials) = %q, want ok", st)
	}
	if st, _, _ := parseKiroStatus(`{"account":null}`, 1); st != protocol.AuthLoggedOut {
		t.Fatalf("parseKiroStatus(null) = %q, want logged_out", st)
	}
	if st, email, _ := parseKiroStatus(`{"account":{"email":"dev@example.com"}}`, 0); st != protocol.AuthOK || email != "dev@example.com" {
		t.Fatalf("parseKiroStatus(ok) = (%q, %q)", st, email)
	}
}

// piEvents collects a session's events and signals each one.
type piEvents struct {
	mu  sync.Mutex
	evs []protocol.AgentChatEvent
	ch  chan protocol.AgentChatEvent
}

func newPiEvents() *piEvents { return &piEvents{ch: make(chan protocol.AgentChatEvent, 64)} }

func (p *piEvents) emit(ev protocol.AgentChatEvent) {
	p.mu.Lock()
	p.evs = append(p.evs, ev)
	p.mu.Unlock()
	p.ch <- ev
}

// waitFor returns the first event (from now on) that match accepts.
func (p *piEvents) waitFor(t *testing.T, ctx context.Context, what string, match func(protocol.AgentChatEvent) bool) protocol.AgentChatEvent {
	t.Helper()
	for {
		select {
		case ev := <-p.ch:
			if match(ev) {
				return ev
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestPiExtensionDialogsAndExit: a confirm dialog is a Yes/No question answered with
// Pi's confirmed field, status updates ask nothing, a notify is a notice; a Pi process
// that dies mid-turn ends the turn with an exit error (code and stderr), and the next
// message starts it again on the same session.
func TestPiExtensionDialogsAndExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	evs := newPiEvents()
	sess, err := NewPiEngine().Open(ctx, fakePiAccount(t), protocol.AgentChatOpen{
		ChatID: "c1", Agent: "pi", Cwd: t.TempDir(), ApprovalMode: protocol.ApprovalModeFullAccess,
	}, evs.emit)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()

	if err := sess.Prompt(ctx, protocol.AgentChatPrompt{TurnID: "t1", Text: "ask"}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	notice := evs.waitFor(t, ctx, "notice", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventNotice })
	if notice.Text != "heads up" {
		t.Errorf("notice = %q", notice.Text)
	}
	el := evs.waitFor(t, ctx, "elicitation", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventElicitation }).Elicitation
	if el.ID != "ui-1" || el.Title != "Deploy?" || el.Detail != "to prod" || len(el.Options) != 2 || el.Options[0].ID != piConfirmYes {
		t.Fatalf("elicitation = %+v; want the confirm as a Yes/No question (not setStatus)", el)
	}
	if err := sess.Respond(ctx, protocol.AgentChatRespond{ElicitationID: "ui-1", OptionID: piConfirmYes}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	reply := evs.waitFor(t, ctx, "the dialog's answer", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventMessageDelta })
	if reply.Text != "confirmed=true" {
		t.Fatalf("Pi got %q; want confirmed=true", reply.Text)
	}
	evs.waitFor(t, ctx, "turn end", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd })

	if err := sess.Prompt(ctx, protocol.AgentChatPrompt{TurnID: "t2", Text: "crash"}); err != nil && !errors.Is(err, errPiClosed) {
		t.Fatalf("Prompt(crash): %v", err)
	}
	fail := evs.waitFor(t, ctx, "exit error", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventError })
	if fail.Error == nil || fail.Error.Kind != protocol.ErrKindExit || fail.Error.ExitCode == nil || *fail.Error.ExitCode != 3 || !strings.Contains(fail.Error.Message, "boom") {
		t.Fatalf("error = %+v; want an exit (code 3) naming stderr's last line", fail.Error)
	}

	if err := sess.Prompt(ctx, protocol.AgentChatPrompt{TurnID: "t3", Text: "hi"}); err != nil {
		t.Fatalf("Prompt after the crash: %v", err)
	}
	end := evs.waitFor(t, ctx, "turn end after restart", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd })
	if end.TurnID != "t3" || end.StopReason != protocol.StopEndTurn {
		t.Fatalf("turn end = %+v; want t3 ended normally", end)
	}
}

func TestPiUIResponse(t *testing.T) {
	cases := []struct {
		name   string
		method piUIMethod
		r      protocol.AgentChatRespond
		want   map[string]any
	}{
		{"confirm yes", piUIConfirm, protocol.AgentChatRespond{OptionID: piConfirmYes}, map[string]any{"confirmed": true}},
		{"confirm no", piUIConfirm, protocol.AgentChatRespond{OptionID: piConfirmNo}, map[string]any{"confirmed": false}},
		{"confirm dismissed", piUIConfirm, protocol.AgentChatRespond{}, map[string]any{"cancelled": true}},
		{"select", piUISelect, protocol.AgentChatRespond{OptionID: "b"}, map[string]any{"value": "b"}},
		{"input", piUIInput, protocol.AgentChatRespond{Text: "v1.2"}, map[string]any{"value": "v1.2"}},
		{"editor empty", piUIEditor, protocol.AgentChatRespond{}, map[string]any{"cancelled": true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.r.ElicitationID = "x"
			got := piUIResponse(tc.r, tc.method)
			tc.want["type"], tc.want["id"] = "extension_ui_response", "x"
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPiClassifyErr maps Pi's error texts (the first as Pi 1.8 prints it with no
// provider signed in) to the kinds the hub acts on: auth asks for a sign-in, a rate
// limit retries, spent credits are a credits usage limit with the provider's top-up page.
func TestPiClassifyErr(t *testing.T) {
	cases := []struct {
		msg       string
		kind      protocol.ErrorKind
		retryable bool
		window    string
	}{
		{"No API key found for the selected model.\n\nUse /login to log into a provider via OAuth or API key.", protocol.ErrKindAuth, false, ""},
		{"401 Unauthorized: invalid x-api-key", protocol.ErrKindAuth, false, ""},
		{"429 Too Many Requests", protocol.ErrKindRateLimit, true, ""},
		{"400 Your credit balance is too low to access the Anthropic API", protocol.ErrKindUsageLimit, false, protocol.RateLimitWindowCredits},
		{"Model not found: anthropic/nope", protocol.ErrKindModel, false, ""},
		{"socket hang up", protocol.ErrKindOther, false, ""},
	}
	for _, tc := range cases {
		s := &piSession{model: "anthropic/claude-opus"}
		ce := s.classifyErr(errors.New(tc.msg))
		if ce.Kind != tc.kind || ce.Retryable != tc.retryable || ce.Window != tc.window {
			t.Errorf("classifyErr(%q) = kind %s retryable %v window %q; want %s %v %q", tc.msg, ce.Kind, ce.Retryable, ce.Window, tc.kind, tc.retryable, tc.window)
		}
	}
}

// Pi runs under the same guard as every other chat engine: owned by the chat for shed
// and OOM attribution, in the project's container.
func TestPiProcessUsesChatGuard(t *testing.T) {
	ctr := &protocol.ContainerSpec{Image: "img"}
	s := &piSession{eng: NewPiEngine().(*piEngine), acct: fakePiAccount(t), opts: protocol.AgentChatOpen{ChatID: "c1", Agent: "pi", Container: ctr}}
	g := s.procSpec("").Guard
	if g == nil || g.Owner != "c1" || g.Kind != protocol.ShedSessionChat || g.Container != ctr {
		t.Fatalf("guard = %+v", g)
	}
}

// Pi takes its approval mode only at launch: changing it mid-turn restarts Pi, which ends
// the running turn, and the next prompt runs instead of failing on a turn that is gone.
func TestPiApprovalChangeMidTurnEndsTheTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	evs := newPiEvents()
	sess, err := NewPiEngine().Open(ctx, fakePiAccount(t), protocol.AgentChatOpen{
		ChatID: "c1", Agent: "pi", Cwd: t.TempDir(), ApprovalMode: protocol.ApprovalModeFullAccess,
	}, evs.emit)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()
	if err := sess.Prompt(ctx, protocol.AgentChatPrompt{TurnID: "t1", Text: "sleep"}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	evs.waitFor(t, ctx, "the running tool", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventToolCall })
	if err := sess.Control(ctx, protocol.AgentChatControl{ApprovalMode: protocol.ApprovalModePlan}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	end := evs.waitFor(t, ctx, "turn end", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd })
	if end.TurnID != "t1" || end.StopReason != protocol.StopCancelled {
		t.Fatalf("turn end = %+v; want t1 cancelled", end)
	}
	if err := sess.Prompt(ctx, protocol.AgentChatPrompt{TurnID: "t2", Text: "hi"}); err != nil {
		t.Fatalf("Prompt after the mode change: %v", err)
	}
	if end := evs.waitFor(t, ctx, "t2 end", func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd }); end.TurnID != "t2" {
		t.Fatalf("turn end = %+v; want t2", end)
	}
}

// A Pi RPC call Pi never answers gives up instead of holding the chat's op queue.
func TestPiRPCCallTimesOut(t *testing.T) {
	old := piRPCTimeout
	piRPCTimeout = 300 * time.Millisecond
	t.Cleanup(func() { piRPCTimeout = old })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := NewPiEngine().Open(ctx, fakePiAccount(t), protocol.AgentChatOpen{
		ChatID: "c1", Agent: "pi", Cwd: t.TempDir(), ApprovalMode: protocol.ApprovalModeFullAccess,
	}, func(protocol.AgentChatEvent) {})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()
	res := make(chan error, 1)
	go func() { res <- sess.Control(context.Background(), protocol.AgentChatControl{Effort: "hang"}) }()
	select {
	case err := <-res:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Control = %v; want a deadline error", err)
		}
	case <-ctx.Done():
		t.Fatal("the unanswered call never gave up")
	}
}

// A Pi that fails to start leaves no MCP extension behind: it holds the servers' tokens.
func TestPiFailedOpenRemovesMCPExtension(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	acct := fakePiAccount(t)
	acct.Env["FAKE_PI_FAIL_START"] = "1"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := NewPiEngine().Open(ctx, acct, protocol.AgentChatOpen{
		ChatID: "c1", Agent: "pi", Cwd: t.TempDir(), ApprovalMode: protocol.ApprovalModeFullAccess,
		MCPServers: []protocol.AgentMCPServer{{Name: "syre", URL: "http://hub/mcp", Headers: map[string]string{"Authorization": "Bearer secret"}}},
	}, func(protocol.AgentChatEvent) {})
	if err == nil {
		t.Fatal("Open succeeded")
	}
	left, _ := filepath.Glob(filepath.Join(tmp, "syre-pi-mcp-*"))
	if len(left) > 0 {
		t.Fatalf("the MCP extension was left behind: %v", left)
	}
}

// A Pi prompt sends images inline and names every other attachment for Pi to read.
func TestPiAttachments(t *testing.T) {
	dir := t.TempDir()
	png := filepath.Join(dir, "shot.png")
	txt := filepath.Join(dir, "notes.txt")
	for _, f := range []string{png, txt} {
		if err := os.WriteFile(f, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	imgs, others := piEncodeImages([]string{png, txt})
	if len(imgs) != 1 || imgs[0]["mimeType"] != "image/png" || len(others) != 1 || others[0] != txt {
		t.Fatalf("images %v, others %v", imgs, others)
	}
	if got := withAttachedFiles("look", others); got != "look\n\nAttached files (read them from disk):\n- "+txt {
		t.Fatalf("message = %q", got)
	}
}
