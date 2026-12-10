package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// chatServer is a full controller Server (REST, WebSockets, per-chat MCP) over
// httptest with --no-auth, reusing the testHub dialing helpers.
type chatServer struct {
	*testHub
	srv *Server
}

func newChatServer(t *testing.T) *chatServer {
	t.Helper()
	return newChatServerAt(t, filepath.Join(t.TempDir(), "hub.db"))
}

// newChatServerAt is newChatServer on the SQLite file dbPath, so a test can restart the
// hub on the same store.
func newChatServerAt(t *testing.T, dbPath string) *chatServer {
	t.Helper()
	return newChatServerWith(t, dbPath, nil)
}

// newChatServerWith is newChatServerAt with its configuration changed by mut (nil: none).
func newChatServerWith(t *testing.T, dbPath string, mut func(*config.ControllerConfig)) *chatServer {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	if mut != nil {
		mut(&cfg)
	}
	srv := mustNewServer(t, cfg, st, nil, "test")
	srv.hub.hostname = func() string { return "hub-host" }
	th := &testHub{h: srv.hub, st: st, svc: srv.service, ts: httptest.NewServer(srv), dbPath: dbPath, shutdown: srv.Shutdown}
	t.Cleanup(th.stop)
	return &chatServer{testHub: th, srv: srv}
}

func (cs *chatServer) api(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, cs.ts.URL+path, r)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (cs *chatServer) createChat(t *testing.T, body map[string]any) store.ChatSession {
	t.Helper()
	code, raw := cs.api(t, http.MethodPost, "/api/chats", body)
	if code != http.StatusCreated {
		t.Fatalf("create chat: %d %s", code, raw)
	}
	var s store.ChatSession
	_ = json.Unmarshal(raw, &s)
	if !ids.IsUUIDv7(s.ID) || !ids.Valid(ids.Chat, s.SID) {
		t.Fatalf("chat id %q / sid %q: want a UUIDv7 and a c- sid", s.ID, s.SID)
	}
	return s
}

func claudeAccount(id string, def bool) protocol.AgentAccount {
	return protocol.AgentAccount{
		ID: id, Agent: "claude", Label: strings.ToUpper(id[:1]) + id[1:], IsDefault: def, ChatSupported: true,
		Auth:         protocol.AgentAuthStatus{State: protocol.AuthOK},
		DefaultModel: "opus",
		Models: []protocol.AgentModel{{ID: "opus", DisplayName: "Opus", DefaultEffort: "medium",
			Efforts: []protocol.AgentEffort{{ID: "low", Label: "Low"}, {ID: "medium", Label: "Medium"}}}},
		Approvals:       []protocol.AgentApprovalMode{{ID: "default", Label: "Ask"}, {ID: "plan", Label: "Plan"}},
		DefaultApproval: "default",
	}
}

// mockAccount is a mock-engine subscription with claudeAccount's models and modes.
func mockAccount(id string, def bool) protocol.AgentAccount {
	a := claudeAccount(id, def)
	a.Agent = "mock"
	return a
}

// connectAgentWorker adds accts as subscriptions (those not there yet), connects a fake
// worker with their agents installed (and the mock engine), and reports the ones it
// keeps. An account no machine has read yet is stored as given before the worker
// connects, so the scheduler pass at connect never sees it without its state (a used-up
// window, a sign-out).
func (cs *chatServer) connectAgentWorker(t *testing.T, id, name string, accts ...protocol.AgentAccount) *fakeWorker {
	t.Helper()
	addAccountSubscriptions(t, cs.h, accts...)
	read := map[string]bool{}
	if recs, err := cs.st.ListAgentAccounts(context.Background()); err == nil {
		for _, r := range recs {
			read[r.AccountID] = true
		}
	}
	for _, a := range accts {
		if read[a.ID] {
			continue
		}
		raw, err := json.Marshal(a, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.UpsertAgentAccount(context.Background(), store.AgentAccountRecord{WorkerID: id, AccountID: a.ID, JSON: string(raw), UpdatedAt: time.Now().UTC().Add(-time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	info := testWorkerInfo(id, name)
	for _, agent := range accountAgents(accts) {
		if !slices.Contains(info.Agents, agent) {
			info.Agents = append(info.Agents, agent)
		}
	}
	fw := cs.connectWorker(t, withChatAgents(info, accts...), nil, id)
	reportKept(t, cs.h, fw, id, accts...)
	return fw
}

func expectChatEvent(t *testing.T, fw *fakeWorker, kind protocol.ChatEventKind) protocol.AgentChatEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		env := fw.expect(protocol.MsgAgentChatEvent, time.Until(deadline))
		ev, _ := protocol.DecodePayload[protocol.AgentChatEvent](env)
		if ev.Kind == kind {
			return ev
		}
	}
	t.Fatalf("no agent.chat.event of kind %s", kind)
	return protocol.AgentChatEvent{}
}

func decodeOpen(t *testing.T, fw *fakeWorker) protocol.AgentChatOpen {
	t.Helper()
	open, err := protocol.DecodePayload[protocol.AgentChatOpen](fw.expect(protocol.MsgAgentChatOpen, 3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return open
}

func mustSession(t *testing.T, st store.Store, id string) store.ChatSession {
	t.Helper()
	s, err := st.GetChatSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAgentChatRoundTripPersistenceAndResume(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "hello"})
	if chat.Backend != store.ChatBackendAgent || chat.WorkerID != "w1" || chat.Agent != "claude" || chat.AccountID != "claude" ||
		chat.Model != "opus" || chat.ApprovalMode != "default" || chat.Effort != "medium" {
		t.Fatalf("defaults not taken from capabilities: %+v", chat)
	}
	b := cs.dialBrowser(t)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "hi"})

	open := decodeOpen(t, w)
	if open.ChatID != chat.ID || open.Agent != "claude" || open.Model != "opus" || open.AgentSessionID != "" ||
		!strings.Contains(open.SystemPrompt, "ask_user") || len(open.MCPServers) != 1 {
		t.Fatalf("unexpected open: %+v", open)
	}
	mcpSrv := open.MCPServers[0]
	if mcpSrv.Name != "syre" || mcpSrv.URL != "/mcp/chat/"+chat.ID || !mcpSrv.Relay || !strings.HasPrefix(mcpSrv.Headers["Authorization"], "Bearer ") {
		t.Fatalf("unexpected MCP server: %+v", mcpSrv)
	}
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	if prompt.Text != "hi" || prompt.TurnID == "" {
		t.Fatalf("unexpected prompt: %+v", prompt)
	}
	if ev := expectChatEvent(t, b, protocol.EventUserMessage); ev.Text != "hi" || ev.Seq != 1 || ev.TurnID != prompt.TurnID {
		t.Fatalf("user message event: %+v", ev)
	}

	turn := prompt.TurnID
	evs := []protocol.AgentChatEvent{
		{Seq: 1, Kind: protocol.EventSessionReady, AgentSessionID: "sess-1"},
		{Seq: 2, Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking, TurnID: turn},
		{Seq: 3, Kind: protocol.EventMessageDelta, Text: "Hel", TurnID: turn},
		{Seq: 4, Kind: protocol.EventMessageDelta, Text: "lo", TurnID: turn},
		{Seq: 5, Kind: protocol.EventMessage, Text: "Hello", TurnID: turn},
		{Seq: 6, Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn},
		{Seq: 6, Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn}, // duplicate
	}
	for _, ev := range evs {
		ev.ChatID = chat.ID
		w.send(protocol.MsgAgentChatEvent, ev)
	}
	end := expectChatEvent(t, b, protocol.EventTurnEnd)
	if end.Seq != 7 {
		t.Fatalf("turn_end hub seq = %d, want 7", end.Seq)
	}
	if extra := b.drain(protocol.MsgAgentChatEvent, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("duplicate worker event was re-broadcast: %d frames", len(extra))
	}
	s := mustSession(t, cs.st, chat.ID)
	if s.Status != protocol.ChatStatusDone || s.AgentSessionID != "sess-1" {
		t.Fatalf("session after turn: %+v", s)
	}

	// Transcript: deltas coalesced away, message kept.
	code, raw := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/events?after_seq=0", nil)
	var tr struct {
		Events  []protocol.AgentChatEvent `json:"events"`
		LastSeq int64                     `json:"last_seq"`
	}
	_ = json.Unmarshal(raw, &tr)
	var kinds []string
	for _, e := range tr.Events {
		kinds = append(kinds, string(e.Kind))
	}
	if code != 200 || strings.Join(kinds, ",") != "user_message,session_ready,status,message,turn_end" || tr.LastSeq != 7 {
		t.Fatalf("transcript %d %v last=%d", code, kinds, tr.LastSeq)
	}
	_, raw = cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/events?after_seq=5", nil)
	_ = json.Unmarshal(raw, &tr)
	if len(tr.Events) != 2 || tr.Events[0].Seq != 6 {
		t.Fatalf("catch-up after_seq=5: %+v", tr.Events)
	}

	// Second turn starts, then the worker connection drops mid-turn.
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "more"})
	decodeOpen(t, w)
	w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	w.close()
	waitFor(t, 3*time.Second, "worker to disconnect", func() bool { return !cs.h.IsWorkerConnected("w1") })
	w2 := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	lost := expectChatEvent(t, b, protocol.EventError)
	if lost.Error == nil || lost.Error.Kind != protocol.ErrKindExit {
		t.Fatalf("connection lost event: %+v", lost)
	}
	if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusFailed || !strings.Contains(s.LastErrorJSON, `"exit"`) {
		t.Fatalf("session after connection loss: %+v", s)
	}
	// The next message resumes the CLI session.
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "again"})
	if open := decodeOpen(t, w2); open.AgentSessionID != "sess-1" {
		t.Fatalf("resume open: %+v", open)
	}
}

