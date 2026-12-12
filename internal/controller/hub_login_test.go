package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/coder/websocket"
)

func dialBrowser(t *testing.T, ctx context.Context, th *testHub) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, th.wsURL("/ws/client"), nil)
	if err != nil {
		t.Fatalf("dial browser ws: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(websocket.StatusNormalClosure, "") })
	return c
}

func sendBrowserMsg(t *testing.T, ctx context.Context, c *websocket.Conn, msgType string, payload any) {
	t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		t.Fatalf("encode %s: %v", msgType, err)
	}
	if err := c.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("write %s: %v", msgType, err)
	}
}

func readBrowserLoginEvent(t *testing.T, ctx context.Context, c *websocket.Conn) protocol.AgentLoginEvent {
	t.Helper()
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for {
		mt, data, err := c.Read(rctx)
		if err != nil {
			t.Fatalf("read browser event: %v", err)
		}
		if mt != websocket.MessageText {
			continue
		}
		env, err := protocol.DecodeEnvelope(data)
		if err != nil || env.Type != protocol.MsgAgentLoginEvent {
			continue
		}
		ev, err := protocol.DecodePayload[protocol.AgentLoginEvent](env)
		if err != nil {
			t.Fatalf("decode agent.login.event: %v", err)
		}
		return ev
	}
}

func assertNoBrowserLoginEvent(t *testing.T, c *websocket.Conn, wait time.Duration) {
	t.Helper()
	rctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		mt, data, err := c.Read(rctx)
		if err != nil {
			return
		}
		if mt == websocket.MessageBinary {
			t.Fatalf("bystander unexpectedly received binary PTY frame")
		}
		if env, err := protocol.DecodeEnvelope(data); err == nil && env.Type == protocol.MsgAgentLoginEvent {
			t.Fatalf("bystander unexpectedly received agent.login.event: %s", string(data))
		}
	}
}

