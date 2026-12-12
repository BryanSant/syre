package question

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// sendingChats is a chat runtime whose turns go out: it records what each chat was sent.
type sendingChats struct {
	fakeChats
	mu   sync.Mutex
	sent map[string][]string
}

func (c *sendingChats) Send(_ context.Context, cs store.ChatSession, req hubchat.SendRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent == nil {
		c.sent = map[string][]string{}
	}
	c.sent[cs.ID] = append(c.sent[cs.ID], req.Content)
	return nil
}

func (c *sendingChats) sentTo(chatID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.sent[chatID]...)
}

// checkpointLinks is a fleet whose machines are connected and take decision
// checkpoints: each capture gets a ref, each revert succeeds.
type checkpointLinks struct {
	mu      sync.Mutex
	reverts []string
}

func (*checkpointLinks) Linked(string) bool                             { return true }
func (*checkpointLinks) Label(_ context.Context, machine string) string { return machine }
func (*checkpointLinks) Send(string, string, any) error                 { return nil }
func (l *checkpointLinks) Request(_ context.Context, _, msgType string, payload any) (protocol.Envelope, error) {
	var res any
	switch msgType {
	case protocol.MsgCheckpointCreate:
		req, _ := payload.(protocol.CheckpointCreateRequest)
		res = protocol.CheckpointCreateResult{OK: true, Ref: "refs/syre/decisions/" + req.QuestionSID, SHA: "0123456789abcdef0123456789abcdef01234567"}
	case protocol.MsgCheckpointRevert:
		req, _ := payload.(protocol.CheckpointRevertRequest)
		l.mu.Lock()
		l.reverts = append(l.reverts, req.Ref)
		l.mu.Unlock()
		res = protocol.CheckpointRevertResult{OK: true}
	default:
		return protocol.Envelope{}, fleet.ErrNoLink
	}
	raw, err := json.Marshal(res, protocol.JSONOptions)
	if err != nil {
		return protocol.Envelope{}, err
	}
	return protocol.Envelope{Type: msgType + ".result", Payload: jsontext.Value(raw)}, nil
}

// recordingTimeline keeps the fleet events recorded.
type recordingTimeline struct {
	mu     sync.Mutex
	events []store.FleetEvent
}

func (r *recordingTimeline) Record(_ context.Context, e store.FleetEvent) store.FleetEvent {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
	return e
}

// actions lists the actions recorded for question sid, in order.
func (r *recordingTimeline) actions(sid string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		if strings.Contains(e.MetaJSON, `"`+sid+`"`) {
			out = append(out, e.Action)
		}
	}
	return out
}

// event is the last event of action recorded for question sid.
func (r *recordingTimeline) event(sid, action string) (store.FleetEvent, map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.events) - 1; i >= 0; i-- {
		e := r.events[i]
		if e.Action == action && strings.Contains(e.MetaJSON, `"`+sid+`"`) {
			var meta map[string]any
			_ = json.Unmarshal([]byte(e.MetaJSON), &meta)
			return e, meta
		}
	}
	return store.FleetEvent{}, nil
}

// oneOrchestrator is a fleet with one Orchestrator chat, or none.
type oneOrchestrator struct{ chat *store.ChatSession }

func (o oneOrchestrator) Current(context.Context) (store.ChatSession, bool) {
	if o.chat == nil {
		return store.ChatSession{}, false
	}
	return *o.chat, true
}
func (o oneOrchestrator) All(context.Context) []store.ChatSession {
	if o.chat == nil {
		return nil
	}
	return []store.ChatSession{*o.chat}
}
func (oneOrchestrator) Start(context.Context) (store.ChatSession, error) {
	return store.ChatSession{}, ErrNoOrchestratorStarter
}

// adoptingObserved adopts an observed session into a chat as the hub does: the
// adoption hands the task's questions to the chat before AdoptForReply returns.
type adoptingObserved struct {
	recordingObserved
	svc  func() *Service
	chat store.ChatSession
}

func (o *adoptingObserved) AdoptForReply(ctx context.Context, taskID string, _ bool) (ObservedAdoptResult, int, error) {
	o.svc().TransferObservedToChat(ctx, taskID, o.chat)
	return ObservedAdoptResult{OK: true, State: ObservedAdopted, TaskID: taskID, ChatID: o.chat.ID, ChatSID: o.chat.SID}, http.StatusOK, nil
}

// autopilotHarness is a Service on a real store whose chats take turns, whose machines
// are connected, and that may have an Orchestrator chat and a prose classifier.
type autopilotHarness struct {
	*Service
	t        *testing.T
	st       *sqlite.SQLiteStore
	chats    *sendingChats
	links    *checkpointLinks
	timeline *recordingTimeline
	bg       *trackedBackground
	shot     *fakeOneShot
	observed *adoptingObserved
	orch     *store.ChatSession
	seq      map[string]int64
}

