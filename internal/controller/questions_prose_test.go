package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestDetectProseQuestion(t *testing.T) {
	t.Parallel()

	longCompletion := strings.Repeat("All tests pass and the refactor is complete across every package. ", 5)

	cases := []struct {
		name        string
		text        string
		wantMatch   bool
		wantRule    string
		wantPrompt  string
		wantContext string // substring expected in Context ("" means Context must be empty)
	}{
		{
			name:       "simple trailing question",
			text:       "Want me to go ahead?",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Want me to go ahead?",
		},
		{
			name:        "question followed by reasoning in same paragraph",
			text:        "Should I continue? I think it is the correct thing to do.",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Should I continue?",
			wantContext: "I think it is the correct thing to do.",
		},
		{
			name:       "inline code holding '?' and '.' does not shift the prompt",
			text:       "I ran `rg 'TODO?' main.go`. Should I delete the stale `cfg.v1` keys? They are unused.",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Should I delete the stale `cfg.v1` keys?",
		},
		{
			name:        "question followed by reasoning in next paragraph",
			text:        "Should I continue?\n\nI think it is the correct thing to do.",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Should I continue?",
			wantContext: "I think it is the correct thing to do.",
		},
		{
			name:        "question followed by numbered option list",
			text:        "Which approach do you prefer?\n\n1. Option A — keep the old format\n2. Option B — migrate all rows",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Which approach do you prefer?",
			wantContext: "2. Option B",
		},
		{
			name:        "question followed by list and trailing recommendation",
			text:        "Which approach do you prefer?\n\n- Option A: fast\n- Option B: thorough\n\nI recommend Option A.",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Which approach do you prefer?",
			wantContext: "I recommend Option A.",
		},
		{
			name:       "bold markdown question",
			text:       "I prepared the patch.\n\n**Should I commit and push?**",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Should I commit and push?",
		},
		{
			name:        "question followed by parenthetical aside",
			text:        "Want me to push? (I can also open a PR.)",
			wantMatch:   true,
			wantRule:    proseRuleQuestionMark,
			wantPrompt:  "Want me to push?",
			wantContext: "open a PR",
		},
		{
			name:       "whole parenthetical question at end",
			text:       "(Should I also update the docs?)",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "(Should I also update the docs?)",
		},
		{
			name:       "handoff without question mark: let me know",
			text:       "I found two ways to fix this. Let me know how you'd like to proceed.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Let me know how you'd like to proceed.",
		},
		{
			name:       "handoff without question mark: please confirm",
			text:       "The migration drops the legacy index. Please confirm before I run it.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Please confirm before I run it.",
		},
		{
			name:       "handoff without question mark: waiting for approval",
			text:       "Everything is staged. Waiting for your approval to deploy.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Waiting for your approval to deploy.",
		},
		{
			name:       "handoff without question mark: reply with",
			text:       "Reply with 1 or 2 to continue.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Reply with 1 or 2 to continue.",
		},
		{
			name:       "handoff without question mark: go-ahead",
			text:       "Give me the go-ahead and I will merge the PR.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Give me the go-ahead and I will merge the PR.",
		},
		{
			name:      "plain declarative completion",
			text:      "All tests pass and the change is ready.",
			wantMatch: false,
		},
		{
			name:      "question mark only in fenced code block",
			text:      "Updated the interface:\n\n```ts\ninterface Foo {\n  bar?: string;\n  ok: boolean;\n}\n```\n\nDone.",
			wantMatch: false,
		},
		{
			name:      "question mark only in inline code",
			text:      "Changed `foo?: string` and `a ? b : c` to match the new schema.",
			wantMatch: false,
		},
		{
			name:      "question mark only in URL query string",
			text:      "Opened https://example.com/pr/123?tab=files&w=1 — all checks are green.",
			wantMatch: false,
		},
		{
			name:      "question mark only in markdown link target",
			text:      "See [the PR diff](https://example.com/pr/123?w=1) for full details.",
			wantMatch: false,
		},
		{
			name:      "question mark only in blockquote",
			text:      "> Should we fix this flaky test?\n\nFixed the race condition and verified with 50 runs.",
			wantMatch: false,
		},
		{
			name:      "early rhetorical question followed by long completion paragraph",
			text:      "Why did the build fail? Because the lockfile was stale.\n\n" + longCompletion,
			wantMatch: false,
		},
		{
			name:      "mid-sentence parenthetical question",
			text:      "I fixed the flaky test (why did it fail? race condition) and all checks pass.",
			wantMatch: false,
		},
		{
			name:      "markdown heading question followed by answer and bullets",
			text:      "### 2. Was this caused because Google logged you out?\n\n**No.** It was caused by restarting the worker:\n\n- Restarting syred severed the connection.\n- Clicking Retry succeeded before re-auth.",
			wantMatch: false,
		},
		{
			name:      "markdown heading question without blank line before answer",
			text:      "### Did we just get lucky?\n**Yes, mostly.** The build had already finished before the restart.",
			wantMatch: false,
		},
		{
			name:      "self-answered rhetorical question in prose",
			text:      "Was this caused by an auth expiry? No. The daemon was restarted mid-turn.",
			wantMatch: false,
		},
		{
			name:      "self-answered rhetorical question across paragraphs",
			text:      "Did the migration break existing rows?\n\nNot quite — only rows without a default value were affected.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with Note and let me know offer",
			text:      "All subtasks are complete and verified.\n\nNote: Epic ih4xv9 still has 3 child issues in todo — let me know if you'd like me to move them to backlog.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with bold Note",
			text:      "Deployed to staging.\n\n**Note:** The legacy flag is still enabled; let me know how you want to schedule cleanup.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with FYI",
			text:      "Tests are green.\n\nFYI: There are two unused fixtures left in testdata — let me know if you want me to remove them.",
			wantMatch: false,
		},
		{
			name:      "soft closing aside starting with Aside",
			text:      "Merged the fix.\n\nAside: Let me know if you'd like any follow-up benchmarks.",
			wantMatch: false,
		},
		{
			name:      "trailing soft offer after completed summary without question mark",
			text:      "I implemented the parser changes and all unit tests pass. Let me know if you'd like me to open a PR.",
			wantMatch: false,
		},
		{
			name:      "trailing polite closing let me know if you need anything else",
			text:      "The migration succeeded and the service is healthy.\n\nLet me know if you need anything else.",
			wantMatch: false,
		},
		{
			name:       "Note paragraph with explicit confirmation request still triggers",
			text:       "Prepared the schema migration.\n\nNote: This drops the legacy index. Please confirm before I run it.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Please confirm before I run it.",
		},
		{
			name:       "Note paragraph with explicit question mark still triggers",
			text:       "All subtasks are done.\n\nNote: Should I move the remaining child issues of ih4xv9 to backlog?",
			wantMatch:  true,
			wantRule:   proseRuleQuestionMark,
			wantPrompt: "Note: Should I move the remaining child issues of ih4xv9 to backlog?",
		},
		{
			name:       "real blocking handoff choosing between options still triggers",
			text:       "I'm paused on the schema choice. Let me know which option you prefer.",
			wantMatch:  true,
			wantRule:   proseRuleHandoffPhrase,
			wantPrompt: "Let me know which option you prefer.",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := detectProseQuestion(c.text)
			if ok != c.wantMatch {
				t.Fatalf("detectProseQuestion(%q) matched=%v (%+v), want %v", c.text, ok, got, c.wantMatch)
			}
			if !c.wantMatch {
				return
			}
			if got.Rule != c.wantRule {
				t.Errorf("rule = %q, want %q", got.Rule, c.wantRule)
			}
			if got.Prompt != c.wantPrompt {
				t.Errorf("prompt = %q, want %q", got.Prompt, c.wantPrompt)
			}
			if c.wantContext != "" && !strings.Contains(got.Context, c.wantContext) {
				t.Errorf("context = %q, want substring %q", got.Context, c.wantContext)
			}
		})
	}
}

func TestProseQuestionLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-prose", "prose-box", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "prose test"})

	// 1. A turn ending with a prose question (even followed by reasoning) creates a Needs-you prose question.
	turn1 := "turn-prose-1"
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventMessage,
		TurnID: turn1,
		Text:   "Should I continue? I think it is the correct thing to do.",
	}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:       protocol.EventTurnEnd,
		TurnID:     turn1,
		StopReason: "end_turn",
	}, hubchat.EmitOpts{})

	qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []string{store.QuestionOpen}})
	if err != nil || len(qs) != 1 {
		t.Fatalf("expected 1 open prose question, got %d (err=%v)", len(qs), err)
	}
	q := qs[0]
	if q.Source != store.QuestionSourceProse || q.Prompt != "Should I continue?" || !q.AllowText {
		t.Fatalf("unexpected prose question: %+v", q)
	}
	if !strings.Contains(q.Context, "I think it is the correct thing to do.") {
		t.Fatalf("expected context to carry reasoning, got %q", q.Context)
	}
	if q.Category != "prose:question_mark" {
		t.Fatalf("category = %q, want prose:question_mark", q.Category)
	}
	view := cs.h.questionView(ctx, cs.h.newViewContext(), q, false)
	if view.TurnID != turn1 {
		t.Fatalf("view.TurnID = %q, want %q", view.TurnID, turn1)
	}

	// 2. Sending a direct user reply in the chat auto-closes the prose question as answered (delivered via chat).
	cs.send(t, chat, "Yes, go ahead")
	gotQ, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotQ.Status != store.QuestionAnswered || gotQ.Answer == nil || gotQ.Answer.Delivery != store.DeliveryChat || gotQ.Answer.DeliveredAt == nil {
		t.Fatalf("expected prose question auto-answered via chat, got status=%q answer=%+v", gotQ.Status, gotQ.Answer)
	}
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	_ = w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)

	// 3. A second turn with a prose question answered via the REST API delivers the reply as a normal chat turn.
	turn2 := "turn-prose-2"
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventMessage,
		TurnID: turn2,
		Text:   "Let me know how you'd like to proceed.",
	}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:       protocol.EventTurnEnd,
		TurnID:     turn2,
		StopReason: "end_turn",
	}, hubchat.EmitOpts{})

	qs, _ = cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []string{store.QuestionOpen}})
	if len(qs) != 1 || qs[0].Category != "prose:handoff_phrase" {
		t.Fatalf("expected 1 handoff prose question, got %+v", qs)
	}
	q2 := qs[0]

	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q2.ID+"/answer", map[string]any{"text": "Proceed with option 1"})
	var answered QuestionView
	_ = json.Unmarshal(raw, &answered)
	if code != http.StatusOK || answered.Status != store.QuestionAnswered || answered.Answer == nil || answered.Answer.Delivery != store.DeliveryChat {
		t.Fatalf("answer API: code=%d raw=%s", code, raw)
	}
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	promptEnv := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	promptPayload, err := protocol.DecodePayload[protocol.AgentChatPrompt](promptEnv)
	if err != nil || promptPayload.Text != "Proceed with option 1" {
		t.Fatalf("expected chat prompt with user answer, got %+v (err=%v)", promptPayload, err)
	}

	// 4. Dismissing a prose question closes it as dismissed without messaging the agent and updates metrics.
	turn3 := "turn-prose-3"
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventMessage,
		TurnID: turn3,
		Text:   "Hope that helps — any other questions?",
	}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:       protocol.EventTurnEnd,
		TurnID:     turn3,
		StopReason: "end_turn",
	}, hubchat.EmitOpts{})

	qs, _ = cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []string{store.QuestionOpen}})
	if len(qs) != 1 {
		t.Fatalf("expected 1 open prose question, got %d", len(qs))
	}
	q3 := qs[0]
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q3.ID+"/dismiss", nil)
	var dismissed QuestionView
	_ = json.Unmarshal(raw, &dismissed)
	if code != http.StatusOK || dismissed.Status != store.QuestionDismissed {
		t.Fatalf("dismiss API: code=%d raw=%s", code, raw)
	}

	code, raw = cs.api(t, http.MethodGet, "/api/questions/metrics?days=7", nil)
	var metrics QuestionMetrics
	_ = json.Unmarshal(raw, &metrics)
	if code != http.StatusOK || metrics.ProseDetected != 3 || metrics.ProseDismissed != 1 {
		t.Fatalf("metrics: code=%d prose_detected=%d prose_dismissed=%d raw=%s", code, metrics.ProseDetected, metrics.ProseDismissed, raw)
	}

	// 5. Explicit ask_user questions cannot be dismissed, and suppress duplicate prose detection.
	askQ, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, WorkerID: chat.WorkerID, Agent: chat.Agent,
		Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Pick a branch?", AllowText: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+askQ.ID+"/dismiss", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 dismissing ask_user question, got %d (%s)", code, raw)
	}
	// A turn_end while ask_user is open must not create a second prose question.
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "turn-4", Text: "Which branch should I use?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "turn-4", StopReason: "end_turn"}, hubchat.EmitOpts{})
	openQs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []string{store.QuestionOpen}})
	if len(openQs) != 1 || openQs[0].ID != askQ.ID {
		t.Fatalf("expected only the existing ask_user question to remain open, got %+v", openQs)
	}

	// 6. Cancelled turns and hidden side-conversation chats never create prose questions.
	chat2 := cs.createChat(t, map[string]any{"title": "cancel test"})
	cs.h.emitChatEvent(ctx, chat2.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "tc", Text: "Want me to go ahead?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat2.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "tc", StopReason: "cancelled"}, hubchat.EmitOpts{})
	if open2, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat2.ID, Statuses: []string{store.QuestionOpen}}); len(open2) != 0 {
		t.Fatalf("cancelled turn should not create prose question, got %+v", open2)
	}

	hidden := store.ChatSession{
		ID: "chat-hidden-prose", Backend: store.ChatBackendAgent, WorkerID: "worker-prose",
		Agent: "claude", AccountID: "claude", QuestionID: askQ.ID,
	}
	if err := cs.st.CreateChatSession(ctx, hidden); err != nil {
		t.Fatal(err)
	}
	cs.h.emitChatEvent(ctx, hidden.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "th", Text: "Want me to explain more?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, hidden.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "th", StopReason: "end_turn"}, hubchat.EmitOpts{})
	if openH, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: hidden.ID, Statuses: []string{store.QuestionOpen}}); len(openH) != 0 {
		t.Fatalf("hidden side-conversation chat should not create prose question, got %+v", openH)
	}

	// 7. Abandoned ask_user questions can be dismissed via the API without incrementing prose_dismissed.
	abandonedQ, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, WorkerID: chat.WorkerID, Agent: chat.Agent,
		Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Abandoned question to dismiss?", AllowText: true, Abandoned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+abandonedQ.ID+"/dismiss", nil)
	var dismissedAbandoned QuestionView
	_ = json.Unmarshal(raw, &dismissedAbandoned)
	if code != http.StatusOK || dismissedAbandoned.Status != store.QuestionDismissed {
		t.Fatalf("dismiss abandoned ask_user: code=%d raw=%s", code, raw)
	}
	code, raw = cs.api(t, http.MethodGet, "/api/questions/metrics?days=7", nil)
	var metricsAfter QuestionMetrics
	_ = json.Unmarshal(raw, &metricsAfter)
	if code != http.StatusOK || metricsAfter.ProseDismissed != 1 {
		t.Fatalf("abandoned ask_user dismiss should not increment prose_dismissed: %+v", metricsAfter)
	}

	// 8. Sending a user message in the chat auto-expires abandoned ask_user questions,
	// while leaving active (non-abandoned) ask_user questions open.
	abandonedQ2, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, WorkerID: chat.WorkerID, Agent: chat.Agent,
		Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Abandoned question before user message?", AllowText: true, Abandoned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs.send(t, chat, "Never mind, do something else")
	if got, _ := cs.st.GetQuestion(ctx, abandonedQ2.ID); got.Status != store.QuestionExpired {
		t.Fatalf("abandoned ask_user after user message: status=%q, want expired", got.Status)
	}
	if got, _ := cs.st.GetQuestion(ctx, askQ.ID); got.Status != store.QuestionOpen {
		t.Fatalf("active ask_user after user message: status=%q, want open", got.Status)
	}
}

