package fleetapi

import (
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

type DispatchRequest struct {
	WorkerSelector WorkerSelector `json:"worker_selector,omitzero"`
	ProjectID      string         `json:"project_id,omitempty"`
	RepoID         string         `json:"repo_id,omitempty"`
	IssueID        string         `json:"issue_id,omitempty"`
	IssueTitle     string         `json:"issue_title,omitempty"`
	ParentChatID   string         `json:"parent_chat_id,omitempty"`
	SessionKind    string         `json:"session_kind,omitempty"` // "chat" | "terminal"
	// Title is a short name for the task shown in the live work views (default: the
	// prompt's first line).
	Title       string `json:"title,omitempty" jsonschema:"Short name for the task (max 80 chars), e.g. 'SYR-2Q0CH: questions card on mobile'"`
	Agent       string `json:"agent"`
	Model       string `json:"model,omitempty"`
	RepoPath    string `json:"repo_path"`
	Branch      string `json:"branch,omitempty"`
	UseCheckout *bool  `json:"use_checkout,omitzero"`
	// CreateWorkdir creates a missing home-relative RepoPath on the machine the work
	// lands on (the fleet workspace folder; SYR-W3SVZ).
	CreateWorkdir  bool                    `json:"create_workdir,omitzero"`
	Prompt         string                  `json:"prompt"`
	Mode           string                  `json:"mode,omitempty"`
	Origin         string                  `json:"origin,omitempty"` // "orchestrator" | "direct" | "scratch"
	PermissionMode protocol.PermissionMode `json:"permission_mode,omitempty"`
	OrphanPolicy   string                  `json:"orphan_policy,omitempty"`
	TimeoutSeconds *int                    `json:"timeout_seconds,omitzero"`
	// AccountID selects the worker-local agent account ("" = the agent's default);
	// ApprovalMode and Effort are the agent's own approval mode and effort IDs.
	AccountID    string                `json:"account_id,omitempty" jsonschema:"Agent account on the worker (see GET /api/agents/accounts); empty = the agent's default account"`
	ApprovalMode protocol.ApprovalMode `json:"approval_mode,omitempty" jsonschema:"The agent's approval mode ID (from its capabilities); empty = the account default"`
	Effort       string                `json:"effort,omitempty" jsonschema:"Reasoning effort ID of the model (from capabilities); empty = the model default"`
	// Stage optionally pins the declarative routing stage ("plan", "implement",
	// "verify", "review", "orchestrate") for routing policy evaluation (SYR-GAQXS).
	Stage string `json:"stage,omitempty"`
	// Shell selects the terminal shell ID (e.g. "git-bash", "pwsh", "powershell",
	// "zsh", "bash", "fish") for terminal sessions; empty = machine default.
	Shell string `json:"shell,omitempty" jsonschema:"Terminal shell ID (git-bash, pwsh, powershell, zsh, bash, fish); empty = machine default"`
	// Kind, WorkKey and Requirements (SYR-2BE8M): the kind of work, appended to the
	// derived work key; the dispatcher's own work key instead; hard requirements on the
	// machine, remembered for the work key and inherited by later work of it.
	Kind         string            `json:"kind,omitempty" jsonschema:"Kind of work (build, test, ml-train, review, …); part of the work key"`
	WorkKey      string            `json:"work_key,omitempty" jsonschema:"Work key override; default project/epic-or-issue/repo[/kind]"`
	Requirements *WorkRequirements `json:"requirements,omitzero" jsonschema:"Hard requirements on the machine (os, arch, min_ram_gb, min_disk_free_gb, tools, auth, virtualization); remembered for the work key"`
	// DryRun explains where the work would go without dispatching it (SYR-QY2TG);
	// Seed stands in for the task id in the rotation of work with no profile yet.
	DryRun bool   `json:"dry_run,omitzero"`
	Seed   string `json:"seed,omitempty"`
}

type DispatchResult struct {
	TaskID           string              `json:"task_id"`
	TaskSID          string              `json:"task_sid"`
	ChatID           string              `json:"chat_id,omitempty"`
	ChatSID          string              `json:"chat_sid,omitempty"`
	WorkerID         string              `json:"worker_id,omitempty"`
	ProjectID        string              `json:"project_id,omitempty"`
	RepoID           string              `json:"repo_id,omitempty"`
	IssueID          string              `json:"issue_id,omitempty"`
	SessionKind      string              `json:"session_kind,omitempty"`
	Agent            string              `json:"agent,omitempty"`
	Model            string              `json:"model,omitempty"`
	Status           protocol.TaskStatus `json:"status"`
	WorkdirEffective string              `json:"workdir_effective"`
	// Warnings are non-fatal notes, e.g. the account's usage window is exhausted.
	Warnings []string `json:"warnings,omitempty"`
	// Placement answers a dry run (nothing was dispatched).
	Placement *PlacementExplanation `json:"placement,omitzero"`
}

type TaskListItem struct {
	TaskID         string              `json:"task_id"`
	TaskSID        string              `json:"task_sid"`
	WorkerID       string              `json:"worker_id,omitempty"`
	WorkerSID      string              `json:"worker_sid,omitempty"`
	Agent          string              `json:"agent"`
	Status         protocol.TaskStatus `json:"status"`
	Branch         string              `json:"branch,omitempty"`
	Workdir        string              `json:"workdir"`
	Mode           string              `json:"mode"`
	ElapsedSeconds int64               `json:"elapsed_seconds"`
	LastMilestone  string              `json:"last_milestone,omitempty"`
	CreatedAt      string              `json:"created_at"`
	// LastCause attributes the last status change (who, through what, how sure).
	LastCause *store.Cause `json:"last_cause,omitzero"`
	// SuspendedBy is "user" or "pause" while the task is suspended.
	SuspendedBy string `json:"suspended_by,omitempty"`
	// Holds lists active holds on the task's session or machine ("h… summary").
	Holds []string `json:"holds,omitempty"`
}

type TaskResult struct {
	TaskID           string               `json:"task_id"`
	TaskSID          string               `json:"task_sid"`
	WorkerID         string               `json:"worker_id,omitempty"`
	Agent            string               `json:"agent"`
	Status           protocol.TaskStatus  `json:"status"`
	ExitCode         *int                 `json:"exit_code,omitzero"`
	DurationSeconds  int64                `json:"duration_seconds"`
	Summary          string               `json:"summary"`
	Digest           *protocol.RunDigest  `json:"digest,omitzero"`
	GitSummary       *protocol.GitSummary `json:"git_summary,omitzero"`
	RecentMilestones []string             `json:"recent_milestones,omitempty"`
	// LastCause attributes the last status change; Holds lists active holds covering it.
	LastCause   *store.Cause `json:"last_cause,omitzero"`
	SuspendedBy string       `json:"suspended_by,omitempty"`
	Holds       []string     `json:"holds,omitempty"`
}

type ActionResult struct {
	OK      bool                `json:"ok"`
	TaskID  string              `json:"task_id"`
	TaskSID string              `json:"task_sid"`
	Status  protocol.TaskStatus `json:"status"`
}