// newAutopilotHarness opens a store with an Orchestrator chat (busy, so a question
// handed to it waits for the test to decide it) unless noOrchestrator.
func newAutopilotHarness(t *testing.T, noOrchestrator bool) *autopilotHarness {
	t.Helper()
	st, err := sqlitetest.Open(t.Context(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &autopilotHarness{t: t, st: st, chats: &sendingChats{}, links: &checkpointLinks{}, timeline: &recordingTimeline{},
		bg: &trackedBackground{}, shot: &fakeOneShot{answer: func(string) (string, error) { return "", errors.New("no answer set") }}, seq: map[string]int64{}}
	h.observed = &adoptingObserved{recordingObserved: recordingObserved{st: st}, svc: func() *Service { return h.Service }}
	if !noOrchestrator {
		orch := newTestChat(t, st, "orchestrator")
		orch.FleetTools, orch.Status = true, protocol.ChatStatusWorking
		if err := st.UpdateChatSession(t.Context(), orch); err != nil {
			t.Fatal(err)
		}
		h.orch = &orch
	}
	t.Cleanup(h.bg.wg.Wait)
	h.start()
	return h
}

// start builds the Service on the harness's store: again, it is the hub restarted.
func (h *autopilotHarness) start() {
	if h.Service != nil {
		h.Close()
	}
	h.Service = New(Deps{
		Store: h.st, Links: h.links, Chats: h.chats, Timeline: h.timeline, Updates: nopUpdates{},
		Activity: nopActivity{}, Accounts: fleetAccounts{}, Work: nopWork{}, Orchestrators: oneOrchestrator{h.orch},
		Background: h.bg, Observed: h.observed, OneShot: h.shot, Lifetime: h.t.Context(),
	})
	svc := h.Service
	h.t.Cleanup(svc.Close)
}

func (h *autopilotHarness) settings(in Settings) {
	h.t.Helper()
	if in.DelegationGraceSeconds == 0 {
		in.DelegationGraceSeconds = 600
	}
	if _, err := h.SaveSettings(h.t.Context(), in); err != nil {
		h.t.Fatal(err)
	}
}

// chat stores an agent chat of claude on machine w1.
func (h *autopilotHarness) chat() store.ChatSession {
	h.t.Helper()
	cs := newTestChat(h.t, h.st, "autopilot")
	cs.Agent, cs.WorkerID, cs.AccountID, cs.Cwd = "claude", "w1", "acct-claude", "/home/dev/src/app"
	if err := h.st.UpdateChatSession(h.t.Context(), cs); err != nil {
		h.t.Fatal(err)
	}
	return cs
}

// ask stores the prose question match becomes in cs and runs what follows a new
// question. Unlike a turn's own question it leaves the chat's earlier ones alone.
func (h *autopilotHarness) ask(cs store.ChatSession, m proseMatch) store.Question {
	h.t.Helper()
	q := proseQuestion(m, cs.Cwd)
	q.ChatID, q.WorkerID, q.Agent, q.AccountID = cs.ID, cs.WorkerID, cs.Agent, cs.AccountID
	return h.create(q)
}

func (h *autopilotHarness) create(q store.Question) store.Question {
	h.t.Helper()
	created, err := h.st.CreateQuestion(h.t.Context(), q)
	if err != nil {
		h.t.Fatal(err)
	}
	h.AfterCreated(created)
	return h.get(created.ID)
}

func (h *autopilotHarness) get(id string) store.Question {
	h.t.Helper()
	q, err := h.st.GetQuestion(h.t.Context(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return q
}

// endTurn stores a turn of cs that ends with the agent saying text, and has the
// Service read it as the hub does when the turn ends.
func (h *autopilotHarness) endTurn(cs store.ChatSession, turnID, text string) {
	h.t.Helper()
	var end protocol.AgentChatEvent
	for _, ev := range []protocol.AgentChatEvent{
		{Kind: protocol.EventUserMessage, Text: "go on"},
		{Kind: protocol.EventMessage, Text: text},
		{Kind: protocol.EventTurnEnd, StopReason: protocol.StopEndTurn},
	} {
		h.seq[cs.ID]++
		ev.ChatID, ev.Seq, ev.TurnID = cs.ID, h.seq[cs.ID], turnID
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			h.t.Fatal(err)
		}
		if _, err := h.st.AppendChatEvent(h.t.Context(), store.ChatEvent{ChatID: cs.ID, Seq: ev.Seq, TurnID: turnID, Kind: ev.Kind, JSON: string(raw), CreatedAt: time.Now().UTC()}); err != nil {
			h.t.Fatal(err)
		}
		end = ev
	}
	h.CreateFromProse(h.t.Context(), cs, end)
}

func (h *autopilotHarness) latest(chatID string) store.Question {
	h.t.Helper()
	qs, err := h.st.ListQuestions(h.t.Context(), store.QuestionFilter{ChatID: chatID, Limit: 1})
	if err != nil || len(qs) != 1 {
		h.t.Fatalf("the chat's latest question: %+v (err %v)", qs, err)
	}
	return qs[0]
}

// until waits for cond, which the countdowns and the classifier make true.
func (h *autopilotHarness) until(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func userCtx(ctx context.Context) context.Context {
	return cause.With(ctx, store.Cause{Actor: store.ActorUser, Source: store.SourceUI, ActorID: "bryan", Confidence: store.ConfidenceCertain})
}

// The asks of the tests, as the detector or the classifier would read them.
var (
	routineConfirm = proseMatch{Prompt: "Want me to do that?", Rule: proseRuleQuestionMark, Shape: ProseShapeConfirm,
		Recommendation: "I recommend renaming the helper first.", Ask: "Want me to do that?", Source: ProseSourceDeterministic}
	bareConfirm = proseMatch{Prompt: "Should I proceed?", Rule: proseRuleQuestionMark, Shape: ProseShapeConfirm,
		Ask: "Should I proceed?", Source: ProseSourceDeterministic}
	elevatedConfirm = proseMatch{Prompt: "Should I push it to main?", Rule: proseRuleQuestionMark, Shape: ProseShapeConfirm,
		Recommendation: "I recommend pushing the branch now.", Ask: "Should I push it to main?", Source: ProseSourceDeterministic}
	classifierConfirmQuoted = proseMatch{Prompt: "Nothing changes until you approve it.", Rule: proseRuleClassifier, Shape: ProseShapeConfirm,
		Recommendation: "I would inline the helper.", Ask: "Nothing changes until you approve it.", Source: ProseSourceClassifier, ModelStakes: ProseStakesRoutine}
	classifierConfirmBare = proseMatch{Prompt: "Nothing changes until you approve it.", Rule: proseRuleClassifier, Shape: ProseShapeConfirm,
		Ask: "Nothing changes until you approve it.", Source: ProseSourceClassifier, ModelStakes: ProseStakesRoutine}
	preferredChoice = proseMatch{Prompt: "Which approach?", Rule: proseRuleQuestionMark, Shape: ProseShapeChoice, Ask: "Which approach?",
		Options: []proseOption{{Label: "Option A: fast"}, {Label: "Option B: thorough", Recommended: true}}, Source: ProseSourceDeterministic}
	classifierChoice = proseMatch{Prompt: "Which approach?", Rule: proseRuleQuestionMark, Shape: ProseShapeChoice, Ask: "Which approach?",
		Options: []proseOption{{Label: "Option A: fast", Recommended: true}, {Label: "Option B: thorough"}}, Source: ProseSourceClassifier, ModelStakes: ProseStakesRoutine}
	plainChoice = proseMatch{Prompt: "Which approach?", Rule: proseRuleQuestionMark, Shape: ProseShapeChoice, Ask: "Which approach?",
		Options: []proseOption{{Label: "Option A: fast"}, {Label: "Option B: thorough"}}, Source: ProseSourceDeterministic}
	twoPreferredChoice = proseMatch{Prompt: "Which approach?", Rule: proseRuleQuestionMark, Shape: ProseShapeChoice, Ask: "Which approach?",
		Options: []proseOption{{Label: "Option A: fast", Recommended: true}, {Label: "Option B: thorough", Recommended: true}}, Source: ProseSourceDeterministic}
	someMulti = proseMatch{Prompt: "Which of these should I do?", Rule: proseRuleClassifier, Shape: ProseShapeMulti, Ask: "Which of these should I do?",
		Options: []proseOption{{Label: "Fix the flaky test"}, {Label: "Update the docs", Recommended: true}}, Source: ProseSourceClassifier, ModelStakes: ProseStakesRoutine}
	openAskMatch = proseMatch{Prompt: "Which database should it use?", Rule: proseRuleQuestionMark, Shape: ProseShapeOpen,
		Ask: "Which database should it use?", Source: ProseSourceBoth, ModelStakes: ProseStakesRoutine}
)

// What "confident" means, in full: a table over shape, source and recommendation.
func TestProseConfident(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		m    proseMatch
		want bool
	}{
		{"a confirm the detector shaped, quoting a recommendation", routineConfirm, true},
		{"a confirm the detector shaped, with no recommendation to quote", bareConfirm, true},
		{"a confirm only the classifier shaped, quoting a recommendation", classifierConfirmQuoted, true},
		{"a confirm only the classifier shaped, quoting none", classifierConfirmBare, false},
		{"a choice with one option the agent prefers", preferredChoice, true},
		{"a choice the classifier shaped, with one option the agent prefers", classifierChoice, true},
		{"a choice with no stated preference", plainChoice, false},
		{"a choice with two options marked", twoPreferredChoice, false},
		{"a multi, even with an item marked", someMulti, false},
		{"an open question", openAskMatch, false},
	} {
		if got := proseConfident(proseQuestion(c.m, "")); got != c.want {
			t.Errorf("%s: confident = %v, want %v", c.name, got, c.want)
		}
	}
	// Confidence is about the reading, not the stakes: those are the rule of their own.
	if q := proseQuestion(elevatedConfirm, ""); !proseConfident(q) || !notReversible(q) {
		t.Errorf("an elevated confirm: confident %v, not reversible %v", proseConfident(q), notReversible(q))
	}
	if q := proseQuestion(routineConfirm, ""); notReversible(q) {
		t.Error("a routine confirm is not reversible")
	}
	if !notReversible(store.Question{Source: store.QuestionSourceAskUser, Reversibility: store.QuestionReversibilityHardToReverse}) ||
		notReversible(store.Question{Source: store.QuestionSourceAskUser, Reversibility: store.QuestionReversibilityReversible}) ||
		!notReversible(store.Question{Source: store.QuestionSourceProse, Category: "prose"}) {
		t.Error("notReversible: hard_to_reverse and an unreadable prose category are, reversible is not")
	}
}

// Every rung of the ladder under each level: what autopilot does with a new prose
// question of a session Syre runs.
func TestAutopilotLadder(t *testing.T) {
	t.Parallel()
	type outcome int
	const (
		recommended  outcome = iota // rung 1: the agent's own recommendation
		orchestrator                // rung 2: handed to the orchestrator
		staysOpen                   // nobody to decide: it waits for the user, untouched
		waits                       // rung 3: left with the user, and the card says why
	)
	cases := []struct {
		name           string
		m              proseMatch
		noOrchestrator bool
		source         string
		want           outcome
		option, reply  string
	}{
		{name: "routine confirm", m: routineConfirm, want: recommended, option: proseOptionGoAhead,
			reply: "Yes, go ahead with what you recommended: “I recommend renaming the helper first.”"},
		{name: "routine confirm with nothing to quote", m: bareConfirm, want: recommended, option: proseOptionGoAhead, reply: "Yes, go ahead."},
		{name: "routine confirm, no orchestrator needed", m: routineConfirm, noOrchestrator: true, want: recommended, option: proseOptionGoAhead,
			reply: "Yes, go ahead with what you recommended: “I recommend renaming the helper first.”"},
		{name: "choice with a stated preference", m: preferredChoice, want: recommended, option: "option_2", reply: "Go with: Option B: thorough"},
		{name: "classifier's confirm that quotes the recommendation", m: classifierConfirmQuoted, want: recommended, option: proseOptionGoAhead,
			reply: "Yes, go ahead with what you recommended: “I would inline the helper.”"},
		{name: "classifier's confirm that quotes nothing", m: classifierConfirmBare, want: orchestrator},
		{name: "choice without a stated preference", m: plainChoice, want: orchestrator},
		{name: "multi", m: someMulti, want: orchestrator},
		{name: "open question", m: openAskMatch, want: orchestrator},
		{name: "open question with no orchestrator running", m: openAskMatch, noOrchestrator: true, want: staysOpen},
		{name: "routine confirm when the orchestrator answers everything", m: routineConfirm, source: AnswerSourceOrchestrator, want: orchestrator},
		{name: "elevated confirm", m: elevatedConfirm, want: waits},
		{name: "elevated confirm with no orchestrator running", m: elevatedConfirm, noOrchestrator: true, want: waits},
	}
	for _, level := range []string{store.QuestionAutonomyAutoOverride, store.QuestionAutonomyFullAutopilot} {
		for _, c := range cases {
			t.Run(level+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				h := newAutopilotHarness(t, c.noOrchestrator)
				h.settings(Settings{AutonomyLevel: level, AnswerSource: c.source})
				cs := h.chat()
				q := h.ask(cs, c.m)
				d := q.Delegation
				switch c.want {
				case recommended:
					if level == store.QuestionAutonomyAutoOverride {
						// Held for the grace countdown, where the user can override or hold it.
						if q.Status != store.QuestionDelegated || d == nil || d.State != store.DelegationDecided || d.OptionID != c.option ||
							d.DeliverAt == nil || time.Until(*d.DeliverAt) < 9*time.Minute || !h.HasDelegationTimer(q.ID) || len(h.chats.sentTo(cs.ID)) != 0 {
							t.Fatalf("during the grace countdown: status %s delegation %+v sent %q", q.Status, d, h.chats.sentTo(cs.ID))
						}
						h.StopDelegationTimer(q.ID)
						h.DeliverDelegation(t.Context(), q.ID)
						q = h.get(q.ID)
						d = q.Delegation
					}
					if q.Status != store.QuestionAnswered || q.Answer == nil || q.Answer.OptionID != c.option || q.Answer.By != autopilotCause ||
						d == nil || !d.Auto || d.Source != AnswerSourceRecommendation || d.Rule != store.AutopilotRuleProseConfidentRecommendation || d.AutonomyLevel != level {
						t.Fatalf("status %s answer %+v delegation %+v", q.Status, q.Answer, d)
					}
					// The agent reads the hub's own sentence for the option, as after a click.
					if sent := h.chats.sentTo(cs.ID); len(sent) != 1 || sent[0] != c.reply {
						t.Errorf("sent %q, want %q", sent, c.reply)
					}
				case orchestrator:
					if q.Status != store.QuestionDelegated || d == nil || d.State != store.DelegationPending || !d.Auto || d.ChatID != h.orch.ID ||
						d.Source != AnswerSourceOrchestrator || d.Rule != store.AutopilotRuleOrchestrator || d.AutonomyLevel != level || q.Answer != nil {
						t.Fatalf("status %s answer %+v delegation %+v", q.Status, q.Answer, d)
					}
				case staysOpen:
					if q.Status != store.QuestionOpen || d != nil || q.Answer != nil || h.DelegationTimers() != 0 {
						t.Fatalf("status %s answer %+v delegation %+v", q.Status, q.Answer, d)
					}
				case waits:
					if q.Status != store.QuestionOpen || q.Answer != nil || d == nil || d.State != store.DelegationWaiting ||
						d.Stop != store.AutopilotStopNotReversible || d.DeliverAt != nil || d.Note == "" || h.DelegationTimers() != 0 {
						t.Fatalf("status %s answer %+v delegation %+v", q.Status, q.Answer, d)
					}
					if acts := h.timeline.actions(q.SID); len(acts) != 1 || acts[0] != "left_with_user" {
						t.Errorf("recorded %v", acts)
					}
				}
				if c.want != recommended && len(h.chats.sentTo(cs.ID)) != 0 {
					t.Errorf("the agent was sent %q", h.chats.sentTo(cs.ID))
				}
			})
		}
	}
}

// The manual level is untouched: nothing answers, counts down or is recorded, whatever
// the question and whatever the timeout.
func TestAutopilotManualLevelIsUntouched(t *testing.T) {
	t.Parallel()
	h := newAutopilotHarness(t, false)
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyManual, NotReversibleTimeout: NotReversible1m})
	h.SetNotReversibleDelay(time.Millisecond)
	cs := h.chat()
	for _, m := range []proseMatch{routineConfirm, preferredChoice, openAskMatch, elevatedConfirm} {
		q := h.ask(cs, m)
		if q.Status != store.QuestionOpen || q.Delegation != nil || q.Answer != nil {
			t.Fatalf("%s under manual: status %s answer %+v delegation %+v", q.Category, q.Status, q.Answer, q.Delegation)
		}
	}
	h.ResumeDelegations(t.Context())
	time.Sleep(50 * time.Millisecond)
	if h.DelegationTimers() != 0 || len(h.timeline.events) != 0 || len(h.chats.sentTo(cs.ID)) != 0 {
		t.Fatalf("timers %d events %d sent %q", h.DelegationTimers(), len(h.timeline.events), h.chats.sentTo(cs.ID))
	}
	// A question autopilot left waiting loses its countdown when its level turns manual.
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, NotReversibleTimeout: NotReversible1h})
	h.SetNotReversibleDelay(0)
	q := h.ask(cs, elevatedConfirm)
	if q.Delegation == nil || q.Delegation.DeliverAt == nil || !h.HasDelegationTimer(q.ID) {
		t.Fatalf("waiting with a timeout: %+v", q.Delegation)
	}
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyManual})
	if q = h.get(q.ID); q.Status != store.QuestionOpen || q.Delegation.DeliverAt != nil || h.DelegationTimers() != 0 {
		t.Fatalf("after turning manual: status %s delegation %+v timers %d", q.Status, q.Delegation, h.DelegationTimers())
	}
}

