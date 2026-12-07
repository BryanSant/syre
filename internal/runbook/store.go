package runbook

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Store persists revisions, proofs, applications and grants (runbooksql is the hub's).
// Other domains' records (projects, repos, environments, machines, pipeline runs) are
// named by id only, never joined.
type Store interface {
	// PutRevision records a revision; a repo's revision at a commit it has already is
	// returned as it was (created false).
	PutRevision(ctx context.Context, r Revision) (rev Revision, created bool, err error)
	// GetRevision returns a revision with its scripts' content.
	GetRevision(ctx context.Context, id string) (Revision, error)
	// LatestRevisions returns each repo's newest revision in a project (every project's
	// for ""), without scripts' content.
	LatestRevisions(ctx context.Context, projectID string) ([]Revision, error)
	// LatestRevision returns a repo's newest revision, with its scripts' content.
	LatestRevision(ctx context.Context, repoID string) (Revision, error)

	// CreateProof inserts a proof (id and sid minted).
	CreateProof(ctx context.Context, p Proof) (Proof, error)
	// GetProof returns a proof.
	GetProof(ctx context.Context, id string) (Proof, error)
	// ResolveProof returns the id of the proof ref names (its id or sid).
	ResolveProof(ctx context.Context, ref string) (string, error)
	// LatestProof returns the newest proof of digest on image and arch.
	LatestProof(ctx context.Context, digest, image, arch string) (Proof, error)
	// ListProofs returns proofs in these states (any for none), oldest first; of one
	// digest when digest is set.
	ListProofs(ctx context.Context, digest string, states ...protocol.ProofState) ([]Proof, error)
	// ClaimProof moves a queued proof to running on machine; false when it was not queued.
	ClaimProof(ctx context.Context, id, machine string, at time.Time) (bool, error)
	// RequeueProof returns a running proof to queued, counting a refusal when refused.
	RequeueProof(ctx context.Context, id string, refused bool) error
	// FinishProof ends a proof that has not ended; false when it had.
	FinishProof(ctx context.Context, p Proof, at time.Time) (bool, error)

	// CreateApplication inserts an application (id and sid minted) with its targets, unless
	// an application has its Key: then that one is returned and created is false.
	CreateApplication(ctx context.Context, a Application) (app Application, created bool, err error)
	// GetApplication returns an application with its targets.
	GetApplication(ctx context.Context, id string) (Application, error)
	// ResolveApplication returns the id of the application ref names (its id or sid).
	ResolveApplication(ctx context.Context, ref string) (string, error)
	// ListApplications returns applications without their targets, newest first.
	ListApplications(ctx context.Context, f ApplicationFilter) ([]Application, error)
	// SetApplicationState moves an application that has not ended from one of from to
	// state, with its reasons (when state awaits approval), its waiting or planned
	// targets' new state (when targets is not ""), and evs in the same transaction. False
	// when it was not in from.
	SetApplicationState(ctx context.Context, id string, from []State, state State, reasons []Reason, targets TargetState, evs ...Event) (bool, error)
	// ApproveApplication moves an application awaiting approval to queued (its targets
	// too), approved by g.Approver, and records g in the same transaction; false when it
	// no longer awaited approval.
	ApproveApplication(ctx context.Context, id string, g Grant) (bool, error)
	// FinishApplication ends an application that has not ended (its targets that have not
	// ended end canceled) and records evs; false when it had ended.
	FinishApplication(ctx context.Context, id string, state State, errMsg string, at time.Time, evs ...Event) (bool, error)

	// ClaimTarget moves a queued target to applying (and its application to applying);
	// false when it was not queued.
	ClaimTarget(ctx context.Context, appID, machine string, at time.Time) (bool, error)
	// RequeueTarget returns an applying target to queued.
	RequeueTarget(ctx context.Context, appID, machine string) error
	// PutTargetStep records one step of an applying target.
	PutTargetStep(ctx context.Context, appID, machine string, step protocol.RunbookStepReport) error
	// PlanTarget records an applying target's plan pass: it is planned, with plan.
	PlanTarget(ctx context.Context, appID, machine string, plan []protocol.RunbookStepReport) error
	// FinishTarget ends a target that has not ended; false when it had.
	FinishTarget(ctx context.Context, t Target, at time.Time) (bool, error)
	// ListTargets returns targets in these states (any for none), of machine ("" any).
	ListTargets(ctx context.Context, machine string, states ...TargetState) ([]Target, error)

	// GetGrant returns an environment's grant of repoID's digest (ErrNotFound: none).
	GetGrant(ctx context.Context, envID, repoID, digest string) (Grant, error)

	// LastApplied returns the revision of repoID that last succeeded in envID
	// (ErrNotFound: none).
	LastApplied(ctx context.Context, envID, repoID string) (Revision, error)

	// DeleteRepo and DeleteProject delete a repo's or a project's records.
	DeleteRepo(ctx context.Context, repoID string) error
	DeleteProject(ctx context.Context, projectID string) error
}
