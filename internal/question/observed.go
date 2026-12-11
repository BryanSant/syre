package question

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

const (
	observedProsePrefix  = "prose-obs:"
	observedPromptPrefix = "obs:"
)

// ErrObservedNeedsAdopt is returned when a caller tries to directly answer, delegate,
// or start a side conversation on a question attached to an unadopted observed session.
var ErrObservedNeedsAdopt = errors.New("observed sessions must be adopted before replying from Syre")

// AdoptReplyInput is the request body of POST /api/questions/{id}/adopt-reply.
type AdoptReplyInput struct {
	Text      string `json:"text"`
	ForceStop bool   `json:"force_stop,omitzero"`
}

// AdoptReplyResult is returned by AdoptAndReply (200 on success, 409 on live conflict).
type AdoptReplyResult struct {
	Question *View                `json:"question,omitempty"`
	Adopt    *ObservedAdoptResult `json:"adopt,omitempty"`
	Error    string               `json:"error,omitempty"`
}

func isObservedQuestion(q store.Question) bool {
	return q.ChatID == "" && q.TaskID != ""
}

func observedKey(prefix, s string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(s)))
	return prefix + hex.EncodeToString(sum[:8])
}

func observedGroupKey(q store.Question) string {
	for _, r := range q.Refs {
		if r.Kind == "issue" {
			return "issue:" + r.Ref
		}
	}
	return "task:" + q.TaskID
}

// CreateFromObservedProse inspects the raw closing tail of a settled observed session
// turn and, if it asks the user a question, creates (or reuses an existing pending)
// Decisions question with source = "prose" attached to t.ID.
//
// Deduplication uses a content hash of replyTail in ElicitationID so dismissing a false
// positive (or resyncing an unchanged idle row) never resurrects the card.
// Returns (question, true) when a pending question is open for this reply.
func (s *Service) CreateFromObservedProse(ctx context.Context, t store.Task, account, replyTail string) (store.Question, bool) {
	if s == nil || s.store == nil || t.ID == "" || t.Origin != protocol.TaskOriginExternal {
		return store.Question{}, false
	}
	replyTail = protocol.ObservedReplyTail(replyTail)
	if replyTail == "" {
		return store.Question{}, false
	}
	match, ok := detectProseQuestion(replyTail)
	if !ok {
		return store.Question{}, false
	}
	key := observedKey(observedProsePrefix, replyTail)

	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		TaskID: t.ID,
		Limit:  50,
	})
	if err != nil {
		s.mu.Unlock()
		return store.Question{}, false
	}
	var stale []store.Question
	for _, e := range existing {
		if e.ElicitationID == key {
			// Already tracked for this exact reply: keep it if still pending, never
			// resurrect it if the user dismissed/answered/expired it.
			s.mu.Unlock()
			return e, e.Pending()
		}
		if !e.Pending() {
			continue
		}
		if e.Source == store.QuestionSourceObserved {
			// An explicit external blocking prompt is already open: don't duplicate.
			s.mu.Unlock()
			return e, true
		}
		stale = append(stale, e)
	}
	now := time.Now().UTC()
	for i := range stale {
		stale[i].Status = store.QuestionExpired
		stale[i].ClosedAt = &now
		if err := s.store.UpdateQuestion(ctx, stale[i]); err != nil {
			s.logger.Warn("expire prior observed prose question failed", "question", stale[i].SID, "err", err)
		}
	}
	q := store.Question{
		TaskID:        t.ID,
		WorkerID:      t.WorkerID,
		Agent:         t.Agent,
		AccountID:     account,
		Kind:          store.QuestionKindQuestion,
		Source:        store.QuestionSourceProse,
		ElicitationID: key,
		Prompt:        match.Prompt,
		Context:       match.Context,
		AllowText:     true,
		Category:      proseTurnPrefix + match.Rule,
	}
	q.Refs = s.Refs(ctx, q.Prompt, q.Context)
	q.GroupKey = observedGroupKey(q)
	created, err := s.store.CreateQuestion(ctx, q)
	s.mu.Unlock()

	for _, old := range stale {
		s.broadcastQuestion(ctx, old)
		s.discardThread(ctx, old.ID)
	}
	if err != nil {
		s.logger.Warn("store observed prose question failed", "task_id", t.ID, "err", err)
		return store.Question{}, false
	}
	s.AfterCreated(created)
	return created, true
}

