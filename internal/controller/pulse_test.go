package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPulseDebounceBatchingAndNoRoutinePulse(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 120 * time.Millisecond
	cs.h.pulseNow = func() time.Time { return time.Date(2026, 11, 25, 14, 32, 0, 0, time.Local) }
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64
	finishTurn := func(chatID, turn string) {
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}

	// Create autopilot project + repo + idle orchestrator chat.
	// expand_scope on: followups reach the Orchestrator in the pulse instead of being filed.
	expand := true
	if err := cs.st.CreateProject(ctx, store.Project{Name: "billing", Autopilot: true, Autonomy: store.AutonomyPolicy{ExpandScope: &expand}}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: "https://example.com/api.git"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repo := repos[0]

	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var cmdr store.ChatSession
	_ = json.Unmarshal(raw, &cmdr)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdr.ID, Content: "watch billing"})
	p0, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	finishTurn(cmdr.ID, p0.TurnID)

	// Routine progress: creating a ready repo-bound issue, moving to running, lease renewal,
	// and posting a comment must NEVER trigger a pulse.
	tk1, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "T1", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk1.ID, RepoID: repo.ID})
	tk2, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "T2", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk2.ID, RepoID: repo.ID})
	tk3, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "T3", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk3.ID, RepoID: repo.ID})
	// Extra ready issue so board does not go idle during the 3 transitions.
	tkKeepBusy, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "T4", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tkKeepBusy.ID, RepoID: repo.ID})

	// Claim (running), renew lease, comment -> routine progress.
	_, _, _ = cs.st.ClaimIssue(ctx, tk1.ID, "w1", "task-1", time.Now().UTC(), 10*time.Minute)
	_, _ = cs.st.RenewLeases(ctx, "w1", []string{tk1.ID}, time.Now().UTC(), 10*time.Minute)
	_, _ = cs.st.CreateIssueComment(ctx, store.IssueComment{IssueID: tk1.ID, Author: "worker", Body: "still working", CreatedAt: time.Now().UTC()})

	if extra := w.drain(protocol.MsgAgentChatPrompt, 300*time.Millisecond); len(extra) != 0 {
		t.Fatalf("routine progress unexpectedly triggered %d orchestrator prompt(s)", len(extra))
	}

	// Fire 3 actionable transitions within the 120ms debounce window -> must produce ONE pulse.
	tk1.Status = store.IssueStatusReview
	_, _ = cs.st.UpdateIssue(ctx, tk1)
	cs.h.pulseIssueTransition(ctx, tk1, nil, &protocol.RunDigest{Followups: []string{"clean up v1"}}, "")

	tk2.Status = store.IssueStatusFailed
	_, _ = cs.st.UpdateIssue(ctx, tk2)
	cs.h.pulseIssueTransition(ctx, tk2, nil, &protocol.RunDigest{Failure: &protocol.DigestFailure{Category: protocol.ErrKindVerify}}, "")

	tk3.Status = store.IssueStatusAwaitingDecision
	_, _ = cs.st.UpdateIssue(ctx, tk3)
	cs.h.pulseIssueTransition(ctx, tk3, nil, nil, "question")

	env := expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdr.ID
	})
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
	if !strings.HasPrefix(prompt.Text, "[SYRE PULSE | autopilot on | 14:32]\n") {
		t.Fatalf("unexpected pulse header:\n%s", prompt.Text)
	}
	for _, want := range []string{
		tk1.SID + " → review; 1 followup",
		tk2.SID + " → failed (verify)",
		tk3.SID + " → awaiting decision (question)",
	} {
		if !strings.Contains(prompt.Text, want) {
			t.Fatalf("batched pulse missing %q:\n%s", want, prompt.Text)
		}
	}
	if tok := protocol.EstimateTokens(prompt.Text); tok > protocol.PulseMaxTokens {
		t.Fatalf("pulse exceeded %d tokens: got %d\n%s", protocol.PulseMaxTokens, tok, prompt.Text)
	}
	finishTurn(cmdr.ID, prompt.TurnID)

	// Cursor dedupe: no second pulse for the same 3 transitions.
	if extra := w.drain(protocol.MsgAgentChatPrompt, 350*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected 1 batched pulse, got %d extra prompt(s)", len(extra))
	}
}