func TestAgentChatLoggedOutRefusalAndExhaustedHint(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	out := claudeAccount("claude2", false)
	out.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut}
	resets := time.Now().Add(3 * time.Hour).UTC()
	tired := claudeAccount("claude3", false)
	tired.Usage = []protocol.AgentRateLimit{{Window: "seven_day", UsedPercent: 100, State: "exhausted", ResetsAt: &resets}}
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true), out, tired)
	b := cs.dialBrowser(t)

	// Logged out: auth error pointing at Agents, nothing sent to the worker.
	chat := cs.createChat(t, map[string]any{"account_id": "claude2"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "hi"})
	ev := expectChatEvent(t, b, protocol.EventError)
	if ev.Error == nil || ev.Error.Kind != protocol.ErrKindAuth || !strings.Contains(ev.Error.Message, "Agents") {
		t.Fatalf("logged-out refusal: %+v", ev.Error)
	}
	if got := w.drain(protocol.MsgAgentChatOpen, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("agent.chat.open sent for a logged-out account")
	}

	// Exhausted with a reset: placement substitutes the logged-in account and does not hint rate_limit.
	chat3 := cs.createChat(t, map[string]any{"account_id": "claude3"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat3.ID, Content: "hi"})
	open := decodeOpen(t, w)
	if open.Agent != "claude" || open.AccountID != "claude" {
		t.Fatalf("substituted open: %+v", open)
	}
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	// A usage_limit error is persisted on the session.
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat3.ID, Seq: 1, TurnID: prompt.TurnID, Kind: protocol.EventError,
		Error: &protocol.AgentChatError{Kind: protocol.ErrKindUsageLimit, Message: "limit", Window: "seven_day", ResetsAt: &resets}})
	deadline := time.Now().Add(3 * time.Second)
	sawError := false
	for time.Now().Before(deadline) && !sawError {
		ev, err := protocol.DecodePayload[protocol.AgentChatEvent](b.expect(protocol.MsgAgentChatEvent, time.Until(deadline)))
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == protocol.EventRateLimit {
			t.Fatalf("rate_limit after substitution: %+v", ev)
		}
		if ev.Kind == protocol.EventError && ev.Error != nil && ev.Error.Kind == protocol.ErrKindUsageLimit {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("usage_limit error was not delivered")
	}
	if s := mustSession(t, cs.st, chat3.ID); s.Status != protocol.ChatStatusFailed || !strings.Contains(s.LastErrorJSON, `"usage_limit"`) || s.AccountID != "claude" {
		t.Fatalf("usage_limit not persisted on the substituted account: %+v", s)
	}

	// /api/agents/accounts exposes auth and exhausted state.
	_, raw := cs.api(t, http.MethodGet, "/api/agents/accounts", nil)
	var res struct {
		Accounts []AgentAccountView `json:"accounts"`
	}
	_ = json.Unmarshal(raw, &res)
	byID := map[string]AgentAccountView{}
	for _, a := range res.Accounts {
		byID[a.ID] = a
	}
	if len(res.Accounts) != 5 || !byID["claude3"].Exhausted || byID["claude3"].ExhaustedUntil == nil || byID["claude"].Exhausted ||
		byID["claude2"].Auth.State != protocol.AuthLoggedOut || !byID["claude"].WorkerOnline || byID["claude"].WorkerName != "box" {
		t.Fatalf("accounts view: %s", raw)
	}
}

