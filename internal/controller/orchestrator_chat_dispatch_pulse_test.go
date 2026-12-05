package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// chatDispatchRig is an Orchestrator chat on a worker whose claude account runs
// dispatched work as structured agent chats (task Mode "chat"), the path the Orchestrator
// takes for every agent that supports chat.
type chatDispatchRig struct {
	cs      *chatServer
	w       *fakeWorker
	orch    store.ChatSession
	seq     atomic.Int64
	project store.Project
	repo    store.Repo
}

func newChatDispatchRig(t *testing.T) *chatDispatchRig {
	t.Helper()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	info := testWorkerInfo("w-cd", "box")
	info.Agents = []string{"claude", "mock"}
	info.ChatAgents = []string{"claude"}
	w := cs.connectWorker(t, info, nil, "w-cd")
	w.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{claudeAccount("claude", true)}})
	waitFor(t, 3*time.Second, "accounts stored", func() bool {
		recs, _ := cs.st.ListAgentAccounts(ctx, "w-cd")
		return len(recs) == 1
	})
	r := &chatDispatchRig{cs: cs, w: w}

	if err := cs.st.CreateProject(ctx, store.Project{Name: "proj-cd"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	r.project = projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{r.project.ID}, Name: "api", RemoteURL: "https://example.com/api.git", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, r.project.ID)
	r.repo = repos[0]

	// The Orchestrator chat that dispatches, idle so a pulse starts a turn in it.
	b := cs.dialBrowser(t)
	r.orch = cs.createChat(t, map[string]any{"title": "orchestrator", "fleet_tools": true})
	b.send(protocol.MsgChatSend, chatSendRequest{SessionID: r.orch.ID, Content: "ready"})
	p := r.expectPrompt(t, r.orch.ID)
	r.endTurn(t, r.orch.ID, p.TurnID, "")
	return r
}

func (r *chatDispatchRig) expectPrompt(t *testing.T, chatID string) protocol.AgentChatPrompt {
	t.Helper()
	p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](expectWhere(t, r.w, protocol.MsgAgentChatPrompt, 3*time.Second, func(env protocol.Envelope) bool {
		pr, _ := protocol.DecodePayload[protocol.AgentChatPrompt](env)
		return pr.ChatID == chatID
	}))
	return p
}

func (r *chatDispatchRig) expectOpen(t *testing.T, chatID string) protocol.AgentChatOpen {
	t.Helper()
	o, _ := protocol.DecodePayload[protocol.AgentChatOpen](expectWhere(t, r.w, protocol.MsgAgentChatOpen, 3*time.Second, func(env protocol.Envelope) bool {
		op, _ := protocol.DecodePayload[protocol.AgentChatOpen](env)
		return op.ChatID == chatID
	}))
	return o
}

// endTurn reports an assistant message (when text is set) and a turn_end that carries no
// text, as agents do.
func (r *chatDispatchRig) endTurn(t *testing.T, chatID, turnID, text string) {
	t.Helper()
	mark := lastChatTransition(t, r.cs.st, chatID)
	if text != "" {
		r.w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
			ChatID: chatID, Seq: r.seq.Add(1), Kind: protocol.EventMessage, TurnID: turnID, MessageID: "m-" + turnID, Text: text,
		})
	}
	r.w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatID, Seq: r.seq.Add(1), Kind: protocol.EventTurnEnd, StopReason: "end_turn", TurnID: turnID,
	})
	// A pulse can start the orchestrator's next turn right after this one ends: wait on the
	// recorded transition, not the (passing) status.
	waitChatTransition(t, r.cs.st, chatID, mark, protocol.ChatStatusDone)
}

func (r *chatDispatchRig) dispatch(t *testing.T, item WorkItemInput) DispatchResult {
	t.Helper()
	res, err := r.cs.svc.ManageWork(orchestratorCtx(r.orch.ID), ManageWorkInput{Action: "dispatch", Items: []WorkItemInput{item}})
	if err != nil {
		t.Fatalf("ManageWork dispatch: %v", err)
	}
	disp, ok := res.Results[0].(DispatchResult)
	if !ok {
		t.Fatalf("unexpected result type %T", res.Results[0])
	}
	if disp.ChatID == "" {
		t.Fatalf("expected a structured agent chat dispatch, got %+v", disp)
	}
	if got := mustTask(t, r.cs.st, disp.TaskID); got.Mode != "chat" || got.ParentChatID != r.orch.ID {
		t.Fatalf("task mode/parent = (%q, %q), want (chat, %q)", got.Mode, got.ParentChatID, r.orch.ID)
	}
	return disp
}