func TestPulseDeliveryIdleVsBusyAndScoping(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64
	finishTurn := func(chatID, turn string) {
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}

	// Two projects: projA and projB (autopilot off so we test explicit project scoping).
	_ = cs.st.CreateProject(ctx, store.Project{Name: "projA"})
	_ = cs.st.CreateProject(ctx, store.Project{Name: "projB"})
	projs, _ := cs.st.ListProjects(ctx)
	var projA, projB store.Project
	for _, p := range projs {
		if p.Name == "projA" {
			projA = p
		} else if p.Name == "projB" {
			projB = p
		}
	}

	// Orchestrator A (busy!) owns tkA in projA; Orchestrator B (idle!) is the designated orchestrator.
	cmdrA := cs.createChat(t, map[string]any{"title": "cmdrA", "fleet_tools": true})
	cmdrB := cs.createChat(t, map[string]any{"title": "cmdrB", "fleet_tools": true})
	if err := cs.st.SetSettings(ctx, map[string]string{orchestratorChatSetting: cmdrB.ID}); err != nil {
		t.Fatal(err)
	}

	// Create tkA and seed a task for it owned by cmdrA, plus a task in projB owned by cmdrB.
	tkA, _ := cs.st.CreateIssue(ctx, store.Issue{ProjectID: projA.ID, Kind: store.IssueKindFeature, Title: "A work", Status: store.IssueStatusReview})
	_ = cs.st.CreateTask(ctx, store.Task{ID: "t-a", SID: "ta", WorkerID: "w1", ProjectID: projA.ID, IssueID: tkA.ID, ParentChatID: cmdrA.ID, Status: protocol.TaskStatusRunning, Agent: "claude"})
	_ = cs.st.CreateTask(ctx, store.Task{ID: "t-b", SID: "tb", WorkerID: "w1", ProjectID: projB.ID, ParentChatID: cmdrB.ID, Status: protocol.TaskStatusRunning, Agent: "claude"})

	// Start a turn on cmdrA and leave it BUSY (working).
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdrA.ID, Content: "working on projA"})
	_, _ = protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdrA.ID
	}))

	// Put cmdrB in idle state after a completed turn.
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdrB.ID, Content: "init projB"})
	pb0, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdrB.ID
	}))
	finishTurn(cmdrB.ID, pb0.TurnID)

	// Trigger a review transition for tkA (owned by cmdrA via t-a.ParentChatID).
	cs.h.pulseIssueTransition(ctx, tkA, nil, nil, "")

	// Wait past debounce:
	// - cmdrA is BUSY -> must NOT receive a new turn;
	// - cmdrB is scoped to projB -> must NOT receive a pulse for projA!
	if extra := w.drain(protocol.MsgAgentChatPrompt, 250*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected no turn for busy cmdrA or unrelated cmdrB, got %d", len(extra))
	}

	// Now send next prompt to cmdrA -> pulse must be prepended to its prompt!
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdrA.ID, Content: "what next?"})
	pNext, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdrA.ID
	}))
	if !strings.HasPrefix(pNext.Text, "[SYRE PULSE |") || !strings.Contains(pNext.Text, tkA.SID+" → review") || !strings.HasSuffix(pNext.Text, "what next?") {
		t.Fatalf("expected pulse prepended to busy orchestrator's next prompt, got:\n%s", pNext.Text)
	}
	// That turn began at the user's message: the pulse that went with it is a note which
	// starts no turn.
	if user, notes := turnStarters(t, cs.st, cmdrA.ID, pNext.TurnID); user != 1 || len(notes) != 1 || notes[0].Pulse == nil || notes[0].StartsTurn {
		t.Fatalf("a pulse with a prompt: %d user message(s), notes %+v; want one user message and one pulse note that starts no turn", user, notes)
	}

	// Project-level trigger (directive expiring without specific chatID) -> idle cmdrB receives it!
	cs.h.NotifyDirectiveExpiring(ctx, "", "", "directive mini-mac.throttle expiring")
	pDir, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdrB.ID
	}))
	if !strings.HasPrefix(pDir.Text, "[SYRE PULSE |") || !strings.Contains(pDir.Text, "directive mini-mac.throttle expiring") {
		t.Fatalf("expected project-level directive pulse on cmdrB, got:\n%s", pDir.Text)
	}
	// The idle Orchestrator's turn is Syre's own: no user message, and its note begins it.
	if user, notes := turnStarters(t, cs.st, cmdrB.ID, pDir.TurnID); user != 0 || len(notes) != 1 || !notes[0].StartsTurn || !notes[0].BeginsTurn() {
		t.Fatalf("a pulse-started turn: %d user message(s), notes %+v; want no user message and one note that starts the turn", user, notes)
	}
}

// turnStarters are the user messages (counted) and Syre notes of chatID's turn turnID.
func turnStarters(t *testing.T, st store.Store, chatID, turnID string) (user int, notes []protocol.AgentChatEvent) {
	t.Helper()
	evs, err := st.ListChatEvents(context.Background(), chatID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, ce := range evs {
		if ce.TurnID != turnID {
			continue
		}
		if ce.Kind == protocol.EventUserMessage {
			user++
		}
		if ce.Kind == protocol.EventSyreNote {
			var ev protocol.AgentChatEvent
			if err := json.Unmarshal([]byte(ce.JSON), &ev, protocol.JSONOptions); err != nil {
				t.Fatalf("decode a syre_note: %v", err)
			}
			notes = append(notes, ev)
		}
	}
	return user, notes
}

func TestPulseExternalMCPResourceAndNotifications(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	mcpSrv := fleetapi.NewMCPServer(cs.svc, "test")
	cTrans, sTrans := mcp.NewInMemoryTransports()
	srvSess, err := mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srvSess.Close()

	var mu sync.Mutex
	var updatedURIs []string

	client := mcp.NewClient(&mcp.Implementation{Name: "ext-orchestrator", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			mu.Lock()
			updatedURIs = append(updatedURIs, req.Params.URI)
			mu.Unlock()
		},
	})
	sess, err := client.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Subscribe to syre://pulse and read initial snapshot.
	if err := sess.Subscribe(ctx, &mcp.SubscribeParams{URI: fleetapi.PulseResourceURI}); err != nil {
		t.Fatalf("subscribe syre://pulse: %v", err)
	}
	res0, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: fleetapi.PulseResourceURI})
	if err != nil {
		t.Fatalf("read initial pulse resource: %v", err)
	}
	if len(res0.Contents) == 0 || !strings.HasPrefix(res0.Contents[0].Text, "[SYRE PULSE |") {
		t.Fatalf("unexpected initial pulse resource: %+v", res0.Contents)
	}

	// Trigger an issue transition -> expect resource updated notification and updated `pulse` resource.
	tk, _ := cs.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "MCP pulse", Status: store.IssueStatusReview})
	cs.h.pulseIssueTransition(ctx, tk, nil, nil, "")

	waitFor(t, 3*time.Second, "external MCP pulse resource updated notification", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(updatedURIs) > 0
	})

	mu.Lock()
	gotURI := updatedURIs[0]
	mu.Unlock()
	if gotURI != fleetapi.PulseResourceURI {
		t.Fatalf("expected resource updated URI %q, got %q", fleetapi.PulseResourceURI, gotURI)
	}

	// Reading the `pulse` resource now returns the latest emitted pulse.
	res1, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: fleetapi.PulseResourceURI})
	if err != nil {
		t.Fatalf("read updated pulse resource: %v", err)
	}
	if len(res1.Contents) == 0 || !strings.Contains(res1.Contents[0].Text, tk.SID+" → review") {
		t.Fatalf("expected issue transition in pulse resource, got:\n%+v", res1.Contents)
	}
}