func TestExplicitChatKeepsUsageHeldAccount(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	resets := time.Now().Add(2 * time.Hour).UTC()
	tired := func(id string) protocol.AgentAccount {
		a := claudeAccount(id, id == "mock")
		a.Agent = "mock"
		a.Usage = []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted", ResetsAt: &resets}}
		return a
	}
	w := cs.connectAgentWorker(t, "w1", "box", tired("mock"), tired("mock2"))
	b := cs.dialBrowser(t)
	chat := cs.createChat(t, map[string]any{"account_id": "mock2"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "still send"})
	open := decodeOpen(t, w)
	if open.AccountID != "mock2" || open.Agent != "mock" {
		t.Fatalf("open: %+v", open)
	}
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	if prompt.Text != "still send" {
		t.Fatalf("prompt: %+v", prompt)
	}

	// An operator disable still refuses the chat.
	until := time.Now().Add(time.Hour).UTC()
	mustDirective(t, cs.h, directive.Input{Kind: store.DirectiveProviderDisable, Target: "mock", Until: &until})
	chat2 := cs.createChat(t, map[string]any{"account_id": "mock2"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat2.ID, Content: "nope"})
	ev := expectChatEvent(t, b, protocol.EventError)
	if ev.Error == nil || ev.Error.Kind != protocol.ErrKindUsageLimit || !strings.Contains(ev.Error.Message, "disabled") {
		t.Fatalf("operator disable: %+v", ev.Error)
	}
	if got := w.drain(protocol.MsgAgentChatOpen, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("agent.chat.open sent for an operator-disabled agent")
	}
}

// Switching a chat to an account whose usage window is used up keeps the account and its
// agent: the composer's account picker does this, and dropping the agent made the next
// send report "mock is not installed on this machine" instead of running with the
// exhausted-window warning.
func TestChatSwitchedToUsageHeldAccountKeepsItsAgent(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	resets := time.Now().Add(2 * time.Hour).UTC()
	tired := func(id string) protocol.AgentAccount {
		a := claudeAccount(id, id == "mock")
		a.Agent = "mock"
		a.Usage = []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted", ResetsAt: &resets}}
		return a
	}
	w := cs.connectAgentWorker(t, "w1", "box", tired("mock"), tired("mock2"))
	b := cs.dialBrowser(t)
	chat := cs.createChat(t, map[string]any{"worker_id": "w1", "account_id": "mock", "model": "opus"})
	code, raw := cs.api(t, http.MethodPatch, "/api/chats/"+chat.ID, map[string]any{"account_id": "mock2"})
	if code != http.StatusOK {
		t.Fatalf("patch: %d %s", code, raw)
	}
	if s := mustSession(t, cs.st, chat.ID); s.Agent != "mock" || s.AccountID != "mock2" || s.WorkerID != "w1" {
		t.Fatalf("after the switch: agent=%q account=%q worker=%q", s.Agent, s.AccountID, s.WorkerID)
	}
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "hello"})
	open := decodeOpen(t, w)
	if open.Agent != "mock" || open.AccountID != "mock2" {
		t.Fatalf("open: %+v", open)
	}
	// The exhausted window is a warning on the turn, not an error.
	ev := expectChatEvent(t, b, protocol.EventRateLimit)
	if ev.RateLimit == nil || ev.RateLimit.State != protocol.RateLimitExhausted {
		t.Fatalf("warning: %+v", ev)
	}
}

func TestAgentCapabilitiesBroadcastAndRefresh(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	b := cs.dialBrowser(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	// Updates carry the fleet's whole account list (every subscription), each with the
	// machine keeping it; the one after w1's report has claude read by w1.
	for {
		env := b.expect(protocol.MsgFleetUpdate, 3*time.Second)
		var p struct {
			Kind     string             `json:"kind"`
			Accounts []AgentAccountView `json:"accounts"`
		}
		_ = json.Unmarshal(env.Payload, &p)
		if p.Kind != "agent_accounts" {
			continue
		}
		if len(p.Accounts) != 3 {
			t.Fatalf("agent_accounts update without every subscription: %s", env.Payload)
		}
		i := slices.IndexFunc(p.Accounts, func(a AgentAccountView) bool { return a.ID == "claude" })
		if i >= 0 && p.Accounts[i].Auth.State == protocol.AuthOK {
			if p.Accounts[i].WorkerID != "w1" || !p.Accounts[i].WorkerOnline {
				t.Fatalf("agent_accounts update: %s", env.Payload)
			}
			break
		}
	}
	code, raw := cs.api(t, http.MethodPost, "/api/agents/accounts/refresh", map[string]string{"worker_id": "w1", "account_id": "claude"})
	if code != http.StatusAccepted {
		t.Fatalf("refresh: %d %s", code, raw)
	}
	var p agentCapabilitiesRefresh
	_ = json.Unmarshal(w.expect(protocol.MsgAgentCapabilitiesRefresh, 3*time.Second).Payload, &p)
	if p.AccountID != "claude" {
		t.Fatalf("refresh payload %+v", p)
	}
	if code, _ := cs.api(t, http.MethodPost, "/api/agents/accounts/refresh", map[string]string{"worker_id": "nope"}); code != http.StatusConflict {
		t.Fatalf("refresh unknown worker: %d", code)
	}
}

// chatBearerTransport adds an Authorization header to every request.
type chatBearerTransport struct{ tok string }

func (b chatBearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(r)
}

func connectChatMCP(t *testing.T, url, tok string) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil)
	return c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: url, HTTPClient: &http.Client{Transport: chatBearerTransport{tok}}, MaxRetries: -1,
	}, nil)
}

func openChat(t *testing.T, cs *chatServer, w, b *fakeWorker, body map[string]any) (store.ChatSession, protocol.AgentChatOpen, string) {
	t.Helper()
	chat := cs.createChat(t, body)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "go"})
	open := decodeOpen(t, w)
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	return chat, open, prompt.TurnID
}

