package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
)

// Cross-agent review (docs/design/autopilot.md "Verification gate and self-repair";
// docs/design/review.md): with autonomy.cross_review on, an issue whose verify passed
// isn't moved to review yet. The review domain opens a round: a reviewer chat on a
// different agent (or model), read-only, reads the change from the hub's shadow repo and
// answers APPROVE or CHANGES with a Change Guide. Approval completes the run; changes go
// back to the author session as its next turn, up to retry_limit rounds. The rounds are
// the domain's rows, so a hub restart loses none. This file is the core's side: whether
// cross-review applies, who reviews, and the reviewer chats themselves (coreReviewers).

// issueCrossReview resolves autonomy.cross_review: issue, then project, then off.
func (h *Hub) issueCrossReview(ctx context.Context, tk store.Issue) bool {
	if tk.Autonomy.CrossReview != nil {
		return *tk.Autonomy.CrossReview
	}
	if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil && p.Autonomy.CrossReview != nil {
		return *p.Autonomy.CrossReview
	}
	return false
}

// maybeStartCrossReview starts a review round for tk when cross-review applies and
// returns true; false means the run should complete normally. The round starts in the
// background: this is called on the worker connection's read loop, and the round waits
// for the turn's snapshots to reach the hub.
func (h *Hub) maybeStartCrossReview(ctx context.Context, tk store.Issue, author store.ChatSession, task *store.Task, dig *protocol.RunDigest, summary string) bool {
	revs := h.mods.reviews
	if task == nil || revs == nil || !h.issueCrossReview(ctx, tk) {
		return false
	}
	run := review.Run{IssueID: tk.ID, AuthorChatID: author.ID, TaskID: task.ID, Digest: dig, Summary: summary}
	return h.goBackground(func(bctx context.Context) {
		if !revs.StartCrossReview(bctx, run) {
			coreReviewRuns{h}.Complete(bctx, run)
		}
	})
}

// pickReviewerForIssue resolves the reviewer agent/account/model/effort using the
// effective "review" stage routing policy when configured (SYR-7PHCM), falling back
// to pickReviewer when no review rule matches.
func (h *Hub) pickReviewerForIssue(ctx context.Context, tk store.Issue, author store.ChatSession) (agent, accountID, model, effort, waitReason string) {
	if policy := h.effectiveRoutingPolicy(ctx, tk.ProjectID); policy != nil {
		idx, _ := h.loadProviderIndex(ctx)
		var workerAgents []string
		if w, err := h.store.GetWorker(ctx, author.WorkerID); err == nil {
			workerAgents = w.Agents
		}
		rd := routing.Evaluate(policy, routing.Input{
			Stage:           store.RoutingStageReview,
			Issue:           h.routingIssueContext(ctx, tk, nil),
			ProviderIndex:   idx,
			ActiveCounts:    h.activeRoutingCounts(ctx),
			MachineAccounts: h.subscriptions.WorkerAccounts(ctx, author.WorkerID),
			MachineAgents:   workerAgents,
		})
		if rd.Matched {
			if rd.WaitForReset {
				return "", "", "", "", rd.Reason
			}
			if rd.Selected.Agent != "" || rd.Selected.AccountID != "" {
				return rd.Selected.Agent, rd.Selected.AccountID, rd.Selected.Model, rd.Selected.Effort, ""
			}
		}
	}
	a, m := h.pickReviewer(ctx, author)
	return a, "", m, "", ""
}

// pickReviewer prefers a different agent on the author's machine; otherwise the same
// agent with a different model when one is known.
func (h *Hub) pickReviewer(ctx context.Context, author store.ChatSession) (agent, model string) {
	if w, err := h.store.GetWorker(ctx, author.WorkerID); err == nil {
		for _, a := range w.Agents {
			if a == author.Agent || a == "shell" {
				continue
			}
			if acct, ok := h.lookupAccount(ctx, w.ID, a, ""); ok && acct.ChatSupported {
				return a, ""
			}
		}
	}
	if acct, ok := h.lookupAccount(ctx, author.WorkerID, author.Agent, author.AccountID); ok {
		for _, m := range acct.Models {
			if m.ID != author.Model {
				return author.Agent, m.ID
			}
		}
	}
	return author.Agent, author.Model
}