func TestPulseDebounceSetting(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	if got := cs.h.pulseDebounce(ctx); got != 20*time.Second {
		t.Fatalf("default pulseDebounce = %v, want 20s", got)
	}
	sec := 45
	if err := cs.srv.applySettings(ctx, SettingsUpdate{PulseDebounceSeconds: &sec}); err != nil {
		t.Fatalf("applySettings pulse_debounce_seconds: %v", err)
	}
	if got := cs.h.pulseDebounce(ctx); got != 45*time.Second {
		t.Fatalf("updated pulseDebounce = %v, want 45s", got)
	}
	if resp := cs.srv.buildSettingsResponse(ctx); resp.PulseDebounceSeconds != 45 {
		t.Fatalf("settingsResponse.PulseDebounceSeconds = %d, want 45", resp.PulseDebounceSeconds)
	}
}

func TestIssueVerifyFailTwiceProducesOneFailedPulseE2E(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh verify commands")
	}

	cs := newChatServer(t)
	cs.h.PulseDebounce = 100 * time.Millisecond
	ctx := context.Background()

	workdirRoot := t.TempDir()
	repoOrigin := filepath.Join(t.TempDir(), "app-origin")
	initTestGitRepo(t, repoOrigin, "main")

	_, stop := startIssueTestDaemon(t, cs, workdirRoot)
	defer stop()

	// Connect an external MCP orchestrator subscribed to syre://pulse to observe every pulse emitted.
	mcpSrv := fleetapi.NewMCPServer(cs.svc, "test")
	cTrans, sTrans := mcp.NewInMemoryTransports()
	srvSess, err := mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srvSess.Close()
	var mu sync.Mutex
	var pulses []string
	var sess *mcp.ClientSession
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-orchestrator", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(hctx context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			if req.Params.URI != fleetapi.PulseResourceURI {
				return
			}
			if res, err := sess.ReadResource(hctx, &mcp.ReadResourceParams{URI: fleetapi.PulseResourceURI}); err == nil && len(res.Contents) > 0 {
				mu.Lock()
				pulses = append(pulses, res.Contents[0].Text)
				mu.Unlock()
			}
		},
	})
	sess, err = client.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.Subscribe(ctx, &mcp.SubscribeParams{URI: fleetapi.PulseResourceURI}); err != nil {
		t.Fatalf("subscribe syre://pulse: %v", err)
	}

	if err := cs.st.CreateProject(ctx, store.Project{Name: "PulseVerifyE2E", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{
		ProjectIDs:    []string{proj.ID},
		Name:          "app",
		RemoteURL:     repoOrigin,
		DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repo := repos[0]

	alwaysFailCmd := "printf '%s\\n' '--- FAIL: TestAlwaysBroken (0.00s)' 'FAIL\texample.com/app\t0.01s' && exit 1"
	tkFail, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindBug,
		Title:     "Verify fails twice",
		Status:    store.IssueStatusBacklog,
		VerifyCmd: alwaysFailCmd,
		Hints:     store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tkFail.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	// Ready only once it has its repo: the daemon is already connected, and a scheduler
	// pass that saw it ready without one would raise a "needs decomposition" pulse.
	tkFail.Status = store.IssueStatusReady
	if tkFail, err = cs.st.UpdateIssue(ctx, tkFail); err != nil {
		t.Fatal(err)
	}

	cs.h.SchedulePending(ctx)

	waitFor(t, 15*time.Second, "issue reaches failed on attempt 2", func() bool {
		cur, err := cs.st.GetIssue(ctx, tkFail.ID)
		return err == nil && cur.Status == store.IssueStatusFailed && cur.Attempt == 2
	})

	// Wait for the debounced pulse to be pushed.
	waitFor(t, 5*time.Second, "failed pulse delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(pulses) >= 1
	})
	// A second pulse would follow within a few debounce windows.
	time.Sleep(3 * cs.h.PulseDebounce)

	// Only pulses naming the failure count: the board going idle afterwards may be a pulse
	// of its own.
	mu.Lock()
	var got []string
	for _, p := range pulses {
		if strings.Contains(p, "→ failed") {
			got = append(got, p)
		}
	}
	mu.Unlock()

	if len(got) != 1 {
		t.Fatalf("expected exactly 1 failure pulse after 2 verify failures, got %d:\n%v", len(got), got)
	}
	if !strings.Contains(got[0], tkFail.SID+" → failed (verify)") {
		t.Fatalf("expected failed (verify) trigger for %s, got:\n%s", tkFail.SID, got[0])
	}
	if tok := protocol.EstimateTokens(got[0]); tok > protocol.PulseMaxTokens {
		t.Fatalf("e2e pulse exceeded %d tokens: got %d\n%s", protocol.PulseMaxTokens, tok, got[0])
	}
}

func TestPulseProjectLevelRoutesOnlyToDesignatedOrchestrator(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64
	makeIdle := func(chatID string) {
		b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chatID, Content: "init"})
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
			pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
			return pr.ChatID == chatID
		}))
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: p.TurnID,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}

	if err := cs.st.CreateProject(ctx, store.Project{Name: "alpha", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]

	// Create two historical fleet_tools=1 chats and one designated orchestrator chat.
	old1 := cs.createChat(t, map[string]any{"title": "old-exec-1", "fleet_tools": true})
	old2 := cs.createChat(t, map[string]any{"title": "old-exec-2", "fleet_tools": true})
	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var designated store.ChatSession
	_ = json.Unmarshal(raw, &designated)

	// Give old2 a historical task in the same project to verify it still does not receive ProjectLevel pulses.
	_ = cs.st.CreateTask(ctx, store.Task{
		ID: "t-old", SID: "told", WorkerID: "w1", ProjectID: proj.ID,
		ParentChatID: old2.ID, Status: protocol.TaskStatusCompleted, Agent: "claude",
	})

	makeIdle(old1.ID)
	makeIdle(old2.ID)
	makeIdle(designated.ID)

	// Fire a ProjectLevel needs_decomposition pulse (issue with no repo binding).
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Unbound issue", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs.h.pulseIssueDecompositionCheck(ctx, tk)

	// Only the designated orchestrator must wake; historical fleet_tools=1 chats must not.
	env := expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == designated.ID
	})
	p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
	if !strings.Contains(p.Text, tk.SID) {
		t.Fatalf("designated orchestrator pulse missing %s:\n%s", tk.SID, p.Text)
	}
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: designated.ID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: p.TurnID,
	})
	waitFor(t, 3*time.Second, "designated turn end", func() bool {
		return mustSession(t, cs.st, designated.ID).Status == protocol.ChatStatusDone
	})

	// No prompts for old1 or old2.
	if extra := w.drain(protocol.MsgAgentChatPrompt, 250*time.Millisecond); len(extra) != 0 {
		t.Fatalf("historical fleet_tools=1 chats unexpectedly woke on ProjectLevel pulse: got %d extra prompt(s)", len(extra))
	}

	// Sending a manual prompt to old1 must NOT prepend the ProjectLevel pulse (prepareNote).
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: old1.ID, Content: "hello old1"})
	pOld1, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == old1.ID
	}))
	if strings.Contains(pOld1.Text, "[SYRE PULSE |") {
		t.Fatalf("historical chat old1 unexpectedly received ProjectLevel pulse in its note:\n%s", pOld1.Text)
	}
}

