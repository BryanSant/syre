package question

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Prose question detection (SYR-5X5NK): when an agent ends a turn normally without
// calling ask_user or raising a native elicitation, inspect the scrubbed closing tail
// of its final message. If it is asking the user a question or explicitly waiting for
// confirmation/input, create a persistent Needs-you question (source = "prose") that
// auto-closes on reply and can be dismissed with one click if it was a false positive.
// The detector is in prose_detect.go; this file raises, closes and answers the questions.

// proseTurnPrefix starts the ElicitationID of a prose question raised for a chat turn.
const proseTurnPrefix = "prose:"

// proseCategoryPrefix starts the Category of a prose question: "prose:<rule>:<shape>".
const proseCategoryPrefix = "prose:"

// The option ids of a confirm, and the one option of an open question. A choice's
// options are "option_1", "option_2", ….
const (
	proseOptionGoAhead   = "go_ahead"
	proseOptionNo        = "no"
	proseOptionYouDecide = "you_decide"
)

// proseCategory is the Category of a prose question found by rule with shape.
func proseCategory(rule ProseRule, shape ProseShape) string {
	return proseCategoryPrefix + string(rule) + ":" + string(shape)
}

// ParseProseCategory reads the rule and shape of a prose question from its Category
// (ok false when category is not a prose question's).
func ParseProseCategory(category string) (rule ProseRule, shape ProseShape, ok bool) {
	rest, found := strings.CutPrefix(category, proseCategoryPrefix)
	if !found {
		return "", "", false
	}
	r, s, _ := strings.Cut(rest, ":")
	switch rule = ProseRule(r); rule {
	case proseRuleQuestionMark, proseRuleHandoffPhrase, proseRuleRecommendation, proseRuleNextStep:
	default:
		return "", "", false
	}
	switch shape = ProseShape(s); shape {
	case ProseShapeConfirm, ProseShapeChoice, ProseShapeOpen:
		return rule, shape, true
	}
	return "", "", false
}

// proseQuestion is the question a detected prose question is stored as, without where
// it was asked: prompt, context, category (rule and shape) and the one-click options.
// A typed answer is always accepted.
func proseQuestion(m proseMatch) store.Question {
	q := store.Question{
		Kind:      store.QuestionKindQuestion,
		Source:    store.QuestionSourceProse,
		Prompt:    m.Prompt,
		Context:   m.Context,
		AllowText: true,
		Category:  proseCategory(m.Rule, m.Shape),
	}
	switch m.Shape {
	case ProseShapeConfirm:
		// "Go ahead" carries the agent's recommendation verbatim as what it leads to: the
		// card shows it under the option and the reply quotes it (proseReplyText).
		q.Options = []store.QuestionOption{
			{ID: proseOptionGoAhead, Label: "Go ahead", Consequence: m.Recommendation, Recommended: true},
			{ID: proseOptionNo, Label: "No", Consequence: "Tells the agent not to, and to wait for your next instruction."},
		}
		q.Recommendation = proseOptionGoAhead
	case ProseShapeChoice:
		for i, o := range m.Options {
			id := fmt.Sprintf("option_%d", i+1)
			q.Options = append(q.Options, store.QuestionOption{ID: id, Label: o.Label, Recommended: o.Recommended})
			if o.Recommended {
				q.Recommendation = id
			}
		}
	case ProseShapeOpen:
		// Nothing to pick, so the typed answer leads; "You decide" hands the question back.
		q.Options = []store.QuestionOption{
			{ID: proseOptionYouDecide, Label: "You decide", Consequence: "Tells the agent to use its own judgement and continue."},
		}
	}
	return q
}

