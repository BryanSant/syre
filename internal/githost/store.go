package githost

import (
	"context"

	"github.com/BryanSant/syre/internal/events"
)

// Store is the git host's record of its repos (githostsql). Errors wrap ErrNotFound for
// what does not exist.
type Store interface {
	// Create records a hosted repo (ErrInvalid when the repo is hosted already).
	Create(ctx context.Context, r Repo) error
	Get(ctx context.Context, repoID string) (Repo, error)
	// List lists the hosted repos, oldest first.
	List(ctx context.Context) ([]Repo, error)
	// Delete forgets a hosted repo (nothing to delete is fine).
	Delete(ctx context.Context, repoID string) error
	// Refs are the refs last recorded for the repo (empty for a new one).
	Refs(ctx context.Context, repoID string) (Refs, error)
	// RecordRefs records the repo's refs and appends evs to the event outbox, in one
	// transaction.
	RecordRefs(ctx context.Context, repoID string, refs Refs, evs ...events.Event) error
}