func toolText(res *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func TestAskUserBlocksUntilAnswerAndTokenAuth(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	chat, open, turn := openChat(t, cs, w, b, nil)
	url := w.mcpURL(open.MCPServers[0])
	tok := strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")

	// Wrong token: 401.
	resp := doReq(t, http.MethodPost, url, strings.NewReader(`{}`), map[string]string{"Authorization": "Bearer nope", "Content-Type": "application/json"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	resp = doReq(t, http.MethodPost, url, strings.NewReader(`{}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", resp.StatusCode)
	}

	sess, err := connectChatMCP(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	// Every non-fleet agent chat gets ask_user, human-control tools, and the unified issue/signal bus (no fleet tools).
	nameSet := map[string]bool{}
	for _, n := range names {
		nameSet[n] = true
	}
	for _, req := range []string{"ask_user", "recent_events", "release_hold", "request_user_action", "issue_next", "issue_get", "issue_search", "signal_send", "signal_read"} {
		if !nameSet[req] {
			t.Fatalf("non-fleet chat missing %q; tools = %v", req, names)
		}
	}
	for _, forbidden := range []string{"fleet_status", "manage_work", "set_policy", "control"} {
		if nameSet[forbidden] {
			t.Fatalf("non-fleet chat must not expose fleet tool %q; tools = %v", forbidden, names)
		}
	}

	type result struct {
		text string
		err  error
	}
	// An under-specified question is sent back with what to add.
	bad, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_user", Arguments: map[string]any{
		"question": "Which DB?", "options": []string{"postgres", "sqlite"},
	}})
	if err != nil || !bad.IsError || !strings.Contains(toolText(bad), "context") || !strings.Contains(toolText(bad), "consequence") {
		t.Fatalf("under-specified ask_user: %v %+v", err, toolText(bad))
	}
	done := make(chan result, 1)
	go func() {
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_user", Arguments: map[string]any{
			"question": "Which DB?", "context": "Picking the store for the new cache service.", "why_now": "The schema work waits on it.",
			"options": []map[string]any{{"label": "postgres", "consequence": "Shared server"}, {"label": "sqlite", "consequence": "Embedded file"}},
		}})
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{text: toolText(res)}
	}()
	q := expectChatEvent(t, b, protocol.EventElicitation)
	if q.Elicitation == nil || q.Elicitation.Kind != protocol.ElicitQuestion || q.Elicitation.Title != "Which DB?" || len(q.Elicitation.Options) != 2 || q.TurnID != turn {
		t.Fatalf("question event: %+v", q)
	}
	if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusAwaitingDecision {
		t.Fatalf("status while asking: %q", s.Status)
	}
	select {
	case r := <-done:
		t.Fatalf("ask_user returned before the answer: %+v", r)
	case <-time.After(200 * time.Millisecond):
	}
	b.send(msgChatRespond, chatRespondRequest{SessionID: chat.ID, ElicitationID: q.Elicitation.ID, OptionID: q.Elicitation.Options[1].ID})
	select {
	case r := <-done:
		if r.err != nil || r.text != `The user chose: "sqlite".` {
			t.Fatalf("ask_user result: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ask_user did not return after the answer")
	}
	expectChatEvent(t, b, protocol.EventElicitationOK)
	if got := w.drain(protocol.MsgAgentChatRespond, 100*time.Millisecond); len(got) != 0 {
		t.Fatal("hub ask_user answer was forwarded to the worker")
	}

	// Audit: the response is recorded with the option id only.
	evs, _ := cs.st.ListAudit(context.Background(), store.AuditFilter{Action: audit.ChatRespond})
	if len(evs) != 1 || !strings.Contains(evs[0].MetaJSON, `"option_id":"option_2"`) || strings.Contains(evs[0].MetaJSON, "sqlite") || evs[0].Source != audit.SourceWS {
		t.Fatalf("respond audit: %+v", evs)
	}

	// Timeout: the question stays open; the agent is told the answer comes as a note.
	cs.h.AskUserTimeout = 150 * time.Millisecond
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_user", Arguments: map[string]any{
		"question": "Still there?", "context": "Checking in.", "why_now": "Nothing else to do."}})
	if err != nil || !strings.Contains(toolText(res), "still open") {
		t.Fatalf("timeout result: %v %v", toolText(res), err)
	}
	if qs := cs.h.questions.PendingQuestions(context.Background(), chat.ID); len(qs) != 1 || !qs[0].Abandoned {
		t.Fatalf("abandoned question: %+v", qs)
	}

	// A cross-site Origin does not block the bearer-authenticated endpoint.
	resp = doReq(t, http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), map[string]string{
		"Authorization": "Bearer " + tok, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		"Origin": "http://evil.example", "Sec-Fetch-Site": "cross-site",
	})
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		t.Fatalf("bearer MCP request with Origin rejected: %d", resp.StatusCode)
	}

	// Deleting the chat revokes the token, and the machine forgets the chat.
	if code, raw := cs.api(t, http.MethodDelete, "/api/chats/"+chat.ID, nil); code != 200 {
		t.Fatalf("delete: %d %s", code, raw)
	}
	if cl, _ := protocol.DecodePayload[protocol.AgentChatClose](w.expect(protocol.MsgAgentChatClose, 3*time.Second)); !cl.Forget || cl.Discard {
		t.Fatalf("close on delete: %+v", cl)
	}
	resp = doReq(t, http.MethodPost, url, strings.NewReader(`{}`), map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token after delete: %d", resp.StatusCode)
	}
}

// A chat's MCP token only reaches its own chat's tools, and only through the link of
// the machine the chat runs on; the hub serves no per-chat MCP over HTTP (SYR-DTN92).
func TestRelayedChatMCPAuthIsolation(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w1 := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	w2 := cs.connectAgentWorker(t, "w2", "pc", claudeAccount("claude", true))
	b := cs.dialBrowser(t)

	open := func(workerID string, w *fakeWorker) (store.ChatSession, protocol.AgentMCPServer, string) {
		t.Helper()
		chat := cs.createChat(t, map[string]any{"worker_id": workerID})
		b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "go"})
		o := decodeOpen(t, w)
		if o.ChatID != chat.ID || len(o.MCPServers) != 1 || !o.MCPServers[0].Relay {
			t.Fatalf("open for %s: %+v", workerID, o)
		}
		return chat, o.MCPServers[0], strings.TrimPrefix(o.MCPServers[0].Headers["Authorization"], "Bearer ")
	}
	chatA, srvA, tokA := open("w1", w1)
	chatB, srvB, tokB := open("w1", w1)
	_, srvC, tokC := open("w2", w2)

	// Each chat's own token works through its machine's relay.
	for _, tc := range []struct {
		w   *fakeWorker
		srv protocol.AgentMCPServer
		tok string
	}{{w1, srvA, tokA}, {w1, srvB, tokB}, {w2, srvC, tokC}} {
		sess, err := connectChatMCP(t, tc.w.mcpURL(tc.srv), tc.tok)
		if err != nil {
			t.Fatalf("own token on %s: %v", tc.srv.URL, err)
		}
		if _, err := sess.ListTools(context.Background(), nil); err != nil {
			t.Fatalf("list tools on %s: %v", tc.srv.URL, err)
		}
		sess.Close()
	}

	status := func(url, tok string) int {
		t.Helper()
		hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
		if tok != "" {
			hdr["Authorization"] = "Bearer " + tok
		}
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`
		resp := doReq(t, http.MethodPost, url, strings.NewReader(body), hdr)
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := status(w1.mcpURL(srvB), tokA); got != http.StatusUnauthorized {
		t.Errorf("chat A's token on chat B: %d", got)
	}
	if got := status(w1.mcpURL(srvB), ""); got != http.StatusUnauthorized {
		t.Errorf("no token: %d", got)
	}
	if got := status(w1.mcpURL(srvC), tokC); got != http.StatusUnauthorized {
		t.Errorf("chat C's own token through another machine's link: %d", got)
	}
	if got := status(w2.mcpURL(srvA), tokA); got != http.StatusUnauthorized {
		t.Errorf("chat A's own token through another machine's link: %d", got)
	}
	// The hub's HTTP listener has no per-chat MCP endpoint at all.
	// (Unknown paths fall through to the PWA shell, which is HTML, never MCP.)
	direct := doReq(t, http.MethodPost, cs.ts.URL+"/mcp/chat/"+chatA.ID, strings.NewReader(`{}`), map[string]string{
		"Authorization": "Bearer " + tokA, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
	})
	direct.Body.Close()
	if ct := direct.Header.Get("Content-Type"); direct.Header.Get("Mcp-Session-Id") != "" ||
		strings.HasPrefix(ct, "application/json") || strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("hub served per-chat MCP over HTTP: %d %s", direct.StatusCode, ct)
	}
	// Deleting the chat revokes its token.
	if code, _ := cs.api(t, http.MethodDelete, "/api/chats/"+chatB.ID, nil); code/100 != 2 {
		t.Fatalf("delete chat: %d", code)
	}
	if got := status(w1.mcpURL(srvB), tokB); got != http.StatusUnauthorized {
		t.Errorf("deleted chat's token: %d", got)
	}
}

func TestChatTokenSurvivesHubRestartViaHash(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	chat, open, _ := openChat(t, cs, w, b, nil)
	tok := strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")
	// Simulate a restart: drop the in-memory state; the stored hash still verifies.
	cs.h.mu.Lock()
	delete(cs.h.agentChats, chat.ID)
	cs.h.mu.Unlock()
	if _, ok := cs.h.verifyChatToken(context.Background(), chat.ID, tok); !ok {
		t.Fatal("token not verified from the stored hash")
	}
	if _, ok := cs.h.verifyChatToken(context.Background(), chat.ID, tok+"x"); ok {
		t.Fatal("wrong token verified")
	}
	if s := mustSession(t, cs.st, chat.ID); s.MCPTokenHash == "" || strings.Contains(s.MCPTokenHash, tok) {
		t.Fatalf("token hash: %q", s.MCPTokenHash)
	}
}

func TestChatControlPatchAndAudit(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true), claudeAccount("claude2", false))
	b := cs.dialBrowser(t)
	chat, _, _ := openChat(t, cs, w, b, nil)

	b.send(msgChatControl, chatControlRequest{SessionID: chat.ID, Model: "sonnet", ApprovalMode: "plan"})
	ctl, _ := protocol.DecodePayload[protocol.AgentChatControl](w.expect(protocol.MsgAgentChatControl, 3*time.Second))
	if ctl.Model != "sonnet" || ctl.ApprovalMode != "plan" || ctl.Cancel {
		t.Fatalf("control: %+v", ctl)
	}
	waitFor(t, 2*time.Second, "settings persisted", func() bool {
		s := mustSession(t, cs.st, chat.ID)
		return s.Model == "sonnet" && s.ApprovalMode == "plan"
	})
	b.send(msgChatControl, chatControlRequest{SessionID: chat.ID, Cancel: true})
	if ctl, _ := protocol.DecodePayload[protocol.AgentChatControl](w.expect(protocol.MsgAgentChatControl, 3*time.Second)); !ctl.Cancel {
		t.Fatalf("cancel control: %+v", ctl)
	}

	// PATCH the account: engine closed, session id cleared, new account defaults.
	s := mustSession(t, cs.st, chat.ID)
	s.AgentSessionID = "sess-x"
	_ = cs.st.UpdateChatSession(context.Background(), s)
	code, raw := cs.api(t, http.MethodPatch, "/api/chats/"+chat.ID, map[string]any{"account_id": "claude2"})
	if code != 200 {
		t.Fatalf("patch: %d %s", code, raw)
	}
	w.expect(protocol.MsgAgentChatClose, 3*time.Second)
	s = mustSession(t, cs.st, chat.ID)
	if s.AccountID != "claude2" || s.AgentSessionID != "" || s.Model != "opus" || s.ApprovalMode != "default" {
		t.Fatalf("after account patch: %+v", s)
	}
	if code, _ := cs.api(t, http.MethodPatch, "/api/chats/"+chat.ID, map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("empty patch: %d", code)
	}

	for _, action := range []string{audit.ChatModel, audit.ChatApprovalMode, audit.ChatAccount} {
		evs, _ := cs.st.ListAudit(context.Background(), store.AuditFilter{Action: action})
		if len(evs) == 0 || !strings.Contains(evs[0].MetaJSON, chat.ID) {
			t.Fatalf("no %s audit entry: %+v", action, evs)
		}
	}

	b.send(msgChatClose, chatCloseRequest{SessionID: chat.ID})
	w.expect(protocol.MsgAgentChatClose, 3*time.Second)

	// Permission elicitations from the worker are answered through the worker.
	b.send(msgChatRespond, chatRespondRequest{SessionID: chat.ID, ElicitationID: "perm-1", OptionID: "allow_once"})
	r, _ := protocol.DecodePayload[protocol.AgentChatRespond](w.expect(protocol.MsgAgentChatRespond, 3*time.Second))
	if r.ElicitationID != "perm-1" || r.OptionID != "allow_once" || r.ChatID != chat.ID {
		t.Fatalf("respond forwarded: %+v", r)
	}
}

func TestDefaultAgentTargetSelection(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	grok := protocol.AgentAccount{ID: "grok", Agent: "grok", IsDefault: true, ChatSupported: true, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
	codexOut := protocol.AgentAccount{ID: "codex", Agent: "codex", IsDefault: true, ChatSupported: true, Auth: protocol.AgentAuthStatus{State: protocol.AuthLoggedOut}}
	cs.connectAgentWorker(t, "w-a", "alpha", grok)
	cs.connectAgentWorker(t, "w-b", "beta", codexOut, claudeAccount("claude", true))

	// No worker on the hub's machine: the first signed-in account in the person's order,
	// on the machine that has it.
	if wid, a, ok := cs.h.defaultAgentTarget(ctx); !ok || wid != "w-a" || a.ID != "grok" {
		t.Fatalf("got %s/%s %v, want w-a/grok", wid, a.ID, ok)
	}
	var order []string
	for _, a := range cs.h.subscriptions.FleetAccounts(ctx) {
		order = append(order, a.ID)
	}
	slices.Sort(order) // claude, codex, grok
	if err := cs.h.subscriptions.Reorder(ctx, order); err != nil {
		t.Fatalf("reorder %v: %v", order, err)
	}
	if wid, a, ok := cs.h.defaultAgentTarget(ctx); !ok || wid != "w-b" || a.ID != "claude" {
		t.Fatalf("claude first: got %s/%s %v, want w-b/claude", wid, a.ID, ok)
	}
	// A worker on the hub's own machine wins with what it has.
	cs.h.hostname = func() string { return "alpha" }
	if wid, a, ok := cs.h.defaultAgentTarget(ctx); !ok || wid != "w-a" || a.ID != "grok" {
		t.Fatalf("got %s/%s %v, want w-a/grok", wid, a.ID, ok)
	}
}

func TestDefaultTargetSkipsExhaustedAccount(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	resets := time.Now().Add(time.Hour)
	c2 := claudeAccount("claude2", true) // default but exhausted
	c2.Usage = []protocol.AgentRateLimit{{Window: "seven_day", State: "exhausted", ResetsAt: &resets}}
	cs.connectAgentWorker(t, "w1", "hub-host", c2, claudeAccount("claude", false))
	if wid, a, ok := cs.h.defaultAgentTarget(context.Background()); !ok || wid != "w1" || a.ID != "claude" {
		t.Fatalf("got %s/%s %v, want w1/claude", wid, a.ID, ok)
	}
	// Only an exhausted account with a future reset: a system disable blocks it.
	cs2 := newChatServer(t)
	cs2.connectAgentWorker(t, "w1", "box", c2)
	if _, a, ok := cs2.h.defaultAgentTarget(context.Background()); ok {
		t.Fatalf("exhausted-only with a reset should not be a target: %s", a.ID)
	}
}

func TestOrchestratorIsAgentChatWithFleetTools(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	code, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var orch store.ChatSession
	_ = json.Unmarshal(raw, &orch)
	if code != 200 || orch.Backend != store.ChatBackendAgent || !orch.FleetTools || orch.WorkerID != "w1" || orch.Agent != "claude" {
		t.Fatalf("orchestrator chat: %d %s", code, raw)
	}
	_, raw = cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var again store.ChatSession
	_ = json.Unmarshal(raw, &again)
	if again.ID != orch.ID {
		t.Fatal("orchestrator chat not reused")
	}
	_, raw = cs.api(t, http.MethodGet, "/api/settings", nil)
	var settings settingsResponse
	_ = json.Unmarshal(raw, &settings)
	if settings.APIKeyRequired || settings.OrchestratorBackend != "agent" || settings.OrchestratorChatID != orch.ID || settings.LLMModel != "" {
		t.Fatalf("settings: %s", raw)
	}

	b := cs.dialBrowser(t)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: orch.ID, Content: "status?"})
	open := decodeOpen(t, w)
	if !strings.Contains(open.SystemPrompt, "Syre Orchestrator") || !strings.Contains(open.SystemPrompt, "ask_user") {
		t.Fatalf("orchestrator system prompt: %q", open.SystemPrompt)
	}
	tok := strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")
	sess, err := connectChatMCP(t, w.mcpURL(open.MCPServers[0]), tok)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tl := range tools.Tools {
		names[tl.Name] = true
	}
	if !names["ask_user"] || !names["manage_work"] || !names["fleet_status"] || !names["set_policy"] {
		t.Fatalf("orchestrator tools: %v", names)
	}
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "fleet_status", Arguments: map[string]any{"detail": "machines"}})
	if err != nil || res.IsError || !strings.Contains(toolText(res), "w1") {
		t.Fatalf("fleet_status via chat MCP: %v %+v", err, res)
	}
}

