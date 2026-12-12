package question

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Autopilot's ladder (docs/design/autopilot-plan.md §3.5): "autopilot means nothing
// routine waits for you". Under an auto level (auto_override holds each automatic answer
// for the grace countdown, full_autopilot sends it at once) a new question of a session
// Syre runs goes down these rungs, all in code:
//
//  1. Routine, with a recommendation autopilot may use: answered with it, zero tokens.
//     An ask_user question's is the option its agent recommended; a prose question's
//     counts only when Syre read the ask confidently (proseConfident).
//  2. Routine, without one: the orchestrator decides. With none running the question
//     stays open for the user.
//  3. Not reversible (notReversible): it waits for the user. With a not-reversible
//     timeout set, the wait ends that long after the question was asked and the question
//     then goes down rungs 1 and 2 as a routine one.
//
// Two brakes hold at every rung: a category routed human_only, a permission prompt and
// an observed session's question are never autopilot's; and after AutopilotLoopCap
// automatic answers in a row in one session, the next question stops for the user.

// NotReversibleTimeout is how long a not-reversible question waits for the user under an
// auto level before autopilot handles it as a routine one (Settings.NotReversibleTimeout).
type NotReversibleTimeout string

const (
	// NotReversibleUnlimited: it waits for the user forever (the default).
	NotReversibleUnlimited NotReversibleTimeout = "unlimited"
	NotReversible1h        NotReversibleTimeout = "1h"
	NotReversible30m       NotReversibleTimeout = "30m"
	NotReversible15m       NotReversibleTimeout = "15m"
	NotReversible10m       NotReversibleTimeout = "10m"
	NotReversible5m        NotReversibleTimeout = "5m"
	NotReversible1m        NotReversibleTimeout = "1m"
)

// Duration is the wait t stands for; ok false for unlimited and for a value that is not
// one of the set.
func (t NotReversibleTimeout) Duration() (d time.Duration, ok bool) {
	switch t {
	case NotReversible1h:
		return time.Hour, true
	case NotReversible30m:
		return 30 * time.Minute, true
	case NotReversible15m:
		return 15 * time.Minute, true
	case NotReversible10m:
		return 10 * time.Minute, true
	case NotReversible5m:
		return 5 * time.Minute, true
	case NotReversible1m:
		return time.Minute, true
	case NotReversibleUnlimited:
	}
	return 0, false
}

// Valid reports whether t is one of the seven values.
func (t NotReversibleTimeout) Valid() bool {
	_, timed := t.Duration()
	return timed || t == NotReversibleUnlimited
}

// The loop cap's default and range (Settings.AutopilotLoopCap).
const (
	DefaultAutopilotLoopCap = 5
	MinAutopilotLoopCap     = 1
	MaxAutopilotLoopCap     = 50
)

// ValidAutopilotLoopCap reports whether n is a loop cap the settings take.
func ValidAutopilotLoopCap(n int) bool { return n >= MinAutopilotLoopCap && n <= MaxAutopilotLoopCap }

// autopilotCause is the cause of what autopilot does by itself.
var autopilotCause = store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain}

// notReversible is the one rule for a question whose answer could not be taken back,
// whatever asked it: an ask_user question its agent marked hard_to_reverse, or a prose
// question of elevated stakes (one whose reading is unknown counts as elevated).
func notReversible(q store.Question) bool {
	if q.IsHardToReverse() {
		return true
	}
	if q.Source != store.QuestionSourceProse {
		return false
	}
	r, ok := ParseProseCategory(q.Category)
	return !ok || r.Stakes == ProseStakesElevated
}

// proseConfident reports whether Syre read prose question q surely enough for autopilot
// to answer it with the agent's own recommendation:
//   - a confirm the detector's rules shaped (source deterministic, or both): Go ahead;
//   - a confirm only the classifier shaped: Go ahead, when it quotes the recommendation
//     the yes agrees to (a verbatim span of the agent's message, as validation checked);
//   - a choice, whoever shaped it, with exactly one option the agent recommended.
//
// A multi, an open question and a choice without a stated preference never are.
func proseConfident(q store.Question) bool {
	r, ok := ParseProseCategory(q.Category)
	if !ok || q.Source != store.QuestionSourceProse {
		return false
	}
	rec := recommendedOption(q)
	if rec == nil {
		return false
	}
	switch r.Shape {
	case ProseShapeConfirm:
		if rec.ID != proseOptionGoAhead {
			return false
		}
		switch r.Source {
		case ProseSourceDeterministic, ProseSourceBoth:
			return true
		case ProseSourceClassifier:
			return strings.TrimSpace(rec.Consequence) != ""
		}
	case ProseShapeChoice:
		marked := 0
		for _, o := range q.Options {
			if o.Recommended {
				marked++
			}
		}
		return marked == 1 && rec.Recommended && q.Recommendation == rec.ID
	case ProseShapeMulti, ProseShapeOpen:
	}
	return false
}