// readOnlyApprovalMode picks the reviewer's lowest-risk mode (plan/read-only).
func (h *Hub) readOnlyApprovalMode(ctx context.Context, cs store.ChatSession) protocol.ApprovalMode {
	acct, ok := h.lookupAccount(ctx, cs.WorkerID, cs.Agent, cs.AccountID)
	if !ok || len(acct.Approvals) == 0 {
		return cs.ApprovalMode
	}
	var best protocol.ApprovalMode
	bestRisk := 1 << 30
	for _, m := range acct.Approvals {
		if m.Disabled == "" && m.Risk < bestRisk {
			best, bestRisk = m.ID, m.Risk
		}
	}
	return best
}

// lastAssistantText is the agent's answer in the chat's last turn ("" none yet).
func (h *Hub) lastAssistantText(ctx context.Context, chatID string) string {
	// The events since the last turn began (a prompt, or the note of a turn Syre
	// started), walked back from the chat's end.
	var turn []store.ChatEvent
	if err := h.chatEventsBackward(ctx, chatID, func(e store.ChatEvent) bool {
		if e.BeginsTurn() {
			return false
		}
		turn = append(turn, e)
		return true
	}); err != nil {
		return ""
	}
	slices.Reverse(turn)
	var deltas []byte
	last := ""
	for _, e := range turn {
		var ev protocol.AgentChatEvent
		if err := json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions); err != nil {
			continue
		}
		switch ev.Kind {
		case protocol.EventUserMessage: // the walk stopped at it
		case protocol.EventMessage:
			last, deltas = ev.Text, deltas[:0]
		case protocol.EventMessageDelta:
			deltas = append(deltas, ev.Text...)
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventThoughtDelta,
			protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK,
			protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent,
			protocol.EventJob, protocol.EventError, protocol.EventTitle, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	if last == "" {
		last = string(deltas)
	}
	return last
}

// --- the review domain's reviewers ---------------------------------------------------------

// coreReviewers is review.Reviewers over the hub's chats: a reviewer is a chat on the
// author's machine and folder, on a different agent (or model) when one is available (the
// review stage's routing policy first, for an issue), in its lowest-risk approval mode,
// with the issue's tools (issue_get view=diff|file reads the hub's copy of the change).
type coreReviewers struct{ h *Hub }

func (c coreReviewers) Create(ctx context.Context, req review.ReviewerRequest) (review.Reviewer, error) {
	h := c.h
	sub := req.Subject
	author, err := h.store.GetChatSession(ctx, sub.ChatID)
	if err != nil {
		return review.Reviewer{}, domainErr{err: err, kind: review.ErrUnavailable}
	}
	var agent, accountID, model, effort string
	if sub.IssueID != "" {
		tk, err := h.store.GetIssue(ctx, sub.IssueID)
		if err != nil {
			return review.Reviewer{}, reviewErr(err)
		}
		var wait string
		if agent, accountID, model, effort, wait = h.pickReviewerForIssue(ctx, tk, author); wait != "" {
			return review.Reviewer{}, domainErr{err: errors.New("the review routing policy waits: " + wait), kind: review.ErrUnavailable}
		}
	} else {
		agent, model = h.pickReviewer(ctx, author)
	}
	now := time.Now().UTC()
	cs := store.ChatSession{
		ID: ids.UUID(), Title: req.Title, Backend: store.ChatBackendAgent, WorkerID: author.WorkerID, Agent: agent, AccountID: accountID,
		Model: model, Effort: effort, Cwd: author.Cwd, ProjectID: sub.ProjectID, IssueID: sub.IssueID, Origin: store.ChatOriginReview,
		ParentChatID: author.ID, Status: protocol.ChatStatusStarting, CreatedAt: now, UpdatedAt: now,
	}
	if sid, err := h.store.NewSID(ctx, ids.Chat); err == nil {
		cs.SID = sid
	}
	h.resolveChatTarget(ctx, &cs)
	cs.ApprovalMode = h.readOnlyApprovalMode(ctx, cs)
	h.initNotesCursor(ctx, &cs)
	if err := h.store.CreateChatSession(ctx, cs); err != nil {
		return review.Reviewer{}, err
	}
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
	return review.Reviewer{ChatID: cs.ID, Agent: cs.Agent}, nil
}

func (c coreReviewers) Send(ctx context.Context, chatID, prompt string) error {
	cs, err := c.h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return reviewErr(err)
	}
	return c.h.sendAgentChat(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: prompt})
}