func TestDispatchAccountChecksAndFields(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	out := claudeAccount("claude2", false)
	out.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut}
	resets := time.Now().Add(time.Hour)
	tired := claudeAccount("claude3", false)
	tired.Usage = []protocol.AgentRateLimit{{Window: "five_hour", State: "exhausted", ResetsAt: &resets}}
	accts := []protocol.AgentAccount{claudeAccount("claude", true), out, tired}
	addAccountSubscriptions(t, cs.h, accts...)
	info := testWorkerInfo("w1", "box")
	info.Agents = []string{"claude", "mock"}
	info.ChatAgents = []string{"claude"}
	w := cs.connectWorker(t, info, nil, "w1")
	reportKept(t, cs.h, w, "w1", accts...)

	code, raw := cs.api(t, http.MethodPost, "/api/tasks", map[string]any{"agent": "claude", "account_id": "claude2", "repo_path": "/tmp", "prompt": "x"})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "signed out") || !strings.Contains(string(raw), "Agents") {
		t.Fatalf("logged-out dispatch: %d %s", code, raw)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/tasks", map[string]any{
		"agent": "claude", "account_id": "claude3", "approval_mode": "auto", "effort": "low", "repo_path": "/tmp", "prompt": "x",
	})
	var res fleetapi.DispatchResult
	_ = json.Unmarshal(raw, &res)
	if code != http.StatusCreated || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "substituted claude for claude3") || strings.Contains(res.Warnings[0], "five_hour") {
		t.Fatalf("exhausted dispatch: %d %s", code, raw)
	}
	// Work for a chat-capable account runs as an agent chat (SYR-3AZCZ).
	open := decodeOpen(t, w)
	if open.AccountID != "claude" || open.ApprovalMode != "auto" || open.Effort != "low" {
		t.Fatalf("agent.chat.open payload: %+v", open)
	}
}