// A hard stop is untouched: a permission prompt that tripped a safety valve, a category
// routed human_only, and an agent's own permission prompt get no countdown and no
// answer, with every timeout set.
func TestAutopilotHardStopsAreUntouched(t *testing.T) {
	t.Parallel()
	h := newAutopilotHarness(t, false)
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, NotReversibleTimeout: NotReversible1m})
	h.SetNotReversibleDelay(time.Millisecond)
	cs := h.chat()
	opts := []store.QuestionOption{{ID: "option_1", Label: "Yes", Recommended: true, Kind: protocol.OptionAllowOnce}, {ID: "option_2", Label: "No"}}
	for name, q := range map[string]store.Question{
		"hard-stop permission": {ChatID: cs.ID, Kind: store.QuestionKindPermission, Source: store.QuestionSourceElicitation, Category: "permission",
			HardStop: true, HardStopReason: "outside the workspace", Prompt: "Run rm -rf ~/src?", Options: opts, ElicitationID: "el-1"},
		"human_only category, hard to reverse": {ChatID: cs.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser, Category: "risk",
			Reversibility: store.QuestionReversibilityHardToReverse, Prompt: "Rotate the root keys?", Options: opts, Recommendation: "option_1"},
		"human_only category": {ChatID: cs.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser, Category: "policy",
			Prompt: "Skip the review?", Options: opts, Recommendation: "option_1"},
	} {
		got := h.create(q)
		time.Sleep(30 * time.Millisecond)
		if got = h.get(got.ID); got.Status != store.QuestionOpen || got.Delegation != nil || got.Answer != nil {
			t.Errorf("%s: status %s answer %+v delegation %+v", name, got.Status, got.Answer, got.Delegation)
		}
	}
	h.ResumeDelegations(t.Context())
	if h.DelegationTimers() != 0 {
		t.Errorf("%d countdowns armed", h.DelegationTimers())
	}
}