func TestPulseScopedRoutesToSpawningChatWithDesignatedFallback(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64
	finishTurn := func(chatID, turn string) {
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}
	makeIdle := func(chatID string) {
		b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chatID, Content: "init"})
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
			pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
			return pr.ChatID == chatID
		}))
		finishTurn(chatID, p.TurnID)
	}

	_ = cs.st.CreateProject(ctx, store.Project{Name: "scoped"})
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]

	historical := cs.createChat(t, map[string]any{"title": "historical", "fleet_tools": true})
	spawner := cs.createChat(t, map[string]any{"title": "spawner", "fleet_tools": true})
	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var designated store.ChatSession
	_ = json.Unmarshal(raw, &designated)

	makeIdle(historical.ID)
	makeIdle(spawner.ID)
	makeIdle(designated.ID)

	// 1. Task-scoped pulse -> routes only to spawner (ParentChatID).
	tk1, _ := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Owned task", Status: store.IssueStatusReview})
	task1 := store.Task{ID: "t-owned-1", SID: "towned1", WorkerID: "w1", ProjectID: proj.ID, IssueID: tk1.ID, ParentChatID: spawner.ID, Status: protocol.TaskStatusCompleted, Agent: "claude"}
	_ = cs.st.CreateTask(ctx, task1)
	cs.h.pulseIssueTransition(ctx, tk1, &task1, nil, "")

	p1, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == spawner.ID
	}))
	if !strings.Contains(p1.Text, tk1.SID+" → review") {
		t.Fatalf("expected %s review in spawner pulse, got:\n%s", tk1.SID, p1.Text)
	}
	finishTurn(spawner.ID, p1.TurnID)
	if extra := w.drain(protocol.MsgAgentChatPrompt, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected only spawner to wake for task-scoped pulse, got %d extra prompt(s)", len(extra))
	}

	// 2. Issue-scoped pulse (nil task arg) -> resolves ParentChatID via issue's task.
	tk2, _ := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Owned issue", Status: store.IssueStatusFailed})
	_ = cs.st.CreateTask(ctx, store.Task{ID: "t-owned-2", SID: "towned2", WorkerID: "w1", ProjectID: proj.ID, IssueID: tk2.ID, ParentChatID: spawner.ID, Status: protocol.TaskStatusFailed, Agent: "claude"})
	cs.h.pulseIssueTransition(ctx, tk2, nil, nil, "verify")

	p2, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == spawner.ID
	}))
	if !strings.Contains(p2.Text, tk2.SID+" → failed (verify)") {
		t.Fatalf("expected %s failed in spawner pulse, got:\n%s", tk2.SID, p2.Text)
	}
	finishTurn(spawner.ID, p2.TurnID)
	if extra := w.drain(protocol.MsgAgentChatPrompt, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected only spawner to wake for issue-scoped pulse, got %d extra prompt(s)", len(extra))
	}

	// 3. Unowned task/issue pulse (no ParentChatID) -> falls back only to designated orchestrator.
	tk3, _ := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Autopilot issue", Status: store.IssueStatusReview})
	task3 := store.Task{ID: "t-auto-3", SID: "tauto3", WorkerID: "w1", ProjectID: proj.ID, IssueID: tk3.ID, ParentChatID: "", Status: protocol.TaskStatusCompleted, Agent: "claude"}
	_ = cs.st.CreateTask(ctx, task3)
	cs.h.pulseIssueTransition(ctx, tk3, &task3, nil, "")

	p3, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == designated.ID
	}))
	if !strings.Contains(p3.Text, tk3.SID+" → review") {
		t.Fatalf("expected %s review in designated orchestrator pulse, got:\n%s", tk3.SID, p3.Text)
	}
	finishTurn(designated.ID, p3.TurnID)
	if extra := w.drain(protocol.MsgAgentChatPrompt, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected only designated orchestrator to wake on unowned fallback, got %d extra prompt(s)", len(extra))
	}
}