// Sign-in URLs, codes, handover PTYs and completion events must be relayed strictly
// to the requesting browser session, never broadcast to other connected browsers.
func TestHubAgentLoginRelayScopedToRequestingSession(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	fw := th.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	requester := dialBrowser(t, ctx, th)
	bystander := dialBrowser(t, ctx, th)

	loginID := ids.UUID()
	sendBrowserMsg(t, ctx, requester, protocol.MsgAgentLoginStart, protocol.AgentLoginStart{
		LoginID:   loginID,
		WorkerID:  "w1",
		AccountID: "claude",
		Provider:  "claude", SubscriptionName: "Test claude",
	})

	env := fw.expect(protocol.MsgAgentLoginStart, 3*time.Second)
	gotStart, err := protocol.DecodePayload[protocol.AgentLoginStart](env)
	if err != nil || gotStart.LoginID != loginID || gotStart.AccountID != "claude" {
		t.Fatalf("worker received unexpected start: %+v err=%v", gotStart, err)
	}

	// Worker streams url, user_code, needs_code -> only requester receives them.
	fw.send(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
		LoginID:   loginID,
		AccountID: "claude",
		Kind:      protocol.LoginEventURL,
		URL:       "https://auth.example.test/secret-url-only-for-requester",
		At:        time.Now().UTC(),
	})
	fw.send(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
		LoginID:   loginID,
		AccountID: "claude",
		Kind:      protocol.LoginEventUserCode,
		UserCode:  "ABCD-9999",
		At:        time.Now().UTC(),
	})
	fw.send(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
		LoginID:   loginID,
		AccountID: "claude",
		Kind:      protocol.LoginEventNeedsCode,
		NeedsCode: true,
		At:        time.Now().UTC(),
	})

	evURL := readBrowserLoginEvent(t, ctx, requester)
	if evURL.Kind != protocol.LoginEventURL || evURL.URL != "https://auth.example.test/secret-url-only-for-requester" {
		t.Fatalf("unexpected url event: %+v", evURL)
	}
	evCode := readBrowserLoginEvent(t, ctx, requester)
	if evCode.Kind != protocol.LoginEventUserCode || evCode.UserCode != "ABCD-9999" {
		t.Fatalf("unexpected user_code event: %+v", evCode)
	}
	evNeeds := readBrowserLoginEvent(t, ctx, requester)
	if evNeeds.Kind != protocol.LoginEventNeedsCode || !evNeeds.NeedsCode {
		t.Fatalf("unexpected needs_code event: %+v", evNeeds)
	}

	// Bystander cannot submit a code or cancel requester's login.
	sendBrowserMsg(t, ctx, bystander, protocol.MsgAgentLoginCode, protocol.AgentLoginCode{
		LoginID: loginID,
		Code:    "HIJACK-CODE",
	})
	sendBrowserMsg(t, ctx, requester, protocol.MsgAgentLoginCode, protocol.AgentLoginCode{
		LoginID: loginID,
		Code:    "REAL-CODE",
	})
	codeEnv := fw.expect(protocol.MsgAgentLoginCode, 3*time.Second)
	gotCode, _ := protocol.DecodePayload[protocol.AgentLoginCode](codeEnv)
	if gotCode.Code != "REAL-CODE" {
		t.Fatalf("worker received wrong code %q (expected REAL-CODE, not bystander's)", gotCode.Code)
	}

	// Worker hands over a live PTY -> only requester can subscribe and receive frames.
	ptyID := ids.UUID()
	fw.send(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
		LoginID:   loginID,
		AccountID: "claude",
		Kind:      protocol.LoginEventHandover,
		PtyID:     ptyID,
		Message:   "interactive handover",
		At:        time.Now().UTC(),
	})
	evHandover := readBrowserLoginEvent(t, ctx, requester)
	if evHandover.Kind != protocol.LoginEventHandover || evHandover.PtyID != ptyID {
		t.Fatalf("unexpected handover event: %+v", evHandover)
	}

	// Bystander tries to subscribe to the handover PTY -> must be ignored.
	sendBrowserMsg(t, ctx, bystander, protocol.MsgPtySubscribe, protocol.PtySubscribePayload{TaskID: ptyID})
	// Requester subscribes -> forwarded to worker.
	sendBrowserMsg(t, ctx, requester, protocol.MsgPtySubscribe, protocol.PtySubscribePayload{TaskID: ptyID})
	subEnv := fw.expect(protocol.MsgPtySubscribe, 3*time.Second)
	subPayload, _ := protocol.DecodePayload[protocol.PtySubscribePayload](subEnv)
	if subPayload.TaskID != ptyID {
		t.Fatalf("expected pty.subscribe for %s, got %+v", ptyID, subPayload)
	}

	// Worker emits live PTY data -> only requester receives it.
	frame, err := protocol.EncodeFrame(protocol.FramePtyData, ptyID, []byte("hello-login-tty"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fw.conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
		t.Fatal(err)
	}

	rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
	mt, data, err := requester.Read(rctx)
	rcancel()
	if err != nil || mt != websocket.MessageBinary {
		t.Fatalf("requester expected binary PTY frame, got mt=%v err=%v", mt, err)
	}
	ft, tid, payload, err := protocol.DecodeFrame(data)
	if err != nil || ft != protocol.FramePtyData || tid != ptyID || string(payload) != "hello-login-tty" {
		t.Fatalf("unexpected PTY frame: ft=%d tid=%s payload=%q err=%v", ft, tid, string(payload), err)
	}

	// Worker ships the harvest, then emits done -> requester receives done once the hub has
	// saved it; bystander received nothing at all.
	fw.send(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
		LoginID:  loginID,
		Provider: "claude",
		Found: []protocol.HarvestedCredential{{AuthType: protocol.SubscriptionAuthAPIKey,
			Bundle: &protocol.CredentialBundle{EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-relay-0000000000"}}}},
	})
	fw.send(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
		LoginID:   loginID,
		AccountID: "claude",
		Kind:      protocol.LoginEventDone,
		At:        time.Now().UTC(),
	})
	evDone := readBrowserLoginEvent(t, ctx, requester)
	if evDone.Kind != protocol.LoginEventDone {
		t.Fatalf("expected done, got %+v", evDone)
	}
	assertNoBrowserLoginEvent(t, bystander, 150*time.Millisecond)
}

// Disconnecting the requesting browser cancels its active login so the worker kills the PTY.
func TestHubAgentLoginBrowserDisconnectCancelsOnWorker(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	fw := th.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	requester := dialBrowser(t, ctx, th)
	loginID := ids.UUID()
	sendBrowserMsg(t, ctx, requester, protocol.MsgAgentLoginStart, protocol.AgentLoginStart{
		LoginID:   loginID,
		WorkerID:  "w1",
		AccountID: "codex",
		Provider:  "codex", SubscriptionName: "Test codex",
	})
	fw.expect(protocol.MsgAgentLoginStart, 3*time.Second)

	// Close the browser WebSocket -> hub sends agent.login.cancel to the worker.
	_ = requester.Close(websocket.StatusNormalClosure, "tab closed")
	cancelEnv := fw.expect(protocol.MsgAgentLoginCancel, 3*time.Second)
	gotCancel, err := protocol.DecodePayload[protocol.AgentLoginCancel](cancelEnv)
	if err != nil || gotCancel.LoginID != loginID || gotCancel.AccountID != "codex" {
		t.Fatalf("unexpected cancel payload: %+v err=%v", gotCancel, err)
	}
}

// A second connection that reuses an active login's id is refused, so it can't take
// over that login's URL and code.
func TestHubAgentLoginIDInUseIsRefused(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	fw := th.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	requester := dialBrowser(t, ctx, th)
	thief := dialBrowser(t, ctx, th)

	loginID := ids.UUID()
	sendBrowserMsg(t, ctx, requester, protocol.MsgAgentLoginStart, protocol.AgentLoginStart{LoginID: loginID, WorkerID: "w1", AccountID: "claude", Provider: "claude", SubscriptionName: "Test claude"})
	fw.expect(protocol.MsgAgentLoginStart, 3*time.Second)

	sendBrowserMsg(t, ctx, thief, protocol.MsgAgentLoginStart, protocol.AgentLoginStart{LoginID: loginID, WorkerID: "w1", AccountID: "claude", Provider: "claude", SubscriptionName: "Test claude"})
	if ev := readBrowserLoginEvent(t, ctx, thief); ev.Kind != protocol.LoginEventError || ev.Message != "login_id is in use" {
		t.Fatalf("thief got %+v, want a login_id is in use error", ev)
	}

	fw.send(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{LoginID: loginID, AccountID: "claude", Kind: protocol.LoginEventURL, URL: "https://auth.example.test/x", At: time.Now().UTC()})
	if ev := readBrowserLoginEvent(t, ctx, requester); ev.Kind != protocol.LoginEventURL {
		t.Fatalf("requester got %+v, want its url event", ev)
	}
	assertNoBrowserLoginEvent(t, thief, 300*time.Millisecond)
}