// An ad-hoc chat-mode dispatch for a project repo starts in a worktree of that repo, and
// when its turn ends the task records the agent's reply, an attempt and its timeline, and
// the Orchestrator that dispatched it is woken with a pulse.
func TestOrchestratorChatDispatchAdHocRepoWorktreeSummaryAttemptAndPulse(t *testing.T) {
	t.Parallel()
	r := newChatDispatchRig(t)
	ctx := context.Background()

	disp := r.dispatch(t, WorkItemInput{Project: r.project.SID, Repo: r.repo.SID, Title: "fix the build", Agent: "claude", Prompt: "fix the build"})
	open := r.expectOpen(t, disp.ChatID)
	if open.TicketSID != "" {
		t.Fatalf("ad-hoc chat must not open as a ticket chat, got ticket_sid %q", open.TicketSID)
	}
	if len(open.Bindings) != 1 || open.Bindings[0].RepoName != "api" || open.Bindings[0].BaseBranch != "main" ||
		open.Bindings[0].TargetBranch != "syre/"+disp.TaskSID || open.Bindings[0].RemoteURL != r.repo.RemoteURL {
		t.Fatalf("open bindings = %+v, want one binding of api on syre/%s from main", open.Bindings, disp.TaskSID)
	}

	p := r.expectPrompt(t, disp.ChatID)
	r.endTurn(t, disp.ChatID, p.TurnID, "Fixed the build: the import path was wrong.")

	// The hub syncs the task from the chat's turn end just after it stores the chat.
	waitFor(t, 3*time.Second, "task completed", func() bool {
		return mustTask(t, r.cs.st, disp.TaskID).Status == protocol.TaskStatusCompleted
	})
	task := mustTask(t, r.cs.st, disp.TaskID)
	if task.Summary != "Fixed the build: the import path was wrong." {
		t.Fatalf("task summary = %q, want the agent's reply", task.Summary)
	}

	pulse := r.expectPrompt(t, r.orch.ID)
	if !strings.HasPrefix(pulse.Text, "[SYRE PULSE |") || !strings.Contains(pulse.Text, disp.TaskSID+" → completed") {
		t.Fatalf("expected a [SYRE PULSE] with %s → completed on the Orchestrator, got:\n%s", disp.TaskSID, pulse.Text)
	}
	r.endTurn(t, r.orch.ID, pulse.TurnID, "")

	hist, err := r.cs.svc.AttemptHistory(ctx, disp.TaskSID)
	if err != nil {
		t.Fatalf("AttemptHistory: %v", err)
	}
	if len(hist.Attempts) != 1 || hist.Attempts[0].Status != store.AttemptCompleted || hist.Attempts[0].WorkerID != "w-cd" ||
		hist.Attempts[0].Agent != "claude" || hist.Attempts[0].ChatID != disp.ChatID {
		t.Fatalf("attempts = %+v, want one completed claude attempt on w-cd in chat %s", hist.Attempts, disp.ChatID)
	}

	ev, err := r.cs.svc.Inspect(ctx, InspectRequest{Kind: "events", Target: disp.TaskSID})
	if err != nil {
		t.Fatalf("inspect events: %v", err)
	}
	var evs RecentEventsResult
	if err := json.Unmarshal([]byte(ev.Text), &evs); err != nil {
		t.Fatalf("decode events %q: %v", ev.Text, err)
	}
	var sawEnd bool
	for _, e := range evs.Events {
		if e.Task == disp.TaskID && strings.Contains(e.Summary, "→ completed") {
			sawEnd = true
		}
	}
	if !sawEnd {
		t.Fatalf("inspect events for %s has no completed transition: %+v", disp.TaskSID, evs.Events)
	}
}

