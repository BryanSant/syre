package question

import (
	"context"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/oneshot"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// fakeOneShot is the model call of a test: it records what it was asked and answers
// with answer. With gate set, a call waits there until the test lets it go, so the
// test can change the session while the classifier is out.
type fakeOneShot struct {
	mu     sync.Mutex
	calls  []fakeShotCall
	answer func(user string) (string, error)
	gate   chan struct{}
}

type fakeShotCall struct {
	target       ClassifierTarget
	system, user string
}

func (f *fakeOneShot) Run(ctx context.Context, t ClassifierTarget, system, user string) (oneshot.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeShotCall{t, system, user})
	gate, answer := f.gate, f.answer
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return oneshot.Result{}, ctx.Err()
		}
	}
	raw, err := answer(user)
	return oneshot.Result{Raw: raw, Model: "haiku", Effort: "low"}, err
}

func (f *fakeOneShot) called() []fakeShotCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeShotCall(nil), f.calls...)
}

// trackedBackground runs background work on goroutines the test can wait for.
type trackedBackground struct{ wg sync.WaitGroup }

func (b *trackedBackground) Go(fn func(ctx context.Context)) bool {
	b.wg.Go(func() { fn(context.Background()) })
	return true
}

// fleetAccounts is a fleet with one chat account each of claude and codex.
type fleetAccounts struct{}

func (fleetAccounts) Lookup(context.Context, string, string, string) (protocol.AgentAccount, bool) {
	return protocol.AgentAccount{}, false
}
func (fleetAccounts) Fleet(context.Context) []protocol.AgentAccount {
	return []protocol.AgentAccount{
		{ID: "acct-claude", Agent: "claude", ChatSupported: true},
		{ID: "acct-codex", Agent: "codex", ChatSupported: true},
		{ID: "acct-shell", Agent: "shell"},
	}
}

// countingUpdates counts the question updates browsers were sent.
type countingUpdates struct {
	mu        sync.Mutex
	questions int
}

func (u *countingUpdates) Broadcast(kind protocol.FleetKind, _ any) {
	if kind == protocol.FleetKindQuestion {
		u.mu.Lock()
		u.questions++
		u.mu.Unlock()
	}
}

func (u *countingUpdates) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.questions
}

// recordingObserved records the status an observed task was given.
type recordingObserved struct {
	mu       sync.Mutex
	st       *sqlite.SQLiteStore
	statuses []protocol.TaskStatus
}

func (o *recordingObserved) SetStatus(ctx context.Context, taskID string, status protocol.TaskStatus, _ string, _ store.Cause) (store.Task, error) {
	o.mu.Lock()
	o.statuses = append(o.statuses, status)
	o.mu.Unlock()
	if _, err := o.st.UpdateTaskStatus(ctx, taskID, status, "", "", nil, store.Cause{Actor: store.ActorAgent}); err != nil {
		return store.Task{}, err
	}
	return o.st.GetTask(ctx, taskID)
}

func (*recordingObserved) AdoptForReply(context.Context, string, bool) (ObservedAdoptResult, int, error) {
	return ObservedAdoptResult{}, 0, errors.New("not in this test")
}

func (*recordingObserved) Transcript(context.Context, string) (protocol.ObservedTranscript, error) {
	return protocol.ObservedTranscript{}, nil
}

// recordingActivity keeps the last activity set.
type recordingActivity struct {
	mu   sync.Mutex
	last protocol.SessionActivity
}

func (a *recordingActivity) Set(act protocol.SessionActivity) {
	a.mu.Lock()
	a.last = act
	a.mu.Unlock()
}

// classifierHarness is a Service whose classifier is a fakeOneShot.
type classifierHarness struct {
	*Service
	st       *sqlite.SQLiteStore
	shot     *fakeOneShot
	bg       *trackedBackground
	updates  *countingUpdates
	observed *recordingObserved
	activity *recordingActivity
	seq      map[string]int64
}

