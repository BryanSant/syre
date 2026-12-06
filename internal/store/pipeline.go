package store

import (
	"context"
	"time"
)

// Pipeline runs at a commit (docs/design/factory.md, "Pipeline runs"): one run of a
// repo's pipeline at one commit, on one machine, and its steps. States are the
// protocol.Pipeline* constants (queued, running, passed, failed, canceled, error,
// skipped); step states the protocol.Step* constants.

// Pipeline run triggers.
const (
	// PipelineTriggerMerge: a delivery merged into the repo's default branch (a direct
	// merge, or a PR/MR Syre merged or saw merged).
	PipelineTriggerMerge = "merge"
	// PipelineTriggerManual: a person (REST) asked for a run at a ref or commit.
	PipelineTriggerManual = "manual"
)

// PipelineRun is one run of a repo's pipeline at a commit.
type PipelineRun struct {
	ID        string `json:"id"`
	SID       string `json:"sid"`
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	// Ref is the branch the commit is on; SHA the commit ("" until the machine resolved
	// the ref, for a run asked for by ref).
	Ref string `json:"ref,omitempty"`
	SHA string `json:"sha,omitempty"`
	// Trigger is what queued it (PipelineTrigger*); TaskID the delivered task of a merge.
	Trigger string `json:"trigger"`
	TaskID  string `json:"task_id,omitempty"`
	// WorkerID is the machine it was placed on ("" while queued).
	WorkerID string `json:"worker_id,omitempty"`
	State    string `json:"state"`
	// Error says why a run ended in error or was skipped, or why a machine refused it.
	Error string `json:"error,omitempty"`
	// Requires is what the machine must have: the union of the pipeline's steps'
	// requires (from the hub-stored pipeline, or as a machine last read the repo's file).
	Requires IssueHints `json:"requires"`
	// Refusals counts machines that refused the run for its requires; past a few the run
	// ends in error instead of being placed again.
	Refusals int `json:"refusals,omitzero"`
	// DigestJSON is the run's protocol.RunDigest (for a failed run, the failing step's).
	DigestJSON string     `json:"digest_json,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
	UpdatedAt  time.Time  `json:"updated_at"`
	// Steps are filled by GetPipelineRun only, in run order.
	Steps []PipelineStep `json:"steps,omitempty"`
}

// PipelineStep is one step of a run.
type PipelineStep struct {
	RunID   string `json:"run_id"`
	Index   int    `json:"index"`
	Name    string `json:"name"`
	Run     string `json:"run,omitempty"`
	Release bool   `json:"release,omitzero"`
	State   string `json:"state"`
	// Exit is the command's exit code (-1: it could not start or timed out).
	Exit       int        `json:"exit,omitzero"`
	DurationMS int64      `json:"duration_ms,omitzero"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
	// OutputTail is the end of the step's redacted output (protocol.PipelineTailMax).
	OutputTail string `json:"output_tail,omitempty"`
}

// PipelineRunFilter selects runs, newest first.
type PipelineRunFilter struct {
	ProjectID string
	RepoID    string
	WorkerID  string
	Ref       string
	// States limits the runs to these states (none: any).
	States []string
	Limit  int
}

// PipelineStore persists pipeline runs and their steps.
type PipelineStore interface {
	// CreatePipelineRun inserts a run (id and sid minted when empty; state queued when
	// empty) and returns it.
	CreatePipelineRun(ctx context.Context, r PipelineRun) (PipelineRun, error)
	// GetPipelineRun returns a run with its steps (ErrNotFound when there is none).
	GetPipelineRun(ctx context.Context, id string) (PipelineRun, error)
	// ListPipelineRuns returns runs without their steps, newest first.
	ListPipelineRuns(ctx context.Context, f PipelineRunFilter) ([]PipelineRun, error)
	// ClaimPipelineRun moves a queued run to running on workerID; false when it was no
	// longer queued.
	ClaimPipelineRun(ctx context.Context, id, workerID string, at time.Time) (bool, error)
	// RequeuePipelineRun returns a running run to queued: its machine and steps are
	// cleared, requires replaced, note kept as its error, and refusals raised by
	// refused (0 or 1). False when it was not running.
	RequeuePipelineRun(ctx context.Context, id string, requires IssueHints, note string, refused int) (bool, error)
	// SetPipelineRunRequires replaces a run's requires.
	SetPipelineRunRequires(ctx context.Context, id string, requires IssueHints) error
	// SetPipelineRunSHA records the commit a run resolved its ref to, when it has none.
	SetPipelineRunSHA(ctx context.Context, id, sha string) error
	// FinishPipelineRun ends a queued or running run in a final state and records its
	// artifacts in the same transaction; false (and nothing recorded) when it had already
	// ended.
	FinishPipelineRun(ctx context.Context, end PipelineRunEnd) (bool, error)
	// UpsertPipelineStep inserts or replaces one step of a run, keyed by (run, index).
	UpsertPipelineStep(ctx context.Context, s PipelineStep) error
	// GetPipelineStep returns one step with its output tail (ErrNotFound when none).
	GetPipelineStep(ctx context.Context, runID string, index int) (PipelineStep, error)
}
