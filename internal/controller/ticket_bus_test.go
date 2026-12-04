package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestTicketBusEndToEndAndUpstreamPropagation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "syre.db")
	st, err := sqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	cfg := config.DefaultControllerConfig()
	cfg.DBPath = dbPath
	cfg.NoAuth = true
	cfg.EnableMCPHTTP = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	defer srv.Close()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Connect an external agent over Streamable HTTP to /mcp/tickets.
	client := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp/tickets",
		HTTPClient: &http.Client{
			Transport: headerRoundTripper{
				base:    http.DefaultTransport,
				headers: map[string]string{"X-Syre-Actor": "agent/claude-ext"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp/tickets: %v", err)
	}
	defer func() { _ = session.Close() }()

	// 1. Create an epic and two dependent tickets via ticket_create.
	epicRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "ticket_create",
		Arguments: map[string]any{
			"tickets": []map[string]any{
				{"title": "Auth overhaul", "slug": "auth-overhaul", "kind": "epic", "priority": "P1"},
			},
		},
	})
	if err != nil || epicRes.IsError {
		t.Fatalf("create epic: err=%v res=%+v", err, epicRes)
	}
	epics, err := st.ListTickets(ctx, store.TicketFilter{Kind: store.TicketKindEpic})
	if err != nil || len(epics) != 1 {
		t.Fatalf("expected 1 epic, got %d (%v)", len(epics), err)
	}
	epicRef := store.TicketRef(epics[0])

	t1Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "ticket_create",
		Arguments: map[string]any{
			"tickets": []map[string]any{
				{
					"title":      "Design token schema",
					"slug":       "token-schema",
					"kind":       "feature",
					"priority":   "P0",
					"parent":     epicRef,
					"acceptance": []string{"Schema documented", "Tests pass"},
				},
			},
		},
	})
	if err != nil || t1Res.IsError {
		t.Fatalf("create t1: err=%v res=%+v", err, t1Res)
	}
	allTks, _ := st.ListTickets(ctx, store.TicketFilter{Kind: store.TicketKindFeature})
	if len(allTks) != 1 {
		t.Fatalf("expected 1 feature ticket, got %d", len(allTks))
	}
	t1Ref := store.TicketRef(allTks[0])

	t2Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "ticket_create",
		Arguments: map[string]any{
			"tickets": []map[string]any{
				{
					"title":      "Implement token verifier",
					"slug":       "token-verifier",
					"kind":       "feature",
					"priority":   "P1",
					"parent":     epicRef,
					"blocked_by": []string{t1Ref},
				},
			},
		},
	})
	if err != nil || t2Res.IsError {
		t.Fatalf("create t2: err=%v res=%+v", err, t2Res)
	}
	allTks, _ = st.ListTickets(ctx, store.TicketFilter{Kind: store.TicketKindFeature})
	var t2 store.Ticket
	for _, tk := range allTks {
		if tk.Slug == "token-verifier" {
			t2 = tk
		}
	}
	t2Ref := store.TicketRef(t2)

	// 2. ticket_next inside epic claims t1 (t2 is blocked).
	nextRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ticket_next",
		Arguments: map[string]any{"within": epicRef},
	})
	if err != nil || nextRes.IsError {
		t.Fatalf("ticket_next: err=%v res=%+v", err, nextRes)
	}
	nextText := nextRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(nextText, t1Ref) || !strings.Contains(nextText, "claimed:") {
		t.Fatalf("expected ticket_next to claim %s, got:\n%s", t1Ref, nextText)
	}

	// 3. Another external agent attempting to claim t1 gets claim_lost.
	if _, err := srv.Hub().TicketClaim(ctx, TicketCaller{Actor: "agent/other", SessionID: "other-sess"}, t1Ref); err == nil {
		t.Fatal("expected claim_lost for second agent")
	} else if te := asTicketError(err); te.Code != ErrCodeClaimLost {
		t.Fatalf("expected code %s, got %+v", ErrCodeClaimLost, te)
	}

	// 4. Post a decision comment and check an acceptance item.
	decRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "ticket_comment",
		Arguments: map[string]any{
			"id":   t1Ref,
			"type": "decision",
			"body": "Use Ed25519 signed tokens with 15m TTL",
		},
	})
	if err != nil || decRes.IsError {
		t.Fatalf("ticket_comment decision: err=%v res=%+v", err, decRes)
	}

	chkRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "ticket_check",
		Arguments: map[string]any{
			"id":    t1Ref,
			"items": []map[string]any{{"index": 0, "done": true}},
		},
	})
	if err != nil || chkRes.IsError {
		t.Fatalf("ticket_check: err=%v res=%+v", err, chkRes)
	}

	// 5. Closing without summary fails with resolution_required.
	noSumRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ticket_transition",
		Arguments: map[string]any{"id": t1Ref, "status": "done"},
	})
	if err != nil || !noSumRes.IsError {
		t.Fatalf("expected resolution_required error, got err=%v res=%+v", err, noSumRes)
	}

	// 6. Close t1 with summary; dependent t2 should now inherit t1's resolution + pinned decision.
	doneRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "ticket_transition",
		Arguments: map[string]any{
			"id":      t1Ref,
			"status":  "done",
			"summary": "Added token schema in internal/auth/token.go",
		},
	})
	if err != nil || doneRes.IsError {
		t.Fatalf("ticket_transition done: err=%v res=%+v", err, doneRes)
	}

	getT2Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ticket_get",
		Arguments: map[string]any{"id": t2Ref},
	})
	if err != nil || getT2Res.IsError {
		t.Fatalf("ticket_get t2: err=%v res=%+v", err, getT2Res)
	}
	t2Text := getT2Res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(t2Text, "upstream blocker context") ||
		!strings.Contains(t2Text, "Added token schema in internal/auth/token.go") ||
		!strings.Contains(t2Text, "Use Ed25519 signed tokens with 15m TTL") {
		t.Fatalf("expected upstream resolution and pinned decision in t2 digest, got:\n%s", t2Text)
	}

	// 7. Ephemeral signal sub-channel: send on epic, read, and promote into durable decision.
	sigSendRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "signal_send",
		Arguments: map[string]any{
			"scope": epicRef,
			"kind":  signals.KindFileClaim,
			"body":  "touching internal/auth/verify.go",
		},
	})
	if err != nil || sigSendRes.IsError {
		t.Fatalf("signal_send: err=%v res=%+v", err, sigSendRes)
	}

	sigReadRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "signal_read",
		Arguments: map[string]any{"scope": epicRef, "since_seq": 0},
	})
	if err != nil || sigReadRes.IsError {
		t.Fatalf("signal_read: err=%v res=%+v", err, sigReadRes)
	}
	if !strings.Contains(sigReadRes.Content[0].(*mcp.TextContent).Text, "touching internal/auth/verify.go") {
		t.Fatalf("expected signal in signal_read output, got: %s", sigReadRes.Content[0].(*mcp.TextContent).Text)
	}

	promRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "signal_promote",
		Arguments: map[string]any{"seq": 1, "type": "decision"},
	})
	if err != nil || promRes.IsError {
		t.Fatalf("signal_promote: err=%v res=%+v", err, promRes)
	}

	// 8. ticket_ask routes into unified Needs-You question queue.
	askRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "ticket_ask",
		Arguments: map[string]any{
			"id":       t2Ref,
			"question": "Should expired tokens return 401 or 403?",
			"options":  []string{"401 Unauthorized", "403 Forbidden"},
		},
	})
	if err != nil || askRes.IsError {
		t.Fatalf("ticket_ask: err=%v res=%+v", err, askRes)
	}
	inboxRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ticket_inbox",
		Arguments: map[string]any{},
	})
	if err != nil || inboxRes.IsError {
		t.Fatalf("ticket_inbox: err=%v res=%+v", err, inboxRes)
	}
	if !strings.Contains(inboxRes.Content[0].(*mcp.TextContent).Text, "Should expired tokens return 401 or 403?") {
		t.Fatalf("expected question in ticket_inbox, got: %s", inboxRes.Content[0].(*mcp.TextContent).Text)
	}

	// 9. Verify append-only ticket_events audit trail on t1.
	evs, err := st.ListTicketEvents(ctx, allTks[0].ID, 0, 50)
	if err != nil {
		t.Fatalf("ListTicketEvents: %v", err)
	}
	if len(evs) < 4 {
		t.Fatalf("expected at least 4 audit events on t1 (created/claimed/commented/checked/transitioned), got %d", len(evs))
	}
}