// A prose question answered while its machine is offline is not shown delivered: the
// answer goes to the chat as a note once the machine is back.
func TestProseAnswerWhileOfflineGoesWhenTheMachineIsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-prose-off", "prose-off", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "prose offline"})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "t1", Text: "Should I continue?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "t1", StopReason: "end_turn"}, hubchat.EmitOpts{})
	qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []string{store.QuestionOpen}})
	if len(qs) != 1 || qs[0].Source != store.QuestionSourceProse {
		t.Fatalf("prose questions %+v", qs)
	}
	w.close()
	waitFor(t, 3*time.Second, "the machine offline", func() bool { return cs.h.workerConnFor(chat.WorkerID) == nil })

	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+qs[0].ID+"/answer", map[string]any{"text": "Yes, continue"})
	if code != http.StatusOK {
		t.Fatalf("answer: %d %s", code, raw)
	}
	if got, _ := cs.st.GetQuestion(ctx, qs[0].ID); got.Status != store.QuestionAnswered || got.Answer == nil || got.Answer.DeliveredAt != nil {
		t.Fatalf("the answer while offline %+v", got.Answer)
	}

	// The chat goes idle again once its machine is back, and the answer goes to it then.
	w = cs.connectAgentWorker(t, "worker-prose-off", "prose-off", claudeAccount("claude", true))
	p, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 5*time.Second))
	if err != nil || !strings.Contains(p.Text, "Yes, continue") {
		t.Fatalf("the next prompt %q (err %v)", p.Text, err)
	}
	if got, _ := cs.st.GetQuestion(ctx, qs[0].ID); got.Answer == nil || got.Answer.DeliveredAt == nil || got.Answer.Delivery != store.DeliveryNote {
		t.Fatalf("the answer after the next prompt %+v", got.Answer)
	}
}
