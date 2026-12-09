package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

const decisionCheckpointTimeout = 3 * time.Second

// errQuestionReverted is returned when reverting a question that was (or is being) reverted.
var errQuestionReverted = errors.New("this question was already reverted to its checkpoint")

// resolveQuestionWorkdir finds the worker ID and git workdir associated with q.
func (h *Hub) resolveQuestionWorkdir(ctx context.Context, q store.Question) (workerID, workdir string) {
	workerID = strings.TrimSpace(q.WorkerID)
	workdir = strings.TrimSpace(q.CheckpointWorkdir)
	var taskID = strings.TrimSpace(q.TaskID)
	if q.ChatID != "" {
		if cs, err := h.store.GetChatSession(ctx, q.ChatID); err == nil {
			if workerID == "" {
				workerID = strings.TrimSpace(cs.WorkerID)
			}
			if workdir == "" {
				workdir = strings.TrimSpace(cs.Cwd)
			}
			if taskID == "" {
				taskID = strings.TrimSpace(cs.TaskID)
			}
		}
	}
	if (workdir == "" || workerID == "") && taskID != "" {
		if tk, err := h.store.GetTask(ctx, taskID); err == nil {
			if workdir == "" {
				workdir = strings.TrimSpace(firstNonEmpty(tk.EffectiveDir, tk.Workdir))
			}
			if workerID == "" {
				workerID = strings.TrimSpace(tk.WorkerID)
			}
		}
	}
	return workerID, workdir
}

// captureDecisionCheckpoint asks syred to record a lightweight git checkpoint
// (refs/syre/decisions/<q.SID>) for q's chat workdir. Best-effort with a short
// timeout so it never blocks auto-decision delivery.
func (h *Hub) captureDecisionCheckpoint(ctx context.Context, q store.Question) (ref, sha, workdir string) {
	if h == nil || q.SID == "" {
		return "", "", ""
	}
	ctx = context.WithoutCancel(ctx)
	workerID, dir := h.resolveQuestionWorkdir(ctx, q)
	if workerID == "" || dir == "" || h.workerConnFor(workerID) == nil {
		return "", "", ""
	}
	rpcCtx, cancel := context.WithTimeout(ctx, decisionCheckpointTimeout)
	defer cancel()
	env, err := h.RequestWorker(rpcCtx, workerID, protocol.MsgCheckpointCreate, protocol.CheckpointCreateRequest{
		Workdir:     dir,
		QuestionSID: q.SID,
	})
	if err != nil {
		h.logger.Debug("decision checkpoint capture skipped", "question", q.SID, "worker_id", workerID, "err", err)
		return "", "", ""
	}
	res, err := protocol.DecodePayload[protocol.CheckpointCreateResult](env)
	if err != nil || !res.OK || res.Ref == "" {
		if err != nil {
			h.logger.Debug("decision checkpoint decode failed", "question", q.SID, "err", err)
		} else if res.Error != "" {
			h.logger.Debug("decision checkpoint not captured", "question", q.SID, "err", res.Error)
		}
		return "", "", ""
	}
	return res.Ref, res.SHA, dir
}

