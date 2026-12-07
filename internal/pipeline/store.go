package pipeline

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
)

// Store persists runs, their steps and their artifacts (pipelinesql is the hub's).
// Its tables are the domain's own: other domains are named by id only, never joined.
type Store interface {
	// CreateRun inserts a run (id and sid minted when empty; state queued when empty)
	// and returns it. A run whose Key another run has already is not inserted: that run
	// is returned.
	CreateRun(ctx context.Context, r Run) (Run, error)
	// GetRun returns a run with its steps (ErrNotFound when there is none).
	GetRun(ctx context.Context, id string) (Run, error)
	// ResolveRun returns the id of the run ref names (its id or sid).
	ResolveRun(ctx context.Context, ref string) (string, error)
	// ListRuns returns runs without their steps, newest first.
	ListRuns(ctx context.Context, f RunFilter) ([]Run, error)
	// ClaimRun moves a queued run to running on workerID; false when it was no longer
	// queued.
	ClaimRun(ctx context.Context, id, workerID string, at time.Time) (bool, error)
	// RequeueRun returns a running run to queued: its machine and steps are cleared,
	// requires replaced, note kept as its error, and refusals raised by refused (0 or
	// 1). False when it was not running.
	RequeueRun(ctx context.Context, id string, requires fleet.Requires, note string, refused int) (bool, error)
	// SetRunRequires replaces a run's requires.
	SetRunRequires(ctx context.Context, id string, requires fleet.Requires) error
	// SetRunSHA records the commit a run resolved its ref to, when it has none.
	SetRunSHA(ctx context.Context, id, sha string) error
	// FinishRun ends a queued or running run in a final state and records its artifacts
	// and evs (in the event outbox) in the same transaction; false (and nothing
	// recorded) when it had already ended.
	FinishRun(ctx context.Context, end RunEnd, evs ...events.Event) (bool, error)
	// UpsertStep inserts or replaces one step of a run, keyed by (run, index).
	UpsertStep(ctx context.Context, s Step) error
	// GetStep returns one step with its output tail (ErrNotFound when none).
	GetStep(ctx context.Context, runID string, index int) (Step, error)
	// DeleteRuns deletes the runs of a repo, or of a project (one of the two is set),
	// with their steps and artifacts.
	DeleteRuns(ctx context.Context, projectID, repoID string) (int64, error)

	// ListArtifacts returns artifacts, the newest run's first, then by name.
	ListArtifacts(ctx context.Context, f ArtifactFilter) ([]Artifact, error)
	// FindArtifact returns the artifact called name of the newest run of repoID at commit
	// sha that has one (ErrNotFound when none does).
	FindArtifact(ctx context.Context, repoID, sha, name string) (Artifact, error)
	// Digests returns every digest an artifact or an image (its manifest and every blob
	// it reaches) names, once each.
	Digests(ctx context.Context) ([]string, error)

	// ListImages returns images, the newest run's first, then by name.
	ListImages(ctx context.Context, f ImageFilter) ([]Image, error)
	// FindImage returns the image called name of the newest run of repoID at commit sha
	// that has one (ErrNotFound when none does).
	FindImage(ctx context.Context, repoID, sha, name string) (Image, error)

	// Compact runs one bounded retention batch (see Retention); keep are digests other
	// domains still need.
	Compact(ctx context.Context, now time.Time, r Retention, keep []string, limit int) (Compacted, error)
}

// Compacted is what one retention batch did.
type Compacted struct {
	// Rows is how many rows it deleted; Items how many runs.
	Rows  int64
	Items int
	// Images are the image rows it deleted (their registry tags go next).
	Images []Image
	// Done: nothing is left to do as of now.
	Done bool
}