// TurnAssistantText returns the final assistant prose of ev's turn (before ev.Seq).
func (s *Service) TurnAssistantText(ctx context.Context, chatID string, ev protocol.AgentChatEvent) string {
	evs, err := s.store.ListChatEventsBefore(ctx, chatID, ev.Seq, 100)
	if err != nil || len(evs) == 0 {
		return ""
	}
	// Walk backward from the event right before turn_end, stopping at the start of this turn.
	var (
		lastMsg string
		deltas  []string
	)
	for i := len(evs) - 1; i >= 0; i-- {
		ce := evs[i]
		if ev.TurnID != "" && ce.TurnID != "" && ce.TurnID != ev.TurnID {
			break
		}
		if ce.Kind == protocol.EventTurnEnd || ce.Kind == protocol.EventError || ce.BeginsTurn() {
			break
		}
		if ce.Kind != protocol.EventMessage && ce.Kind != protocol.EventMessageDelta {
			continue
		}
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(ce.JSON), &body) != nil || body.Text == "" {
			continue
		}
		if ce.Kind == protocol.EventMessage {
			lastMsg = body.Text
			break
		}
		deltas = append(deltas, body.Text)
	}
	if lastMsg != "" {
		return lastMsg
	}
	if len(deltas) == 0 {
		return ""
	}
	var b strings.Builder
	for i := len(deltas) - 1; i >= 0; i-- {
		b.WriteString(deltas[i])
	}
	return b.String()
}

// CreateFromProse inspects a completed agent turn and, if its closing prose
// asks the user a question without an existing open ask_user/elicitation question, creates
// a Needs-you question with source = "prose".
func (s *Service) CreateFromProse(ctx context.Context, cs store.ChatSession, ev protocol.AgentChatEvent) {
	if cs.QuestionID != "" || cs.Backend != store.ChatBackendAgent {
		return
	}
	if ev.StopReason != "" && ev.StopReason != protocol.StopEndTurn {
		return
	}
	if cs.Origin == store.ChatOriginReview {
		return
	}
	text := s.TurnAssistantText(ctx, cs.ID, ev)
	if strings.TrimSpace(text) == "" {
		return
	}
	match, ok := detectProseQuestion(text)
	if !ok {
		return
	}

	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		ChatID:   cs.ID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	})
	if err != nil {
		s.mu.Unlock()
		return
	}
	var staleProse []store.Question
	for _, e := range existing {
		if e.Source != store.QuestionSourceProse {
			// An explicit ask_user or native elicitation is already open: don't duplicate.
			s.mu.Unlock()
			return
		}
		staleProse = append(staleProse, e)
	}
	now := time.Now().UTC()
	for _, old := range staleProse {
		old.Status = store.QuestionExpired
		old.ClosedAt = &now
		if old.Delegation != nil && old.Delegation.State == store.DelegationPending {
			old.Delegation.State, old.Delegation.Note = store.DelegationFailed, "replaced by a newer reply"
		}
		s.stopDelegationTimer(old.ID)
		if err := s.store.UpdateQuestion(ctx, old); err != nil {
			s.logger.Warn("expire prior prose question failed", "question", old.SID, "err", err)
		}
	}

	q := proseQuestion(match)
	q.ChatID, q.TaskID, q.WorkerID, q.Agent, q.AccountID = cs.ID, cs.TaskID, cs.WorkerID, cs.Agent, cs.AccountID
	if ev.TurnID != "" {
		q.ElicitationID = proseTurnPrefix + ev.TurnID
	}
	q.Blocks = s.derivedBlocks(ctx, cs)
	q.Refs = s.Refs(ctx, q.Prompt, q.Context, strings.Join(optionLabels(q.Options), " "))
	q.GroupKey = questionGroupKey(q, cs)
	created, err := s.store.CreateQuestion(ctx, q)
	s.mu.Unlock()

	for _, old := range staleProse {
		s.broadcastQuestion(ctx, old)
		s.discardThread(ctx, old.ID)
	}
	if err != nil {
		s.logger.Warn("store prose question failed", "chat_id", cs.ID, "err", err)
		return
	}
	s.AfterCreated(created)
	s.markChatWaitingForQuestion(ctx, created)
}