func TestPulseNeedsDecompositionDeferredWhileCreatorMidTurn(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64

	if err := cs.st.CreateProject(ctx, store.Project{Name: "defer-proj", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "app", RemoteURL: "https://example.com/app.git"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repo := repos[0]

	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var exec store.ChatSession
	_ = json.Unmarshal(raw, &exec)

	// Start a turn on the orchestrator so it is mid-turn (Status == ChatStatusWorking).
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: exec.ID, Content: "create issues"})
	p0, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == exec.ID
	}))
	if got := mustSession(t, cs.st, exec.ID).Status; got != protocol.ChatStatusWorking {
		t.Fatalf("expected orchestrator working, got %s", got)
	}

	// While mid-turn, the orchestrator creates two unbound ready issues.
	execCtx := orchestratorCtx(exec.ID)
	tkBoundLater, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Bound before turn end", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs.h.pulseIssueDecompositionCheck(execCtx, tkBoundLater)

	tkStillUnbound, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Left unbound", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs.h.pulseIssueDecompositionCheck(execCtx, tkStillUnbound)

	// Even a background scheduler scan while the creator is mid-turn must not record a pulse.
	cs.h.scanIssuesAwaitingDecomposition(ctx, map[string]store.Project{proj.ID: proj})

	evs, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no needs_decomposition pulse while creating chat is mid-turn, got %d: %+v", len(evs), evs)
	}

	// Still mid-turn, the orchestrator binds a repo to tkBoundLater -> clears its deferred check.
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tkBoundLater.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	cs.h.pulseIssueDecompositionCheck(execCtx, tkBoundLater)

	// Finish the orchestrator's turn -> deferred check flushes:
	// tkBoundLater must NOT pulse, tkStillUnbound MUST pulse once.
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: exec.ID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: p0.TurnID,
	})
	waitFor(t, 3*time.Second, "orchestrator turn end", func() bool {
		return mustSession(t, cs.st, exec.ID).Status == protocol.ChatStatusDone
	})

	pPulse, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == exec.ID
	}))
	if !strings.Contains(pPulse.Text, tkStillUnbound.SID) {
		t.Fatalf("expected deferred needs_decomposition pulse for %s after turn end, got:\n%s", tkStillUnbound.SID, pPulse.Text)
	}
	if strings.Contains(pPulse.Text, tkBoundLater.SID) {
		t.Fatalf("issue bound before turn end (%s) must not appear in needs_decomposition pulse:\n%s", tkBoundLater.SID, pPulse.Text)
	}
}

func TestManageWorkDispatchIssueBindsAndPulsesOrchestrator(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64
	finishTurn := func(chatID, turn string) {
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}

	if err := cs.st.CreateProject(ctx, store.Project{Name: "proj-tk"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: "https://example.com/api.git"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repo := repos[0]

	tk1, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Implement pulse binding", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk1.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	tk2, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindBug, Title: "Fix flaky worker", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk2.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var exec store.ChatSession
	_ = json.Unmarshal(raw, &exec)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: exec.ID, Content: "watch board"})
	p0, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == exec.ID
	}))
	finishTurn(exec.ID, p0.TurnID)

	// 1. Dispatch tk1 by SID via manage_work from the Orchestrator chat (without explicit project/repo).
	mwRes, err := cs.svc.ManageWork(orchestratorCtx(exec.ID), fleetapi.ManageWorkInput{
		Action: "dispatch",
		Items:  []fleetapi.WorkItemInput{{ID: tk1.SID, Agent: "mock", Prompt: "implement tk1"}},
	})
	if err != nil {
		t.Fatalf("ManageWork dispatch tk1: %v", err)
	}
	disp1, ok := mwRes.Results[0].(fleetapi.DispatchResult)
	if !ok {
		t.Fatalf("unexpected result type %T", mwRes.Results[0])
	}
	task1 := mustTask(t, cs.st, disp1.TaskID)
	if task1.IssueID != tk1.ID || task1.IssueTitle != tk1.Title {
		t.Fatalf("task issue binding = (%q, %q), want (%q, %q)", task1.IssueID, task1.IssueTitle, tk1.ID, tk1.Title)
	}
	if task1.ParentChatID != exec.ID {
		t.Fatalf("task ParentChatID = %q, want %q", task1.ParentChatID, exec.ID)
	}
	if task1.ProjectID != proj.ID || task1.RepoID != repo.ID {
		t.Fatalf("task project/repo = (%q, %q), want (%q, %q)", task1.ProjectID, task1.RepoID, proj.ID, repo.ID)
	}
	if got, err := cs.st.GetIssue(ctx, tk1.ID); err != nil || got.Status != store.IssueStatusRunning {
		t.Fatalf("expected %s to transition to running on dispatch, got %q (err=%v)", tk1.SID, got.Status, err)
	}

	// Complete task1 -> issue transitions to review and wakes Orchestrator with ONE pulse.
	code0 := 0
	w.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{
		TaskID: task1.ID, Status: protocol.TaskStatusCompleted, ExitCode: &code0, Summary: "all done",
	})
	waitFor(t, 3*time.Second, "task1 completed", func() bool {
		return mustTask(t, cs.st, task1.ID).Status == protocol.TaskStatusCompleted
	})
	// The hub moves the issue on just after it stores the task's status.
	waitFor(t, 3*time.Second, tk1.SID+" in review on completion", func() bool {
		got, err := cs.st.GetIssue(ctx, tk1.ID)
		return err == nil && got.Status == store.IssueStatusReview
	})

	p1, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == exec.ID
	}))
	if !strings.HasPrefix(p1.Text, "[SYRE PULSE |") || !strings.Contains(p1.Text, tk1.SID+" → review") {
		t.Fatalf("expected [SYRE PULSE] with %s → review, got:\n%s", tk1.SID, p1.Text)
	}
	if strings.Contains(p1.Text, task1.SID+" → completed") {
		t.Fatalf("expected no duplicate task pulse when issue transition already pulsed:\n%s", p1.Text)
	}
	finishTurn(exec.ID, p1.TurnID)
	if extra := w.drain(protocol.MsgAgentChatPrompt, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected single pulse for tk1 completion, got %d extra prompt(s)", len(extra))
	}

	// 2. Dispatch tk2 and fail it -> issue transitions to failed and wakes Orchestrator.
	mwRes2, err := cs.svc.ManageWork(orchestratorCtx(exec.ID), fleetapi.ManageWorkInput{
		Action: "dispatch",
		Items:  []fleetapi.WorkItemInput{{ID: tk2.SID, Agent: "mock", Prompt: "fix tk2"}},
	})
	if err != nil {
		t.Fatalf("ManageWork dispatch tk2: %v", err)
	}
	disp2 := mwRes2.Results[0].(fleetapi.DispatchResult)
	code1 := 1
	w.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{
		TaskID: disp2.TaskID, Status: protocol.TaskStatusFailed, ExitCode: &code1, Summary: "build failed",
	})
	waitFor(t, 3*time.Second, "task2 failed", func() bool {
		return mustTask(t, cs.st, disp2.TaskID).Status == protocol.TaskStatusFailed
	})
	waitFor(t, 3*time.Second, tk2.SID+" failed", func() bool {
		got, err := cs.st.GetIssue(ctx, tk2.ID)
		return err == nil && got.Status == store.IssueStatusFailed
	})
	p2, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == exec.ID
	}))
	if !strings.HasPrefix(p2.Text, "[SYRE PULSE |") || !strings.Contains(p2.Text, tk2.SID+" → failed") {
		t.Fatalf("expected [SYRE PULSE] with %s → failed, got:\n%s", tk2.SID, p2.Text)
	}
	if strings.Contains(p2.Text, disp2.TaskSID+" → failed") {
		t.Fatalf("expected no duplicate task pulse when issue failure already pulsed:\n%s", p2.Text)
	}
	finishTurn(exec.ID, p2.TurnID)
}

