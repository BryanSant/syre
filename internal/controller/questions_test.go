package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// --- validation -------------------------------------------------------------------------

func TestValidateAskRejectsUnderSpecifiedQuestions(t *testing.T) {
	t.Parallel()
	good := askUserInput{
		Question: "Accept the shortened exit criteria on SYR-2Q0CH?", Context: "SYR-2Q0CH 'Questions and steering'", WhyNow: "Closing waits on it",
		Options:   []askOption{{Label: "Yes", Consequence: "Closes today", Recommended: true}, {Label: "No", Consequence: "Stays open"}},
		Rationale: "e2e covers it",
	}
	if err := validateAsk(normalizeAskInput(good)); err != nil {
		t.Fatalf("good question rejected: %v", err)
	}
	cases := []struct {
		name    string
		mutate  func(*askUserInput)
		missing []string
		says    string
	}{
		{"the user's example", func(in *askUserInput) {
			*in = askUserInput{Question: "Accept the shortened exit criteria on JK-ABC12?", Options: []askOption{{Label: "Yes (recommended)"}, {Label: "No keep the strict exit criteria"}}}
		}, []string{"context", "why_now", "consequence", "rationale"}, `why you recommend "Yes"`},
		{"no context", func(in *askUserInput) { in.Context = " " }, []string{"context"}, "issue/PR/files with their titles"},
		{"no why_now", func(in *askUserInput) { in.WhyNow = "" }, []string{"why_now"}, "what is blocked"},
		{"missing consequence", func(in *askUserInput) { in.Options[1].Consequence = "" }, []string{"consequence"}, `option 2 ("No")`},
		{"recommendation without rationale", func(in *askUserInput) { in.Rationale = "" }, []string{"rationale"}, `why you recommend "Yes"`},
		{"two recommended", func(in *askUserInput) { in.Options[1].Recommended = true }, []string{"recommended"}, "at most one option"},
		{"one option", func(in *askUserInput) { in.Options = in.Options[:1] }, []string{"options"}, "at least two"},
	}
	for _, c := range cases {
		in := good
		in.Options = append([]askOption(nil), good.Options...)
		c.mutate(&in)
		err := validateAsk(normalizeAskInput(in))
		if err == nil {
			t.Fatalf("%s: accepted", c.name)
		}
		if strings.Join(err.missing, ",") != strings.Join(c.missing, ",") || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "call ask_user again") {
			t.Errorf("%s: missing %v, error:\n%s", c.name, err.missing, err.Error())
		}
	}
	// "(recommended)" decorations become the flag.
	n := normalizeAskInput(askUserInput{Options: []askOption{{Label: "A"}, {Label: "B (recommended)"}}})
	if n.Options[0].Recommended || !n.Options[1].Recommended || n.Options[1].Label != "B" {
		t.Fatalf("normalize: %+v", n.Options)
	}
	// Free-form questions need no options.
	if err := validateAsk(normalizeAskInput(askUserInput{Question: "Which port?", Context: "Dev server", WhyNow: "Can't start it"})); err != nil {
		t.Fatalf("free-form rejected: %v", err)
	}
}

func TestParseDraft(t *testing.T) {
	t.Parallel()
	q := store.Question{AllowText: true, Options: []store.QuestionOption{{ID: "option_1", Label: "Yes"}, {ID: "option_2", Label: "No, keep the strict exit criteria"}}}
	for in, want := range map[string]store.QuestionDraft{
		"It covers the flow.\nDRAFT ANSWER: Yes":                            {OptionID: "option_1", Label: "Yes"},
		"Because.\n**DRAFT ANSWER:** \"No, keep the strict exit criteria\"": {OptionID: "option_2", Label: "No, keep the strict exit criteria"},
		"x\nDRAFT ANSWER: option 2":                                         {OptionID: "option_2", Label: "No, keep the strict exit criteria"},
		"x\nDRAFT ANSWER: Yes (recommended)":                                {OptionID: "option_1", Label: "Yes"},
		"x\nDRAFT ANSWER: Yes — but do the phone run next week":             {OptionID: "option_1", Label: "Yes", Text: "but do the phone run next week"},
		"x\nDRAFT ANSWER: Schedule the phone run for Friday, then close":    {Text: "Schedule the phone run for Friday, then close"},
	} {
		display, d := parseDraft(in, q)
		if d == nil || *d != want || strings.Contains(display, "DRAFT ANSWER") {
			t.Errorf("parseDraft(%q) = %q, %+v; want %+v", in, display, d, want)
		}
	}
	// The longest label the draft starts with wins, whatever the options' order.
	keep := store.Question{Options: []store.QuestionOption{{ID: "option_1", Label: "Keep"}, {ID: "option_2", Label: "Keep strict"}}}
	if _, d := parseDraft("x\nDRAFT ANSWER: Keep strict, it is safer", keep); d == nil || d.OptionID != "option_2" || d.Text != "it is safer" {
		t.Errorf("parseDraft(Keep strict) = %+v", d)
	}
	if _, d := parseDraft("No draft here.", q); d != nil {
		t.Errorf("unexpected draft %+v", d)
	}
}

// --- queue ------------------------------------------------------------------------------