// autopilotMayRecommend reports whether q has a recommendation autopilot may answer it
// with: the option an ask_user question's agent recommended, or a prose question's when
// Syre read it confidently.
func autopilotMayRecommend(q store.Question) bool {
	if q.Source == store.QuestionSourceProse {
		return proseConfident(q)
	}
	return recommendedOption(q) != nil
}

// recommendationRule names the rule by which q is answered with its recommendation.
func recommendationRule(q store.Question, timedOut bool) store.AutopilotRule {
	switch {
	case timedOut:
		return store.AutopilotRuleNotReversibleTimeout
	case q.Source == store.QuestionSourceProse:
		return store.AutopilotRuleProseConfidentRecommendation
	}
	return store.AutopilotRuleRecommendation
}

// streakStep is what a question of a session is to the loop cap's count.
type streakStep int

const (
	streakSkip  streakStep = iota // says nothing: pending, expired, a permission
	streakCount                   // an automatic answer
	streakEnd                     // the user had a word: an answer, a dismissal, a message
)

// autopilotStreakStep reads q, a question of a session, for the loop cap: an answer by a
// rule (the recommendation or the orchestrator) counts, until the user sent the session
// a message after it; an answer of the user's own (also one that overrode an automatic
// answer, or handed the question to the orchestrator) and a dismissal end the count.
func autopilotStreakStep(q store.Question) streakStep {
	if q.Kind == store.QuestionKindPermission {
		return streakSkip
	}
	switch q.Status {
	case store.QuestionDismissed:
		return streakEnd
	case store.QuestionAnswered:
		if q.Answer == nil {
			return streakSkip
		}
		d := q.Delegation
		if !isAutoActor(q.Answer.By.Actor) || d == nil || !d.Auto || d.HumanTurnAfter {
			return streakEnd
		}
		return streakCount
	case store.QuestionOpen, store.QuestionDelegated, store.QuestionExpired, store.QuestionCanceled:
	}
	return streakSkip
}

// autopilotStreak counts the automatic answers in a row at the end of chatID's
// questions. It is read from the stored questions, so it is the same after a hub
// restart.
func (s *Service) autopilotStreak(ctx context.Context, chatID string) int {
	if chatID == "" {
		return 0
	}
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 4 * MaxAutopilotLoopCap}) // newest first
	if err != nil {
		return 0
	}
	n := 0
	for _, q := range qs {
		switch autopilotStreakStep(q) {
		case streakCount:
			n++
		case streakEnd:
			return n
		case streakSkip:
		}
	}
	return n
}

// markHumanTurnLocked records that the user sent chatID a message: its latest automatic
// answer, when no word of the user's followed it yet, ends the loop cap's count. Caller
// holds s.mu.
func (s *Service) markHumanTurnLocked(ctx context.Context, chatID string) {
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 50}) // newest first
	if err != nil {
		return
	}
	for _, q := range qs {
		switch autopilotStreakStep(q) {
		case streakCount:
			q.Delegation.HumanTurnAfter = true
			if err := s.store.UpdateQuestion(ctx, q); err != nil {
				s.logger.Warn("recording the user's turn for the loop cap failed", "question", q.SID, "err", err)
			}
			return
		case streakEnd:
			return
		case streakSkip:
		}
	}
}

// loopCapNote is the reason a question stopped by the loop cap shows.
func loopCapNote(n int) string {
	return fmt.Sprintf("Autopilot answered %d in a row: checking in", n)
}

// autopilotBrake reports why autopilot must leave new question q with the user instead
// of answering it or handing it over: the loop cap is reached in its session, or its
// answer could not be taken back.
func (s *Service) autopilotBrake(ctx context.Context, q store.Question, set Settings) (store.AutopilotStop, bool) {
	if s.autopilotStreak(ctx, q.ChatID) >= set.AutopilotLoopCap {
		return store.AutopilotStopLoopCap, true
	}
	if notReversible(q) {
		return store.AutopilotStopNotReversible, true
	}
	return "", false
}

// notReversibleDelay is the wait the not-reversible timeout of set stands for (ok false:
// unlimited).
func (s *Service) notReversibleDelay(set Settings) (time.Duration, bool) {
	d, ok := set.NotReversibleTimeout.Duration()
	if !ok {
		return 0, false
	}
	s.mu.Lock()
	override := s.notReversibleDelayOverride
	s.mu.Unlock()
	if override > 0 {
		return override, true
	}
	return d, true
}