func TestValidClientTurnID(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"0b5c2f1e-1a2b-4c3d-9e8f-001122334455", "turn_12345678"} {
		if !validClientTurnID(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "short", "has space in it", "a/b/c/d/e/f", strings.Repeat("x", 65)} {
		if validClientTurnID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Every error ends the turn: no engine reports a quiet turn any more (the hub's stall
// handling does, docs/design/stall-handling.md), so a timeout is a real failure.
func TestEveryChatErrorFailsTheChat(t *testing.T) {
	t.Parallel()
	for _, kind := range []protocol.ErrorKind{protocol.ErrKindTimeout, protocol.ErrKindExit, protocol.ErrKindStalled} {
		cs := store.ChatSession{Status: protocol.ChatStatusWorking}
		applyEventToSession(&cs, protocol.AgentChatEvent{Kind: protocol.EventError, Error: &protocol.AgentChatError{Kind: kind}})
		if cs.Status != protocol.ChatStatusFailed {
			t.Fatalf("status after a %s error = %q, want failed", kind, cs.Status)
		}
	}
}

func TestCreateChatWithNewTaskCreatesIssueAndHandlesRetry(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	ctx := context.Background()
	proj, repos := newTaskProject(t, cs.st)
	repo := repos[0]

	// Happy path: creates the issue, binds the repo with target branch, and links the chat.
	code, raw := cs.api(t, http.MethodPost, "/api/chats", map[string]any{
		"worker_id":    "w1",
		"agent":        "claude",
		"account_id":   "claude",
		"cwd":          "/src/syre",
		"project_id":   proj.ID,
		"repo_id":      repo.ID,
		"branch":       "fix/flaky-test",
		"use_checkout": true,
		"new_task":     map[string]any{"title": "Fix flaky test", "repo_ids": []string{repo.ID}},
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /api/chats with new_task: %d %s", code, raw)
	}
	var created store.ChatSession
	_ = json.Unmarshal(raw, &created)
	if created.IssueID == "" || created.Title != "Fix flaky test" {
		t.Fatalf("created chat = %+v, want IssueID and title", created)
	}
	bindings, err := cs.st.ListIssueRepoBindings(ctx, created.IssueID)
	if err != nil || len(bindings) != 1 || bindings[0].RepoID != repo.ID || bindings[0].TargetBranch != "fix/flaky-test" {
		t.Fatalf("bindings = %+v, err=%v", bindings, err)
	}

	// Failure after issue creation (unknown worker_id): returns 400 with issue_id and issue_sid for retry.
	code, raw = cs.api(t, http.MethodPost, "/api/chats", map[string]any{
		"worker_id":  "no-such-worker",
		"agent":      "claude",
		"project_id": proj.ID,
		"repo_id":    repo.ID,
		"new_task":   map[string]any{"title": "Retry me", "repo_ids": []string{repo.ID}},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("failed chat with new_task: %d %s, want 400", code, raw)
	}
	var errResp map[string]string
	_ = json.Unmarshal(raw, &errResp)
	if errResp["issue_id"] == "" || errResp["issue_sid"] == "" {
		t.Fatalf("error response missing issue details: %s", raw)
	}
	// The message names the issue the way people see it: <ID>-<slug>.
	if want := "created " + strings.ToUpper(errResp["issue_sid"]) + "-retry-me "; !strings.Contains(errResp["error"], want) {
		t.Fatalf("error %q does not name the issue as %q", errResp["error"], want)
	}
}

func TestAgentChatTokenUsageAccumulatesOnSession(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	fw := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"worker_id": "w1", "agent": "claude", "title": "Token meter"})
	b := cs.dialBrowser(t)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "hi"})
	fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)

	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, TurnID: "t1", Kind: protocol.EventUsage,
		Usage: &protocol.AgentTokenUsage{InputTokens: 200, OutputTokens: 50, CacheReadTokens: 1000, CacheCreateTokens: 100},
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, TurnID: "t1", Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, TurnID: "t2", Kind: protocol.EventUsage,
		Usage: &protocol.AgentTokenUsage{InputTokens: 300, OutputTokens: 75, CacheReadTokens: 2500, CacheCreateTokens: 50},
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, TurnID: "t2", Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})

	waitFor(t, 3*time.Second, "token totals persisted", func() bool {
		got, err := cs.st.GetChatSession(context.Background(), chat.ID)
		return err == nil && got.InputTokens == 500 && got.OutputTokens == 125 &&
			got.CacheReadTokens == 3500 && got.CacheCreateTokens == 150
	})
}