func TestQuestionQueueOrderAndDedupe(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	orch := store.ChatSession{Title: "Orchestrator", Backend: store.ChatBackendAgent, FleetTools: true, Agent: "claude"}
	worker := store.ChatSession{Title: "Fix e2e", Backend: store.ChatBackendAgent, Agent: "codex"}
	for _, c := range []*store.ChatSession{&orch, &worker} {
		if err := cs.st.CreateChatSession(ctx, *c); err != nil {
			t.Fatal(err)
		}
		all, _ := cs.st.ListChatSessions(ctx, 10)
		for _, x := range all {
			if x.Title == c.Title {
				*c = x
			}
		}
	}
	mk := func(chat store.ChatSession, prompt string, age time.Duration, kind string) store.Question {
		q, _, err := cs.h.createOrReuseQuestion(ctx, chat, store.Question{
			ChatID: chat.ID, Kind: kind, Source: store.QuestionSourceAskUser, Prompt: prompt,
			Options: []store.QuestionOption{{ID: "option_1", Label: "Yes"}, {ID: "option_2", Label: "No"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		q.BlockedSince = time.Now().Add(-age)
		_ = cs.st.UpdateQuestion(ctx, q)
		return q
	}
	old := mk(worker, "Old worker question?", 30*time.Minute, store.QuestionKindQuestion)
	young := mk(worker, "Young worker question?", time.Minute, store.QuestionKindQuestion)
	fromOrch := mk(orch, "Orchestrator question?", 2*time.Minute, store.QuestionKindQuestion)
	perm := mk(worker, "Allow rm?", 10*time.Second, store.QuestionKindPermission)

	// Re-asking the same question (any spacing/case) maps to the same card.
	again, reused, err := cs.h.createOrReuseQuestion(ctx, worker, store.Question{
		ChatID: worker.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser, Prompt: "  young WORKER question? ",
		Options: []store.QuestionOption{{ID: "option_1", Label: "yes"}, {ID: "option_2", Label: "no"}},
	})
	if err != nil || !reused || again.ID != young.ID || again.AskCount != 2 {
		t.Fatalf("re-ask: reused=%v id=%s (want %s) count=%d err=%v", reused, again.SID, young.SID, again.AskCount, err)
	}

	if _, err := cs.h.snoozeQuestion(ctx, old.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	views, err := cs.h.questionQueue(ctx, false, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range views {
		got = append(got, v.Prompt)
	}
	// Orchestrator first (1 derived block), then by wait age (young 1m before perm 10s);
	// snoozed last.
	want := []string{fromOrch.Prompt, young.Prompt, perm.Prompt, old.Prompt}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("queue order:\n got %v\nwant %v", got, want)
	}
	if len(views[0].Blocks) <= len(views[2].Blocks) || !views[0].Orchestrator || views[0].GroupLabel != "Orchestrator" {
		t.Fatalf("views: %+v", views[0])
	}

	// The REST queue answers the same, and sids work in paths.
	code, raw := cs.api(t, http.MethodGet, "/api/questions", nil)
	if code != 200 || !strings.Contains(string(raw), fromOrch.SID) {
		t.Fatalf("GET /api/questions: %d %s", code, raw)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/questions/"+young.SID, nil); code != 200 {
		t.Fatalf("GET by sid: %d", code)
	}
	// Survives a "restart": a fresh hub on the same store sees the same queue.
	h2 := NewHub(cs.st, nil)
	defer h2.Close()
	if v2, _ := h2.questionQueue(ctx, false, ""); len(v2) != 4 {
		t.Fatalf("after restart: %d questions", len(v2))
	}
}

// --- references -------------------------------------------------------------------------

func TestDetectRefsAndEnrichWithFakeKa(t *testing.T) {
	t.Parallel()
	refs := detectRefs("Accept the shortened exit criteria on JK-ABC12? See PR #123, internal/controller/questions.go:42 and t7qk3m.", "cw47xk")
	var kinds []string
	for _, r := range refs {
		kinds = append(kinds, r.Kind+":"+r.Ref)
	}
	want := "issue:JK-ABC12 pr:#123 task:t7qk3m chat:cw47xk file:internal/controller/questions.go"
	if strings.Join(kinds, " ") != want {
		t.Fatalf("refs = %v", kinds)
	}

	cs := newChatServer(t)
	ctx := context.Background()
	chat := store.ChatSession{Title: "c", Backend: store.ChatBackendAgent}
	_ = cs.st.CreateChatSession(ctx, chat)
	all, _ := cs.st.ListChatSessions(ctx, 1)
	chat = all[0]

	// A fake ka CLI on disk (the real resolution path), counting its calls.
	calls := filepath.Join(t.TempDir(), "calls")
	if runtime.GOOS != "windows" {
		ka := filepath.Join(t.TempDir(), "ka")
		script := "#!/bin/sh\necho \"$@\" >> " + calls + "\n" +
			`if [ "$2" = "JK-ABC12" ]; then printf '%s\n' '{"id":"JK-ABC12","title":"Exit criteria for the beta","status":"in_progress","body":"\n## Problem\n\nThe beta exits when 3 users finish onboarding.\n"}'; else exit 1; fi` + "\n"
		if err := os.WriteFile(ka, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cs.h.KaPath = ka
	} else {
		cs.h.kaShowFn = func(_ context.Context, id string) ([]byte, error) {
			if id != "JK-ABC12" {
				return nil, errors.New("not found")
			}
			return []byte(`{"id":"JK-ABC12","title":"Exit criteria for the beta","status":"in_progress","body":"The beta exits when 3 users finish onboarding."}`), nil
		}
	}
	q, _, err := cs.h.createOrReuseQuestion(ctx, chat, store.Question{ChatID: chat.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Accept the shortened exit criteria on JK-ABC12?", Context: "Also mentions ZZ-00000."})
	if err != nil {
		t.Fatal(err)
	}
	if q.GroupKey != "issue:JK-ABC12" {
		t.Fatalf("group key %q", q.GroupKey)
	}
	cs.h.enrichQuestion(ctx, q.ID)
	q, _ = cs.st.GetQuestion(ctx, q.ID)
	r := q.Refs[0]
	if !r.Resolved || r.Title != "Exit criteria for the beta" || r.Status != "in_progress" || r.Excerpt != "The beta exits when 3 users finish onboarding." {
		t.Fatalf("issue card: %+v", r)
	}
	if q.Refs[1].Resolved {
		t.Fatalf("unknown issue resolved: %+v", q.Refs[1])
	}
	// Cached: a second enrichment does not run ka again.
	cs.h.enrichQuestion(ctx, q.ID)
	if runtime.GOOS != "windows" {
		b, _ := os.ReadFile(calls)
		if n := strings.Count(string(b), "JK-ABC12"); n != 1 {
			t.Fatalf("ka ran %d times for JK-ABC12 (want 1, cached)", n)
		}
	}
	v := cs.h.questionView(ctx, cs.h.newViewContext(), q, false)
	if v.GroupLabel != "JK-ABC12 Exit criteria for the beta" {
		t.Fatalf("group label %q", v.GroupLabel)
	}
}

// --- end to end with a real syred and the mock agent ---------------------------------

// mockFleet runs a real syred with the mock engine against a test hub.
func mockFleet(t *testing.T) (*chatServer, string) {
	t.Helper()
	cs := newChatServer(t)
	cs.h.kaShowFn = func(_ context.Context, id string) ([]byte, error) {
		if id == "SYR-2Q0CH" {
			return []byte(`{"id":"SYR-2Q0CH","title":"Questions and steering","status":"in_progress","body":"Clear, context-rich questions."}`), nil
		}
		return nil, errors.New("not found")
	}
	ctx, cancel := context.WithCancel(context.Background())
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID = "worker-q"
	wCfg.Name = "q-box"
	wCfg.HostGroup = "q"
	wCfg.EnableMockDriver = true
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	var acct string
	waitFor(t, 10*time.Second, "mock account", func() bool {
		views, _ := cs.h.agentAccountViews(ctx)
		for _, v := range views {
			if v.Agent == "mock" && v.ChatSupported {
				acct = v.ID
				return true
			}
		}
		return false
	})
	return cs, acct
}

// askWaiting reports whether an ask_user call in chatID waits for questionID's answer.
func (cs *chatServer) askWaiting(chatID, questionID string) bool {
	rt := cs.h.chatRT(chatID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.asks[questionElicitationID(questionID)] != nil
}

func (cs *chatServer) send(t *testing.T, chat store.ChatSession, text string) {
	t.Helper()
	if err := cs.h.sendAgentChat(audit.WithActor(context.Background(), "tester", audit.SourceWS), mustSession(t, cs.st, chat.ID), hubchat.SendRequest{SessionID: chat.ID, Content: text}); err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
}

// waitReply waits for an assistant message in the chat containing all of subs.
func (cs *chatServer) waitReply(t *testing.T, chatID string, subs ...string) string {
	t.Helper()
	var found string
	waitFor(t, 20*time.Second, "reply containing "+strings.Join(subs, " & "), func() bool {
		evs, _ := cs.st.ListChatEvents(context.Background(), chatID, 0, 5000)
		for _, e := range evs {
			if e.Kind != protocol.EventMessage {
				continue
			}
			var ev protocol.AgentChatEvent
			_ = json.Unmarshal([]byte(e.JSON), &ev)
			ok := true
			for _, s := range subs {
				ok = ok && strings.Contains(ev.Text, s)
			}
			if ok {
				found = ev.Text
				return true
			}
		}
		return false
	})
	return found
}

func (cs *chatServer) waitQuestion(t *testing.T, chatID string, what string, pred func(store.Question) bool) store.Question {
	t.Helper()
	var out store.Question
	waitFor(t, 20*time.Second, what, func() bool {
		qs, _ := cs.st.ListQuestions(context.Background(), store.QuestionFilter{ChatID: chatID})
		for _, q := range qs {
			if pred(q) {
				out = q
				return true
			}
		}
		return false
	})
	return out
}

func (cs *chatServer) postQuestion(t *testing.T, q store.Question, action string, body any) QuestionView {
	t.Helper()
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/"+action, body)
	if code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", action, q.SID, code, raw)
	}
	var v QuestionView
	_ = json.Unmarshal(raw, &v)
	return v
}

func isPending(q store.Question) bool { return q.Pending() }

func TestQuestionAnsweredInTurnAfterRejection(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat, "ASK_USER_VAGUE")
	q := cs.waitQuestion(t, chat.ID, "open question", isPending)
	if q.Rejections != 1 || q.Context == "" || q.WhyNow == "" || q.Recommendation != "option_1" || q.Rationale == "" || q.Options[1].Consequence == "" {
		t.Fatalf("question: %+v", q)
	}
	if rs, _ := cs.st.ListQuestionRejects(context.Background(), time.Now().Add(-time.Hour)); len(rs) != 1 || rs[0].Agent != "mock" || !strings.Contains(rs[0].Missing, "context") {
		t.Fatalf("rejects: %+v", rs)
	}
	// Enrichment resolves the issue asynchronously.
	q = cs.waitQuestion(t, chat.ID, "issue card", func(q store.Question) bool {
		return len(q.Refs) > 0 && q.Refs[0].Title == "Questions and steering"
	})
	if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusAwaitingDecision {
		t.Fatalf("chat status while asking: %s", s.Status)
	}
	v := cs.postQuestion(t, q, "answer", map[string]any{"option_id": "option_2"})
	if v.Status != store.QuestionAnswered {
		t.Fatalf("after answer: %+v", v.Question)
	}
	cs.waitReply(t, chat.ID, "Rejected first", `The user chose: "No, keep the strict exit criteria".`)
	q, _ = cs.st.GetQuestion(context.Background(), q.ID)
	if q.Answer.Delivery != store.DeliveryTool || q.Answer.By.Actor != store.ActorUser {
		t.Fatalf("answer: %+v", q.Answer)
	}
	// Answering again is refused.
	if code, _ := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/answer", map[string]any{"option_id": "option_1"}); code != http.StatusConflict {
		t.Fatalf("second answer: %d", code)
	}
	m, _ := cs.h.questionMetrics(context.Background(), 7)
	if m.Asked != 1 || m.Answered != 1 || m.AnsweredWithoutClarify != 1 || m.Rejected != 1 || len(m.Agents) != 1 || m.Agents[0].UnclearPct != 100 {
		t.Fatalf("metrics: %+v", m)
	}
}

func TestQuestionReaskAndAbandonedAnswerDeliveredAsNote(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})

	// The agent's tool call ends before the user answers (like an MCP client timeout).
	cs.h.AskUserTimeout = 300 * time.Millisecond
	cs.send(t, chat, "ASK_USER")
	cs.waitReply(t, chat.ID, "Ask result: The question is still open")
	q := cs.waitQuestion(t, chat.ID, "abandoned question", func(q store.Question) bool { return q.Pending() && q.Abandoned })
	waitFor(t, 5*time.Second, "chat turn idle while parked in awaiting_decision", func() bool {
		s := mustSession(t, cs.st, chat.ID)
		return cs.h.chatTurnIdle(s) && s.Status == protocol.ChatStatusAwaitingDecision
	})

	// The agent asks the same question again on a system-initiated turn: same card, now answered in-turn.
	cs.h.AskUserTimeout = 20 * time.Second
	if err := cs.h.sendAgentChat(cause.With(context.Background(), store.Cause{Actor: store.ActorSystem, Source: "test"}), mustSession(t, cs.st, chat.ID), hubchat.SendRequest{SessionID: chat.ID, Content: "ASK_USER"}); err != nil {
		t.Fatalf("system send: %v", err)
	}
	again := cs.waitQuestion(t, chat.ID, "re-ask", func(x store.Question) bool { return x.ID == q.ID && x.AskCount == 2 && !x.Abandoned })
	if !again.BlockedSince.Equal(q.BlockedSince) {
		t.Fatalf("re-ask reset blocked_since: %v vs %v", again.BlockedSince, q.BlockedSince)
	}
	// Answered in-turn only once the re-asked call waits for it.
	waitFor(t, 10*time.Second, "the re-asked call waiting", func() bool { return cs.askWaiting(chat.ID, q.ID) })
	cs.postQuestion(t, again, "answer", map[string]any{"text": "Do the phone run Friday"})
	cs.waitReply(t, chat.ID, "Ask result: The user answered: Do the phone run Friday")

	// A new question abandoned, answered later: delivered as a [Syre] note turn.
	// The turn must have ended in the hub, not just look idle in the store: a send that
	// overlaps the previous turn is not the fresh turn this part of the test is about.
	waitFor(t, 5*time.Second, "chat turn ended", func() bool {
		s := mustSession(t, cs.st, chat.ID)
		return s.Status.Idle() && cs.h.chatTurnIdle(s)
	})
	cs.h.AskUserTimeout = 300 * time.Millisecond
	cs.send(t, chat, "ASK_USER")
	q2 := cs.waitQuestion(t, chat.ID, "second abandoned question", func(x store.Question) bool { return x.ID != q.ID && x.Pending() && x.Abandoned })
	waitFor(t, 5*time.Second, "chat turn idle while parked in awaiting_decision", func() bool {
		s := mustSession(t, cs.st, chat.ID)
		return cs.h.chatTurnIdle(s) && s.Status == protocol.ChatStatusAwaitingDecision
	})
	cs.postQuestion(t, q2, "answer", map[string]any{"option_id": "option_1"})
	cs.waitReply(t, chat.ID, "[Syre] Answer to your earlier question "+q2.SID, `The user chose: "Yes".`)
	q2, _ = cs.st.GetQuestion(context.Background(), q2.ID)
	if q2.Answer.Delivery != store.DeliveryNote || q2.Answer.DeliveredAt == nil {
		t.Fatalf("note delivery: %+v", q2.Answer)
	}
}

func TestSideConversationForkThenAnswerWithSummary(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat, "ASK_USER")
	q := cs.waitQuestion(t, chat.ID, "open question", isPending)
	asker := mustSession(t, cs.st, chat.ID)

	cs.postQuestion(t, q, "ask", map[string]any{"text": "What is SYR-2Q0CH and why do you recommend Yes?"})
	q = cs.waitQuestion(t, chat.ID, "fork answered", func(x store.Question) bool {
		return x.Thread != nil && x.Thread.Status == "idle" && x.Thread.Draft != nil
	})
	if q.Thread.Answerer != store.AnswererFork || q.Thread.Draft.OptionID != "option_1" || q.Thread.WorkerID != "worker-q" || q.Thread.AccountID != acct {
		t.Fatalf("thread: %+v", q.Thread)
	}
	fork, err := cs.st.GetChatSession(context.Background(), q.Thread.ChatID)
	// The fork is read-only: the account's lowest-risk mode, plan (SYR-S5PQ5).
	if err != nil || fork.ForkOf != chat.ID || fork.QuestionID != q.ID || fork.ApprovalMode != protocol.ApprovalModePlan {
		t.Fatalf("fork chat: %+v %v", fork, err)
	}
	msgs, _ := cs.st.ListQuestionMessages(context.Background(), q.ID)
	if len(msgs) != 2 || msgs[1].Role != "answerer" || !strings.Contains(msgs[1].Text, "read-only fork of "+asker.AgentSessionID) ||
		!strings.Contains(msgs[1].Text, `the original was asked: "ASK_USER"`) || strings.Contains(msgs[1].Text, "DRAFT ANSWER") {
		t.Fatalf("thread messages: %+v", msgs)
	}
	// The hidden chat is not listed; the original is still blocked.
	if _, raw := cs.api(t, http.MethodGet, "/api/chats", nil); strings.Contains(string(raw), fork.ID) {
		t.Fatal("side-conversation chat listed")
	}
	if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusAwaitingDecision {
		t.Fatalf("original disturbed: %s", s.Status)
	}
	// A follow-up keeps the same fork.
	cs.postQuestion(t, q, "ask", map[string]any{"text": "And what if the phone run finds a bug?"})
	waitFor(t, 10*time.Second, "follow-up answered", func() bool {
		m, _ := cs.st.ListQuestionMessages(context.Background(), q.ID)
		return len(m) == 4
	})

	// Use the draft: the answer reaches the original with the fork's summary.
	cs.postQuestion(t, q, "answer", map[string]any{"option_id": q.Thread.Draft.OptionID})
	reply := cs.waitReply(t, chat.ID, `The user chose: "Yes".`, "Side conversation: The user asked what SYR-2Q0CH is")
	if !strings.Contains(reply, `chose "Yes"`) {
		t.Fatalf("summary: %s", reply)
	}
	q = cs.waitQuestion(t, chat.ID, "thread discarded", func(x store.Question) bool { return x.ID == q.ID && x.Thread != nil && x.Thread.Discarded })
	if _, err := cs.st.GetChatSession(context.Background(), fork.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("fork chat not deleted: %v", err)
	}
	if !strings.HasPrefix(q.Answer.Summary, "The user asked") || q.Answer.Preparing {
		t.Fatalf("answer: %+v", q.Answer)
	}
	m, _ := cs.h.questionMetrics(context.Background(), 7)
	if m.AnsweredWithClarify != 1 || m.Agents[0].Clarified != 1 {
		t.Fatalf("metrics: %+v", m)
	}
}

func TestSideConversationFallsBackToOrchestrator(t *testing.T) {
	t.Parallel()
	cs, _ := mockFleet(t)
	// A subscription whose agent can't fork (as for cursor or copilot): its keeper reports
	// so, as every report after it does.
	ctx := context.Background()
	const acct = "mock-nofork"
	sealed, err := cs.h.SealCredentialBundle(acct, &protocol.CredentialBundle{EnvVars: map[string]string{"SYRE_MOCK_ACCOUNT": acct, "SYRE_MOCK_FORK": "off"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.st.CreateSubscription(ctx, store.Subscription{
		ID: acct, Name: "Mock (no fork)", Provider: "mock", AuthType: protocol.SubscriptionAuthAPIKey,
		EncryptedPayload: sealed, Status: protocol.SubscriptionStatusActive, MaxConcurrentSlots: 64,
	}); err != nil {
		t.Fatal(err)
	}
	cs.h.assignKeepersSoon()
	waitFor(t, 10*time.Second, "no-fork account", func() bool {
		views, _ := cs.h.agentAccountViews(ctx)
		for _, v := range views {
			if v.ID == acct && v.ChatSupported && !v.Fork {
				return true
			}
		}
		return false
	})
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat, "please remember the deploy freeze, then ASK_USER")
	q := cs.waitQuestion(t, chat.ID, "open question", isPending)
	cs.postQuestion(t, q, "ask", map[string]any{"text": "Why now?"})
	q = cs.waitQuestion(t, chat.ID, "orchestrator answered", func(x store.Question) bool { return x.Thread != nil && x.Thread.Status == "idle" })
	if q.Thread.Answerer != store.AnswererOrchestrator || !strings.Contains(q.Thread.Note, "can't fork") {
		t.Fatalf("thread: %+v", q.Thread)
	}
	msgs, _ := cs.st.ListQuestionMessages(context.Background(), q.ID)
	if !strings.Contains(msgs[len(msgs)-1].Text, "the orchestrator, answering from a context pack") {
		t.Fatalf("answer: %+v", msgs)
	}
	// The context pack carried the asking session's transcript.
	thread := mustSession(t, cs.st, q.Thread.ChatID)
	evs, _ := cs.st.ListChatEvents(context.Background(), thread.ID, 0, 100)
	var prompt string
	for _, e := range evs {
		if e.Kind == protocol.EventUserMessage {
			var ev protocol.AgentChatEvent
			_ = json.Unmarshal([]byte(e.JSON), &ev)
			prompt = ev.Text
		}
	}
	if !strings.Contains(prompt, "Recent transcript") || !strings.Contains(prompt, "deploy freeze") || thread.ForkOf != "" {
		t.Fatalf("context pack prompt: %s", prompt)
	}
	// Cancelling the turn cancels the question and discards the side conversation.
	if err := cs.h.controlChat(audit.WithActor(context.Background(), "tester", audit.SourceWS), chatControlRequest{SessionID: chat.ID, Cancel: true}); err != nil {
		t.Fatal(err)
	}
	q = cs.waitQuestion(t, chat.ID, "cancelled", func(x store.Question) bool { return x.ID == q.ID && x.Status == store.QuestionCancelled })
	waitFor(t, 5*time.Second, "thread discarded", func() bool {
		_, err := cs.st.GetChatSession(context.Background(), thread.ID)
		return errors.Is(err, store.ErrNotFound)
	})
}

func TestDelegationReceiptAndOverride(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{"auto_delegate": []string{}, "delegation_grace_seconds": 1}); code != 200 {
		t.Fatalf("settings: %d %s", code, raw)
	}
	orch := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct, "fleet_tools": true})
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat, "ASK_USER")
	q := cs.waitQuestion(t, chat.ID, "open question", isPending)

	v := cs.postQuestion(t, q, "delegate", nil)
	if v.Status != store.QuestionDelegated || v.Delegation == nil || v.Delegation.ChatID != orch.ID {
		t.Fatalf("delegated: %+v", v.Question)
	}
	q = cs.waitQuestion(t, chat.ID, "decided", func(x store.Question) bool {
		return x.Delegation != nil && x.Delegation.State == store.DelegationDecided
	})
	if q.Status != store.QuestionDelegated || q.Delegation.OptionID != "option_1" || !strings.HasPrefix(q.Delegation.Rationale, "Mock orchestrator") || q.Delegation.DeliverAt == nil {
		t.Fatalf("receipt: %+v", q.Delegation)
	}
	// After the grace period the decision reaches the agent's pending call.
	cs.waitReply(t, chat.ID, "The orchestrator answered on the user's behalf", `"Yes"`, "Mock orchestrator")
	q = cs.waitQuestion(t, chat.ID, "delivered", func(x store.Question) bool { return x.Status == store.QuestionAnswered && x.Answer.DeliveredAt != nil })
	if q.Answer.By.Actor != store.ActorOrchestrator || q.Delegation.State != store.DelegationDelivered {
		t.Fatalf("answer: %+v delegation %+v", q.Answer, q.Delegation)
	}
	// The user overrides afterwards: a correction note.
	waitFor(t, 5*time.Second, "chat idle", func() bool { return mustSession(t, cs.st, chat.ID).Status.Idle() })
	cs.postQuestion(t, q, "answer", map[string]any{"option_id": "option_2"})
	cs.waitReply(t, chat.ID, "[Syre] Correction to your question "+q.SID, `The orchestrator had answered "Yes"`, `"No, keep the strict exit criteria"`)
	q, _ = cs.st.GetQuestion(context.Background(), q.ID)
	if q.Delegation.State != store.DelegationOverridden || !q.Answer.Correction || q.Answer.By.Actor != store.ActorUser {
		t.Fatalf("override: %+v %+v", q.Delegation, q.Answer)
	}

	// Auto-delegate rules (default off) match non-permission question categories, never permission prompts.
	if cs.h.autoDelegates(context.Background(), store.Question{Kind: store.QuestionKindQuestion, Category: "routine"}) {
		t.Fatal("auto-delegation must be off by default")
	}
	_, _ = cs.h.saveQuestionSettings(context.Background(), QuestionSettings{AutoDelegate: []string{"Routine", "Permission"}, DelegationGraceSeconds: 5})
	if !cs.h.autoDelegates(context.Background(), store.Question{Kind: store.QuestionKindQuestion, Category: "routine"}) {
		t.Fatal("rule not applied for non-permission question")
	}
	if cs.h.autoDelegates(context.Background(), store.Question{Kind: store.QuestionKindPermission, Category: "permission"}) {
		t.Fatal("autoDelegates must never apply to permission prompts")
	}
}

// New chat and /clear detach the Orchestrator chat (dormant). A question delegated to it
// then goes to the Orchestrator chat that replaced it, one it was given but had not
// decided is sent there again, and a dormant chat is never handed one. When the current
// Orchestrator chat asked the question itself, Syre starts another chat to decide it.
func TestDelegationFollowsTheCurrentOrchestratorChat(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	ctx := context.Background()
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{"auto_delegate": []string{}, "delegation_grace_seconds": 0}); code != 200 {
		t.Fatalf("settings: %d %s", code, raw)
	}
	code, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("ensure orchestrator: %d %s", code, raw)
	}
	var first store.ChatSession
	if err := json.Unmarshal(raw, &first, protocol.JSONOptions); err != nil {
		t.Fatal(err)
	}
	// The default Orchestrator chat is busy, so a delegation waits for its turn to end.
	cs.send(t, first, "SLOW_TURN")
	waitFor(t, 10*time.Second, "orchestrator working", func() bool {
		return mustSession(t, cs.st, first.ID).Status == protocol.ChatStatusWorking
	})
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat, "ASK_USER")
	q := cs.waitQuestion(t, chat.ID, "open question", isPending)
	if v := cs.postQuestion(t, q, "delegate", nil); v.Delegation == nil || v.Delegation.ChatID != first.ID || v.Delegation.SentAt != nil {
		t.Fatalf("delegated to the busy default chat: %+v", v.Delegation)
	}

	// New chat: the replacement is made and the old chat detached.
	next := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct, "fleet_tools": true})
	if err := cs.h.detachChat(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	q = cs.waitQuestion(t, chat.ID, "redirected and decided", func(x store.Question) bool {
		return x.ID == q.ID && x.Status == store.QuestionAnswered
	})
	if q.Delegation.ChatID != next.ID || q.Answer.By.Actor != store.ActorOrchestrator {
		t.Fatalf("decided by %q (want %q), answer %+v", q.Delegation.ChatID, next.ID, q.Answer)
	}
	if got, ok := cs.h.orchestratorChat(ctx); !ok || got.ID != next.ID {
		t.Fatalf("current orchestrator chat = %q, want %q", got.ID, next.ID)
	}
	cs.waitReply(t, chat.ID, "The orchestrator answered on the user's behalf")
	waitFor(t, 10*time.Second, "asker idle", func() bool { return mustSession(t, cs.st, chat.ID).Status.Idle() })

	// A later delegation goes to the current chat, never to the dormant one.
	cs.send(t, chat, "ASK_USER")
	q2 := cs.waitQuestion(t, chat.ID, "second question", func(x store.Question) bool { return x.ID != q.ID && x.Pending() })
	if v := cs.postQuestion(t, q2, "delegate", nil); v.Delegation == nil || v.Delegation.ChatID != next.ID {
		t.Fatalf("second delegation: %+v", v.Delegation)
	}
	cs.waitQuestion(t, chat.ID, "second decided", func(x store.Question) bool { return x.ID == q2.ID && x.Status == store.QuestionAnswered })

	// The current Orchestrator chat's own question goes to a chat Syre starts for it.
	waitFor(t, 10*time.Second, "orchestrator idle", func() bool { return mustSession(t, cs.st, next.ID).Status.Idle() })
	cs.send(t, next, "ASK_USER")
	own := cs.waitQuestion(t, next.ID, "orchestrator's own question", isPending)
	v := cs.postQuestion(t, own, "delegate", nil)
	if v.Delegation == nil || v.Delegation.ChatID == next.ID || v.Delegation.ChatID == first.ID {
		t.Fatalf("own question delegated to %+v", v.Delegation)
	}
	if decider := mustSession(t, cs.st, v.Delegation.ChatID); !liveOrchestratorChat(decider) {
		t.Fatalf("decider: %+v", decider)
	}
	cs.waitQuestion(t, next.ID, "own question decided", func(x store.Question) bool { return x.ID == own.ID && x.Status == store.QuestionAnswered })
	if s := mustSession(t, cs.st, first.ID); s.Status != protocol.ChatStatusDormant {
		t.Fatalf("the detached chat woke up: %s", s.Status)
	}
}

