package provenance

import (
	"context"
	"time"
)

// Store is the domain's persistence (provenancesql). Errors wrap ErrNotFound for what
// does not exist.
type Store interface {
	// Begin records a landed merge (pending) with its review comments, in one
	// transaction. A merge recorded already (the same event, or the same commit of the
	// repo) is returned as it is, with false.
	Begin(ctx context.Context, m Merge) (Merge, bool, error)
	// Comments are a merge's review comments of a file ("": every file), oldest first.
	Comments(ctx context.Context, mergeID, path string) ([]ReviewComment, error)
	// Merge finds a merge by id.
	Merge(ctx context.Context, id string) (Merge, error)
	// Pending lists the pending merges: of a machine ("": every machine's) that landed
	// before before (zero: any time).
	Pending(ctx context.Context, machineID string, before time.Time) ([]Merge, error)
	// Record stores a pending merge's range, source and hunks, and its comments' lines in
	// its To (m.Comments), and marks it recorded, in one transaction; false when it was not
	// pending.
	Record(ctx context.Context, m Merge, hunks []Hunk) (bool, error)
	// Fail marks a pending merge failed.
	Fail(ctx context.Context, id, why string) error

	// ByCommit is the merge of a repo's commit.
	ByCommit(ctx context.Context, repoID, commit string) (Merge, error)
	// ByWork are a repo's recorded merges of an issue (by sid) or, with no issue, of a
	// chat (by sid), newest first.
	ByWork(ctx context.Context, repoID, issueSID, chatSID string, limit int) ([]Merge, error)
	// Latest is a repo's newest recorded merge with a commit.
	Latest(ctx context.Context, repoID string) (Merge, error)
	// Hunks are a merge's hunks of a file ("": every file), by line.
	Hunks(ctx context.Context, mergeID, path string) ([]Hunk, error)
	// PathHunks are up to limit hunks of a repo's file, newest merge first.
	PathHunks(ctx context.Context, repoID, path string, limit int) ([]Hunk, error)

	// DeleteRepo and DeleteProject delete a repo's or a project's merges and hunks; they
	// return the merges deleted.
	DeleteRepo(ctx context.Context, repoID string) (int64, error)
	DeleteProject(ctx context.Context, projectID string) (int64, error)

	// RepoSettings is a repo's settings (the defaults when none are stored).
	RepoSettings(ctx context.Context, repoID string) (RepoSettings, error)
	SetRepoSettings(ctx context.Context, s RepoSettings) error
}