// A chat-mode dispatch for a ticket moves the ticket to running at dispatch and to
// review when the turn ends, with one ticket pulse and no duplicate task pulse.
func TestOrchestratorChatDispatchTicketRunsAndReviewsWithOnePulse(t *testing.T) {
	t.Parallel()
	r := newChatDispatchRig(t)
	ctx := context.Background()

	tk, err := r.cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: r.project.ID, Kind: store.TicketKindFeature, Title: "Add the widget", Status: store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: r.repo.ID}); err != nil {
		t.Fatal(err)
	}

	disp := r.dispatch(t, WorkItemInput{ID: tk.SID, Agent: "claude", Prompt: "add the widget"})
	if got, _ := r.cs.st.GetTicket(ctx, tk.ID); got.Status != store.TicketStatusRunning {
		t.Fatalf("ticket status after dispatch = %q, want running", got.Status)
	}
	open := r.expectOpen(t, disp.ChatID)
	if open.TicketSID != tk.SID || len(open.Bindings) != 1 {
		t.Fatalf("ticket chat open = ticket %q bindings %+v, want %s with its one binding", open.TicketSID, open.Bindings, tk.SID)
	}
	p := r.expectPrompt(t, disp.ChatID)
	r.endTurn(t, disp.ChatID, p.TurnID, "Added the widget.")

	waitFor(t, 3*time.Second, "ticket review", func() bool {
		got, _ := r.cs.st.GetTicket(ctx, tk.ID)
		return got.Status == store.TicketStatusReview
	})
	pulse := r.expectPrompt(t, r.orch.ID)
	if !strings.Contains(pulse.Text, tk.SID+" → review") {
		t.Fatalf("expected a pulse with %s → review, got:\n%s", tk.SID, pulse.Text)
	}
	if strings.Contains(pulse.Text, disp.TaskSID+" → completed") {
		t.Fatalf("expected no duplicate task pulse after the ticket pulsed:\n%s", pulse.Text)
	}
	r.endTurn(t, r.orch.ID, pulse.TurnID, "")
	if extra := r.w.drain(protocol.MsgAgentChatPrompt, 300*time.Millisecond); len(extra) != 0 {
		t.Fatalf("expected a single pulse, got %d more prompt(s)", len(extra))
	}
}

// A task whose parent chat is its own session (an Autopilot run) leaves pulsing to its
// ticket: the task transition itself raises nothing.
func TestPulseTaskTransitionSkipsOwnSessionRuns(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	now := time.Now().UTC()
	chat := store.ChatSession{
		ID: "c-own", SID: "cown01", Title: "run", Backend: store.ChatBackendAgent, WorkerID: "w-x", Agent: "claude",
		TaskID: "t-own", Status: protocol.ChatStatusDone, CreatedAt: now, UpdatedAt: now,
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	pulses := func() int {
		evs, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Limit: 500})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range evs {
			if e.Kind == store.EventKindPulse {
				n++
			}
		}
		return n
	}
	before := pulses()
	cs.h.pulseTaskTransition(ctx, store.Task{
		ID: "t-own", SID: "town01", Mode: "chat", Origin: protocol.TaskOriginOrchestrator,
		ParentChatID: chat.ID, Status: protocol.TaskStatusCompleted,
	})
	cs.h.pulseTaskTransition(ctx, store.Task{
		ID: "t-direct", SID: "tdir01", Origin: protocol.TaskOriginDirect, ParentChatID: "c-other", Status: protocol.TaskStatusCompleted,
	})
	if after := pulses(); after != before {
		t.Fatalf("pending pulse triggers %d → %d, want no new trigger for own-session or direct runs", before, after)
	}
}

// manage_work create/update refuses repo (tickets bind repos through repos) instead of
// leaving the ticket unbound.
func TestManageWorkTicketRejectsRepoField(t *testing.T) {
	t.Parallel()
	r := newChatServer(t)
	ctx := context.Background()
	if err := r.st.CreateProject(ctx, store.Project{Name: "proj-rf"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := r.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	for _, action := range []string{"create", "update"} {
		_, err := r.svc.ManageWork(orchestratorCtx(""), ManageWorkInput{Action: action, Items: []WorkItemInput{{
			ID: "ticket-none", Project: proj.SID, Title: "x", Repo: "api",
		}}})
		if err == nil || !errors.Is(err, store.ErrInvalidWork) || !strings.Contains(err.Error(), "repos") {
			t.Fatalf("%s with repo: err = %v, want an invalid-work error naming repos", action, err)
		}
	}
	if tks, _ := r.st.ListTickets(ctx, store.TicketFilter{ProjectID: proj.ID}); len(tks) != 0 {
		t.Fatalf("expected no ticket created, got %d", len(tks))
	}
}