// "You decide" is the user's to say: the orchestrator answers an open question in
// words, and its answer goes out with the rule that handed the question over.
func TestAutopilotOrchestratorNeverSendsYouDecide(t *testing.T) {
	t.Parallel()
	h := newAutopilotHarness(t, false)
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot})
	cs := h.chat()
	q := h.ask(cs, openAskMatch)
	octx := cause.With(t.Context(), store.Cause{Actor: store.ActorOrchestrator, Source: "mcp", ActorID: h.orch.ID, Confidence: store.ConfidenceCertain})
	if _, err := h.DecideDelegated(octx, h.orch.ID, DecideInput{Question: q.SID, Option: "You decide", Rationale: "It knows best."}); err == nil {
		t.Fatal("the orchestrator sent You decide")
	}
	if got := h.get(q.ID); got.Status != store.QuestionDelegated || got.Delegation.State != store.DelegationPending || got.Delegation.OptionID != "" {
		t.Fatalf("after the refused decision: status %s delegation %+v", got.Status, got.Delegation)
	}
	if _, err := h.DecideDelegated(octx, h.orch.ID, DecideInput{Question: q.SID, Text: "Use SQLite.", Rationale: "The hub already embeds it."}); err != nil {
		t.Fatal(err)
	}
	got := h.get(q.ID)
	if got.Status != store.QuestionAnswered || got.Answer.By.Actor != store.ActorOrchestrator || got.Answer.Text != "Use SQLite." ||
		got.Delegation.Rule != store.AutopilotRuleOrchestrator || got.CheckpointRef == "" {
		t.Fatalf("status %s answer %+v delegation %+v checkpoint %q", got.Status, got.Answer, got.Delegation, got.CheckpointRef)
	}
	if sent := h.chats.sentTo(cs.ID); len(sent) != 1 || !strings.Contains(sent[0], "Use SQLite.") {
		t.Errorf("sent %q", sent)
	}
	if _, meta := h.timeline.event(q.SID, "answered"); meta["rule"] != string(store.AutopilotRuleOrchestrator) {
		t.Errorf("answered meta = %v", meta)
	}
}

// A question the classifier may still give another shape is nobody's until the
// classification ended: autopilot then decides once, on the final reading.
func TestAutopilotWaitsForTheClassifier(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		answer func(string) (string, error)
		check  func(t *testing.T, h *autopilotHarness, cs store.ChatSession, q store.Question)
	}{
		{"the classifier gives the open ask a shape with a preference: answered with it", choiceAnswer,
			func(t *testing.T, h *autopilotHarness, cs store.ChatSession, q store.Question) {
				if q.Status != store.QuestionAnswered || q.Answer.OptionID != "option_1" || q.Category != "prose:question_mark:choice:routine:classifier" ||
					q.Delegation.Rule != store.AutopilotRuleProseConfidentRecommendation {
					t.Fatalf("status %s category %s answer %+v delegation %+v", q.Status, q.Category, q.Answer, q.Delegation)
				}
				if sent := h.chats.sentTo(cs.ID); len(sent) != 1 || sent[0] != "Go with: archive them" {
					t.Errorf("sent %q", sent)
				}
			}},
		{"the classifier fails: the detector's open ask goes to the orchestrator", func(string) (string, error) { return "", errors.New("model unavailable") },
			func(t *testing.T, h *autopilotHarness, cs store.ChatSession, q store.Question) {
				if q.Status != store.QuestionDelegated || q.Category != "prose:question_mark:open:routine:deterministic" || q.Delegation.Rule != store.AutopilotRuleOrchestrator {
					t.Fatalf("status %s category %s delegation %+v", q.Status, q.Category, q.Delegation)
				}
			}},
		{"the classifier raises the stakes: left with the user", func(string) (string, error) {
			return answerJSON(true, "choice", openAsk, []string{"archive them", "leave them in place"}, "0", "", "elevated"), nil
		},
			func(t *testing.T, h *autopilotHarness, cs store.ChatSession, q store.Question) {
				if q.Status != store.QuestionOpen || q.Category != "prose:question_mark:choice:elevated:classifier" || q.Delegation == nil ||
					q.Delegation.Stop != store.AutopilotStopNotReversible || len(h.chats.sentTo(cs.ID)) != 0 {
					t.Fatalf("status %s category %s delegation %+v", q.Status, q.Category, q.Delegation)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newAutopilotHarness(t, false)
			h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot})
			h.shot.answer, h.shot.gate = c.answer, make(chan struct{})
			cs := h.chat()
			h.endTurn(cs, "t1", openAskText)

			// While the classifier is out the question is open and untouched, although an
			// orchestrator is there to take an open ask.
			q := h.latest(cs.ID)
			if q.Status != store.QuestionOpen || q.Delegation != nil || q.Answer != nil || len(h.timeline.actions(q.SID)) != 0 {
				t.Fatalf("while the classifier is out: status %s delegation %+v actions %v", q.Status, q.Delegation, h.timeline.actions(q.SID))
			}
			// Nothing else decides it meanwhile either.
			h.routeNew(t.Context(), q.ID)
			if got := h.get(q.ID); got.Status != store.QuestionOpen || got.Delegation != nil {
				t.Fatalf("routed while the classifier is out: %+v", got.Delegation)
			}
			close(h.shot.gate)
			h.bg.wg.Wait()
			q = h.get(q.ID)
			c.check(t, h, cs, q)
			// Once: one decision is on record.
			if acts := h.timeline.actions(q.SID); len(acts) != 1 {
				t.Errorf("recorded %v, want one decision", acts)
			}
			if len(h.shot.called()) != 1 {
				t.Errorf("%d classifier calls", len(h.shot.called()))
			}
		})
	}

	// With the classifier off nothing is waited for.
	t.Run("the classifier is off: decided at once", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, false)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, ProseClassifier: ProseClassifierOff})
		cs := h.chat()
		h.endTurn(cs, "t1", openAskText)
		if q := h.latest(cs.ID); q.Status != store.QuestionDelegated || q.Delegation.Rule != store.AutopilotRuleOrchestrator || len(h.shot.called()) != 0 {
			t.Fatalf("status %s delegation %+v calls %d", q.Status, q.Delegation, len(h.shot.called()))
		}
	})
}