// CloseProseOnTurnStart closes any open prose questions on chatID when a new turn
// starts, and expires any abandoned ask_user questions when the user sends a new message.
// A direct user reply marks prose questions answered (delivered via chat); a system-initiated
// turn expires prose questions.
func (s *Service) CloseProseOnTurnStart(ctx context.Context, chatID, text string, causedBy store.Cause) {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		ChatID:   chatID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	})
	if err != nil || len(existing) == 0 {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	userReply := strings.TrimSpace(text) != "" && causedBy.Actor != store.ActorSystem
	var closed []store.Question
	for _, q := range existing {
		switch {
		case q.Source == store.QuestionSourceProse:
			if userReply {
				q.Status = store.QuestionAnswered
				q.Answer = &store.QuestionAnswer{
					By:          causedBy,
					At:          now,
					Text:        strings.TrimSpace(text),
					Delivery:    store.DeliveryChat,
					DeliveredAt: &now,
				}
				if q.Delegation != nil && q.Delegation.State == store.DelegationPending {
					q.Delegation.State = store.DelegationOverridden
				}
			} else {
				q.Status = store.QuestionExpired
				if q.Delegation != nil && q.Delegation.State == store.DelegationPending {
					q.Delegation.State, q.Delegation.Note = store.DelegationFailed, "a new turn started"
				}
			}
		case q.Source == store.QuestionSourceAskUser && q.Abandoned && userReply:
			q.Status = store.QuestionExpired
			if q.Delegation != nil && q.Delegation.State == store.DelegationPending {
				q.Delegation.State, q.Delegation.Note = store.DelegationFailed, "the user sent a new message"
			}
		default:
			continue
		}
		q.SnoozedUntil = nil
		q.ClosedAt = &now
		s.stopDelegationTimer(q.ID)
		if err := s.store.UpdateQuestion(ctx, q); err != nil {
			s.logger.Warn("close question on turn start failed", "question", q.SID, "err", err)
			continue
		}
		closed = append(closed, q)
	}
	s.mu.Unlock()
	for _, q := range closed {
		s.broadcastQuestion(ctx, q)
		s.resolveQuestionCard(ctx, q)
		s.discardThread(ctx, q.ID)
	}
}

// errQuestionNotDismissible is returned when trying to dismiss a question the agent still
// waits on in Syre (a live ask_user call, or its own prompt in a managed chat).
var errQuestionNotDismissible = errors.New("only prose, observed or abandoned questions can be dismissed")

func isQuestionDismissible(q store.Question) bool {
	return q.Source == store.QuestionSourceProse || q.Source == store.QuestionSourceObserved || (q.Source == store.QuestionSourceAskUser && q.Abandoned)
}

// Dismiss closes a guessed prose question, an observed session's prompt or an abandoned
// ask_user question without messaging the agent and records dismissal telemetry.
func (s *Service) Dismiss(ctx context.Context, id string) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return q, err
	}
	if !isQuestionDismissible(q) {
		s.mu.Unlock()
		return q, errQuestionNotDismissible
	}
	if !q.Pending() {
		s.mu.Unlock()
		return q, ErrClosed
	}
	if err := s.closeQuestionLocked(ctx, &q, store.QuestionDismissed, "dismissed by the user"); err != nil {
		s.mu.Unlock()
		return q, err
	}
	s.mu.Unlock()
	s.afterQuestionClosed(ctx, q)
	kindLabel := "prose question"
	switch {
	case q.Source == store.QuestionSourceObserved:
		kindLabel = "observed prompt"
	case q.Source != store.QuestionSourceProse:
		kindLabel = "abandoned question"
	}
	s.timeline.Record(ctx, store.FleetEvent{
		Kind:     store.EventKindQuestion,
		Action:   "dismissed",
		Cause:    causedBy,
		WorkerID: q.WorkerID,
		ChatID:   q.ChatID,
		Summary:  fmt.Sprintf("%s dismissed %s %s (%s)", textutil.Capitalize(cause.DescribeActor(causedBy)), kindLabel, q.SID, textutil.Clip(q.Prompt, 120)),
		MetaJSON: audit.Meta(dismissalMeta(q)),
	})
	return q, nil
}

