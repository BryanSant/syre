package snapshot

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// Store is the domain's persistence (snapshotsql). Errors wrap ErrNotFound for what does
// not exist.
type Store interface {
	// BeginTurn records the chat (made on its first turn, its machine and issue kept up to
	// date) and returns its turn's number: one more than the last it handed out.
	BeginTurn(ctx context.Context, c Chat) (int, error)
	// Chat finds a recorded chat by id or sid.
	Chat(ctx context.Context, ref string) (Chat, error)
	// SetCheckouts records the chat (made when new) with the checkouts Syre restored for it.
	SetCheckouts(ctx context.Context, c Chat, repos []protocol.SnapshotRepo) error

	// Record inserts a turn's rows; a row already there (chat, seq, repo) is left as it is
	// (a replayed record). It returns the rows as they are now.
	Record(ctx context.Context, rows []Snapshot) ([]Snapshot, error)
	Get(ctx context.Context, id string) (Snapshot, error)
	// List is a chat's rows by seq, then repo.
	List(ctx context.Context, chatID string) ([]Snapshot, error)
	// Pending is a machine's rows still waiting for their objects ("" every machine's).
	Pending(ctx context.Context, machineID string) ([]Snapshot, error)
	// ByPull is the row a pull was asked for.
	ByPull(ctx context.Context, pullID string) (Snapshot, error)
	// SetPull records the pull asked for a pending row (its bundle "" until it arrives).
	SetPull(ctx context.Context, id, pullID, bundle string) error
	// Stored marks a pending row stored with what the turn changed, appending evs to the
	// outbox in the same transaction; false when the row was not pending.
	Stored(ctx context.Context, id string, stats gitutil.DiffStats, files []gitutil.FileChange, at time.Time, evs ...events.Event) (bool, error)
	// Fail marks a pending row failed.
	Fail(ctx context.Context, id, why string) error

	// Delivered starts the retention clock of an issue's chats (once).
	Delivered(ctx context.Context, issueID string, at time.Time) error
	// Expired lists up to limit rows of chats delivered before cutoff.
	Expired(ctx context.Context, cutoff time.Time, limit int) ([]Snapshot, error)
	// DeleteRows deletes rows by id.
	DeleteRows(ctx context.Context, ids []string) error
	// DeleteChat deletes a chat's record, rows and fork, returning the rows deleted.
	DeleteChat(ctx context.Context, chatID string) ([]Snapshot, error)
	// ProjectChats lists the chats recorded for a project.
	ProjectChats(ctx context.Context, projectID string) ([]Chat, error)
	// DeleteRepo deletes a repo's rows and settings.
	DeleteRepo(ctx context.Context, repoID string) error

	// PutFork records a fork; Fork finds one by its chat.
	PutFork(ctx context.Context, f Fork) error
	Fork(ctx context.Context, chatID string) (Fork, error)
	// PutPreamble keeps a history for a chat's next prompt (replacing one not taken);
	// TakePreamble returns it once (and forgets it).
	PutPreamble(ctx context.Context, chatID, preamble string, at time.Time) error
	TakePreamble(ctx context.Context, chatID string) (string, error)

	// RepoSettings is a repo's settings (the defaults when none are stored).
	RepoSettings(ctx context.Context, repoID string) (RepoSettings, error)
	SetRepoSettings(ctx context.Context, s RepoSettings) error
}
