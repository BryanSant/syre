package githost

import (
	"context"
	"time"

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

	// AddSSHKey records a person's key (ErrInvalid when its fingerprint is taken).
	AddSSHKey(ctx context.Context, k SSHKey) error
	GetSSHKey(ctx context.Context, id string) (SSHKey, error)
	// ListSSHKeys lists the keys, oldest first.
	ListSSHKeys(ctx context.Context) ([]SSHKey, error)
	DeleteSSHKey(ctx context.Context, id string) error
	SSHKeyByFingerprint(ctx context.Context, fingerprint string) (SSHKey, error)
	// TouchSSHKey records that a key signed in at.
	TouchSSHKey(ctx context.Context, id string, at time.Time) error

	// GetMirror is a hosted repo's mirror.
	GetMirror(ctx context.Context, repoID string) (Mirror, error)
	ListMirrors(ctx context.Context) ([]Mirror, error)
	// SetMirror mirrors a hosted repo to a machine. Another machine than before starts
	// with nothing synced.
	SetMirror(ctx context.Context, repoID, machineID string) error
	// DeleteMirror stops mirroring a repo (none is fine).
	DeleteMirror(ctx context.Context, repoID string) error
	// RequestMirror records a sync asked for (state pending).
	RequestMirror(ctx context.Context, repoID string, req MirrorRequest) error
	// RemoteHead is what the hub last read of a polled repo (ErrNotFound: never polled).
	RemoteHead(ctx context.Context, repoID string) (RemoteHead, error)
	// ListRemoteHeads lists every polled repo's head.
	ListRemoteHeads(ctx context.Context) ([]RemoteHead, error)
	// PutRemoteHead records a polled repo's head and appends evs to the event outbox, in
	// one transaction.
	PutRemoteHead(ctx context.Context, h RemoteHead, evs ...events.Event) error
	// DeleteRemoteHead forgets a polled repo (none is fine).
	DeleteRemoteHead(ctx context.Context, repoID string) error

	// FinishMirror records how sync syncID ended ("" for a failure before any was asked
	// for), unless another sync replaced it.
	FinishMirror(ctx context.Context, repoID, syncID string, res MirrorResult) error
}
