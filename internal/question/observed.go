package question

import (
	"cmp"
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

// ErrObservedNeedsAdopt is returned when a caller tries to directly answer or delegate
// a question attached to an unadopted observed session. (Side conversations run read-only
// without adopting.)
var ErrObservedNeedsAdopt = errors.New("observed sessions must be adopted before replying from Syre")

// ErrAdoptInProgress is returned by AdoptAndReply while another call is adopting the
// same observed session.
var ErrAdoptInProgress = errors.New("this session is already being adopted")

// AdoptReplyInput is the request body of POST /api/questions/{id}/adopt-reply: the
// answer (one of the question's options, typed text, or both, as AnswerInput) and
// whether a live external CLI may be stopped for it.
type AdoptReplyInput struct {
	OptionID  string   `json:"option_id,omitempty"`
	OptionIDs []string `json:"option_ids,omitempty"`
	Text      string   `json:"text,omitempty"`
	ForceStop bool     `json:"force_stop,omitzero"`
}

// AdoptReplyResult is returned by AdoptAndReply (200 on success, 409 on live conflict).
type AdoptReplyResult struct {
	Question *View                `json:"question,omitempty"`
	Adopt    *ObservedAdoptResult `json:"adopt,omitempty"`
	Error    string               `json:"error,omitempty"`
}

// isObservedQuestion reports whether q is asked by an observed session Syre has not
// adopted: it hangs on the session's task and has no chat to answer it in.
func isObservedQuestion(q store.Question) bool {
	return q.ChatID == "" && q.TaskID != ""
}

// observedKey is the ElicitationID of an observed session's question: prefix and a hash
// of what was asked (a reply's tail, a prompt), by which a repeated report finds it.
func observedKey(prefix, s string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(s)))
	return prefix + hex.EncodeToString(sum[:8])
}

// createObservedProse inspects the closing tail of a settled observed session turn
// and, if it asks the user a question, creates a Decisions question with source =
// "prose" attached to t.ID, expiring the task's pending question for an earlier reply.
//
// The question's ElicitationID is a content hash of replyTail: a reply that already has
// a question (pending, or dismissed, answered or expired) never gets a second one, so a
// report that repeats the reply cannot bring a dismissed card back. Returns (question,
// true) when a pending question is open for this reply.
//
// Where the detector is not sure (an ask it left open, or none found in a tail that
// shows signs of one) the classifier is asked in the background; its answer upgrades
// the open question or raises the missed one (raiseObservedProse, markObservedWaiting).
func (s *Service) createObservedProse(ctx context.Context, t store.Task, account, replyTail string) (store.Question, bool) {
	match, matched := detectProseQuestion(replyTail)
	key := observedKey(observedProsePrefix, replyTail)
	ctx = context.WithoutCancel(ctx)
	scope := "task:" + t.ID
	var (
		q       store.Question
		pending bool
	)
	if matched {
		var fresh bool
		if q, pending, fresh = s.raiseObservedProse(ctx, t, account, key, match, ""); !fresh {
			return q, pending
		}
	} else if e, ok := s.observedQuestionByKey(ctx, t.ID, key); ok {
		// The classifier raised this reply's question on an earlier report.
		return e, e.Pending()
	}
	plan, call := planProseClassification(replyTail, match, matched)
	if !call {
		return q, pending
	}
	job := proseClassifyJob{
		scope: scope, key: key, plan: plan,
		target: ClassifierTarget{Agent: t.Agent, WorkerID: t.WorkerID, AccountID: account},
	}
	if matched {
		job.det, job.questionID = &match, q.ID
	} else {
		job.raise = func(ctx context.Context, m proseMatch) {
			if raised, _, fresh := s.raiseObservedProse(ctx, t, account, key, m, key); fresh {
				s.markObservedWaiting(ctx, raised)
			}
		}
	}
	s.startProseClassification(ctx, job)
	return q, pending
}