// Muse, agy and claude end an ask_user wait before their MCP clients cut the call.
func TestAskWaitHoldsAgentsToTheirToolLimits(t *testing.T) {
	t.Parallel()
	h := &Hub{}
	if got := h.askWait("muse"); got != 120*time.Second {
		t.Errorf("muse ask wait = %v, want 120s", got)
	}
	if got := h.askWait("agy"); got != 170*time.Second {
		t.Errorf("agy ask wait = %v, want 170s", got)
	}
	if got := h.askWait("claude"); got != 100*time.Second {
		t.Errorf("claude ask wait = %v, want 100s", got)
	}
	if got := h.askWait("codex"); got != h.askTimeout() {
		t.Errorf("codex ask wait = %v, want the hub's %v", got, h.askTimeout())
	}
}

func TestAskUserHardStopOnTimeoutAndCtxCancel(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	chat := store.ChatSession{Title: "agy chat", Backend: store.ChatBackendAgent, Agent: "agy"}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	all, _ := cs.st.ListChatSessions(ctx, 1)
	chat = all[0]

	in := askUserInput{
		Question: "Deploy to staging?",
		Context:  "Staging build is ready.",
		WhyNow:   "Waiting for approval to deploy.",
		Options: []askOption{
			{Label: "Yes", Consequence: "Deploys now", Recommended: true},
			{Label: "No", Consequence: "Holds deploy"},
		},
		Rationale: "All checks passed",
	}

	// 1. Timeout path (hits AskUserTimeout / agentMCPCallLimits).
	cs.h.AskUserTimeout = 25 * time.Millisecond
	text, qid, err := cs.h.askUserWait(ctx, chat.ID, in)
	if err != nil || qid != "" {
		t.Fatalf("timeout askUserWait: qid=%q err=%v", qid, err)
	}
	for _, want := range []string{"STOP your turn immediately", "Do not continue", "resume your session automatically"} {
		if !strings.Contains(text, want) {
			t.Errorf("timeout text missing %q: %s", want, text)
		}
	}
	qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []string{store.QuestionOpen}})
	if len(qs) != 1 || !qs[0].Abandoned {
		t.Fatalf("expected 1 abandoned open question, got %+v", qs)
	}

	// 2. ctx.Done() path (client disconnects / cancels tool call).
	cs.h.AskUserTimeout = 10 * time.Second
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// Cancel once the call waits for its answer (its question is the only one waited on).
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			rt := cs.h.chatRT(chat.ID)
			rt.mu.Lock()
			n := len(rt.asks)
			rt.mu.Unlock()
			if n > 0 {
				break
			}
		}
		cancel()
	}()
	in2 := in
	in2.Question = "Run database migration?"
	text2, qid2, err := cs.h.askUserWait(cctx, chat.ID, in2)
	if err != nil || qid2 != "" {
		t.Fatalf("ctx cancel askUserWait: qid=%q err=%v", qid2, err)
	}
	for _, want := range []string{"STOP your turn immediately", "Do not continue", "resume your session automatically"} {
		if !strings.Contains(text2, want) {
			t.Errorf("ctx cancel text missing %q: %s", want, text2)
		}
	}
}