// A not-reversible question with the timeout unlimited is never answered; with a
// timeout it waits that long from when it was asked, through a hub restart, and is
// then handled as a routine one.
func TestAutopilotNotReversibleTimeout(t *testing.T) {
	t.Parallel()
	t.Run("unlimited never answers", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, false)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot})
		h.SetNotReversibleDelay(time.Millisecond) // nothing to replace: no timeout is set
		cs := h.chat()
		q := h.ask(cs, elevatedConfirm)
		h.start() // the hub restarted
		h.SetNotReversibleDelay(time.Millisecond)
		h.ResumeDelegations(t.Context())
		time.Sleep(80 * time.Millisecond)
		if got := h.get(q.ID); got.Status != store.QuestionOpen || got.Answer != nil || got.Delegation.DeliverAt != nil || h.DelegationTimers() != 0 {
			t.Fatalf("status %s answer %+v delegation %+v timers %d", got.Status, got.Answer, got.Delegation, h.DelegationTimers())
		}
	})

	t.Run("the deadline is the question's created time plus the timeout", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, false)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyAutoOverride, NotReversibleTimeout: NotReversible5m})
		cs := h.chat()
		q := h.ask(cs, elevatedConfirm)
		want := func(d time.Duration) {
			t.Helper()
			got := h.get(q.ID)
			if got.Status != store.QuestionOpen || got.Delegation == nil || got.Delegation.DeliverAt == nil ||
				!got.Delegation.DeliverAt.Equal(got.CreatedAt.Add(d)) || !h.HasDelegationTimer(q.ID) {
				t.Fatalf("deadline %+v, want created %s + %s", got.Delegation, got.CreatedAt, d)
			}
		}
		want(5 * time.Minute)
		// A change of the setting moves it, still counted from when the question was asked.
		h.settings(Settings{NotReversibleTimeout: NotReversible1h})
		want(time.Hour)
		h.start()
		h.ResumeDelegations(t.Context())
		want(time.Hour)
		h.settings(Settings{NotReversibleTimeout: NotReversibleUnlimited})
		if got := h.get(q.ID); got.Delegation.DeliverAt != nil || h.DelegationTimers() != 0 {
			t.Fatalf("after unlimited: %+v timers %d", got.Delegation, h.DelegationTimers())
		}
	})

	for _, level := range []string{store.QuestionAutonomyAutoOverride, store.QuestionAutonomyFullAutopilot} {
		t.Run(level+": answers after the timeout, across a restart", func(t *testing.T) {
			t.Parallel()
			h := newAutopilotHarness(t, false)
			h.settings(Settings{AutonomyLevel: level, NotReversibleTimeout: NotReversible1m, DelegationGraceSeconds: 1})
			h.SetNotReversibleDelay(400 * time.Millisecond)
			cs := h.chat()
			q := h.ask(cs, elevatedConfirm)
			if q.Status != store.QuestionOpen || q.Delegation == nil || q.Delegation.DeliverAt == nil || !h.HasDelegationTimer(q.ID) {
				t.Fatalf("waiting: status %s delegation %+v", q.Status, q.Delegation)
			}
			// The hub restarts before the wait is over: nothing was only in memory.
			h.start()
			if h.DelegationTimers() != 0 {
				t.Fatal("a new hub starts with timers armed")
			}
			h.SetNotReversibleDelay(400 * time.Millisecond)
			h.ResumeDelegations(t.Context())
			if got := h.get(q.ID); got.Status != store.QuestionOpen || !h.HasDelegationTimer(q.ID) {
				t.Fatalf("after the restart: status %s timers %d", got.Status, h.DelegationTimers())
			}
			h.until("the answer after the timeout", func() bool { return h.get(q.ID).Status == store.QuestionAnswered })
			got := h.get(q.ID)
			if got.Answer.OptionID != proseOptionGoAhead || got.Answer.By != autopilotCause || got.Delegation.Rule != store.AutopilotRuleNotReversibleTimeout ||
				got.Delegation.Source != AnswerSourceRecommendation || got.Answer.At.Before(got.CreatedAt.Add(400*time.Millisecond)) {
				t.Fatalf("answer %+v delegation %+v created %s", got.Answer, got.Delegation, got.CreatedAt)
			}
			h.until("the reply", func() bool { return len(h.chats.sentTo(cs.ID)) == 1 })
			if sent := h.chats.sentTo(cs.ID); sent[0] != "Yes, go ahead with what you recommended: “I recommend pushing the branch now.”" {
				t.Errorf("sent %q", sent)
			}
			if _, meta := h.timeline.event(q.SID, "answered"); meta["rule"] != string(store.AutopilotRuleNotReversibleTimeout) {
				t.Errorf("answered meta = %v", meta)
			}
		})
	}

	t.Run("after the timeout an ask without a recommendation goes to the orchestrator", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, false)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, NotReversibleTimeout: NotReversible1m})
		h.SetNotReversibleDelay(20 * time.Millisecond)
		cs := h.chat()
		m := openAskMatch
		m.ModelStakes = ProseStakesElevated
		q := h.ask(cs, m)
		h.until("the hand-over", func() bool { return h.get(q.ID).Status == store.QuestionDelegated })
		if d := h.get(q.ID).Delegation; d.State != store.DelegationPending || d.Rule != store.AutopilotRuleNotReversibleTimeout || d.Source != AnswerSourceOrchestrator {
			t.Fatalf("delegation %+v", d)
		}
	})

	t.Run("after the timeout, with nobody to decide, it stays with the user for good", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, true)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, NotReversibleTimeout: NotReversible1m})
		h.SetNotReversibleDelay(20 * time.Millisecond)
		cs := h.chat()
		m := openAskMatch
		m.ModelStakes = ProseStakesElevated
		q := h.ask(cs, m)
		h.until("the wait to end", func() bool { return h.get(q.ID).Delegation.State == store.DelegationFailed })
		h.settings(Settings{NotReversibleTimeout: NotReversible5m})
		if got := h.get(q.ID); got.Status != store.QuestionOpen || got.Delegation.DeliverAt != nil || got.Delegation.Note == "" || h.DelegationTimers() != 0 {
			t.Fatalf("status %s delegation %+v timers %d", got.Status, got.Delegation, h.DelegationTimers())
		}
	})

	t.Run("an ask_user question marked hard_to_reverse follows the same rule", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, false)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, NotReversibleTimeout: NotReversible1m})
		h.SetNotReversibleDelay(150 * time.Millisecond)
		cs := h.chat()
		ask := store.Question{ChatID: cs.ID, WorkerID: cs.WorkerID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
			Category: "implementation", Reversibility: store.QuestionReversibilityHardToReverse, Prompt: "Drop the legacy table?",
			Recommendation: "option_1", Rationale: "Nothing reads it.",
			Options: []store.QuestionOption{{ID: "option_1", Label: "Drop it", Recommended: true}, {ID: "option_2", Label: "Keep it"}}}
		created, err := h.st.CreateQuestion(t.Context(), ask)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := h.TryImmediateAutopilot(t.Context(), created, true); ok {
			t.Fatal("full autopilot answered a hard_to_reverse question at once")
		}
		h.AfterCreated(created)
		if got := h.get(created.ID); got.Status != store.QuestionOpen || got.Delegation == nil || got.Delegation.Stop != store.AutopilotStopNotReversible || got.Delegation.DeliverAt == nil {
			t.Fatalf("waiting: status %s delegation %+v", got.Status, got.Delegation)
		}
		h.until("the answer after the timeout", func() bool { return h.get(created.ID).Status == store.QuestionAnswered })
		if got := h.get(created.ID); got.Answer.OptionID != "option_1" || got.Delegation.Rule != store.AutopilotRuleNotReversibleTimeout {
			t.Fatalf("answer %+v delegation %+v", got.Answer, got.Delegation)
		}
	})
}