func TestAgentChatAutoTitleProgressionAndLocking(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	fw := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)

	// 1. Blank chat starts as "New session" with title_source "default" and status "ready".
	chat := cs.createChat(t, map[string]any{"worker_id": "w1", "agent": "claude"})
	if chat.Title != "New session" || chat.TitleSource != store.ChatTitleSourceDefault || chat.Status != protocol.ChatStatusReady {
		t.Fatalf("blank chat = %q (%q, status=%q), want New session (default, ready)", chat.Title, chat.TitleSource, chat.Status)
	}

	// Bare /compact does not hijack a blank chat title.
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "/compact"})
	fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	waitFor(t, 3*time.Second, "compact prompt recorded", func() bool {
		got, err := cs.st.GetChatSession(context.Background(), chat.ID)
		return err == nil && got.Status == protocol.ChatStatusWorking
	})
	if got, _ := cs.st.GetChatSession(context.Background(), chat.ID); got.Title != "New session" {
		t.Fatalf("bare /compact changed title to %q", got.Title)
	}

	// 2. First real prompt upgrades "New session" -> trimmed first line (title_source "prompt").
	b.send(protocol.MsgChatSend, hubchat.SendRequest{
		SessionID: chat.ID,
		Content:   "\n   Fix   websocket reconnect loop\nwith detailed stack trace",
	})
	fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	waitFor(t, 3*time.Second, "prompt title set", func() bool {
		got, err := cs.st.GetChatSession(context.Background(), chat.ID)
		return err == nil && got.Title == "Fix websocket reconnect loop" && got.TitleSource == store.ChatTitleSourcePrompt
	})

	// Follow-up prompt does NOT overwrite prompt-derived title.
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "Also check tests"})
	fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	if got, _ := cs.st.GetChatSession(context.Background(), chat.ID); got.Title != "Fix websocket reconnect loop" {
		t.Fatalf("second prompt overwrote title: %q", got.Title)
	}

	// 3. Agent placeholder EventTitle is ignored.
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Kind: protocol.EventTitle, Text: "New session",
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Kind: protocol.EventTitle, Text: "Fix WS reconnect leak",
	})
	waitFor(t, 3*time.Second, "agent title applied", func() bool {
		got, err := cs.st.GetChatSession(context.Background(), chat.ID)
		return err == nil && got.Title == "Fix WS reconnect leak" && got.TitleSource == store.ChatTitleSourceAgent
	})

	// Subsequent agent refinement updates Title again.
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Kind: protocol.EventTitle, Text: "Fix WS reconnect & backoff",
	})
	waitFor(t, 3*time.Second, "agent refined title applied", func() bool {
		got, err := cs.st.GetChatSession(context.Background(), chat.ID)
		return err == nil && got.Title == "Fix WS reconnect & backoff" && got.TitleSource == store.ChatTitleSourceAgent
	})

	// 4. Manual rename locks title_source = "user"; later agent titles cannot overwrite it.
	code, raw := cs.api(t, http.MethodPatch, "/api/chats/"+chat.ID, map[string]any{"title": "My pinned name"})
	if code != http.StatusOK {
		t.Fatalf("PATCH rename: %d %s", code, raw)
	}
	got, err := cs.st.GetChatSession(context.Background(), chat.ID)
	if err != nil || got.Title != "My pinned name" || got.TitleSource != store.ChatTitleSourceUser {
		t.Fatalf("after manual rename = %q (%q), err=%v", got.Title, got.TitleSource, err)
	}
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Kind: protocol.EventTitle, Text: "Agent tries to overwrite",
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	waitFor(t, 3*time.Second, "turn ended", func() bool {
		s, err := cs.st.GetChatSession(context.Background(), chat.ID)
		return err == nil && s.Status == protocol.ChatStatusDone
	})
	if after, _ := cs.st.GetChatSession(context.Background(), chat.ID); after.Title != "My pinned name" {
		t.Fatalf("agent EventTitle overwrote user-renamed title: %q", after.Title)
	}

	// 5. Attachment-only first prompt uses filename.
	attChat := cs.createChat(t, map[string]any{"worker_id": "w1", "agent": "claude"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{
		SessionID:   attChat.ID,
		Content:     "   ",
		Attachments: []string{"/tmp/uploads/crash-report.log"},
	})
	fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	waitFor(t, 3*time.Second, "attachment title set", func() bool {
		s, err := cs.st.GetChatSession(context.Background(), attChat.ID)
		return err == nil && s.Title == "crash-report.log" && s.TitleSource == store.ChatTitleSourcePrompt
	})

	// 6. Issue-linked chats stay locked to their issue title.
	proj, repos := newTaskProject(t, cs.st)
	tkChat := cs.createChat(t, map[string]any{
		"worker_id":  "w1",
		"agent":      "claude",
		"project_id": proj.ID,
		"repo_id":    repos[0].ID,
		"new_task":   map[string]any{"title": "Issue title", "repo_ids": []string{repos[0].ID}},
	})
	if tkChat.Title != "Issue title" || tkChat.TitleSource != store.ChatTitleSourceUser {
		t.Fatalf("issue chat = %q (%q)", tkChat.Title, tkChat.TitleSource)
	}
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: tkChat.ID, Kind: protocol.EventTitle, Text: "Agent title on issue",
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: tkChat.ID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	waitFor(t, 3*time.Second, "issue chat turn ended", func() bool {
		s, err := cs.st.GetChatSession(context.Background(), tkChat.ID)
		return err == nil && s.Status == protocol.ChatStatusDone
	})
	if after, _ := cs.st.GetChatSession(context.Background(), tkChat.ID); after.Title != "Issue title" {
		t.Fatalf("agent EventTitle overwrote issue title: %q", after.Title)
	}
}

