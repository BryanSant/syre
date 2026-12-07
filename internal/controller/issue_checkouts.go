package controller

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

const (
	checkoutRetentionDaysSetting = "checkout_retention_days"
	defaultCheckoutRetentionDays = 7
	maxCheckoutRetentionDays     = 365
)

// checkoutRetention returns how long failed/canceled issue checkouts are retained
// before automatic cleanup (Hub override -> controller setting -> 7 days default).
func (h *Hub) checkoutRetention(ctx context.Context) time.Duration {
	if h.CheckoutRetention > 0 {
		return h.CheckoutRetention
	}
	if h.store != nil {
		if saved, err := h.store.GetAllSettings(ctx); err == nil {
			if raw := strings.TrimSpace(saved[checkoutRetentionDaysSetting]); raw != "" {
				if days, err := strconv.Atoi(raw); err == nil && days >= 0 && days <= maxCheckoutRetentionDays {
					return time.Duration(days) * 24 * time.Hour
				}
			}
		}
	}
	return defaultCheckoutRetentionDays * 24 * time.Hour
}

// CleanupIssueCheckouts asks the owning daemon(s) to remove all uncleaned checkouts
// provisioned for tasks of issueID (each checkout's branch is kept in the repository it
// was cloned from, its refs/syre/* go with it).
func (h *Hub) CleanupIssueCheckouts(ctx context.Context, issueID string) error {
	if issueID == "" || h.store == nil {
		return nil
	}
	tasks, err := h.store.ListTasksByIssue(ctx, issueID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, t := range tasks {
		if len(t.Checkouts) == 0 || t.CheckoutsCleanedAt != nil {
			continue
		}
		h.cleanupTaskCheckouts(ctx, t, now)
	}
	return nil
}

// cleanupTaskCheckouts sends git.checkout.cleanup for each checkout recorded on t.
// Returns true if every checkout was removed and the task was marked cleaned.
func (h *Hub) cleanupTaskCheckouts(ctx context.Context, t store.Task, now time.Time) bool {
	if len(t.Checkouts) == 0 || t.WorkerID == "" || !h.IsWorkerConnected(t.WorkerID) {
		return false
	}
	allOK := true
	for _, wt := range t.Checkouts {
		if strings.TrimSpace(wt.Path) == "" {
			continue
		}
		rpcCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		env, err := h.RequestWorker(rpcCtx, t.WorkerID, protocol.MsgGitCheckoutCleanup, protocol.GitCheckoutCleanupRequest{Workdir: wt.Path})
		cancel()
		if err != nil {
			h.logger.Warn("issue checkout cleanup RPC failed",
				"task_id", t.ID, "issue_id", t.IssueID, "worker_id", t.WorkerID, "checkout", wt.Path, "err", err)
			allOK = false
			continue
		}
		res, decErr := protocol.DecodePayload[protocol.GitCheckoutCleanupResult](env)
		if decErr != nil || !res.OK {
			errMsg := ""
			if decErr != nil {
				errMsg = decErr.Error()
			} else {
				errMsg = res.Error
			}
			h.logger.Warn("issue checkout cleanup returned error",
				"task_id", t.ID, "issue_id", t.IssueID, "worker_id", t.WorkerID, "checkout", wt.Path, "err", errMsg)
			allOK = false
		}
	}
	if allOK {
		_ = h.store.MarkTaskCheckoutsCleaned(ctx, t.ID, now)
	}
	return allOK
}

// sweepIssueCheckouts removes checkouts for:
//   - issues in done status (or deleted issues) immediately (retrying if the worker was offline), and
//   - issues in failed/canceled status once their retention period has elapsed.
func (h *Hub) sweepIssueCheckouts(ctx context.Context, now time.Time) {
	if h.store == nil {
		return
	}
	tasks, err := h.store.ListTasksPendingCheckoutCleanup(ctx, 100)
	if err != nil || len(tasks) == 0 {
		return
	}
	retention := h.checkoutRetention(ctx)
	for _, t := range tasks {
		if ctx.Err() != nil {
			return
		}
		tk, err := h.store.GetIssue(ctx, t.IssueID)
		if errors.Is(err, store.ErrNotFound) {
			h.cleanupTaskCheckouts(ctx, t, now)
			continue
		}
		if err != nil {
			continue
		}
		switch tk.Status {
		case store.IssueStatusDone:
			h.cleanupTaskCheckouts(ctx, t, now)
		case store.IssueStatusFailed, store.IssueStatusCanceled:
			ref := tk.UpdatedAt
			if ref.IsZero() && t.CompletedAt != nil {
				ref = *t.CompletedAt
			}
			if !ref.IsZero() && now.Sub(ref) >= retention {
				h.cleanupTaskCheckouts(ctx, t, now)
			}
		}
	}
}