// routeNew decides, once, who answers new question id: under an auto level autopilot's
// ladder (runAutopilot); else, and when the ladder left it open, the per-category
// auto-delegation rules. It does nothing for a question that is no longer new (answered,
// delegated, stopped), for a permission prompt, for an observed session's question, and
// while the prose classifier may still give the question another shape: the
// classification calls it again when it ends.
func (s *Service) routeNew(ctx context.Context, id string) {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	deciding := s.proseDeciding[id]
	s.mu.Unlock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		return
	}
	if deciding || q.Status != store.QuestionOpen || q.Delegation != nil || isObservedQuestion(q) || q.Kind == store.QuestionKindPermission {
		s.broadcastQuestion(ctx, q)
		return
	}
	level, set := s.EffectiveAutonomy(ctx, q)
	if level == store.QuestionAutonomyAutoOverride || level == store.QuestionAutonomyFullAutopilot {
		if s.runAutopilot(ctx, q, level, set, false) {
			return
		}
	}
	if cur, err := s.store.GetQuestion(ctx, q.ID); err == nil {
		s.broadcastQuestion(ctx, cur)
	}
	if !s.AutoDelegates(ctx, q) {
		return
	}
	// A rule that hands questions over by itself answers automatically too: the loop cap
	// holds for it.
	if s.autopilotStreak(ctx, q.ChatID) >= set.AutopilotLoopCap {
		s.leaveWithUser(ctx, q.ID, level, store.AutopilotStopLoopCap, loopCapNote(set.AutopilotLoopCap), nil)
		return
	}
	s.bg.Go(func(ctx context.Context) {
		if _, err := s.DelegateWithLevel(cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "auto-delegate", Confidence: store.ConfidenceCertain}), q.ID, true, store.QuestionAutonomyAutoOverride, ""); err != nil {
			s.logger.Info("auto-delegation skipped", "question", q.SID, "err", err)
		}
	})
}

// runAutopilot takes open question q down autopilot's ladder under auto level `level`
// and reports whether a rung took it (answered, counting down, handed to the
// orchestrator, or left with the user for a reason the card shows). timedOut says q is a
// not-reversible question whose wait for the user ran out: it goes on as a routine one.
func (s *Service) runAutopilot(ctx context.Context, q store.Question, level string, set Settings, timedOut bool) bool {
	if s.autopilotStreak(ctx, q.ChatID) >= set.AutopilotLoopCap {
		return s.leaveWithUser(ctx, q.ID, level, store.AutopilotStopLoopCap, loopCapNote(set.AutopilotLoopCap), nil)
	}
	if !timedOut && notReversible(q) {
		note := "Not reversible: autopilot leaves it with you."
		var deadline *time.Time
		if d, ok := s.notReversibleDelay(set); ok {
			at := q.CreatedAt.Add(d)
			deadline = &at
			note = fmt.Sprintf("Not reversible: autopilot waits %s for you, then handles it as a routine question.", set.NotReversibleTimeout)
		}
		return s.leaveWithUser(ctx, q.ID, level, store.AutopilotStopNotReversible, note, deadline)
	}
	grace := time.Duration(set.DelegationGraceSeconds) * time.Second
	if level == store.QuestionAutonomyFullAutopilot {
		grace = 0
	}
	if decisionRouteForQuestion(q, set) == DecisionRouteLocalRecommendation && autopilotMayRecommend(q) {
		if _, ok := s.AutoAnswerByRecommendation(ctx, q, level, grace, false, recommendationRule(q, timedOut)); ok {
			return true
		}
	}
	// The orchestrator decides: the question is routed to it, or has no recommendation
	// autopilot may use. With none running the question stays open for the user.
	rule := store.AutopilotRuleOrchestrator
	if timedOut {
		rule = store.AutopilotRuleNotReversibleTimeout
	}
	if _, err := s.DelegateWithLevel(cause.With(ctx, autopilotCause), q.ID, true, level, rule); err != nil {
		s.logger.Info("autonomy orchestrator routing skipped", "question", q.SID, "level", level, "err", err)
		return false
	}
	return true
}