// SyncObservedIdle reconciles open observed questions when an observed session reports
// idle. It handles three cases deterministically:
//   - An unchanged reply (same content hash) or a hook/passive idle report without a
//     reply tail keeps an existing pending observed question open without flickering.
//   - A new reply (tryDetect == true, e.g. working→idle or ActivityNew) expires any
//     prior prose question for a different reply and runs prose-question detection on
//     replyTail (never resurrecting a dismissed question for the same reply).
//   - Returns (question, true) when a pending question should keep the task in
//     waiting_input / ActivityAsking.
func (s *Service) SyncObservedIdle(ctx context.Context, t store.Task, account, replyTail string, tryDetect bool) (store.Question, bool) {
	if s == nil || s.store == nil || t.ID == "" || t.Origin != protocol.TaskOriginExternal {
		return store.Question{}, false
	}
	replyTail = protocol.ObservedReplyTail(replyTail)
	pending, hasPending := s.PendingObservedForTask(ctx, t.ID)
	if replyTail == "" {
		return pending, hasPending
	}
	key := observedKey(observedProsePrefix, replyTail)
	if hasPending && pending.Source == store.QuestionSourceProse && pending.ElicitationID == key {
		return pending, true
	}
	if !tryDetect {
		if hasPending {
			return pending, true
		}
		return store.Question{}, false
	}
	// A new reply arrived: if there was an older open observed question for a previous
	// turn or prompt, close it before evaluating the new reply.
	if hasPending {
		s.CloseObservedQuestions(ctx, t.ID, "replaced by a newer reply")
	}
	return s.CreateFromObservedProse(ctx, t, account, replyTail)
}

// SyncObservedPrompt creates or reuses a pending Decisions question when an observed
// external session reports a genuine awaiting_decision state (e.g. Claude permission
// prompt, waitingFor, Copilot ask_user). newPrompt says the report follows new work in
// the session (it was running, or the report carries new activity): without it the
// report repeats the prompt the session already showed, so one the user dismissed is
// not raised again. Returns (question, true) when a pending question exists for this
// prompt.
func (s *Service) SyncObservedPrompt(ctx context.Context, t store.Task, account, prompt string, newPrompt bool) (store.Question, bool) {
	if s == nil || s.store == nil || t.ID == "" || t.Origin != protocol.TaskOriginExternal {
		return store.Question{}, false
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = fmt.Sprintf("Waiting for your input in %s", textutil.FirstNonBlank(t.Agent, "agent"))
	}
	prompt = textutil.Clip(prompt, 240)
	key := observedKey(observedPromptPrefix, normalizedPrompt(prompt, nil))

	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	// Newest first, closed ones too: the latest prompt question says whether this prompt
	// was dismissed.
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{TaskID: t.ID, Limit: 50})
	if err != nil {
		s.mu.Unlock()
		return store.Question{}, false
	}
	var stale []store.Question
	latestPrompt := true
	for _, e := range existing {
		if e.Source == store.QuestionSourceObserved {
			if e.ElicitationID == key && e.Pending() {
				s.mu.Unlock()
				return e, true
			}
			if latestPrompt && e.ElicitationID == key && e.Status == store.QuestionDismissed && !newPrompt {
				s.mu.Unlock()
				return store.Question{}, false
			}
			latestPrompt = false
		}
		if e.Pending() {
			stale = append(stale, e)
		}
	}
	now := time.Now().UTC()
	for i := range stale {
		stale[i].Status = store.QuestionExpired
		stale[i].ClosedAt = &now
		if err := s.store.UpdateQuestion(ctx, stale[i]); err != nil {
			s.logger.Warn("expire prior observed question failed", "question", stale[i].SID, "err", err)
		}
	}
	q := store.Question{
		TaskID:        t.ID,
		WorkerID:      t.WorkerID,
		Agent:         t.Agent,
		AccountID:     account,
		Kind:          store.QuestionKindQuestion,
		Source:        store.QuestionSourceObserved,
		ElicitationID: key,
		Prompt:        prompt,
		AllowText:     true,
		Category:      "observed",
	}
	q.Refs = s.Refs(ctx, q.Prompt, q.Context)
	q.GroupKey = observedGroupKey(q)
	created, err := s.store.CreateQuestion(ctx, q)
	s.mu.Unlock()

	for _, old := range stale {
		s.broadcastQuestion(ctx, old)
		s.discardThread(ctx, old.ID)
	}
	if err != nil {
		s.logger.Warn("store observed prompt question failed", "task_id", t.ID, "err", err)
		return store.Question{}, false
	}
	s.AfterCreated(created)
	return created, true
}