func TestAgentChatDetachMarksDormantAndPrunesEmpty(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	fw := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)

	// 1. Unused blank chat (status ready, zero turns) is pruned on detach instead of polluting history.
	empty := cs.createChat(t, map[string]any{"worker_id": "w1", "agent": "claude"})
	if empty.Status != protocol.ChatStatusReady {
		t.Fatalf("empty chat status = %q, want ready", empty.Status)
	}
	if act, ok := cs.h.sessionActivity("chat:" + empty.ID); !ok || act.State != protocol.ActivityDone || act.Label != "Ready" {
		t.Fatalf("fresh chat activity = %+v (ok=%v), want ActivityDone Ready", act, ok)
	}
	b.send(msgChatClose, chatCloseRequest{SessionID: empty.ID})
	waitFor(t, 3*time.Second, "unused blank chat pruned", func() bool {
		_, err := cs.st.GetChatSession(context.Background(), empty.ID)
		return err != nil
	})

	// 2. A chat with history detaches to dormant (out of Work Pipeline, stays in history and revives on next send).
	used := cs.createChat(t, map[string]any{"worker_id": "w1", "agent": "claude", "fleet_tools": true})
	if used.Title != "New session" || used.TitleSource != store.ChatTitleSourceDefault {
		t.Fatalf("blank orchestrator chat = %q (%q), want New session (default)", used.Title, used.TitleSource)
	}
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: used.ID, Content: "Investigate flaky test"})
	fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: used.ID, Kind: protocol.EventTurnEnd, StopReason: protocol.StopEndTurn,
	})
	waitFor(t, 3*time.Second, "used chat titled and done", func() bool {
		s, err := cs.st.GetChatSession(context.Background(), used.ID)
		return err == nil && s.Status == protocol.ChatStatusDone && s.Title == "Investigate flaky test"
	})
	b.send(msgChatClose, chatCloseRequest{SessionID: used.ID})
	fw.expect(protocol.MsgAgentChatClose, 3*time.Second)
	waitFor(t, 3*time.Second, "used chat detached to dormant", func() bool {
		s, err := cs.st.GetChatSession(context.Background(), used.ID)
		return err == nil && s.Status == protocol.ChatStatusDormant
	})
	if protocol.ChatStatusDormant.Idle() {
		t.Fatal("dormant chat must not be treated as auto-deliverable idle")
	}
	// The closed engine's last words (Manager.closeSession: a cancelled turn's end, then
	// idle) arrive after the detach and must not bring the chat back to the Work Pipeline.
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: used.ID, Kind: protocol.EventTurnEnd, StopReason: protocol.StopCanceled,
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: used.ID, Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle, Text: "closed by hub",
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: used.ID, Kind: protocol.EventNotice, Text: "marker",
	})
	waitFor(t, 3*time.Second, "closing engine's events persisted", func() bool {
		evs, err := cs.st.ListChatEventsBefore(context.Background(), used.ID, 0, 1)
		return err == nil && len(evs) == 1 && evs[0].Kind == protocol.EventNotice && strings.Contains(evs[0].JSON, "marker")
	})
	if s, err := cs.st.GetChatSession(context.Background(), used.ID); err != nil || s.Status != protocol.ChatStatusDormant {
		t.Fatalf("after the closed engine's events: status %q (err %v), want dormant", s.Status, err)
	}

	// Sending a new prompt revives the dormant chat.
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: used.ID, Content: "Continue from earlier"})
	fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	waitFor(t, 3*time.Second, "dormant chat revived", func() bool {
		s, err := cs.st.GetChatSession(context.Background(), used.ID)
		return err == nil && s.Status == protocol.ChatStatusWorking
	})
}