func TestManageWorkDispatchAdHocPulsesOrchestrator(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64
	finishTurn := func(chatID, turn string) {
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}
	primeIdle := func(chatID string) {
		b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chatID, Content: "ready"})
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
			pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
			return pr.ChatID == chatID
		}))
		finishTurn(chatID, p.TurnID)
	}

	// Designated orchestrator + separate spawning orchestrator chat.
	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var designated store.ChatSession
	_ = json.Unmarshal(raw, &designated)
	spawner := cs.createChat(t, map[string]any{"title": "spawner", "fleet_tools": true})
	primeIdle(designated.ID)
	primeIdle(spawner.ID)

	// 1. Ad-hoc task dispatched by spawner -> ParentChatID bound to spawner.
	mwRes, err := cs.svc.ManageWork(orchestratorCtx(spawner.ID), fleetapi.ManageWorkInput{
		Action: "dispatch",
		Items:  []fleetapi.WorkItemInput{{Title: "ad-hoc build", Agent: "claude", Prompt: "run build"}},
	})
	if err != nil {
		t.Fatalf("ManageWork ad-hoc dispatch: %v", err)
	}
	disp := mwRes.Results[0].(fleetapi.DispatchResult)
	task := mustTask(t, cs.st, disp.TaskID)
	if task.IssueID != "" {
		t.Fatalf("expected empty IssueID for ad-hoc task, got %q", task.IssueID)
	}
	if task.ParentChatID != spawner.ID {
		t.Fatalf("ad-hoc task ParentChatID = %q, want %q", task.ParentChatID, spawner.ID)
	}

	// waiting_input wakes spawner (not designated).
	w.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{
		TaskID: task.ID, Status: protocol.TaskStatusWaitingInput, Summary: "need confirmation",
	})
	pWait, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == spawner.ID
	}))
	if !strings.HasPrefix(pWait.Text, "[SYRE PULSE |") || !strings.Contains(pWait.Text, task.SID+" → waiting_input") {
		t.Fatalf("expected [SYRE PULSE] waiting_input on spawner, got:\n%s", pWait.Text)
	}
	finishTurn(spawner.ID, pWait.TurnID)
	if extra := w.drain(protocol.MsgAgentChatPrompt, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected only spawner to wake on waiting_input, got %d extra prompt(s)", len(extra))
	}

	// completed wakes spawner (not designated).
	code0 := 0
	w.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{
		TaskID: task.ID, Status: protocol.TaskStatusCompleted, ExitCode: &code0, Summary: "build succeeded",
	})
	pDone, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == spawner.ID
	}))
	if !strings.HasPrefix(pDone.Text, "[SYRE PULSE |") || !strings.Contains(pDone.Text, task.SID+" → completed") {
		t.Fatalf("expected [SYRE PULSE] completed on spawner, got:\n%s", pDone.Text)
	}
	finishTurn(spawner.ID, pDone.TurnID)
	if extra := w.drain(protocol.MsgAgentChatPrompt, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected only spawner to wake on completion, got %d extra prompt(s)", len(extra))
	}

	// 2. Ad-hoc task dispatched without a ParentChatID (origin=orchestrator) -> falls back to designated Orchestrator on failure.
	execActorCtx := audit.WithActor(ctx, "orchestrator", audit.SourceOrchestrator)
	mwRes2, err := cs.svc.ManageWork(execActorCtx, fleetapi.ManageWorkInput{
		Action: "dispatch",
		Items:  []fleetapi.WorkItemInput{{Title: "orphan check", Agent: "claude", Prompt: "check logs"}},
	})
	if err != nil {
		t.Fatalf("ManageWork fallback dispatch: %v", err)
	}
	disp2 := mwRes2.Results[0].(fleetapi.DispatchResult)
	code1 := 1
	w.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{
		TaskID: disp2.TaskID, Status: protocol.TaskStatusFailed, ExitCode: &code1, Summary: "boom",
	})
	pFail, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == designated.ID
	}))
	if !strings.HasPrefix(pFail.Text, "[SYRE PULSE |") || !strings.Contains(pFail.Text, disp2.TaskSID+" → failed") {
		t.Fatalf("expected [SYRE PULSE] failed on designated orchestrator, got:\n%s", pFail.Text)
	}
	finishTurn(designated.ID, pFail.TurnID)
}