// observedQuestionByKey is the question of observed task taskID keyed key, if it has one.
func (s *Service) observedQuestionByKey(ctx context.Context, taskID, key string) (store.Question, bool) {
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{TaskID: taskID, Limit: 50})
	if err != nil {
		return store.Question{}, false
	}
	for _, e := range existing {
		if e.ElicitationID == key {
			return e, true
		}
	}
	return store.Question{}, false
}

// raiseObservedProse stores match as the prose question keyed key of observed task t,
// expiring the task's pending question for an earlier reply. It returns the question,
// whether it is pending, and whether this call created it (false when the reply already
// had one, or nothing was stored). await, when set, is the prose key the session must
// still stand at (proseAwaits): a match the classifier found is dropped once the
// session moved on.
func (s *Service) raiseObservedProse(ctx context.Context, t store.Task, account, key string, match proseMatch, await string) (q store.Question, pending, fresh bool) {
	s.mu.Lock()
	if await != "" && !s.proseAwaits("task:"+t.ID, await) {
		s.mu.Unlock()
		s.logger.Info("prose classifier: answer dropped, the session moved on", "task_id", t.ID)
		return store.Question{}, false, false
	}
	existing, err := s.store.ListQuestions(ctx, store.QuestionFilter{
		TaskID: t.ID,
		Limit:  50,
	})
	if err != nil {
		s.mu.Unlock()
		return store.Question{}, false, false
	}
	var stale []store.Question
	for _, e := range existing {
		if e.ElicitationID == key {
			s.mu.Unlock()
			return e, e.Pending(), false
		}
		if e.Pending() {
			stale = append(stale, e)
		}
	}
	now := time.Now().UTC()
	for i := range stale {
		stale[i].Status = store.QuestionExpired
		stale[i].SnoozedUntil = nil
		stale[i].ClosedAt = &now
		if err := s.store.UpdateQuestion(ctx, stale[i]); err != nil {
			s.logger.Warn("expire prior observed prose question failed", "question", stale[i].SID, "err", err)
		}
	}
	nq := proseQuestion(match, "")
	nq.TaskID, nq.WorkerID, nq.Agent, nq.AccountID, nq.ElicitationID = t.ID, t.WorkerID, t.Agent, account, key
	nq.Refs = s.Refs(ctx, nq.Prompt, nq.Context, strings.Join(optionLabels(nq.Options), " "))
	nq.GroupKey = questionGroupKey(nq, store.ChatSession{})
	created, err := s.store.CreateQuestion(ctx, nq)
	s.mu.Unlock()

	for _, old := range stale {
		s.broadcastQuestion(ctx, old)
		s.discardThread(ctx, old.ID)
	}
	if err != nil {
		s.logger.Warn("store observed prose question failed", "task_id", t.ID, "err", err)
		return store.Question{}, false, false
	}
	s.AfterCreated(created)
	return created, true, true
}

// idleKeepsObservedQuestion reports whether pending, an observed task's open question,
// stays open when the session reports idle with replyTail (already capped). A prose
// question does until a new reply replaces it: a report with no reply tail (a hook's)
// or with no new work says nothing about the reply, and one with the question's own
// reply repeats it. A native prompt's question never does: an idle session shows no
// prompt.
func idleKeepsObservedQuestion(pending store.Question, replyTail string, newReply bool) bool {
	if pending.Source != store.QuestionSourceProse {
		return false
	}
	return replyTail == "" || !newReply || pending.ElicitationID == observedKey(observedProsePrefix, replyTail)
}

// ObservedIdleKeepsWaiting reports whether an idle report of observed task taskID, with
// replyTail and newReply as SyncObservedIdle takes them, leaves the task's pending
// question open, so the task stays waiting_input through the report.
func (s *Service) ObservedIdleKeepsWaiting(ctx context.Context, taskID, replyTail string, newReply bool) bool {
	pending, ok := s.pendingObservedQuestion(ctx, taskID)
	return ok && idleKeepsObservedQuestion(pending, protocol.ObservedReplyTail(replyTail), newReply)
}