func newClassifierHarness(t *testing.T, answer func(user string) (string, error)) *classifierHarness {
	t.Helper()
	st, err := sqlitetest.Open(t.Context(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &classifierHarness{
		st: st, shot: &fakeOneShot{answer: answer}, bg: &trackedBackground{}, updates: &countingUpdates{},
		observed: &recordingObserved{st: st}, activity: &recordingActivity{}, seq: map[string]int64{},
	}
	h.Service = New(Deps{
		Store: st, Links: noLinks{}, Chats: &fakeChats{}, Timeline: nopTimeline{}, Updates: h.updates,
		Activity: h.activity, Accounts: fleetAccounts{}, Work: nopWork{}, Orchestrators: noOrchestrators{},
		Background: h.bg, Observed: h.observed, OneShot: h.shot, Lifetime: t.Context(),
	})
	t.Cleanup(h.bg.wg.Wait)
	t.Cleanup(h.Close)
	return h
}

// chat stores an agent chat of claude on machine w1.
func (h *classifierHarness) chat(t *testing.T) store.ChatSession {
	t.Helper()
	cs := newTestChat(t, h.st, "classifier")
	cs.Agent, cs.WorkerID, cs.AccountID, cs.Cwd = "claude", "w1", "acct-claude", "/home/dev/src/app"
	if err := h.st.UpdateChatSession(t.Context(), cs); err != nil {
		t.Fatal(err)
	}
	return cs
}

// endTurn stores a turn of cs that ends with the agent saying text, and has the
// Service read it as the hub does when the turn ends.
func (h *classifierHarness) endTurn(t *testing.T, cs store.ChatSession, turnID, text string) protocol.AgentChatEvent {
	t.Helper()
	add := func(ev protocol.AgentChatEvent) protocol.AgentChatEvent {
		h.seq[cs.ID]++
		ev.ChatID, ev.Seq, ev.TurnID = cs.ID, h.seq[cs.ID], turnID
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.AppendChatEvent(t.Context(), store.ChatEvent{ChatID: cs.ID, Seq: ev.Seq, TurnID: turnID, Kind: ev.Kind, JSON: string(raw), CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "go on"})
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: text})
	end := add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: protocol.StopEndTurn})
	h.CreateFromProse(t.Context(), cs, end)
	return end
}