// leaveWithUser records that autopilot left open question id with the user, and why
// (the card shows note). With deadline it counts down to it, then goes on down the
// ladder (afterNotReversibleWait); Hold pauses that.
func (s *Service) leaveWithUser(ctx context.Context, id, level string, stop store.AutopilotStop, note string, deadline *time.Time) bool {
	now := time.Now().UTC()
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || q.Status != store.QuestionOpen {
		s.mu.Unlock()
		return false
	}
	s.stopDelegationTimer(q.ID)
	q.Delegation = &store.QuestionDelegation{
		State:         store.DelegationWaiting,
		RequestedAt:   now,
		RequestedBy:   autopilotCause,
		Auto:          true,
		AutonomyLevel: level,
		Stop:          stop,
		Note:          note,
		DeliverAt:     deadline,
	}
	err = s.store.UpdateQuestion(ctx, q)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	s.broadcastQuestion(ctx, q)
	meta := map[string]any{"question_sid": q.SID, "stop": stop, "autonomy_level": level}
	if deadline != nil {
		meta["until"] = deadline.Format(time.RFC3339)
	}
	s.timeline.Record(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "left_with_user", Cause: autopilotCause, WorkerID: q.WorkerID, ChatID: q.ChatID,
		Summary:  fmt.Sprintf("Autopilot left question %s (%s) with the user: %s", q.SID, textutil.Clip(q.Prompt, 100), note),
		MetaJSON: audit.Meta(meta),
	})
	if deadline != nil {
		s.scheduleDelegationDelivery(q.ID, max(0, time.Until(*deadline)))
	}
	return true
}

// notReversibleWaitDue reports whether q is a not-reversible question whose wait for the
// user counts down: not held, answered, dismissed or handed over.
func notReversibleWaitDue(q store.Question) bool {
	return q.WaitsOnUser() && q.Delegation.Stop == store.AutopilotStopNotReversible && q.Delegation.DeliverAt != nil && q.Delegation.HeldAt == nil
}

// afterNotReversibleWait runs when the wait of not-reversible question id ran out: the
// question goes down the ladder as a routine one, once. Under the manual level nothing
// happens (the timeout is autopilot's), and when no rung can take it (no recommendation
// autopilot may use and no orchestrator running) it stays with the user for good.
func (s *Service) afterNotReversibleWait(ctx context.Context, id string) {
	ctx = context.WithoutCancel(ctx)
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil || !notReversibleWaitDue(q) {
		return
	}
	level, set := s.EffectiveAutonomy(ctx, q)
	auto := level == store.QuestionAutonomyAutoOverride || level == store.QuestionAutonomyFullAutopilot
	if auto && s.runAutopilot(ctx, q, level, set, true) {
		return
	}
	note := "Not reversible: autopilot leaves it with you."
	if auto {
		note = "Not reversible, and nobody answered in time: no orchestrator is running to decide it, so it stays with you."
	}
	s.mu.Lock()
	cur, err := s.store.GetQuestion(ctx, id)
	if err != nil || !notReversibleWaitDue(cur) {
		s.mu.Unlock()
		return
	}
	cur.Delegation.DeliverAt, cur.Delegation.Note = nil, note
	if auto {
		// The wait is over: no later change of the timeout starts it again.
		cur.Delegation.State = store.DelegationFailed
	}
	err = s.store.UpdateQuestion(ctx, cur)
	s.mu.Unlock()
	if err == nil {
		s.broadcastQuestion(ctx, cur)
	}
}

// rearmNotReversibleWaits sets the countdown of every not-reversible question that
// waits for the user to what the settings say now: the timeout counted from when the
// question was asked, none when the timeout is unlimited or its level is manual. It
// runs when the hub starts and when the settings change; a held countdown is the
// user's and stays as it is.
func (s *Service) rearmNotReversibleWaits(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionOpen}, Limit: 500})
	if err != nil {
		return
	}
	waits := func(q store.Question) bool {
		return q.WaitsOnUser() && q.Delegation.Stop == store.AutopilotStopNotReversible && q.Delegation.HeldAt == nil
	}
	for _, q := range qs {
		if !waits(q) {
			continue
		}
		level, set := s.EffectiveAutonomy(ctx, q)
		var deadline *time.Time
		if level == store.QuestionAutonomyAutoOverride || level == store.QuestionAutonomyFullAutopilot {
			if d, ok := s.notReversibleDelay(set); ok {
				at := q.CreatedAt.Add(d)
				deadline = &at
			}
		}
		s.mu.Lock()
		cur, err := s.store.GetQuestion(ctx, q.ID)
		if err != nil || !waits(cur) {
			s.mu.Unlock()
			continue
		}
		changed := (cur.Delegation.DeliverAt == nil) != (deadline == nil) ||
			(deadline != nil && !cur.Delegation.DeliverAt.Equal(*deadline))
		if changed {
			cur.Delegation.DeliverAt = deadline
			err = s.store.UpdateQuestion(ctx, cur)
		}
		s.stopDelegationTimer(cur.ID)
		s.mu.Unlock()
		if err != nil {
			continue
		}
		if changed {
			s.broadcastQuestion(ctx, cur)
		}
		if deadline != nil {
			s.scheduleDelegationDelivery(cur.ID, max(0, time.Until(*deadline)))
		}
	}
}

// SetNotReversibleDelay replaces the wait of the not-reversible timeout with d while one
// is set (not unlimited); 0 restores it. For tests.
func (s *Service) SetNotReversibleDelay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notReversibleDelayOverride = d
}