// An ask_user call ended through its channel (the user stopped the turn) returns at once:
// it does not wait for a second answer that never comes.
func TestAskUserCancelledReturnsAtOnce(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	chat := store.ChatSession{ID: "chat-ask-cancel", Title: "chat", Backend: store.ChatBackendAgent, Agent: "claude"}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	cs.h.AskUserTimeout = time.Minute
	done := make(chan string, 1)
	go func() {
		text, _, _ := cs.h.askUserWait(ctx, chat.ID, askUserInput{
			Question: "Deploy to staging?", Context: "Staging build is ready.", WhyNow: "Waiting for approval to deploy.",
			Options:   []askOption{{Label: "Yes", Consequence: "Deploys now", Recommended: true}, {Label: "No", Consequence: "Holds deploy"}},
			Rationale: "All checks passed",
		})
		done <- text
	}()
	waitFor(t, 3*time.Second, "the call waits", func() bool {
		rt := cs.h.chatRT(chat.ID)
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return len(rt.asks) == 1
	})
	start := time.Now()
	cs.h.resolveAsks(chat.ID, "the user stopped the turn", true)
	select {
	case text := <-done:
		if !strings.Contains(text, "the user stopped the turn") {
			t.Fatalf("result %q", text)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("the cancelled call took %s to return", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled call did not return")
	}
}

func TestAutoExpireStaleQuestionsOnIssueSettlement(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	chat := cs.createChat(t, map[string]any{"title": "issue settlement test"})

	tk1, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: store.DefaultProjectID, Title: "First issue", Status: store.IssueStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	tk2, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: store.DefaultProjectID, Title: "Second issue", Status: store.IssueStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Abandoned ask_user referencing tk1 via prompt SID (without pre-populated refs_json).
	qAbandoned, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Should I proceed on " + tk1.SID + "?", AllowText: true, Abandoned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Active (non-abandoned) ask_user referencing tk1: must NOT auto-expire.
	qActive, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Active call for " + tk1.SID + "?", AllowText: true, Abandoned: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Prose question referencing BOTH tk1 (via refs_json) and tk2 (via prompt SID).
	qMulti, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceProse,
		Prompt: "Continue with " + strings.ToUpper(tk2.SID) + "?", AllowText: true,
		Refs: []store.QuestionRef{{Kind: "issue", Ref: tk1.SID}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Moving tk1 to review settles qAbandoned, but NOT qActive and NOT qMulti (tk2 still running).
	code, raw := cs.api(t, http.MethodPatch, "/api/issues/"+tk1.ID, map[string]any{"status": store.IssueStatusReview})
	if code != http.StatusOK {
		t.Fatalf("patch tk1: %d %s", code, raw)
	}
	if got, _ := cs.st.GetQuestion(ctx, qAbandoned.ID); got.Status != store.QuestionExpired {
		t.Fatalf("qAbandoned status = %q, want expired", got.Status)
	}
	if got, _ := cs.st.GetQuestion(ctx, qActive.ID); got.Status != store.QuestionOpen {
		t.Fatalf("qActive status = %q, want open", got.Status)
	}
	if got, _ := cs.st.GetQuestion(ctx, qMulti.ID); got.Status != store.QuestionOpen {
		t.Fatalf("qMulti status = %q, want open while tk2 is running", got.Status)
	}

	// Moving tk2 to canceled settles all referenced issues of qMulti -> expires qMulti.
	code, raw = cs.api(t, http.MethodPatch, "/api/issues/"+tk2.ID, map[string]any{"status": store.IssueStatusCanceled})
	if code != http.StatusOK {
		t.Fatalf("patch tk2: %d %s", code, raw)
	}
	if got, _ := cs.st.GetQuestion(ctx, qMulti.ID); got.Status != store.QuestionExpired {
		t.Fatalf("qMulti status = %q, want expired after tk2 canceled", got.Status)
	}
	if got, _ := cs.st.GetQuestion(ctx, qActive.ID); got.Status != store.QuestionOpen {
		t.Fatalf("qActive status = %q, want open", got.Status)
	}
}

// fileActivity counts each tool call once, from whichever of its events names the file
// (a call's first event may not carry its paths yet).
func TestFileActivityCountsEachCallOnce(t *testing.T) {
	t.Parallel()
	calls := []*protocol.AgentToolCall{
		{ID: "1", Kind: protocol.ToolEdit},
		{ID: "1", Kind: protocol.ToolEdit, Paths: []string{"/repo/internal/a.go"}},
		{ID: "1", Kind: protocol.ToolEdit, Paths: []string{"/repo/internal/a.go"}},
		{ID: "2", Kind: protocol.ToolRead, Paths: []string{"/repo/internal/a.go"}},
		{ID: "3", Kind: protocol.ToolRead, Paths: []string{"/repo/internal/b.go"}},
	}
	if got := fileActivity(calls, "internal/a.go:12"); got != "Edited 1×, read 1× in this session" {
		t.Fatalf("fileActivity = %q", got)
	}
	if got := fileActivity(calls, "c.go"); got != "" {
		t.Fatalf("fileActivity(untouched) = %q", got)
	}
}
