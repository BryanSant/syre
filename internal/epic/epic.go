// Package epic is the epic consolidator (docs/design/epic-consolidator.md): an epic's
// children work on any machines and never push half-finished branches to a remote; their
// work comes together on the epic's integration branch, syre/epic/<epic sid>, kept in the
// hub's shadow repo of each repo, and leaves the fleet once, as one delivery.
//
//   - Fan-out: a child issue dispatched to any machine starts from the integration
//     branch (StartFor: a bundle of it from the shadow repo, downloaded over the
//     machine's link while its checkout is made).
//   - Fan-in: a child whose run passed its gate (it reached review) is merged into the
//     integration branch on the hub, in a temporary worktree of the shadow repo, from the
//     latest turn snapshot of its work (uncommitted work committed on the hub). A genuine
//     conflict opens a conflict-resolution issue under the epic, whose checkout starts
//     with the merge in progress and the conflicts left in.
//   - Default branch: when the repo's default branch moves (a delivery landed, a push),
//     its new head is merged into every open epic's integration branch on the hub, the
//     same way (a sync; a conflict opens a resolution issue), so children dispatched
//     after start from it and the final gate tests the epic on top of it.
//   - Final gate and delivery: once every child is in review or done and everything is
//     merged, the integration branch is restored on a machine, the repos' gate runs in it
//     (pipeline.gate), and the epic goes to review with one delivery task: Approve
//     delivers it as one push or pull request.
//
// The hub is the integration point, so there is no consolidator machine to elect or fail
// over: a child's machine may be offline once its snapshots reached the hub.
package epic

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Errors of the Service; wrapped with what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid")
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
)

// BranchPrefix starts every integration branch's name.
const BranchPrefix = "syre/epic/"

// IntegrationBranch is an epic's integration branch: syre/epic/<epic sid>.
func IntegrationBranch(epicSID string) string { return BranchPrefix + epicSID }

// Issue is an issue as the domain needs it.
type Issue struct {
	ID        string
	SID       string
	Ref       string // <ID>-<slug>, for people and agents
	ProjectID string
	Kind      string
	Status    string
	Title     string
	VerifyCmd string
}

// Settled reports whether the issue's work is ready for the epic's final gate: in review
// or done.
func (i Issue) Settled() bool { return i.Status == StatusReview || i.Status == StatusDone }

// Open reports whether the issue is still being worked (not done, not canceled).
func (i Issue) Open() bool { return i.Status != StatusDone && i.Status != StatusCanceled }

// The issue statuses the domain reads (the core's).
const (
	StatusReview   = "review"
	StatusDone     = "done"
	StatusCanceled = "canceled"
)

// RepoRef is a repo by id and name, with its default branch ("" none named) and its
// hub-stored pipeline ("" none).
type RepoRef struct {
	ID            string
	Name          string
	DefaultBranch string
	Pipeline      string
}

