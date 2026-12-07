package events

// Events the hub's legacy core (projects, repos, delivery; internal/controller) emits.
// Factory domains define their own events in their packages; these live here until the
// core they come from is a domain package of its own.

// MergeLanded: delivery merged a task's work into Branch of a repo at SHA (a direct
// merge, a PR/MR Syre merged, or one the delivery poll saw merged). SHA is "" when the
// forge did not say which commit; DeliveryDefault is the delivery's default branch, for
// a repo that names none. IssueID is the issue the task worked on ("" none).
type MergeLanded struct {
	ProjectID       string `json:"project_id"`
	RepoID          string `json:"repo_id"`
	TaskID          string `json:"task_id,omitempty"`
	IssueID         string `json:"issue_id,omitempty"`
	Branch          string `json:"branch"`
	DeliveryDefault string `json:"delivery_default,omitempty"`
	SHA             string `json:"sha,omitempty"`
}

func (MergeLanded) EventType() string { return "delivery.merge_landed" }

// IssueReviewReady: an issue's run passed its gate and the issue moved to review (its
// work is ready to be delivered, or merged into its epic's integration branch).
type IssueReviewReady struct {
	IssueID   string `json:"issue_id"`
	ProjectID string `json:"project_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	ChatID    string `json:"chat_id,omitempty"`
}

func (IssueReviewReady) EventType() string { return "work.issue_review_ready" }

// RepoDeleted: a repo was deleted (unlinked from its last project, or with its project).
type RepoDeleted struct {
	RepoID string `json:"repo_id"`
}

func (RepoDeleted) EventType() string { return "work.repo_deleted" }

// ProjectDeleted: a project was deleted.
type ProjectDeleted struct {
	ProjectID string `json:"project_id"`
}

func (ProjectDeleted) EventType() string { return "work.project_deleted" }

// ChatDeleted: a chat was deleted (a project's deletion deletes its chats with it, and
// publishes ProjectDeleted only).
type ChatDeleted struct {
	ChatID    string `json:"chat_id"`
	ChatSID   string `json:"chat_sid"`
	ProjectID string `json:"project_id,omitempty"`
}

func (ChatDeleted) EventType() string { return "work.chat_deleted" }