// Hold stops the wait of a not-reversible question; Resume lets it run out; an answer
// of the user's ends it.
func TestAutopilotHoldStopsTheNotReversibleWait(t *testing.T) {
	t.Parallel()
	h := newAutopilotHarness(t, false)
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, NotReversibleTimeout: NotReversible1m})
	h.SetNotReversibleDelay(300 * time.Millisecond)
	cs := h.chat()
	q := h.ask(cs, elevatedConfirm)
	held, err := h.Hold(t.Context(), q.ID)
	if err != nil || held.Delegation.HeldAt == nil || held.Delegation.HeldRemainingMS <= 0 || h.DelegationTimers() != 0 {
		t.Fatalf("hold: %+v timers %d (err %v)", held.Delegation, h.DelegationTimers(), err)
	}
	// Held through the deadline, a restart and a change of the settings.
	h.start()
	h.SetNotReversibleDelay(300 * time.Millisecond)
	h.ResumeDelegations(t.Context())
	h.settings(Settings{NotReversibleTimeout: NotReversible5m})
	time.Sleep(450 * time.Millisecond)
	if got := h.get(q.ID); got.Status != store.QuestionOpen || got.Delegation.HeldAt == nil || h.DelegationTimers() != 0 || len(h.chats.sentTo(cs.ID)) != 0 {
		t.Fatalf("held: status %s delegation %+v timers %d", got.Status, got.Delegation, h.DelegationTimers())
	}
	if _, err := h.Resume(t.Context(), q.ID); err != nil {
		t.Fatal(err)
	}
	h.until("the answer after Resume", func() bool { return h.get(q.ID).Status == store.QuestionAnswered })

	// The user's own answer ends the wait, and nothing of it stays on the receipt.
	q2 := h.ask(cs, elevatedConfirm)
	if _, err := h.Answer(userCtx(t.Context()), q2.ID, AnswerInput{OptionID: proseOptionNo}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(450 * time.Millisecond)
	if got := h.get(q2.ID); got.Status != store.QuestionAnswered || got.Answer.By.Actor != store.ActorUser || got.Answer.OptionID != proseOptionNo ||
		got.Delegation != nil || h.DelegationTimers() != 0 {
		t.Fatalf("answered by the user: answer %+v delegation %+v timers %d", got.Answer, got.Delegation, h.DelegationTimers())
	}
}

// An observed session's questions are never autopilot's. Once the session is adopted
// its open question, and every later one, is a managed session's like any other; an
// "Adopt and reply" is the user answering, so autopilot keeps out of it.
func TestAutopilotObservedNeverAdoptedYes(t *testing.T) {
	t.Parallel()
	const confirmText = "The fix is a two-line change in the retry loop: reset the backoff after a success. Say go to implement that fix."
	observedTask := func(h *autopilotHarness, ext string) store.Task {
		t.Helper()
		if err := h.st.UpsertWorker(t.Context(), store.Worker{ID: "w1", Name: "w1", Status: store.WorkerOnline, Agents: []string{"claude"}}); err != nil {
			t.Fatal(err)
		}
		id, _, err := h.st.UpsertExternalTask(t.Context(), store.Task{ExternalID: ext, WorkerID: "w1", Agent: "claude", Origin: protocol.TaskOriginExternal,
			Status: protocol.TaskStatusIdle, Title: "observed", ProjectID: store.DefaultProjectID}, store.ConversationSame)
		if err != nil {
			t.Fatal(err)
		}
		task, err := h.st.GetTask(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	for _, level := range []string{store.QuestionAutonomyAutoOverride, store.QuestionAutonomyFullAutopilot} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			h := newAutopilotHarness(t, false)
			h.settings(Settings{AutonomyLevel: level, NotReversibleTimeout: NotReversible1m})
			h.SetNotReversibleDelay(time.Millisecond)
			task := observedTask(h, "ext-1")
			q, pending := h.SyncObservedIdle(t.Context(), task, "acct-claude", confirmText, true)
			if !pending || q.Category != "prose:handoff_phrase:confirm:routine:deterministic" {
				t.Fatalf("observed question: %+v pending %v", q, pending)
			}
			// Nothing of autopilot touches it, by any road.
			h.routeNew(t.Context(), q.ID)
			h.ResumeDelegations(t.Context())
			if _, ok := h.AutoAnswerByRecommendation(t.Context(), q, level, 0, false, store.AutopilotRuleProseConfidentRecommendation); ok {
				t.Fatal("the recommendation answered an observed question")
			}
			if _, err := h.Answer(cause.With(t.Context(), autopilotCause), q.ID, AnswerInput{OptionID: proseOptionGoAhead}); !errors.Is(err, ErrObservedNeedsAdopt) {
				t.Fatalf("answering an observed question: %v", err)
			}
			if _, err := h.DelegateWithLevel(t.Context(), q.ID, true, level, store.AutopilotRuleOrchestrator); !errors.Is(err, ErrObservedNeedsAdopt) {
				t.Fatalf("delegating an observed question: %v", err)
			}
			if got := h.get(q.ID); got.Status != store.QuestionOpen || got.Delegation != nil || got.Answer != nil || h.DelegationTimers() != 0 ||
				len(h.timeline.actions(q.SID)) != 0 {
				t.Fatalf("an observed question under %s: status %s answer %+v delegation %+v", level, got.Status, got.Answer, got.Delegation)
			}
		})
	}

	t.Run("observed: untouched until adopted, then autopilot's", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, false)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot})
		task := observedTask(h, "ext-2")
		q, _ := h.SyncObservedIdle(t.Context(), task, "acct-claude", confirmText, true)
		time.Sleep(30 * time.Millisecond)
		if got := h.get(q.ID); got.Status != store.QuestionOpen || got.Delegation != nil || got.Answer != nil || len(h.timeline.actions(q.SID)) != 0 {
			t.Fatalf("while observed: status %s answer %+v delegation %+v", got.Status, got.Answer, got.Delegation)
		}
		// The user adopts the session (the Adopt button): its open question is the chat's now.
		cs := h.chat()
		h.TransferObservedToChat(t.Context(), task.ID, cs)
		got := h.get(q.ID)
		if got.ChatID != cs.ID || got.Status != store.QuestionAnswered || got.Answer.By != autopilotCause || got.Answer.OptionID != proseOptionGoAhead ||
			got.Delegation.Rule != store.AutopilotRuleProseConfidentRecommendation {
			t.Fatalf("after adoption: chat %q status %s answer %+v delegation %+v", got.ChatID, got.Status, got.Answer, got.Delegation)
		}
		if sent := h.chats.sentTo(cs.ID); len(sent) != 1 || !strings.HasPrefix(sent[0], "Yes, go ahead") {
			t.Fatalf("sent %q", sent)
		}
		// And a question the adopted chat asks later.
		h.endTurn(cs, "t9", "Which approach do you prefer?\n\n- Option A: fast\n- Option B: thorough\n\nI recommend Option A.")
		if later := h.latest(cs.ID); later.ID == q.ID || later.Status != store.QuestionAnswered || later.Answer.By != autopilotCause || later.Answer.OptionID != "option_1" {
			t.Fatalf("a later question of the adopted chat: %+v", later)
		}
	})

	t.Run("adopt and reply: the user's answer, not autopilot's", func(t *testing.T) {
		t.Parallel()
		h := newAutopilotHarness(t, false)
		h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot})
		task := observedTask(h, "ext-3")
		q, _ := h.SyncObservedIdle(t.Context(), task, "acct-claude", confirmText, true)
		h.observed.chat = h.chat()
		res, code, err := h.AdoptAndReply(userCtx(t.Context()), q.ID, AdoptReplyInput{OptionID: proseOptionNo})
		if err != nil || code != http.StatusOK || res.Question == nil {
			t.Fatalf("adopt and reply: %d %v %+v", code, err, res)
		}
		got := h.get(q.ID)
		if got.Status != store.QuestionAnswered || got.Answer.By.Actor != store.ActorUser || got.Answer.OptionID != proseOptionNo || got.Delegation != nil {
			t.Fatalf("answer %+v delegation %+v", got.Answer, got.Delegation)
		}
		if sent := h.chats.sentTo(h.observed.chat.ID); len(sent) != 1 || !strings.HasPrefix(sent[0], "No, don't do that.") {
			t.Fatalf("sent %q", sent)
		}
	})
}