// After a hub restart the external MCP orchestrators' first pulse carries only the
// triggers recorded since, not the old ones already sent.
func TestPulseCursorRestoredAfterRestart(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	add := func(sid string) {
		t.Helper()
		meta, _ := json.Marshal(pulseTriggerMeta{Kind: protocol.PulseTriggerReview, IssueSID: sid, Summary: sid + " moved"}, protocol.JSONOptions)
		if _, err := cs.st.AppendFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindPulse, Action: string(protocol.PulseTriggerReview),
			Summary: sid, MetaJSON: string(meta)}); err != nil {
			t.Fatal(err)
		}
	}
	add("iold00001")
	cs.h.restorePulseCursor(ctx)
	cs.h.deliverPulses(ctx)
	cs.h.pulse.mu.Lock()
	latest := cs.h.pulse.latest
	cs.h.pulse.mu.Unlock()
	if latest != "" {
		t.Fatalf("a restart replayed old triggers:\n%s", latest)
	}
	add("inew00001")
	cs.h.deliverPulses(ctx)
	cs.h.pulse.mu.Lock()
	latest = cs.h.pulse.latest
	cs.h.pulse.mu.Unlock()
	if !strings.Contains(latest, "inew00001") || strings.Contains(latest, "iold00001") {
		t.Fatalf("the pulse after the restart:\n%s", latest)
	}
}

// A pulse whose turn could not be sent is not lost: the chat's notes cursor stays, and
// the pulse goes with its next prompt.
func TestPulseNotSentStaysForTheNextTurn(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 50 * time.Millisecond
	ctx := context.Background()
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)

	cmdr := cs.createChat(t, map[string]any{"title": "cmdr", "fleet_tools": true})
	if err := cs.st.SetSettings(ctx, map[string]string{orchestratorChatSetting: cmdr.ID}); err != nil {
		t.Fatal(err)
	}
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdr.ID, Content: "init"})
	p0, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdr.ID
	}))
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: cmdr.ID, Seq: 1, Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: p0.TurnID})
	waitFor(t, 3*time.Second, "turn end", func() bool { return mustSession(t, cs.st, cmdr.ID).Status == protocol.ChatStatusDone })
	before := mustSession(t, cs.st, cmdr.ID).NotesCursor

	// The chat is moving machines: the pulse's turn is refused.
	endSwitch, _ := cs.h.sessionMoves.BeginSwitch(cmdr.ID)
	cs.h.NotifyDirectiveExpiring(ctx, "", "", "directive mini-mac.throttle expiring")
	waitFor(t, 5*time.Second, "the pulse's turn refused", func() bool {
		evs, _ := cs.st.ListChatEvents(ctx, cmdr.ID, 0, 100)
		for _, e := range evs {
			if e.Kind == protocol.EventError && strings.Contains(e.JSON, "moving to another machine") {
				return true
			}
		}
		return false
	})
	if extra := w.drain(protocol.MsgAgentChatPrompt, 100*time.Millisecond); len(extra) != 0 {
		t.Fatalf("a turn went out to a switching chat: %d", len(extra))
	}
	if got := mustSession(t, cs.st, cmdr.ID).NotesCursor; got != before {
		t.Fatalf("notes cursor moved past an unsent pulse: %d -> %d", before, got)
	}
	endSwitch()

	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdr.ID, Content: "what next?"})
	pNext, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdr.ID
	}))
	if !strings.Contains(pNext.Text, "directive mini-mac.throttle expiring") || !strings.HasSuffix(pNext.Text, "what next?") {
		t.Fatalf("the unsent pulse did not go with the next prompt:\n%s", pNext.Text)
	}
	if mustSession(t, cs.st, cmdr.ID).NotesCursor <= before {
		t.Fatal("the notes cursor did not move once the pulse was told")
	}
}