// deliverProseAnswer sends an answered prose question's reply as a normal user turn in its
// chat (with any side-conversation summary prepended). The answer is only marked delivered
// once the turn went out: when the machine is offline or the send fails it stays
// undelivered and goes as a note with the chat's next prompt.
func (s *Service) deliverProseAnswer(ctx context.Context, q store.Question) {
	cs, err := s.store.GetChatSession(ctx, q.ChatID)
	if err != nil {
		return
	}
	if !s.links.Linked(cs.WorkerID) {
		s.logger.Warn("prose question answer waits for the chat's next prompt: worker not connected", "question", q.SID)
		return
	}
	cur, ok := s.claimDelivery(ctx, q.ID, store.DeliveryChat)
	if !ok {
		return
	}
	content := proseAnswerMessage(cur)
	if content == "" {
		return
	}
	dctx := cause.With(ctx, cur.Answer.By)
	if err := s.chats.Send(dctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: content}); err != nil {
		s.logger.Warn("prose question answer delivery failed; it goes with the chat's next prompt", "question", cur.SID, "chat_id", cs.ID, "err", err)
		if back, ok := s.unclaimDelivery(ctx, cur.ID, store.DeliveryChat); ok {
			s.broadcastQuestion(ctx, back)
		}
		return
	}
	s.broadcastQuestion(ctx, cur)
}

// dismissalMeta is what a dismissal records of q: for a prose question the rule that
// found it and the shape it was given, so the dismissals say which guesses are wrong.
func dismissalMeta(q store.Question) map[string]any {
	meta := map[string]any{"question_sid": q.SID, "source": q.Source, "abandoned": q.Abandoned, "category": q.Category, "prompt": textutil.Clip(q.Prompt, 240)}
	if rule, shape, ok := ParseProseCategory(q.Category); ok {
		meta["rule"], meta["shape"] = rule, shape
	}
	return meta
}

// proseAnswerMessage is the user turn that delivers q's answer to the agent: Syre's own
// sentence for a chosen option, what the user typed, or both, then the side
// conversation's summary.
func proseAnswerMessage(q store.Question) string {
	if q.Answer == nil {
		return ""
	}
	if q.Answer.By.Actor == store.ActorOrchestrator {
		return strings.TrimSpace(answerResultText(q))
	}
	text := proseReplyText(q, *q.Answer)
	if q.Answer.Summary != "" {
		text = fmt.Sprintf("%s\n\n(Side conversation summary: %s)", text, q.Answer.Summary)
	}
	return strings.TrimSpace(text)
}

// proseReplyText is the reply a prose question's answer a becomes. Syre writes the
// sentence for an option, so the agent reads the same words whoever clicked: "Go ahead"
// agrees, quoting the agent's recommendation when the question kept one; "No" tells it
// to stop and wait; "You decide" hands an open question back to the agent; Allow and Deny
// on an observed session's permission prompt say what was approved or declined
// (observed_allow.go); a choice's option is named by its label. What the user typed follows the option's sentence, or
// stands alone.
func proseReplyText(q store.Question, a store.QuestionAnswer) string {
	note := strings.TrimSpace(a.Text)
	var reply string
	switch a.OptionID {
	case "":
		return note
	case proseOptionGoAhead:
		reply = "Yes, go ahead."
		if o := findOption(q, a.OptionID); o != nil && strings.TrimSpace(o.Consequence) != "" {
			reply = fmt.Sprintf("Yes, go ahead with what you recommended: “%s”", strings.TrimSpace(o.Consequence))
		}
	case proseOptionNo:
		reply = "No, don't do that."
		if note == "" {
			reply += " Wait for my next instruction."
		}
	case proseOptionYouDecide:
		reply = "You decide: use your own judgement and continue."
	case observedOptionAllow:
		reply = observedAllowReply(q)
	case observedOptionDeny:
		reply = observedDenyReply(q, note)
	default:
		reply = "Go with: " + textutil.FirstNonBlank(a.Label, a.OptionID)
	}
	if note != "" {
		reply += "\n\n" + note
	}
	return reply
}