func (h *classifierHarness) chatQuestions(t *testing.T, chatID string) []store.Question {
	t.Helper()
	qs, err := h.st.ListQuestions(t.Context(), store.QuestionFilter{ChatID: chatID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return qs
}

// observedTask stores an idle observed session of claude on machine w1.
func (h *classifierHarness) observedTask(t *testing.T) store.Task {
	t.Helper()
	if err := h.st.UpsertWorker(t.Context(), store.Worker{ID: "w1", Name: "w1", Status: store.WorkerOnline, Agents: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	id, _, err := h.st.UpsertExternalTask(t.Context(), store.Task{
		ExternalID: "ext-1", WorkerID: "w1", Agent: "claude", Origin: protocol.TaskOriginExternal,
		Status: protocol.TaskStatusIdle, Title: "observed", ProjectID: store.DefaultProjectID,
	}, store.ConversationSame)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.st.GetTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

const (
	// openAskText: the detector finds the ask and can only shape it open.
	openAskText = "I read both stores.\n\nHow should we handle the stale rows: archive them, or leave them in place?"
	openAsk     = "How should we handle the stale rows: archive them, or leave them in place?"
	// missedAskText: no rule of the detector matches, but the pre-filter sees a sign.
	missedAskText = "The retention job is written and its tests pass. I need to know which window you'd rather keep before I deploy it, 30 or 90 days. The job reads the window from the config. The docs describe the flag. The branch is rebased on main. Nothing else is open on this ticket."
	missedAsk     = "I need to know which window you'd rather keep before I deploy it, 30 or 90 days."
)

func choiceAnswer(string) (string, error) {
	return answerJSON(true, "choice", openAsk, []string{"archive them", "leave them in place"}, "0", "", "routine"), nil
}

func missedAnswer(string) (string, error) {
	return answerJSON(true, "choice", missedAsk, []string{"30", "90 days"}, "null", "", "routine"), nil
}

// The detector's open question stands at once; the classifier's answer then gives it a
// shape in place, and browsers are told.
func TestProseClassifierUpgradesAnOpenQuestion(t *testing.T) {
	t.Parallel()
	h := newClassifierHarness(t, choiceAnswer)
	h.shot.gate = make(chan struct{})
	cs := h.chat(t)
	h.endTurn(t, cs, "t1", openAskText)

	// Before the classifier answers: the detector's card, as it read it.
	qs := h.chatQuestions(t, cs.ID)
	if len(qs) != 1 || qs[0].Category != "prose:question_mark:open:routine:deterministic" || qs[0].Options[0].ID != proseOptionYouDecide {
		t.Fatalf("before the classifier: %+v", qs)
	}
	before, sent := qs[0], h.updates.count()
	close(h.shot.gate)
	h.bg.wg.Wait()

	qs = h.chatQuestions(t, cs.ID)
	if len(qs) != 1 || qs[0].ID != before.ID || qs[0].Status != store.QuestionOpen {
		t.Fatalf("after the classifier: %+v", qs)
	}
	q := qs[0]
	if q.Category != "prose:question_mark:choice:routine:classifier" || len(q.Options) != 2 || q.Options[0].Label != "archive them" ||
		!q.Options[0].Recommended || q.Recommendation != "option_1" || q.Prompt != openAsk || !q.AllowText {
		t.Errorf("upgraded question = %+v", q)
	}
	if h.updates.count() <= sent {
		t.Error("the upgrade was not broadcast")
	}
	v := h.View(t.Context(), h.NewViewContext(), q, false)
	if v.ProseShape != ProseShapeChoice || v.ProseShapeSource != ProseSourceClassifier || v.ProseStakes != ProseStakesRoutine || v.ProseRule != proseRuleQuestionMark {
		t.Errorf("view = shape %s source %s stakes %s rule %s", v.ProseShape, v.ProseShapeSource, v.ProseStakes, v.ProseRule)
	}
	// The call: the asking agent on its own machine and account, the system prompt and
	// the tail, nothing else of the chat.
	calls := h.shot.called()
	if len(calls) != 1 || calls[0].target != (ClassifierTarget{Agent: "claude", WorkerID: "w1", AccountID: "acct-claude"}) ||
		calls[0].system != proseClassifierSystemPrompt || !strings.Contains(calls[0].user, openAskText) || strings.Contains(calls[0].user, "go on") {
		t.Errorf("calls = %+v", calls)
	}
	// The reply to the agent is still the hub's sentence for the option picked.
	a, err := resolveAnswer(q, AnswerInput{OptionID: "option_2"})
	if err != nil {
		t.Fatal(err)
	}
	if got := proseReplyText(q, *a); got != "Go with: leave them in place" {
		t.Errorf("reply = %q", got)
	}
}

// Where the detector found no ask, the classifier's answer raises the question, with
// the stakes the code reads from it.
func TestProseClassifierRaisesAMissedAsk(t *testing.T) {
	t.Parallel()
	if _, matched := detectProseQuestion(missedAskText); matched {
		t.Fatal("the detector matches the text: the test needs one it misses")
	}
	h := newClassifierHarness(t, missedAnswer)
	h.shot.gate = make(chan struct{})
	cs := h.chat(t)
	h.endTurn(t, cs, "t1", missedAskText)
	if qs := h.chatQuestions(t, cs.ID); len(qs) != 0 {
		t.Fatalf("a question before the classifier answered: %+v", qs)
	}
	close(h.shot.gate)
	h.bg.wg.Wait()

	qs := h.chatQuestions(t, cs.ID)
	if len(qs) != 1 {
		t.Fatalf("questions = %+v", qs)
	}
	q := qs[0]
	// "deploy" in the ask: elevated, though the model said routine.
	if q.Category != "prose:classifier:choice:elevated:classifier" || q.ElicitationID != proseTurnPrefix+"t1" || q.Source != store.QuestionSourceProse ||
		q.Prompt != missedAsk || len(q.Options) != 2 || q.Options[1].Label != "90 days" || q.Agent != "claude" || q.WorkerID != "w1" {
		t.Errorf("raised question = %+v", q)
	}
	if got, err := h.st.GetChatSession(t.Context(), cs.ID); err != nil || got.Status != protocol.ChatStatusAwaitingDecision {
		t.Errorf("chat status = %s, %v", got.Status, err)
	}
}

// A confident confirm or choice, a turn with no sign of an ask, and a chat that already
// has an ask_user question open never call the model.
func TestProseClassifierIsNotAskedWhenTheDetectorIsSure(t *testing.T) {
	t.Parallel()
	h := newClassifierHarness(t, choiceAnswer)
	cs := h.chat(t)
	h.endTurn(t, cs, "t1", "The patch is ready.\n\nShould I commit it?")
	h.CloseProseOnTurnStart(t.Context(), cs.ID, "", store.Cause{Actor: store.ActorSystem})
	h.endTurn(t, cs, "t2", "Renamed the package and updated the imports. All tests pass.")
	other := h.chat(t)
	if _, err := h.st.CreateQuestion(t.Context(), store.Question{ChatID: other.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser, Prompt: "Which port?", AllowText: true}); err != nil {
		t.Fatal(err)
	}
	h.endTurn(t, other, "t1", missedAskText)
	h.bg.wg.Wait()
	if calls := h.shot.called(); len(calls) != 0 {
		t.Errorf("the model was called %d times", len(calls))
	}
}

// Whatever goes wrong with the call or its answer, the detector's reading stands and
// the model is not asked again for the same tail.
func TestProseClassifierFailuresKeepTheDeterministicResult(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		answer  func(string) (string, error)
		timeout time.Duration
	}{
		{name: "no agent can take the call", answer: func(string) (string, error) { return "", oneshot.ErrUnavailable }},
		{name: "the agent fails", answer: func(string) (string, error) { return "", errors.New("agent crashed") }},
		{name: "not JSON", answer: func(string) (string, error) { return "I think the agent is asking a question.", nil }},
		{name: "an option the tail does not have", answer: func(string) (string, error) {
			return answerJSON(true, "choice", openAsk, []string{"archive them", "delete them for good"}, "null", "", "routine"), nil
		}},
		{name: "a member too many", answer: func(string) (string, error) {
			return strings.Replace(answerJSON(true, "open", openAsk, nil, "null", "", "routine"), "{", `{"note":"x",`, 1), nil
		}},
		{name: "not an ask", answer: func(string) (string, error) { return answerJSON(false, "open", "", nil, "null", "", "routine"), nil }},
		{name: "a timeout", timeout: 30 * time.Millisecond, answer: choiceAnswer},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newClassifierHarness(t, c.answer)
			if c.timeout > 0 {
				h.SetProseClassifierTimeout(c.timeout)
				h.shot.gate = make(chan struct{}) // never opened: the call ends with its context
			}
			cs := h.chat(t)
			end := h.endTurn(t, cs, "t1", openAskText)
			h.bg.wg.Wait()
			qs := h.chatQuestions(t, cs.ID)
			if len(qs) != 1 || qs[0].Category != "prose:question_mark:open:routine:deterministic" || qs[0].Status != store.QuestionOpen || len(qs[0].Options) != 1 {
				t.Errorf("questions = %+v", qs)
			}
			// The same turn end again (a duplicate report): no second call, no retry.
			h.CreateFromProse(t.Context(), cs, end)
			h.bg.wg.Wait()
			if n := len(h.shot.called()); n != 1 {
				t.Errorf("the model was called %d times, want once", n)
			}
		})
	}
}

// An answer that comes back after the question was answered, dismissed or delegated,
// or after its chat moved on, is dropped.
func TestProseClassifierDropsALateAnswer(t *testing.T) {
	t.Parallel()
	user := cause.With(t.Context(), store.Cause{Actor: store.ActorUser, Confidence: store.ConfidenceCertain})
	open := func(t *testing.T, h *classifierHarness, cs store.ChatSession) store.Question {
		t.Helper()
		qs := h.chatQuestions(t, cs.ID)
		if len(qs) != 1 || !qs[0].Pending() {
			t.Fatalf("questions = %+v", qs)
		}
		return qs[0]
	}
	upgradeRaces := []struct {
		name   string
		during func(t *testing.T, h *classifierHarness, cs store.ChatSession)
		status store.QuestionStatus
	}{
		{"answered meanwhile", func(t *testing.T, h *classifierHarness, cs store.ChatSession) {
			if _, err := h.Answer(user, open(t, h, cs).ID, AnswerInput{Text: "Archive them."}); err != nil {
				t.Fatal(err)
			}
		}, store.QuestionAnswered},
		{"dismissed meanwhile", func(t *testing.T, h *classifierHarness, cs store.ChatSession) {
			if _, err := h.Dismiss(user, open(t, h, cs).ID); err != nil {
				t.Fatal(err)
			}
		}, store.QuestionDismissed},
		{"a new turn began", func(t *testing.T, h *classifierHarness, cs store.ChatSession) {
			h.CloseProseOnTurnStart(t.Context(), cs.ID, "", store.Cause{Actor: store.ActorSystem})
		}, store.QuestionExpired},
		{"the user replied in the chat", func(t *testing.T, h *classifierHarness, cs store.ChatSession) {
			h.CloseProseOnTurnStart(t.Context(), cs.ID, "archive them", store.Cause{Actor: store.ActorUser})
		}, store.QuestionAnswered},
		{"snoozed is still open: upgraded", func(t *testing.T, h *classifierHarness, cs store.ChatSession) {
			if _, err := h.Snooze(user, open(t, h, cs).ID, time.Hour); err != nil {
				t.Fatal(err)
			}
		}, store.QuestionOpen},
	}
	for _, c := range upgradeRaces {
		t.Run("upgrade: "+c.name, func(t *testing.T) {
			t.Parallel()
			h := newClassifierHarness(t, choiceAnswer)
			h.shot.gate = make(chan struct{})
			cs := h.chat(t)
			h.endTurn(t, cs, "t1", openAskText)
			c.during(t, h, cs)
			close(h.shot.gate)
			h.bg.wg.Wait()
			qs := h.chatQuestions(t, cs.ID)
			if len(qs) != 1 || qs[0].Status != c.status {
				t.Fatalf("questions = %+v", qs)
			}
			wantCategory := "prose:question_mark:open:routine:deterministic"
			if c.status == store.QuestionOpen {
				wantCategory = "prose:question_mark:choice:routine:classifier"
			}
			if qs[0].Category != wantCategory {
				t.Errorf("category = %q, want %q (options %+v)", qs[0].Category, wantCategory, qs[0].Options)
			}
		})
	}

	raiseRaces := map[string]func(h *classifierHarness, cs store.ChatSession){
		"a new turn began": func(h *classifierHarness, cs store.ChatSession) {
			h.CloseProseOnTurnStart(t.Context(), cs.ID, "30 days", store.Cause{Actor: store.ActorUser})
		},
		"the chat ended": func(h *classifierHarness, cs store.ChatSession) {
			h.EndChatQuestions(t.Context(), cs.ID, true, "chat closed")
		},
		"the agent asked through ask_user meanwhile": func(h *classifierHarness, cs store.ChatSession) {
			if _, err := h.st.CreateQuestion(t.Context(), store.Question{ChatID: cs.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser, Prompt: "30 or 90?", AllowText: true}); err != nil {
				t.Error(err)
			}
		},
	}
	for name, during := range raiseRaces {
		t.Run("raise: "+name, func(t *testing.T) {
			t.Parallel()
			h := newClassifierHarness(t, missedAnswer)
			h.shot.gate = make(chan struct{})
			cs := h.chat(t)
			h.endTurn(t, cs, "t1", missedAskText)
			during(h, cs)
			close(h.shot.gate)
			h.bg.wg.Wait()
			for _, q := range h.chatQuestions(t, cs.ID) {
				if q.Source == store.QuestionSourceProse {
					t.Errorf("a prose question was raised: %+v", q)
				}
			}
			if n := len(h.shot.called()); n != 1 {
				t.Errorf("the model was called %d times", n)
			}
		})
	}
}

// The setting chooses the classifier's agent: the asking agent, one named agent, or
// none. It is validated, and nothing else of the call is a user's to choose.
func TestProseClassifierSetting(t *testing.T) {
	t.Parallel()
	h := newClassifierHarness(t, choiceAnswer)
	ctx := t.Context()
	if set := h.Settings(ctx); set.ProseClassifier != ProseClassifierAskingAgent || set.ProseClassifierAgent != "" {
		t.Fatalf("default = %+v", set)
	}
	save := func(mode ProseClassifierMode, agent string) (Settings, error) {
		in := h.Settings(ctx)
		in.ProseClassifier, in.ProseClassifierAgent = mode, agent
		return h.SaveSettings(ctx, in)
	}
	for name, in := range map[string][2]string{
		"an unknown mode":                  {"cheapest", ""},
		"a named agent with no name":       {string(ProseClassifierNamedAgent), ""},
		"an agent the fleet does not have": {string(ProseClassifierNamedAgent), "gemini"},
		"an agent that takes no chats":     {string(ProseClassifierNamedAgent), "shell"},
		"an agent with the asking agent":   {string(ProseClassifierAskingAgent), "codex"},
		"an agent with off":                {string(ProseClassifierOff), "codex"},
	} {
		if _, err := save(ProseClassifierMode(in[0]), in[1]); err == nil {
			t.Errorf("%s: saved", name)
		}
	}
	if set := h.Settings(ctx); set.ProseClassifier != ProseClassifierAskingAgent {
		t.Fatalf("a refused save changed the setting: %+v", set)
	}

	// Off: the detector's reading is final, and no model is called.
	if set, err := save(ProseClassifierOff, ""); err != nil || set.ProseClassifier != ProseClassifierOff {
		t.Fatalf("off: %+v, %v", set, err)
	}
	cs := h.chat(t)
	h.endTurn(t, cs, "t1", openAskText)
	h.bg.wg.Wait()
	if qs := h.chatQuestions(t, cs.ID); len(h.shot.called()) != 0 || len(qs) != 1 || qs[0].Category != "prose:question_mark:open:routine:deterministic" {
		t.Fatalf("off: %d calls, questions %+v", len(h.shot.called()), qs)
	}

	// One named agent: every classification goes to it, the asker's machine preferred.
	if set, err := save(ProseClassifierNamedAgent, " Codex "); err != nil || set.ProseClassifier != ProseClassifierNamedAgent || set.ProseClassifierAgent != "codex" {
		t.Fatalf("named agent: %+v, %v", set, err)
	}
	// A save that leaves the classifier out keeps it.
	in := h.Settings(ctx)
	in.ProseClassifier, in.ProseClassifierAgent = "", ""
	if set, err := h.SaveSettings(ctx, in); err != nil || set.ProseClassifier != ProseClassifierNamedAgent || set.ProseClassifierAgent != "codex" {
		t.Fatalf("a save without the classifier: %+v, %v", set, err)
	}
	other := h.chat(t)
	h.endTurn(t, other, "t1", openAskText)
	h.bg.wg.Wait()
	calls := h.shot.called()
	if len(calls) != 1 || calls[0].target != (ClassifierTarget{Agent: "codex", WorkerID: "w1"}) {
		t.Fatalf("named agent: calls = %+v", calls)
	}
	if qs := h.chatQuestions(t, other.ID); len(qs) != 1 || qs[0].Category != "prose:question_mark:choice:routine:classifier" {
		t.Errorf("named agent: questions = %+v", qs)
	}

	// Back to the asking agent.
	if set, err := save(ProseClassifierAskingAgent, ""); err != nil || set.ProseClassifier != ProseClassifierAskingAgent || set.ProseClassifierAgent != "" {
		t.Fatalf("asking agent: %+v, %v", set, err)
	}
}

// An observed session's reply: the classifier raises the ask the detector missed, the
// task then waits on it, a repeated report of the same reply calls no model again, and
// an answer for a session that moved on is dropped.
func TestProseClassifierOnObservedSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	t.Run("raises the missed ask", func(t *testing.T) {
		t.Parallel()
		h := newClassifierHarness(t, missedAnswer)
		h.shot.gate = make(chan struct{})
		task := h.observedTask(t)
		if q, waiting := h.SyncObservedIdle(ctx, task, "acct-claude", missedAskText, true); waiting {
			t.Fatalf("a question before the classifier answered: %+v", q)
		}
		// The same report again while the classifier is out: no second call.
		h.SyncObservedIdle(ctx, task, "acct-claude", missedAskText, true)
		close(h.shot.gate)
		h.bg.wg.Wait()
		qs, err := h.st.ListQuestions(ctx, store.QuestionFilter{TaskID: task.ID})
		if err != nil || len(qs) != 1 {
			t.Fatalf("questions = %+v, %v", qs, err)
		}
		q := qs[0]
		if q.Category != "prose:classifier:choice:elevated:classifier" || q.ElicitationID != observedKey(observedProsePrefix, missedAskText) || !q.Pending() || q.ChatID != "" {
			t.Errorf("raised question = %+v", q)
		}
		if got, err := h.st.GetTask(ctx, task.ID); err != nil || got.Status != protocol.TaskStatusWaitingInput {
			t.Errorf("task status = %s, %v", got.Status, err)
		}
		if a := h.activity.last; a.TaskID != task.ID || a.State != protocol.ActivityAsking || a.Label != missedAsk {
			t.Errorf("activity = %+v", a)
		}
		// A later report of the same reply finds the question and keeps the task waiting.
		if again, waiting := h.SyncObservedIdle(ctx, task, "acct-claude", missedAskText, true); !waiting || again.ID != q.ID {
			t.Errorf("repeated report: %+v, %v", again, waiting)
		}
		// Dismissed, the same reply does not bring it back, and no model is asked.
		if _, err := h.Dismiss(ctx, q.ID); err != nil {
			t.Fatal(err)
		}
		if again, waiting := h.SyncObservedIdle(ctx, task, "acct-claude", missedAskText, true); waiting {
			t.Errorf("a dismissed question came back: %+v", again)
		}
		h.bg.wg.Wait()
		if n := len(h.shot.called()); n != 1 {
			t.Errorf("the model was called %d times, want once", n)
		}
		if calls := h.shot.called(); calls[0].target != (ClassifierTarget{Agent: "claude", WorkerID: "w1", AccountID: "acct-claude"}) {
			t.Errorf("target = %+v", calls[0].target)
		}
	})
	t.Run("upgrades the open ask", func(t *testing.T) {
		t.Parallel()
		h := newClassifierHarness(t, choiceAnswer)
		task := h.observedTask(t)
		q, waiting := h.SyncObservedIdle(ctx, task, "acct-claude", openAskText, true)
		if !waiting || q.Category != "prose:question_mark:open:routine:deterministic" {
			t.Fatalf("the detector's question = %+v, %v", q, waiting)
		}
		h.bg.wg.Wait()
		got, err := h.st.GetQuestion(ctx, q.ID)
		if err != nil || got.Category != "prose:question_mark:choice:routine:classifier" || len(got.Options) != 2 {
			t.Errorf("upgraded question = %+v, %v", got, err)
		}
	})
	t.Run("the session moved on", func(t *testing.T) {
		t.Parallel()
		h := newClassifierHarness(t, missedAnswer)
		h.shot.gate = make(chan struct{})
		task := h.observedTask(t)
		h.SyncObservedIdle(ctx, task, "acct-claude", missedAskText, true)
		h.CloseObservedQuestions(ctx, task.ID, "external session moved on")
		close(h.shot.gate)
		h.bg.wg.Wait()
		if qs, err := h.st.ListQuestions(ctx, store.QuestionFilter{TaskID: task.ID}); err != nil || len(qs) != 0 {
			t.Errorf("questions = %+v, %v", qs, err)
		}
		if len(h.observed.statuses) != 0 {
			t.Errorf("task status set: %v", h.observed.statuses)
		}
	})
}

// No classification queues behind a slow agent: with every slot taken, a tail keeps the
// detector's reading.
func TestProseClassifierBusyKeepsTheDeterministicResult(t *testing.T) {
	t.Parallel()
	h := newClassifierHarness(t, choiceAnswer)
	h.shot.gate = make(chan struct{})
	var chats []store.ChatSession
	for range proseClassifyParallel + 2 {
		cs := h.chat(t)
		chats = append(chats, cs)
		h.endTurn(t, cs, "t1", openAskText)
	}
	close(h.shot.gate)
	h.bg.wg.Wait()
	if n := len(h.shot.called()); n != proseClassifyParallel {
		t.Errorf("the model was called %d times, want %d", n, proseClassifyParallel)
	}
	upgraded := 0
	for _, cs := range chats {
		qs := h.chatQuestions(t, cs.ID)
		if len(qs) != 1 {
			t.Fatalf("questions = %+v", qs)
		}
		if qs[0].Category == "prose:question_mark:choice:routine:classifier" {
			upgraded++
		}
	}
	if upgraded != proseClassifyParallel {
		t.Errorf("%d questions upgraded, want %d", upgraded, proseClassifyParallel)
	}
}