// A burst of more pulse triggers than one read takes is read whole, oldest first, from
// the cursor: none of the oldest are skipped.
func TestPulseTriggersAfterPagesForward(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	var ids []int64
	for i := range 2*pulseTriggerPage + 7 {
		id, err := th.st.AppendFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindPulse, Action: string(protocol.PulseTriggerReview), Summary: strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	got := th.h.pulseTriggersAfter(ctx, ids[0])
	if len(got) != len(ids)-1 {
		t.Fatalf("read %d triggers after the cursor, want %d", len(got), len(ids)-1)
	}
	for i, e := range got {
		if e.ID != ids[i+1] {
			t.Fatalf("trigger %d is %d, want %d (oldest first)", i, e.ID, ids[i+1])
		}
	}
}

// A pulse-initiated turn records a structured EventSyreNote (with Pulse populated) in
// the chat transcript instead of a fake EventUserMessage, and never overwrites an
// untitled chat's title with the pulse header.
func TestPulseEmitsSyreNoteWithStructuredPulseNotUserMessage(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 60 * time.Millisecond
	cs.h.pulseNow = func() time.Time { return time.Date(2026, 12, 10, 18, 48, 0, 0, time.Local) }
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "bocabox-1", claudeAccount("claude", true))
	var seq atomic.Int64
	finishTurn := func(chatID, turn string) {
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}

	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var cmdr store.ChatSession
	_ = json.Unmarshal(raw, &cmdr)
	initialTitle := cmdr.Title

	code := 0
	w.send(protocol.MsgExecEvent, protocol.ExecEventPayload{
		ExecID: "x-b1-12345678", OriginChatID: cmdr.ID, Command: "make test",
		Status: protocol.ExecStatusCompleted, ExitCode: &code, DurationMS: 65_000,
	})

	env := expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdr.ID
	})
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
	if !strings.HasPrefix(prompt.Text, "[SYRE PULSE | autopilot off | 18:48]\n") || !strings.Contains(prompt.Text, "exec finished: x-b1-12345678") {
		t.Fatalf("unexpected pulse prompt:\n%s", prompt.Text)
	}
	finishTurn(cmdr.ID, prompt.TurnID)

	evs, err := cs.st.ListChatEvents(ctx, cmdr.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var pulseNote *protocol.AgentChatEvent
	for _, ce := range evs {
		if ce.TurnID != prompt.TurnID {
			continue
		}
		if ce.Kind == protocol.EventUserMessage {
			t.Fatalf("pulse turn emitted EventUserMessage instead of EventSyreNote: %s", ce.JSON)
		}
		if ce.Kind == protocol.EventSyreNote {
			var ev protocol.AgentChatEvent
			if err := json.Unmarshal([]byte(ce.JSON), &ev, protocol.JSONOptions); err != nil {
				t.Fatalf("unmarshal syre_note: %v", err)
			}
			pulseNote = &ev
		}
	}
	if pulseNote == nil {
		t.Fatal("expected an EventSyreNote for the pulse turn, got none")
	}
	if pulseNote.Pulse == nil {
		t.Fatalf("expected structured Pulse on EventSyreNote, got nil (text=%q)", pulseNote.Text)
	}
	if !pulseNote.StartsTurn {
		t.Fatal("the note of a pulse-started turn does not say it starts the turn")
	}
	if pulseNote.Pulse.AutopilotState != protocol.PulseAutopilotOff || pulseNote.Pulse.Time != "18:48" || pulseNote.Pulse.FleetUp != 1 || pulseNote.Pulse.FleetTotal != 1 {
		t.Fatalf("unexpected structured Pulse header: %+v", pulseNote.Pulse)
	}
	if len(pulseNote.Pulse.Triggers) != 1 || pulseNote.Pulse.Triggers[0].Kind != protocol.PulseTriggerExecFinished {
		t.Fatalf("unexpected Pulse triggers: %+v", pulseNote.Pulse.Triggers)
	}
	if got := mustSession(t, cs.st, cmdr.ID).Title; got != initialTitle {
		t.Fatalf("pulse overwrote chat title: %q -> %q", initialTitle, got)
	}
}

// External MCP/CLI fleet_exec runs have an empty OriginChatID: their exec_checkin and
// exec_finished pulses reach external MCP subscribers (syre://pulse) and the fleet
// timeline, but must never wake an unrelated designated UI Orchestrator chat or be
// prepended to its next user prompt. Commands started by an internal chat still wake it.
func TestExternalFleetExecPulseDoesNotWakeDesignatedOrchestrator(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 60 * time.Millisecond
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w1", "bocabox-1", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	var seq atomic.Int64
	finishTurn := func(chatID, turn string) {
		w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turn,
		})
		waitFor(t, 3*time.Second, "turn end", func() bool {
			return mustSession(t, cs.st, chatID).Status == protocol.ChatStatusDone
		})
	}

	// Prime an idle designated Orchestrator chat.
	_, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
	var cmdr store.ChatSession
	_ = json.Unmarshal(raw, &cmdr)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdr.ID, Content: "fix linux logo"})
	p0, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	finishTurn(cmdr.ID, p0.TurnID)

	// External MCP caller runs a background command (OriginChatID == "").
	w.send(protocol.MsgExecCheckin, protocol.ExecEventPayload{
		ExecID: "x-ext-11111111", OriginChatID: "", Command: "sleep 330",
		Status: protocol.ExecStatusRunning, DurationMS: 300_000, IdleSeconds: 299, OutputTail: "loading\n",
	})
	code0 := 0
	w.send(protocol.MsgExecEvent, protocol.ExecEventPayload{
		ExecID: "x-ext-11111111", OriginChatID: "", Command: "sleep 330",
		Status: protocol.ExecStatusCompleted, ExitCode: &code0, DurationMS: 330_000,
	})

	// Wait for external MCP snapshot to record the pulse triggers.
	waitFor(t, 3*time.Second, "external exec pulse recorded in LatestPulse", func() bool {
		latest, err := cs.h.LatestPulse(ctx)
		return err == nil && strings.Contains(latest, "x-ext-11111111") && strings.Contains(latest, "exec finished")
	})

	// The designated UI Orchestrator must NOT be woken.
	if extra := w.drain(protocol.MsgAgentChatPrompt, 250*time.Millisecond); len(extra) != 0 {
		t.Fatalf("external fleet_exec unexpectedly woke designated orchestrator with %d prompt(s)", len(extra))
	}

	// Sending a subsequent user prompt to the designated Orchestrator must NOT prepend
	// the unrelated external exec pulses.
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: cmdr.ID, Content: "looks good"})
	pUser, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdr.ID
	}))
	if strings.Contains(pUser.Text, "x-ext-11111111") || strings.Contains(pUser.Text, "[SYRE PULSE |") {
		t.Fatalf("unrelated external exec pulse leaked into next user prompt:\n%s", pUser.Text)
	}
	finishTurn(cmdr.ID, pUser.TurnID)

	// By contrast, a fleet_exec started BY this chat (OriginChatID == cmdr.ID) DOES wake it.
	w.send(protocol.MsgExecEvent, protocol.ExecEventPayload{
		ExecID: "x-own-22222222", OriginChatID: cmdr.ID, Command: "go test ./...",
		Status: protocol.ExecStatusCompleted, ExitCode: &code0, DurationMS: 60_000,
	})
	pOwn, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return p.ChatID == cmdr.ID
	}))
	if !strings.Contains(pOwn.Text, "x-own-22222222") {
		t.Fatalf("expected own exec_finished pulse to wake origin chat, got:\n%s", pOwn.Text)
	}
	finishTurn(cmdr.ID, pOwn.TurnID)
}