// The loop cap: after N automatic answers in a row in one session the next question
// stops for the user and says why; a message or an answer of the user's starts the
// count again; and the count is read from the stored questions, so a restart keeps it.
func TestAutopilotLoopCap(t *testing.T) {
	t.Parallel()
	h := newAutopilotHarness(t, false)
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot, AutopilotLoopCap: 2})
	cs, other := h.chat(), h.chat()
	answered := func(q store.Question) {
		t.Helper()
		if q.Status != store.QuestionAnswered || q.Answer.By != autopilotCause {
			t.Fatalf("%s: status %s answer %+v delegation %+v", q.SID, q.Status, q.Answer, q.Delegation)
		}
	}
	capped := func(q store.Question) {
		t.Helper()
		if q.Status != store.QuestionOpen || q.Answer != nil || q.Delegation == nil || q.Delegation.State != store.DelegationWaiting ||
			q.Delegation.Stop != store.AutopilotStopLoopCap || q.Delegation.Note != "Autopilot answered 2 in a row: checking in" || q.Delegation.DeliverAt != nil {
			t.Fatalf("%s: status %s answer %+v delegation %+v", q.SID, q.Status, q.Answer, q.Delegation)
		}
	}

	// Two answers: one by the recommendation, one by the orchestrator.
	answered(h.ask(cs, routineConfirm))
	q2 := h.ask(cs, openAskMatch)
	octx := cause.With(t.Context(), store.Cause{Actor: store.ActorOrchestrator, Source: "mcp", ActorID: h.orch.ID, Confidence: store.ConfidenceCertain})
	if _, err := h.DecideDelegated(octx, h.orch.ID, DecideInput{Question: q2.SID, Text: "Use SQLite.", Rationale: "Embedded already."}); err != nil {
		t.Fatal(err)
	}
	if got := h.get(q2.ID); got.Status != store.QuestionAnswered || got.Answer.By.Actor != store.ActorOrchestrator {
		t.Fatalf("the orchestrator's answer: %+v", got.Answer)
	}
	if n := h.autopilotStreak(t.Context(), cs.ID); n != 2 {
		t.Fatalf("streak = %d, want 2", n)
	}
	// The third stops, with the reason on the card and in the audit; another session is
	// not held back by this one.
	q3 := h.ask(cs, routineConfirm)
	capped(q3)
	if e, meta := h.timeline.event(q3.SID, "left_with_user"); e.Cause != autopilotCause || meta["stop"] != string(store.AutopilotStopLoopCap) ||
		!strings.Contains(e.Summary, "Autopilot answered 2 in a row: checking in") {
		t.Errorf("event %+v meta %v", e, meta)
	}
	v := h.View(t.Context(), h.NewViewContext(), q3, false)
	if v.Delegation == nil || v.Delegation.Note != "Autopilot answered 2 in a row: checking in" {
		t.Errorf("view delegation = %+v", v.Delegation)
	}
	answered(h.ask(other, routineConfirm))
	// So does a fourth, by any rung, also after a restart.
	h.start()
	if n := h.autopilotStreak(t.Context(), cs.ID); n != 2 {
		t.Fatalf("streak after a restart = %d, want 2", n)
	}
	capped(h.ask(cs, openAskMatch))
	if _, ok := h.TryImmediateAutopilot(t.Context(), store.Question{ChatID: cs.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Category: "implementation", Recommendation: "option_1", Options: []store.QuestionOption{{ID: "option_1", Label: "Yes", Recommended: true}, {ID: "option_2", Label: "No"}}}, true); ok {
		t.Fatal("an ask_user question was answered at once past the loop cap")
	}

	// The user answers the stopped question: the count starts again.
	if _, err := h.Answer(userCtx(t.Context()), q3.ID, AnswerInput{OptionID: proseOptionGoAhead}); err != nil {
		t.Fatal(err)
	}
	if got := h.get(q3.ID); got.Delegation != nil || got.Answer.By.Actor != store.ActorUser {
		t.Fatalf("answered by the user: answer %+v delegation %+v", got.Answer, got.Delegation)
	}
	answered(h.ask(cs, routineConfirm))
	q6 := h.ask(cs, preferredChoice)
	answered(q6)
	capped(h.ask(cs, routineConfirm))

	// A turn Syre started is no word of the user's; a message of the user's is.
	h.CloseProseOnTurnStart(t.Context(), cs.ID, "Yes, go ahead.", autopilotCause)
	if n := h.autopilotStreak(t.Context(), cs.ID); n != 2 {
		t.Fatalf("streak after a turn Syre started = %d, want 2", n)
	}
	h.CloseProseOnTurnStart(t.Context(), cs.ID, "Carry on, but keep the commits small.", store.Cause{Actor: store.ActorUser, Source: store.SourceUI})
	if n := h.autopilotStreak(t.Context(), cs.ID); n != 0 {
		t.Fatalf("streak after the user's message = %d, want 0", n)
	}
	h.start() // the reset survives a restart too
	answered(h.ask(cs, routineConfirm))

	// An override of an automatic answer is the user's word as well.
	q9 := h.ask(cs, routineConfirm)
	answered(q9)
	if _, err := h.Answer(userCtx(t.Context()), q9.ID, AnswerInput{OptionID: proseOptionNo}); err != nil {
		t.Fatal(err)
	}
	if n := h.autopilotStreak(t.Context(), cs.ID); n != 0 {
		t.Fatalf("streak after an override = %d, want 0", n)
	}
	// And so is a dismissal.
	answered(h.ask(cs, routineConfirm))
	answered(h.ask(cs, routineConfirm))
	q12 := h.ask(cs, routineConfirm)
	capped(q12)
	if _, err := h.Dismiss(userCtx(t.Context()), q12.ID); err != nil {
		t.Fatal(err)
	}
	answered(h.ask(cs, routineConfirm))
}

// The loop cap's count, question by question.
func TestAutopilotStreakStep(t *testing.T) {
	t.Parallel()
	auto := &store.QuestionDelegation{Auto: true, Source: AnswerSourceRecommendation}
	system, user := store.Cause{Actor: store.ActorSystem}, store.Cause{Actor: store.ActorUser}
	for _, c := range []struct {
		name string
		q    store.Question
		want streakStep
	}{
		{"an answer by the recommendation", store.Question{Status: store.QuestionAnswered, Answer: &store.QuestionAnswer{By: system}, Delegation: auto}, streakCount},
		{"an answer by the orchestrator, handed over by a rule", store.Question{Status: store.QuestionAnswered, Answer: &store.QuestionAnswer{By: store.Cause{Actor: store.ActorOrchestrator}},
			Delegation: &store.QuestionDelegation{Auto: true, Source: AnswerSourceOrchestrator}}, streakCount},
		{"an answer by the orchestrator the user handed it to", store.Question{Status: store.QuestionAnswered, Answer: &store.QuestionAnswer{By: store.Cause{Actor: store.ActorOrchestrator}},
			Delegation: &store.QuestionDelegation{Source: AnswerSourceOrchestrator}}, streakEnd},
		{"an automatic answer the user's message followed", store.Question{Status: store.QuestionAnswered, Answer: &store.QuestionAnswer{By: system},
			Delegation: &store.QuestionDelegation{Auto: true, HumanTurnAfter: true}}, streakEnd},
		{"the user's answer", store.Question{Status: store.QuestionAnswered, Answer: &store.QuestionAnswer{By: user}}, streakEnd},
		{"the user's override", store.Question{Status: store.QuestionAnswered, Answer: &store.QuestionAnswer{By: user}, Delegation: auto}, streakEnd},
		{"a dismissal", store.Question{Status: store.QuestionDismissed}, streakEnd},
		{"an auto-approved permission", store.Question{Kind: store.QuestionKindPermission, Status: store.QuestionAnswered, Answer: &store.QuestionAnswer{By: system}, Delegation: auto}, streakSkip},
		{"an open question", store.Question{Status: store.QuestionOpen}, streakSkip},
		{"a delegated question", store.Question{Status: store.QuestionDelegated, Delegation: auto}, streakSkip},
		{"an expired question", store.Question{Status: store.QuestionExpired}, streakSkip},
		{"a cancelled question", store.Question{Status: store.QuestionCanceled}, streakSkip},
	} {
		if got := autopilotStreakStep(c.q); got != c.want {
			t.Errorf("%s: step %d, want %d", c.name, got, c.want)
		}
	}
}

