package store

import (
	"time"

	"github.com/BryanSant/syre/internal/forge"
)

// ReviewDecision is one Review decision on a task's work, kept for the decision timing
// (docs/design/factory.md, "Decision timing"): when the work became available to review,
// when a person decided, and whether it was the first decision on the work. Decision is
// ReviewApproved or ReviewChangesRequested.
type ReviewDecision struct {
	ID        int64  `json:"id"`
	TaskID    string `json:"task_id"`
	IssueID   string `json:"issue_id,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	// Subject is the work the decision is on, across the sessions that carried it: the
	// issue, else the task whose requested changes a follow-up session took over, else the
	// task.
	Subject  string        `json:"subject"`
	Decision ReviewVerdict `json:"decision"`
	// Round is 1 for the first decision on Subject, 2 for the one after changes were
	// requested once, and so on.
	Round       int       `json:"round"`
	DecidedBy   string    `json:"decided_by,omitempty"`
	AvailableAt time.Time `json:"available_at"`
	DecidedAt   time.Time `json:"decided_at"`
}

// ReviewDecisionFilter selects Review decisions made at or after Since.
type ReviewDecisionFilter struct {
	ProjectID string
	Since     time.Time
	Limit     int
}

// RepoPR is one repository's PR/MR in a multi-repo delivery.
type RepoPR struct {
	Repo      string            `json:"repo"`
	Number    int               `json:"number"`
	URL       string            `json:"url,omitempty"`
	RemoteURL string            `json:"remote_url,omitempty"`
	State     forge.PRState     `json:"state,omitempty"`
	Checks    forge.ChecksState `json:"checks,omitempty"`
}

// ReviewVerdict is the user's decision on finished work (Review.Decision, "" while
// undecided; ReviewDecision.Decision).
type ReviewVerdict string

const (
	ReviewApproved         ReviewVerdict = "approved"
	ReviewChangesRequested ReviewVerdict = "changes_requested"
)

// DeliveryMode is what Approve does with an agent's branch (SYR-H50YW). The zero value
// on a project/repo/global setting means "inherit / auto default".
type DeliveryMode string

const (
	DeliveryModeDirect     DeliveryMode = "direct"
	DeliveryModePRMerge    DeliveryMode = "pr_merge"
	DeliveryModePROpen     DeliveryMode = "pr_open"
	DeliveryModeKeepBranch DeliveryMode = "keep_branch"
	// DeliveryModeEpic is an epic child's Approve (a review record's mode, never a
	// setting): its work lands with the epic's integration branch, delivered once.
	DeliveryModeEpic DeliveryMode = "epic"
)

// Merge styles (SYR-H50YW). Empty string means "inherit / default (squash)".
const (
	MergeStyleSquash = "squash"
	MergeStyleMerge  = "merge"
	MergeStyleRebase = "rebase"
)

// DeliveryStatus is the outcome of a delivery (Review.DeliveryStatus).
type DeliveryStatus string

const (
	DeliveryStatusDelivered DeliveryStatus = "delivered"  // merged (direct or PR) or keep_branch accepted
	DeliveryStatusPROpen    DeliveryStatus = "pr_open"    // PR/MR is open (pre-approval in pr_merge, or delivered in pr_open)
	DeliveryStatusAutoMerge DeliveryStatus = "auto_merge" // PR/MR has auto-merge enabled when checks pass
	DeliveryStatusManual    DeliveryStatus = "manual"     // branch pushed; no forge credential, CompareURL shown
	DeliveryStatusConflict  DeliveryStatus = "conflict"   // direct merge conflicted; sent back to the agent
	DeliveryStatusClosed    DeliveryStatus = "closed"     // tracked PR/MR was closed without merging
	DeliveryStatusFailed    DeliveryStatus = "failed"     // delivery failed; DeliveryMessage explains why
	DeliveryStatusOffline   DeliveryStatus = "offline"    // owning machine was offline
)

// ValidDeliveryMode reports whether m is empty (inherit/auto) or a known delivery mode.
func ValidDeliveryMode(m DeliveryMode) bool {
	switch m {
	case "", DeliveryModeDirect, DeliveryModePRMerge, DeliveryModePROpen, DeliveryModeKeepBranch:
		return true
	case DeliveryModeEpic:
		return false
	}
	return false
}

// ValidMergeStyle reports whether s is empty (inherit/default) or a known merge style.
func ValidMergeStyle(s string) bool {
	switch s {
	case "", MergeStyleSquash, MergeStyleMerge, MergeStyleRebase:
		return true
	}
	return false
}

// Review is the user's review decision on finished work, its delivery outcome, PR/MR
// tracking state, and the Expedite flag: one per session (TaskID or ChatID), shared by
// every client.
type Review struct {
	ID     string `json:"id"`
	SID    string `json:"sid"`
	TaskID string `json:"task_id,omitempty"`
	ChatID string `json:"chat_id,omitempty"`
	// Decision is "" (not decided), approved or changes_requested; Note is the change
	// request (or the approval comment).
	Decision  ReviewVerdict `json:"decision,omitempty"`
	Note      string        `json:"note,omitempty"`
	DecidedBy string        `json:"decided_by,omitempty"`
	DecidedAt *time.Time    `json:"decided_at,omitzero"`
	// Delivery outcome and PR/MR tracking (SYR-H50YW).
	DeliveryMode    DeliveryMode      `json:"delivery_mode,omitempty"`
	DeliveryStatus  DeliveryStatus    `json:"delivery_status,omitempty"`
	DeliveryMessage string            `json:"delivery_message,omitempty"`
	MergeMethod     string            `json:"merge_method,omitempty"`
	MergeSHA        string            `json:"merge_sha,omitempty"`
	PRNumber        int               `json:"pr_number,omitzero"`
	PRURL           string            `json:"pr_url,omitempty"`
	PRState         forge.PRState     `json:"pr_state,omitempty"`
	PRChecks        forge.ChecksState `json:"pr_checks,omitempty"`
	PRAutoMerge     bool              `json:"pr_auto_merge,omitzero"`
	CompareURL      string            `json:"compare_url,omitempty"`
	PRRemoteURL     string            `json:"pr_remote_url,omitempty"`
	// PRBase is the PR's base branch: the default branch, or a blocker's branch while
	// the issue is stacked on an unmerged PR (retargeted when that PR merges).
	PRBase          string     `json:"pr_base,omitempty"`
	PRLastCommentAt *time.Time `json:"pr_last_comment_at,omitzero"`
	// RepoPRs tracks the PRs/MRs of a multi-repo issue's other repos (the PR* fields
	// above hold the first repo's).
	RepoPRs []RepoPR `json:"repo_prs,omitempty"`
	// FollowUpTaskID is the session that received requested changes.
	FollowUpTaskID string     `json:"follow_up_task_id,omitempty"`
	Expedite       bool       `json:"expedite"`
	ExpeditedAt    *time.Time `json:"expedited_at,omitzero"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}