// CloseObservedQuestions expires all pending questions attached to an observed task
// (called when the user responds externally so the session resumes working, resets its
// conversation, or exits).
func (s *Service) CloseObservedQuestions(ctx context.Context, taskID, reason string) {
	if s == nil || s.store == nil || taskID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		TaskID:   taskID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	})
	if err != nil || len(existing) == 0 {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	var closed []store.Question
	for _, q := range existing {
		if !isObservedQuestion(q) {
			continue
		}
		q.Status = store.QuestionExpired
		q.SnoozedUntil = nil
		q.ClosedAt = &now
		if err := s.store.UpdateQuestion(ctx, q); err != nil {
			s.logger.Warn("close observed question failed", "question", q.SID, "reason", reason, "err", err)
			continue
		}
		closed = append(closed, q)
	}
	s.mu.Unlock()
	for _, q := range closed {
		s.broadcastQuestion(ctx, q)
		s.discardThread(ctx, q.ID)
	}
}

// PendingObservedForTask returns the newest pending question attached to an observed
// task (without a managed ChatID), if any.
func (s *Service) PendingObservedForTask(ctx context.Context, taskID string) (store.Question, bool) {
	if s == nil || s.store == nil || taskID == "" {
		return store.Question{}, false
	}
	qs, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		TaskID:   taskID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    20,
	})
	if err != nil {
		return store.Question{}, false
	}
	for _, q := range qs {
		if isObservedQuestion(q) {
			return q, true
		}
	}
	return store.Question{}, false
}

// HasPendingObservedForTask reports whether taskID has an open observed question.
func (s *Service) HasPendingObservedForTask(ctx context.Context, taskID string) bool {
	_, ok := s.PendingObservedForTask(ctx, taskID)
	return ok
}

// TransferObservedToChat handles open observed questions when a user adopts an observed
// task into a managed chat (via the regular Adopt button):
//   - Open prose questions are bound to the new chat so the user can answer them in Syre.
//   - Open native observed prompts (whose live CLI prompt ended on adopt) are expired.
func (s *Service) TransferObservedToChat(ctx context.Context, taskID string, cs store.ChatSession) {
	if s == nil || s.store == nil || taskID == "" || cs.ID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		TaskID:   taskID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	})
	if err != nil || len(existing) == 0 {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	var transferred, expired []store.Question
	for _, q := range existing {
		if !isObservedQuestion(q) {
			continue
		}
		if q.Source == store.QuestionSourceProse {
			q.ChatID = cs.ID
			q.TaskID = cs.TaskID
			q.GroupKey = questionGroupKey(q, cs)
			if err := s.store.UpdateQuestion(ctx, q); err != nil {
				s.logger.Warn("transfer observed prose question failed", "question", q.SID, "err", err)
				continue
			}
			transferred = append(transferred, q)
			continue
		}
		q.Status = store.QuestionExpired
		q.SnoozedUntil = nil
		q.ClosedAt = &now
		if err := s.store.UpdateQuestion(ctx, q); err != nil {
			s.logger.Warn("expire observed prompt on adopt failed", "question", q.SID, "err", err)
			continue
		}
		expired = append(expired, q)
	}
	s.mu.Unlock()
	for _, q := range expired {
		s.broadcastQuestion(ctx, q)
		s.discardThread(ctx, q.ID)
	}
	for _, q := range transferred {
		s.broadcastQuestion(ctx, q)
		s.markChatWaitingForQuestion(ctx, q)
	}
}

// settleObservedTaskIfDone transitions an observed task back from waiting_input to idle
// (and ActivityDone) once its last pending observed question is dismissed.
func (s *Service) settleObservedTaskIfDone(ctx context.Context, taskID string) {
	if s == nil || s.store == nil || taskID == "" || s.HasPendingObservedForTask(ctx, taskID) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	t, err := s.store.GetTask(ctx, taskID)
	if err != nil || t.Origin != protocol.TaskOriginExternal || t.Status != protocol.TaskStatusWaitingInput {
		return
	}
	if s.observed != nil {
		causedBy := cause.From(ctx)
		if _, err := s.observed.SetStatus(ctx, t.ID, protocol.TaskStatusIdle, t.Summary, causedBy); err != nil {
			s.logger.Warn("settle observed task after dismiss failed", "task_id", t.ID, "err", err)
			return
		}
	}
	s.activity.Set(protocol.SessionActivity{
		TaskID:   t.ID,
		WorkerID: t.WorkerID,
		State:    protocol.ActivityDone,
		Source:   protocol.ActivitySourceHub,
		At:       time.Now().UTC(),
	})
}