// SyncObservedIdle reconciles an observed task's questions with an idle report of its
// session. replyTail is the closing tail of the session's latest reply ("" when the
// report carries none); newReply says the report follows new work in the session (it
// was running, or the report carries new activity).
//   - A pending prose question stays open until a new reply replaces it
//     (idleKeepsObservedQuestion).
//   - A pending native prompt's question expires: the prompt went away without the
//     session reporting work in between (answered or refused in its own app).
//   - A new reply is read for a prose question (createObservedProse).
//
// Returns (question, true) when a pending question keeps the task in waiting_input /
// ActivityAsking.
func (s *Service) SyncObservedIdle(ctx context.Context, t store.Task, account, replyTail string, newReply bool) (store.Question, bool) {
	if s == nil || s.store == nil || t.ID == "" || t.Origin != protocol.TaskOriginExternal {
		return store.Question{}, false
	}
	replyTail = protocol.ObservedReplyTail(replyTail)
	if pending, ok := s.pendingObservedQuestion(ctx, t.ID); ok {
		if idleKeepsObservedQuestion(pending, replyTail, newReply) {
			return pending, true
		}
		s.CloseObservedQuestions(ctx, t.ID, "the session is idle with no prompt or a newer reply")
	}
	if replyTail == "" || !newReply {
		return store.Question{}, false
	}
	return s.createObservedProse(ctx, t, account, replyTail)
}