// State reads a reviewer chat: working while its turn runs (a chat still starting only
// while its machine runs it: one the hub stopped before it was prompted never answers).
func (c coreReviewers) State(ctx context.Context, chatID string) (review.ReviewerState, error) {
	h := c.h
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return review.ReviewerState{}, reviewErr(err)
	}
	st := review.ReviewerState{Failed: cs.Status == protocol.ChatStatusFailed}
	switch cs.Status {
	case protocol.ChatStatusWorking, protocol.ChatStatusAwaitingDecision:
		st.Working = true
	case protocol.ChatStatusStarting:
		wc := h.workerConnFor(cs.WorkerID)
		st.Working = wc != nil && wc.isChatActive(cs.ID)
	case protocol.ChatStatusReady, protocol.ChatStatusIdle, protocol.ChatStatusDone, protocol.ChatStatusDormant, protocol.ChatStatusFailed,
		protocol.ChatStatusCanceled, protocol.ChatStatusSuspended, protocol.ChatStatusReleased:
	}
	if !st.Failed {
		st.Reply = h.lastAssistantText(ctx, chatID)
	}
	return st, nil
}

func (c coreReviewers) Close(ctx context.Context, chatID string) { c.h.closeChat(ctx, chatID) }

// coreReviewRuns is review.Runs over the issue lifecycle: what a cross-review's verdict
// does to the issue's run.
type coreReviewRuns struct{ h *Hub }

func (c coreReviewRuns) run(ctx context.Context, run review.Run) (store.Issue, store.ChatSession, *store.Task, bool) {
	tk, err := c.h.store.GetIssue(ctx, run.IssueID)
	if err != nil {
		c.h.logger.Warn("cross-review: the issue is gone", "issue_id", run.IssueID, "err", err)
		return store.Issue{}, store.ChatSession{}, nil, false
	}
	author, _ := c.h.store.GetChatSession(ctx, run.AuthorChatID) //nolint:errcheck // a run without its chat still completes
	var task *store.Task
	if t, err := c.h.store.GetTask(ctx, run.TaskID); err == nil {
		task = &t
	}
	return tk, author, task, true
}

func (c coreReviewRuns) Complete(ctx context.Context, run review.Run) {
	if tk, author, task, ok := c.run(ctx, run); ok {
		c.h.completeIssueRun(ctx, tk, author, task, run.Digest, run.Summary)
	}
}

func (c coreReviewRuns) Escalate(ctx context.Context, run review.Run) {
	tk, _, task, ok := c.run(ctx, run)
	if !ok {
		return
	}
	if updated, changed, err := c.h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusAwaitingDecision); err == nil && changed {
		c.h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		c.h.pulseIssueTransition(ctx, updated, task, run.Digest, "")
	}
}

func (c coreReviewRuns) SendTurn(ctx context.Context, issueID, text string) error {
	return c.h.SendIssueTurn(ctx, issueID, text)
}

func (c coreReviewRuns) Comment(ctx context.Context, issueID, author, body string) {
	if _, err := c.h.store.CreateIssueComment(ctx, store.IssueComment{IssueID: issueID, Author: author, Body: body}); err != nil {
		c.h.logger.Warn("cross-review: comment the verdict failed", "issue_id", issueID, "err", err)
		return
	}
	c.h.questions.IssueCommented(ctx, issueID)
}

func (c coreReviewRuns) RetryLimit(ctx context.Context, issueID string) int {
	tk, err := c.h.store.GetIssue(ctx, issueID)
	if err != nil {
		return defaultIssueRetryLimit
	}
	limit, _ := c.h.issueAutonomy(ctx, tk)
	return limit
}