// revertQuestion asks syred to reset the chat's checkout back to the question's pre-decision
// checkpoint, records the user's replacement answer (with Reverted=true), logs the revert
// in Actions, and resumes the chat session with the new answer as a fresh turn.
func (h *Hub) revertQuestion(ctx context.Context, id string, in questionAnswerInput) (store.Question, error) {
	ctx = context.WithoutCancel(ctx)
	cause := causeFrom(ctx)

	h.questions.mu.Lock()
	q, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	if q.CheckpointRef == "" {
		h.questions.mu.Unlock()
		return q, errors.New("this question has no decision checkpoint to revert to")
	}
	if q.Status != store.QuestionAnswered || (!isAutoAnswered(q) && q.Delegation == nil) {
		h.questions.mu.Unlock()
		return q, errors.New("only auto-decided questions with a checkpoint can be reverted")
	}
	// Once reverted, the checkpoint is behind the work done since: reverting again (a
	// double click, a stale card) would reset the checkout under it.
	h.questions.init()
	if q.Answer.Reverted || h.questions.reverting[id] {
		h.questions.mu.Unlock()
		return q, errQuestionReverted
	}

	optID, optLabel := "", ""
	text := strings.TrimSpace(in.Text)
	if in.OptionID != "" {
		found := false
		for _, o := range q.Options {
			if o.ID == in.OptionID || strings.EqualFold(o.Label, in.OptionID) {
				optID, optLabel, found = o.ID, o.Label, true
				break
			}
		}
		if !found {
			h.questions.mu.Unlock()
			return q, fmt.Errorf("unknown option %q", in.OptionID)
		}
	}
	if optID == "" && text == "" {
		h.questions.mu.Unlock()
		return q, errors.New("choose an option or type an answer")
	}
	if optID == "" && !q.AllowText && len(q.Options) > 0 {
		h.questions.mu.Unlock()
		return q, errors.New("this question needs one of its options")
	}
	workerID, workdir := h.resolveQuestionWorkdir(ctx, q)
	checkpointRef := q.CheckpointRef
	checkpointSHA := q.CheckpointSHA
	h.questions.reverting[id] = true
	h.questions.mu.Unlock()
	defer func() {
		h.questions.mu.Lock()
		delete(h.questions.reverting, id)
		h.questions.mu.Unlock()
	}()

	if workerID == "" || workdir == "" {
		return q, errors.New("cannot revert: no worker workdir recorded for this question")
	}

	rpcCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	env, err := h.RequestWorker(rpcCtx, workerID, protocol.MsgCheckpointRevert, protocol.CheckpointRevertRequest{
		Workdir: workdir,
		Ref:     checkpointRef,
	})
	if err != nil {
		return q, fmt.Errorf("revert checkpoint on worker: %w", err)
	}
	res, err := protocol.DecodePayload[protocol.CheckpointRevertResult](env)
	if err != nil {
		return q, fmt.Errorf("decode checkpoint revert result: %w", err)
	}
	if !res.OK {
		return q, errors.New(firstNonEmpty(res.Error, "failed to revert checkout to decision checkpoint"))
	}

	now := time.Now().UTC()
	h.questions.mu.Lock()
	cur, err := h.store.GetQuestion(ctx, id)
	if err != nil {
		h.questions.mu.Unlock()
		return q, err
	}
	a := &store.QuestionAnswer{
		OptionID:   optID,
		Label:      optLabel,
		Text:       text,
		By:         cause,
		At:         now,
		Correction: true,
		Reverted:   true,
	}
	if cur.Delegation != nil {
		cur.Delegation.State = store.DelegationOverridden
		cur.Delegation.HeldAt = nil
		cur.Delegation.HeldRemainingMS = 0
		h.stopDelegationTimer(cur.ID)
	}
	cur.Answer = a
	cur.Status = store.QuestionAnswered
	cur.SnoozedUntil = nil
	cur.ClosedAt = &now
	if err := h.store.UpdateQuestion(ctx, cur); err != nil {
		h.questions.mu.Unlock()
		return cur, err
	}
	h.questions.mu.Unlock()

	h.broadcastQuestion(ctx, cur)
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindQuestion, Action: "reverted", Cause: cause, WorkerID: cur.WorkerID, ChatID: cur.ChatID,
		Summary: fmt.Sprintf("%s reverted %s to checkpoint %s and answered %s", capitalize(describeActor(cause)), cur.SID, firstNonEmpty(shortSHA(checkpointSHA), checkpointRef), answerChoiceText(a)),
		MetaJSON: auditMeta(map[string]any{
			"question_sid":   cur.SID,
			"option_id":      a.OptionID,
			"checkpoint_ref": checkpointRef,
			"checkpoint_sha": checkpointSHA,
			"reverted":       true,
		}),
	})
	h.deliverAnswer(ctx, cur)
	return h.questionByID(ctx, cur.ID), nil
}
