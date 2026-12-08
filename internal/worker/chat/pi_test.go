package chat

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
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
		}
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			continue
		}
		switch cmd.Type {
		case "get_available_models":
			fmt.Printf(`{"id":%q,"type":"response","command":"get_available_models","success":true,"data":{"models":[{"id":"claude-sonnet-5","name":"Claude Sonnet 5","provider":"anthropic","reasoning":true,"contextWindow":200000}]}}`+"\n", cmd.ID)
		case "get_state":
			fmt.Printf(`{"id":%q,"type":"response","command":"get_state","success":true,"data":{"sessionId":"pi-sess-1","model":{"id":"claude-sonnet-5","provider":"anthropic"},"thinkingLevel":"medium"}}`+"\n", cmd.ID)
		case "prompt":
			if cmd.StreamingBehavior == "steer" {
				fmt.Printf(`{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"queued"}}`+"\n", cmd.ID)
				continue
			}
			fmt.Printf(`{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
			fmt.Println(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"hmm"}}`)
			fmt.Println(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello from pi"}}`)
			fmt.Println(`{"type":"tool_execution_start","toolCallId":"tc-1","toolName":"read","args":{"path":"README.md"}}`)
			fmt.Println(`{"type":"tool_execution_end","toolCallId":"tc-1","toolName":"read","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`)
			fmt.Println(`{"type":"message_end","message":{"role":"assistant","usage":{"input":10,"output":5,"cost":{"total":0.001}}}}`)
			fmt.Println(`{"type":"agent_settled","aborted":false}`)
		case "set_model", "set_thinking_level", "abort":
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
		switch ev.Kind {
		case protocol.EventMessageDelta:
			if ev.Text == "hello from pi" {
				sawText = true
			}
		case protocol.EventThoughtDelta:
			if ev.Text == "hmm" {
				sawThought = true
			}
		case protocol.EventToolCall:
			if ev.ToolCall != nil && ev.ToolCall.ID == "tc-1" && ev.ToolCall.Status == protocol.ToolCompleted {
				sawTool = true
			}
		case protocol.EventUsage:
			if ev.Usage != nil && ev.Usage.InputTokens == 10 && ev.Usage.OutputTokens == 5 {
				sawUsage = true
			}
		}
	}
	if !sawText || !sawThought || !sawTool || !sawUsage {
		t.Fatalf("missing events: text=%v thought=%v tool=%v usage=%v", sawText, sawThought, sawTool, sawUsage)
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

func TestBillingURLAndCreditEnrichment(t *testing.T) {
	if u := BillingURLFor("opencode", "openrouter/anthropic/claude-sonnet"); !strings.Contains(u, "openrouter.ai") {
		t.Fatalf("BillingURLFor(openrouter) = %q", u)
	}
	if u := BillingURLFor("pi", "anthropic/claude-opus"); !strings.Contains(u, "console.anthropic.com") {
		t.Fatalf("BillingURLFor(anthropic) = %q", u)
	}
	ce := &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "HTTP 402: Credit balance is too low"}
	enrichBillingError(ce, "opencode", "anthropic/claude-sonnet", ce.Message)
	if ce.Kind != protocol.ErrKindUsageLimit || ce.Window != "credits" || ce.ResetsAt != nil || ce.BillingURL == "" {
		t.Fatalf("enrichBillingError produced %+v", ce)
	}
}