func TestAutopilotAssigneeGuardAndExternalLeaseExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	repo := store.Repo{
		ID:         "repo-demo-1",
		ProjectIDs: []string{store.DefaultProjectID},
		Name:       "demo",
		RemoteURL:  "https://example.com/demo.git",
	}
	if err := st.CreateRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.Ticket{
		ProjectID: store.DefaultProjectID,
		Kind:      store.TicketKindFeature,
		Title:     "Manual external work",
		Status:    store.TicketStatusReady,
		Assignee:  "agent/claude-local",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	// Autopilot must NOT pick up a ticket assigned to a non-syre actor.
	disp, err := st.ListDispatchableTickets(ctx, store.DefaultProjectID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(disp) != 0 {
		t.Fatalf("expected 0 dispatchable tickets for Autopilot, got %d", len(disp))
	}

	// External agent claims it, then its lease expires -> requeued to ready + audit event written.
	now := time.Now().UTC()
	claimed, ok, err := st.ClaimTicketExternal(ctx, tk.ID, "agent/claude-local", "sess-1", false, now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimTicketExternal: ok=%v err=%v", ok, err)
	}
	if claimed.Lease == nil || claimed.Lease.HolderType != store.LeaseHolderExternal {
		t.Fatalf("expected external lease, got %+v", claimed.Lease)
	}

	expired, err := st.ExpireLeases(ctx, now.Add(2*time.Minute))
	if err != nil || len(expired) != 1 {
		t.Fatalf("ExpireLeases: len=%d err=%v", len(expired), err)
	}
	if expired[0].Ticket.Status != store.TicketStatusReady || expired[0].HolderType != store.LeaseHolderExternal {
		t.Fatalf("unexpected expired lease record: %+v", expired[0])
	}
	evs, err := st.ListTicketEvents(ctx, tk.ID, 0, 10)
	if err != nil || len(evs) != 1 || evs[0].Kind != store.TicketEventLeaseExpired {
		t.Fatalf("expected lease_expired event, got %+v (err=%v)", evs, err)
	}
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h headerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	return h.base.RoundTrip(clone)
}

func TestQuestionSideConversationGetsReadOnlyMCP(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))

	qChat := store.ChatSession{
		ID:         "chat-q-1",
		SID:        "ch-q1000",
		Backend:    store.ChatBackendAgent,
		WorkerID:   "w1",
		Agent:      "claude",
		QuestionID: "q-123",
		ProjectID:  store.DefaultProjectID,
	}
	if err := cs.st.CreateChatSession(ctx, qChat); err != nil {
		t.Fatal(err)
	}
	open, err := cs.h.buildChatOpen(ctx, qChat)
	if err != nil {
		t.Fatalf("buildChatOpen: %v", err)
	}
	if len(open.MCPServers) != 1 || open.MCPServers[0].Name != "syre" || !open.MCPServers[0].Relay {
		t.Fatalf("expected relayed syre MCP server on question chat, got %+v", open.MCPServers)
	}
	tok := strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")
	sess, err := connectChatMCP(t, w.mcpURL(open.MCPServers[0]), tok)
	if err != nil {
		t.Fatalf("connectChatMCP: %v", err)
	}
	defer sess.Close()
	listed, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := map[string]bool{}
	for _, tl := range listed.Tools {
		names[tl.Name] = true
	}
	for _, want := range []string{"ticket_get", "ticket_search", "ticket_tree", "signal_read"} {
		if !names[want] {
			t.Fatalf("question chat missing read-only tool %q; got %v", want, names)
		}
	}
	for _, forbid := range []string{"ask_user", "ticket_create", "ticket_claim", "signal_send"} {
		if names[forbid] {
			t.Fatalf("question chat must not expose %q; got %v", forbid, names)
		}
	}
}

func TestPTYTaskRelayedMCP(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))

	mcpSrv, ok := cs.h.ensureTaskMCPServer("w1", "task-pty-1")
	if !ok || !mcpSrv.Relay || mcpSrv.Name != "syre" {
		t.Fatalf("ensureTaskMCPServer failed: ok=%v srv=%+v", ok, mcpSrv)
	}
	tok := strings.TrimPrefix(mcpSrv.Headers["Authorization"], "Bearer ")
	sess, err := connectChatMCP(t, w.mcpURL(mcpSrv), tok)
	if err != nil {
		t.Fatalf("connect relayed PTY task MCP: %v", err)
	}
	defer sess.Close()
	listed, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := map[string]bool{}
	for _, tl := range listed.Tools {
		names[tl.Name] = true
	}
	for _, want := range []string{"ticket_next", "ticket_get", "ticket_search", "signal_send", "signal_read"} {
		if !names[want] {
			t.Fatalf("PTY task MCP missing %q; got %v", want, names)
		}
	}
}