// AdoptAndReply adopts the observed session behind an observed question, marks the
// question answered with in.Text, and sends in.Text as the user's reply in the newly
// adopted chat. Returns HTTP status code 200 on success or 409 with conflict details
// when the external CLI is busy or cannot be stopped.
func (s *Service) AdoptAndReply(ctx context.Context, id string, in AdoptReplyInput) (AdoptReplyResult, int, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return AdoptReplyResult{}, http.StatusBadRequest, errors.New("answer text is required")
	}
	if s.observed == nil {
		return AdoptReplyResult{}, http.StatusServiceUnavailable, errors.New("observed session adoption is not available")
	}
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		return AdoptReplyResult{}, http.StatusNotFound, err
	}
	if !q.Pending() {
		return AdoptReplyResult{}, http.StatusConflict, ErrClosed
	}
	if !isObservedQuestion(q) {
		return AdoptReplyResult{}, http.StatusBadRequest, errors.New("question is already attached to a managed chat")
	}

	adoptRes, code, err := s.observed.AdoptForReply(ctx, q.TaskID, in.ForceStop)
	if err != nil {
		if code == 0 {
			code = http.StatusBadRequest
		}
		return AdoptReplyResult{Adopt: &adoptRes, Error: err.Error()}, code, err
	}
	if !adoptRes.OK {
		return AdoptReplyResult{Adopt: &adoptRes, Error: adoptRes.Reason}, code, nil
	}

	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)
	now := time.Now().UTC()
	taskID := q.TaskID

	s.mu.Lock()
	cur, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return AdoptReplyResult{Adopt: &adoptRes}, http.StatusInternalServerError, err
	}
	cur.ChatID = adoptRes.ChatID
	cur.Status = store.QuestionAnswered
	cur.SnoozedUntil = nil
	cur.ClosedAt = &now
	cur.Answer = &store.QuestionAnswer{
		By:   causedBy,
		At:   now,
		Text: text,
	}
	if err := s.store.UpdateQuestion(ctx, cur); err != nil {
		s.mu.Unlock()
		return AdoptReplyResult{Adopt: &adoptRes}, http.StatusInternalServerError, err
	}
	// Expire any other pending questions that belonged to the retired observed task.
	var others []store.Question
	if list, lerr := s.store.ListQuestions(ctx, store.QuestionFilter{
		TaskID:   taskID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	}); lerr == nil {
		for _, o := range list {
			if o.ID == cur.ID || !isObservedQuestion(o) {
				continue
			}
			o.Status = store.QuestionExpired
			o.SnoozedUntil = nil
			o.ClosedAt = &now
			if s.store.UpdateQuestion(ctx, o) == nil {
				others = append(others, o)
			}
		}
	}
	s.mu.Unlock()

	for _, o := range others {
		s.broadcastQuestion(ctx, o)
		s.discardThread(ctx, o.ID)
	}
	s.broadcastQuestion(ctx, cur)
	s.timeline.Record(ctx, store.FleetEvent{
		Kind:     store.EventKindQuestion,
		Action:   "answered",
		Cause:    causedBy,
		WorkerID: cur.WorkerID,
		ChatID:   cur.ChatID,
		Summary:  fmt.Sprintf("%s adopted session and answered %s (%s): %s", textutil.Capitalize(cause.DescribeActor(causedBy)), cur.SID, textutil.Clip(cur.Prompt, 120), textutil.Clip(text, 120)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": cur.SID, "adopted_chat_sid": adoptRes.ChatSID}),
	})

	// Deliver the answer as the first user turn in the newly adopted chat.
	s.deliverProseAnswer(ctx, cur)

	final := s.questionByID(ctx, cur.ID)
	if final.ID == "" {
		final = cur
	}
	v := s.View(ctx, s.NewViewContext(), final, true)
	return AdoptReplyResult{Question: &v, Adopt: &adoptRes}, http.StatusOK, nil
}