// Branch is an epic's integration branch in one repo's shadow repo: Base is the default
// branch's commit it is based on (the commit the first merged child started from, then
// each head of the default branch merged into it), Tip where it is.
type Branch struct {
	EpicID    string    `json:"epic_id"`
	EpicSID   string    `json:"epic_sid"`
	ProjectID string    `json:"project_id,omitempty"`
	RepoID    string    `json:"repo_id"`
	Repo      string    `json:"repo"`
	Name      string    `json:"name"`
	Base      string    `json:"base"`
	Tip       string    `json:"tip"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MergeState is where a child's fan-in is.
type MergeState string

const (
	// MergePending: the child reached review; its work is merged once its latest turn's
	// snapshot is on the hub.
	MergePending MergeState = "pending"
	// MergeMerged: in the integration branch.
	MergeMerged MergeState = "merged"
	// MergeConflict: the merge has conflicts; a resolution issue resolves them.
	MergeConflict MergeState = "conflict"
	// MergeResolved: the resolution issue's work, which holds this merge, is merged.
	MergeResolved MergeState = "resolved"
	// MergeFailed: the merge could not be made (Error says why); the child's next review
	// tries again.
	MergeFailed MergeState = "failed"
)

// Merge is one child's work of one repo going into the integration branch.
type Merge struct {
	ID        string     `json:"id"`
	EpicID    string     `json:"epic_id"`
	ProjectID string     `json:"project_id,omitempty"`
	IssueID   string     `json:"issue_id"`
	IssueSID  string     `json:"issue_sid"`
	RepoID    string     `json:"repo_id"`
	Repo      string     `json:"repo"`
	State     MergeState `json:"state"`
	// Head is the child's work merged (a commit the hub made of its uncommitted work, or
	// its HEAD); Commit the integration branch's tip after it.
	Head   string `json:"head,omitempty"`
	Commit string `json:"commit,omitempty"`
	// Files are a conflict's files; Resolution the issue resolving it.
	Files      []string  `json:"files,omitempty"`
	Resolution string    `json:"resolution,omitempty"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// FinalState is where an epic's final gate and delivery are.
type FinalState string

const (
	// FinalGating: the integration branch is restored on a machine and its gate runs.
	FinalGating FinalState = "gating"
	// FinalGateFailed: the gate failed (FailedStep, Output) or could not run (Error);
	// RetryGate runs it again.
	FinalGateFailed FinalState = "gate_failed"
	// FinalReview: the gate passed; the epic is in review with its delivery task.
	FinalReview FinalState = "review"
)

// Final is an epic's final gate and its delivery task.
type Final struct {
	EpicID     string     `json:"epic_id"`
	ProjectID  string     `json:"project_id,omitempty"`
	State      FinalState `json:"state"`
	MachineID  string     `json:"machine_id,omitempty"`
	TaskID     string     `json:"task_id,omitempty"`
	FailedStep string     `json:"failed_step,omitempty"`
	Output     string     `json:"output,omitempty"`
	Error      string     `json:"error,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// SyncState is where merging a new head of the default branch into an integration branch
// is.
type SyncState string

const (
	// SyncPending: the head is not in the shadow repo yet; it is fetched from a machine
	// that works on the epic (from its checkout, else its remote).
	SyncPending SyncState = "pending"
	// SyncMerged: in the integration branch (Commit is its tip after).
	SyncMerged SyncState = "merged"
	// SyncConflict: the merge has conflicts; a resolution issue resolves them.
	SyncConflict SyncState = "conflict"
	// SyncResolved: the resolution issue's work, which holds the head, is merged.
	SyncResolved SyncState = "resolved"
	// SyncFailed: the head could not be had or merged (Error says why); the default
	// branch's next head tries again.
	SyncFailed SyncState = "failed"
	// SyncSuperseded: a newer head of the default branch came before this one was merged.
	SyncSuperseded SyncState = "superseded"
)

// Sync is a new head of a repo's default branch going into an epic's integration branch:
// the epic's record that the default branch moved while it was open.
type Sync struct {
	ID        string `json:"id"`
	EpicID    string `json:"epic_id"`
	ProjectID string `json:"project_id,omitempty"`
	RepoID    string `json:"repo_id"`
	Repo      string `json:"repo"`
	// Branch is the default branch; Head its new head.
	Branch string    `json:"branch"`
	Head   string    `json:"head"`
	State  SyncState `json:"state"`
	// Commit is the integration branch's tip after the merge.
	Commit string `json:"commit,omitempty"`
	// Files are a conflict's files; Resolution the issue resolving it.
	Files      []string  `json:"files,omitempty"`
	Resolution string    `json:"resolution,omitempty"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// --- what the domain needs of others ---------------------------------------------------

// Resolution is a conflict to resolve: Head merged into the integration branch (Tip) of
// Repo conflicts in Files. Head is Child's work, or (Child zero) the head of the default
// branch Branch.
type Resolution struct {
	Epic, Child Issue
	Branch      string
	Repo        RepoRef
	Files       []string
	Tip, Head   string
}

// Placed is a repo of the integration branch restored on the final gate's machine.
type Placed struct {
	RepoID, Repo, Path, Source, Base, Branch string
}

// Delivery is an epic ready for its one delivery: its integration branch restored on
// Machine.
type Delivery struct {
	Epic    Issue
	Machine string
	Repos   []Placed
}

// Work is what the domain needs of the core's issues.
type Work interface {
	// Issue finds an issue by id or sid (ErrNotFound).
	Issue(ctx context.Context, ref string) (Issue, error)
	// EpicOf is the nearest epic above the issue (false: none).
	EpicOf(ctx context.Context, issueID string) (Issue, bool, error)
	// Children are the epic's issues (its direct children).
	Children(ctx context.Context, epicID string) ([]Issue, error)
	// Repos are the issue's bound repos.
	Repos(ctx context.Context, issueID string) ([]RepoRef, error)
	// Repo finds a repo by id (ErrNotFound).
	Repo(ctx context.Context, repoID string) (RepoRef, error)
	// Chats are the issue's chats (their turn snapshots hold its work).
	Chats(ctx context.Context, issueID string) ([]string, error)
	// CommitMessage is subject as a commit Syre makes for the issue's work in the repo
	// (with the trailers the repo's settings ask for).
	CommitMessage(ctx context.Context, issueID, repoID, subject string) string
	// OpenResolution files the conflict-resolution issue under the epic (a child's work
	// or the default branch's head conflicting with the integration branch).
	OpenResolution(ctx context.Context, r Resolution) (Issue, error)
	// Note comments on an issue (what the consolidator did).
	Note(ctx context.Context, issueID, text string)
	// Machine picks a linked machine for the final gate (prefer: in order).
	Machine(ctx context.Context, epic Issue, prefer []string) (string, error)
	// Deliver records the epic's delivery task and moves the epic to review.
	Deliver(ctx context.Context, d Delivery) (string, error)
}

// Snapshots is what the domain needs of the snapshot domain.
type Snapshots interface {
	Latest(ctx context.Context, chats []string) ([]snapshot.RepoState, bool, error)
	Place(ctx context.Context, req snapshot.PlaceRequest) ([]snapshot.RestoredRepo, error)
	// FetchCommits brings commits a machine has (the default branch's head) into the
	// shadow repo.
	FetchCommits(ctx context.Context, f snapshot.CommitFetch) error
}

// Shadows are the hub's shadow repos.
type Shadows interface {
	Shadow(ctx context.Context, repoID string) (string, error)
}

// Updates tells browsers about the domain's records (fleet.update).
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Store is the domain's persistence (epicsql). Errors wrap ErrNotFound.
type Store interface {
	Branch(ctx context.Context, epicID, repoID string) (Branch, error)
	Branches(ctx context.Context, epicID string) ([]Branch, error)
	// RepoBranches are every epic's integration branches in a repo.
	RepoBranches(ctx context.Context, repoID string) ([]Branch, error)
	PutBranch(ctx context.Context, b Branch) error
	// QueueMerge records a child's fan-in of a repo as pending (one row per epic, issue
	// and repo; a later review queues it again).
	QueueMerge(ctx context.Context, m Merge) (Merge, error)
	Merges(ctx context.Context, epicID string) ([]Merge, error)
	PutMerge(ctx context.Context, m Merge) error
	// QueueSync records a new head of the default branch for an epic's repo as pending
	// (one row per epic, repo and head; a repeat returns the row as it is), and marks the
	// repo's older pending or failed syncs superseded.
	QueueSync(ctx context.Context, sy Sync) (Sync, error)
	// Syncs are an epic's syncs, oldest first.
	Syncs(ctx context.Context, epicID string) ([]Sync, error)
	PutSync(ctx context.Context, sy Sync) error
	// Epics lists the epics with merges, syncs or a final gate under way.
	Epics(ctx context.Context) ([]string, error)
	Final(ctx context.Context, epicID string) (Final, error)
	PutFinal(ctx context.Context, f Final) error
	// DeleteProject forgets a project's epics; DeleteRepo a repo's branches, merges and
	// syncs.
	DeleteProject(ctx context.Context, projectID string) error
	DeleteRepo(ctx context.Context, repoID string) error
}

// gateOp is a final gate waiting for its machine.
type gateOp struct {
	machine string
	done    chan protocol.PipelineGated
}