// An automatic answer is on record like any other: by the system through autopilot,
// naming the rule that fired, in the Decisions log and on the receipt, with a
// checkpoint to revert to.
func TestAutopilotAuditAndRevert(t *testing.T) {
	t.Parallel()
	h := newAutopilotHarness(t, false)
	h.settings(Settings{AutonomyLevel: store.QuestionAutonomyFullAutopilot})
	cs := h.chat()
	q := h.ask(cs, routineConfirm)
	if q.Status != store.QuestionAnswered || q.CheckpointRef != "refs/syre/decisions/"+q.SID || q.CheckpointWorkdir != cs.Cwd {
		t.Fatalf("status %s checkpoint %q in %q", q.Status, q.CheckpointRef, q.CheckpointWorkdir)
	}
	e, meta := h.timeline.event(q.SID, "answered")
	if e.Cause != autopilotCause || e.Kind != store.EventKindQuestion || e.ChatID != cs.ID ||
		meta["rule"] != string(store.AutopilotRuleProseConfidentRecommendation) || meta["source"] != AnswerSourceRecommendation ||
		meta["autonomy_level"] != store.QuestionAutonomyFullAutopilot || meta["option_id"] != proseOptionGoAhead {
		t.Fatalf("event %+v meta %v", e, meta)
	}
	if e.MetaJSON != audit.Meta(meta) && !strings.Contains(e.MetaJSON, `"rule":"prose_confident_recommendation"`) {
		t.Errorf("meta json = %s", e.MetaJSON)
	}
	log, err := h.Decisions(t.Context(), 30, "")
	if err != nil || len(log) != 1 || log[0].ID != q.ID || log[0].Delegation.Rule != store.AutopilotRuleProseConfidentRecommendation ||
		log[0].Delegation.State != store.DelegationDelivered || log[0].Answer.By != autopilotCause {
		t.Fatalf("decisions log: %+v (err %v)", log, err)
	}

	// Revert & re-run: the checkout goes back to the checkpoint and the user's answer
	// goes to the agent.
	got, err := h.Revert(userCtx(t.Context()), q.ID, AnswerInput{OptionID: proseOptionNo, Text: "Keep the name."})
	if err != nil {
		t.Fatal(err)
	}
	if got.Answer.By.Actor != store.ActorUser || !got.Answer.Reverted || got.Answer.OptionID != proseOptionNo || got.Delegation.State != store.DelegationOverridden ||
		got.Delegation.Rule != store.AutopilotRuleProseConfidentRecommendation {
		t.Fatalf("reverted: answer %+v delegation %+v", got.Answer, got.Delegation)
	}
	if len(h.links.reverts) != 1 || h.links.reverts[0] != q.CheckpointRef {
		t.Errorf("reverts = %v", h.links.reverts)
	}
	if acts := h.timeline.actions(q.SID); fmt.Sprint(acts) != "[answered reverted]" {
		t.Errorf("recorded %v", acts)
	}
	if _, err := h.Revert(userCtx(t.Context()), q.ID, AnswerInput{OptionID: proseOptionGoAhead}); !errors.Is(err, ErrReverted) {
		t.Errorf("a second revert: %v", err)
	}
}

// The settings take exactly the seven timeouts and a loop cap of 1 to 50, keep both
// when left out, and store them with the other question settings.
func TestAutopilotSettings(t *testing.T) {
	t.Parallel()
	s, st := newTestService(t)
	ctx := t.Context()
	if got := s.Settings(ctx); got.NotReversibleTimeout != NotReversibleUnlimited || got.AutopilotLoopCap != 5 {
		t.Fatalf("defaults: %+v", got)
	}
	want := map[NotReversibleTimeout]time.Duration{NotReversible1h: time.Hour, NotReversible30m: 30 * time.Minute, NotReversible15m: 15 * time.Minute,
		NotReversible10m: 10 * time.Minute, NotReversible5m: 5 * time.Minute, NotReversible1m: time.Minute, NotReversibleUnlimited: 0}
	for v, d := range want {
		got, err := s.SaveSettings(ctx, Settings{NotReversibleTimeout: v, AutopilotLoopCap: 7})
		if err != nil || got.NotReversibleTimeout != v || got.AutopilotLoopCap != 7 {
			t.Fatalf("%s: %+v (err %v)", v, got, err)
		}
		if dur, timed := v.Duration(); dur != d || timed != (v != NotReversibleUnlimited) || !v.Valid() {
			t.Errorf("%s: duration %s timed %v", v, dur, timed)
		}
	}
	for _, bad := range []NotReversibleTimeout{"2h", "45m", "60", "never", "0s", "1M"} {
		if _, err := s.SaveSettings(ctx, Settings{NotReversibleTimeout: bad}); err == nil || bad.Valid() {
			t.Errorf("timeout %q accepted", bad)
		}
	}
	for _, bad := range []int{-1, 51, 1000} {
		if _, err := s.SaveSettings(ctx, Settings{AutopilotLoopCap: bad}); err == nil {
			t.Errorf("loop cap %d accepted", bad)
		}
	}
	for _, ok := range []int{1, 50} {
		if got, err := s.SaveSettings(ctx, Settings{AutopilotLoopCap: ok}); err != nil || got.AutopilotLoopCap != ok {
			t.Errorf("loop cap %d: %+v (err %v)", ok, got, err)
		}
	}
	// Left out, both keep their values; they are stored with the other question settings.
	if _, err := s.SaveSettings(ctx, Settings{NotReversibleTimeout: NotReversible10m, AutopilotLoopCap: 9}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.SaveSettings(ctx, Settings{AutonomyLevel: store.QuestionAutonomyAutoOverride}); err != nil || got.NotReversibleTimeout != NotReversible10m || got.AutopilotLoopCap != 9 {
		t.Fatalf("left out: %+v (err %v)", got, err)
	}
	saved, err := st.GetAllSettings(ctx)
	if err != nil || saved["question_not_reversible_timeout"] != "10m" || saved["question_autopilot_loop_cap"] != "9" {
		t.Fatalf("stored: %v (err %v)", saved, err)
	}
	for _, gone := range []string{"question_auto_answer_hard_to_reverse", "question_safety_valve"} {
		if _, ok := saved[gone]; ok {
			t.Errorf("setting %s is still written", gone)
		}
	}
	// A stored value outside the set reads as the default.
	if err := st.SetSettings(ctx, map[string]string{"question_not_reversible_timeout": "2h", "question_autopilot_loop_cap": "99"}); err != nil {
		t.Fatal(err)
	}
	if got := s.Settings(ctx); got.NotReversibleTimeout != NotReversibleUnlimited || got.AutopilotLoopCap != 5 {
		t.Errorf("out-of-set stored values: %+v", got)
	}
}