// SyncObservedPrompt creates or reuses a pending Decisions question when an observed
// external session reports a genuine awaiting_decision state (e.g. Claude permission
// prompt, waitingFor, Copilot ask_user). call is the tool call the prompt asks to
// approve, when the session's machine identified it (nil otherwise): with one that can
// be told from other calls (observedPermission) the question is a permission with Allow
// and Deny, showing the call as a managed chat's permission prompt does; without, it is
// a free-text question carrying replyContext (the session's latest assistant message,
// when available) so the card is never an empty shell. newPrompt says the report follows
// new work in the session (it was running, or the report carries new activity): without
// it the report repeats the prompt the session already showed, so one the user dismissed
// is not raised again, and a bare hook notification never downgrades an already-open
// identified permission prompt.
// Returns (question, true) when a pending question exists for this prompt.
func (s *Service) SyncObservedPrompt(ctx context.Context, t store.Task, account, prompt string, call *protocol.ObservedPendingCall, replyContext string, newPrompt bool) (store.Question, bool) {
	if s == nil || s.store == nil || t.ID == "" || t.Origin != protocol.TaskOriginExternal {
		return store.Question{}, false
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = fmt.Sprintf("Waiting for your input in %s", textutil.FirstNonBlank(t.Agent, "agent"))
	}
	prompt = textutil.Clip(prompt, 240)
	// The call is part of the key: a prompt for another call ("approve Bash" again) is
	// another question, never the earlier one with the earlier call's detail.
	perm, callKey := observedPermission(call)
	key := observedKey(observedPromptPrefix, normalizedPrompt(prompt, nil)+callKey)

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
			// A bare Notification hook ("Claude needs your permission", perm == nil) must
			// not clobber an open permission prompt that already carries the tool call.
			if e.Pending() && e.Kind == store.QuestionKindPermission && perm == nil && !newPrompt {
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
	if perm != nil {
		q.Kind, q.Permission, q.Options = store.QuestionKindPermission, perm, observedPermissionOptions()
		q.Prompt = textutil.Clip(textutil.FirstNonBlank(protocol.PermissionHeadline(call.Permission()), prompt), 240)
	} else if replyContext != "" {
		q.Context = proseFullContext(protocol.ObservedReplyTail(replyContext), prompt)
	}
	q.Refs = s.Refs(ctx, q.Prompt, q.Context)
	q.GroupKey = questionGroupKey(q, store.ChatSession{})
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
	// The session moved on: a classifier answer about its last reply no longer applies.
	s.forgetProseAwait("task:" + taskID)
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

// pendingObservedQuestion returns the newest pending question attached to an observed
// task (without a managed ChatID), if any.
func (s *Service) pendingObservedQuestion(ctx context.Context, taskID string) (store.Question, bool) {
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

// TransferObservedToChat handles open observed questions when a user adopts an observed
// task into a managed chat (via the regular Adopt button):
//   - Open prose questions are bound to the new chat so the user can answer them in Syre.
//     They are the questions of a session Syre runs from here on, so autopilot decides
//     who answers each as it does for any new one (routeNew), unless the adoption is an
//     "Adopt and reply": the user is answering it.
//   - Open native observed prompts (whose live CLI prompt ended on adopt) are expired.
func (s *Service) TransferObservedToChat(ctx context.Context, taskID string, cs store.ChatSession) {
	if s == nil || s.store == nil || taskID == "" || cs.ID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	// The observed task is retired: nothing more is raised on it.
	s.forgetProseAwait("task:" + taskID)
	replying := s.adopting[taskID]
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
		if !replying {
			s.routeNew(ctx, q.ID)
		}
	}
}

// settleObservedTaskIfDone transitions an observed task back from waiting_input to idle
// (and ActivityDone) once its last pending observed question is dismissed.
func (s *Service) settleObservedTaskIfDone(ctx context.Context, taskID string) {
	if s == nil || s.store == nil || taskID == "" {
		return
	}
	if _, pending := s.pendingObservedQuestion(ctx, taskID); pending {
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

// bindObservedToChat attaches q, a question of an observed task, to cs, the managed chat
// its session was adopted into: from then on it is that chat's question.
func bindObservedToChat(q *store.Question, cs store.ChatSession) {
	q.ChatID = cs.ID
	q.TaskID = cs.TaskID
	q.GroupKey = questionGroupKey(*q, cs)
}

// AdoptAndReply adopts the observed session behind an observed question, marks the
// question answered with in's option and text, and sends the answer as the user's reply
// in the newly adopted chat (proseReplyText composes an option's sentence). Allow on a
// native permission prompt also arms the one-time pre-approval of the call it showed
// (observed_allow.go). It returns the HTTP status to answer with: 200 with the question and
// the adoption, 409 (no error) with the adoption's live conflict when the external CLI
// is busy or cannot be stopped, and an error with its status otherwise. One adoption
// runs per session: a second call while the first is in flight is ErrAdoptInProgress.
func (s *Service) AdoptAndReply(ctx context.Context, id string, in AdoptReplyInput) (AdoptReplyResult, int, error) {
	if in.OptionID == "" && len(in.OptionIDs) == 0 && strings.TrimSpace(in.Text) == "" {
		return AdoptReplyResult{}, http.StatusBadRequest, errors.New("choose an option or type a reply")
	}
	if s.observed == nil {
		return AdoptReplyResult{}, http.StatusServiceUnavailable, errors.New("observed session adoption is not available")
	}
	s.mu.Lock()
	q, err := s.store.GetQuestion(ctx, id)
	code := http.StatusOK
	switch {
	case err != nil:
		code = http.StatusNotFound
	case !q.Pending():
		code, err = http.StatusConflict, ErrClosed
	case !isObservedQuestion(q):
		code, err = http.StatusBadRequest, errors.New("question is already attached to a managed chat")
	case s.adopting[q.TaskID]:
		code, err = http.StatusConflict, ErrAdoptInProgress
	}
	// The answer is resolved before the session is touched: an option the question does
	// not have adopts nothing.
	var answer *store.QuestionAnswer
	if err == nil {
		if answer, err = resolveAnswer(q, AnswerInput{OptionID: in.OptionID, OptionIDs: in.OptionIDs, Text: in.Text}); err != nil {
			code = http.StatusBadRequest
		}
	}
	if err != nil {
		s.mu.Unlock()
		return AdoptReplyResult{}, code, err
	}
	taskID := q.TaskID
	s.adopting[taskID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.adopting, taskID)
		s.mu.Unlock()
	}()

	adoptRes, code, err := s.observed.AdoptForReply(ctx, taskID, in.ForceStop)
	if err != nil {
		return AdoptReplyResult{}, cmp.Or(code, http.StatusBadRequest), err
	}
	if !adoptRes.OK {
		return AdoptReplyResult{Adopt: &adoptRes, Error: adoptRes.Reason}, code, nil
	}

	// The session is a managed chat now. Whatever closed the question meanwhile (the
	// stopped CLI reported its session's end), the reply still goes to the chat.
	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)
	now := time.Now().UTC()
	cs, err := s.store.GetChatSession(ctx, adoptRes.ChatID)
	if err != nil {
		s.logger.Warn("adopt-reply: adopted chat not found; the question stays unanswered", "question", q.SID, "chat_id", adoptRes.ChatID, "err", err)
		return AdoptReplyResult{}, http.StatusInternalServerError, err
	}

	// If the user discussed this observed question in a side conversation before adopting,
	// summarize it into the delivered answer and discard the read-only side chat.
	if q.Thread != nil && !q.Thread.Discarded && s.threadHasUserMessages(ctx, q.ID) {
		qCopy := q
		qCopy.Answer = answer
		answer.Summary = s.threadSummary(ctx, qCopy)
	}

	s.mu.Lock()
	cur, err := s.store.GetQuestion(ctx, id)
	if err == nil {
		bindObservedToChat(&cur, cs)
		cur.Status = store.QuestionAnswered
		cur.SnoozedUntil = nil
		cur.ClosedAt = &now
		answer.By, answer.At = causedBy, now
		cur.Answer = answer
		err = s.store.UpdateQuestion(ctx, cur)
	}
	if err == nil {
		// Before the reply goes out: the resumed agent asks again only after it.
		s.armObservedAllowLocked(cur, cs)
	}
	if err != nil {
		s.mu.Unlock()
		s.logger.Warn("adopt-reply: session adopted but its question could not be answered", "question", q.SID, "chat", cs.SID, "err", err)
		return AdoptReplyResult{}, http.StatusInternalServerError, err
	}
	// Expire any other pending questions that belonged to the retired observed task.
	var others []store.Question
	if list, lerr := s.store.ListQuestions(ctx, store.QuestionFilter{
		TaskID:   taskID,
		Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated},
		Limit:    50,
	}); lerr == nil {
		for _, o := range list {
			if !isObservedQuestion(o) {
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
	s.discardThread(ctx, cur.ID)
	s.broadcastQuestion(ctx, cur)
	s.timeline.Record(ctx, store.FleetEvent{
		Kind:     store.EventKindQuestion,
		Action:   "answered",
		Cause:    causedBy,
		WorkerID: cur.WorkerID,
		ChatID:   cur.ChatID,
		Summary:  fmt.Sprintf("%s adopted session and answered %s (%s): %s", textutil.Capitalize(cause.DescribeActor(causedBy)), cur.SID, textutil.Clip(cur.Prompt, 120), answerChoiceText(answer)),
		MetaJSON: audit.Meta(map[string]any{"question_sid": cur.SID, "option_id": answer.OptionID, "adopted_chat_sid": adoptRes.ChatSID}),
	})

	// Deliver the answer as the first user turn in the newly adopted chat. One that cannot
	// be sent now stays undelivered and goes with the chat's next prompt.
	s.deliverProseAnswer(ctx, cur)

	final := s.questionByID(ctx, cur.ID)
	if final.ID == "" {
		final = cur
	}
	v := s.View(ctx, s.NewViewContext(), final, true)
	return AdoptReplyResult{Question: &v, Adopt: &adoptRes}, http.StatusOK, nil
}
