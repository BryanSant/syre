package deploy

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Store persists environments, their targets and secret sets, repo heads, releases and
// deploys (deploysql is the hub's). Its tables are the domain's own: other domains'
// records (projects, repos, machines, pipeline runs) are named by id only, never joined.
type Store interface {
	// CreateEnvironment inserts an environment (id and sid minted); ErrConflict when the
	// project has one of that name.
	CreateEnvironment(ctx context.Context, e Environment) (Environment, error)
	// UpdateEnvironment replaces an environment's name, kind, approval, position, deployer
	// and gitops configuration.
	UpdateEnvironment(ctx context.Context, e Environment) error
	// DeleteEnvironment deletes an environment with its targets, secret sets and deploys.
	DeleteEnvironment(ctx context.Context, id string) error
	// GetEnvironment returns an environment with its targets.
	GetEnvironment(ctx context.Context, id string) (Environment, error)
	// ResolveEnvironment returns the id of the environment ref names: its id or sid, or
	// its name within projectID.
	ResolveEnvironment(ctx context.Context, projectID, ref string) (string, error)
	// ListEnvironments returns a project's environments (every project's for ""), with
	// their targets, in promotion order.
	ListEnvironments(ctx context.Context, projectID string) ([]Environment, error)
	// AddTarget adds machineID to an environment (adding it twice is fine).
	AddTarget(ctx context.Context, envID, machineID string) error
	// RemoveTarget removes machineID; false when it was not a target.
	RemoveTarget(ctx context.Context, envID, machineID string) (bool, error)

	// PutSecretSet inserts or replaces an environment's secret set, by name.
	PutSecretSet(ctx context.Context, s SecretSet) error
	// GetSecretSet returns a secret set with its sealed values.
	GetSecretSet(ctx context.Context, envID, name string) (SecretSet, error)
	// ListSecretSets returns an environment's secret sets by name.
	ListSecretSets(ctx context.Context, envID string) ([]SecretSet, error)
	// DeleteSecretSet deletes a secret set; false when there was none.
	DeleteSecretSet(ctx context.Context, envID, name string) (bool, error)

	// PutHead records a repo's latest default-branch run of a project; false (nothing
	// changed) when the head on record finished later.
	PutHead(ctx context.Context, h Head) (bool, error)
	// SetHeadProblem records why a head cannot be released ("" clears it).
	SetHeadProblem(ctx context.Context, projectID, repoID, problem string) error
	// ListHeads returns a project's heads, by repo name.
	ListHeads(ctx context.Context, projectID string) ([]Head, error)
	// SetHeadExternal records the external CI of a head, while its commit is still sha.
	SetHeadExternal(ctx context.Context, projectID, repoID, sha string, ext ExternalCheck) error
	// GatedProjects lists the projects with a head the release gate holds (its external
	// CI waiting: ExternalState.Waiting).
	GatedProjects(ctx context.Context) ([]string, error)

	// PutReleaseGate inserts or replaces a repo's release gate in a project.
	PutReleaseGate(ctx context.Context, g ReleaseGate) error
	// ListReleaseGates returns a project's release gates.
	ListReleaseGates(ctx context.Context, projectID string) ([]ReleaseGate, error)

	// CreateRelease inserts a release (id and sid minted when empty) and the events evs
	// makes of it, unless the project has a release with its Key: then that release is
	// returned and created is false.
	CreateRelease(ctx context.Context, r Release, evs func(Release) []Event) (rel Release, created bool, err error)
	// GetRelease returns a release.
	GetRelease(ctx context.Context, id string) (Release, error)
	// ResolveRelease returns the id of the release ref names (its id or sid).
	ResolveRelease(ctx context.Context, ref string) (string, error)
	// ListReleases returns a project's releases (every project's for ""), newest first.
	ListReleases(ctx context.Context, projectID string, limit int) ([]Release, error)

	// CreateDeploy inserts a deploy (id and sid minted when empty) with its targets (none
	// while it awaits approval) and the events evs makes of it, unless a deploy has its
	// Key: then that deploy is returned and created is false.
	CreateDeploy(ctx context.Context, d Deploy, targets []string, evs func(Deploy) []Event) (dep Deploy, created bool, err error)
	// GetDeploy returns a deploy with its targets.
	GetDeploy(ctx context.Context, id string) (Deploy, error)
	// ResolveDeploy returns the id of the deploy ref names (its id or sid).
	ResolveDeploy(ctx context.Context, ref string) (string, error)
	// ListDeploys returns deploys without their targets, newest first.
	ListDeploys(ctx context.Context, f DeployFilter) ([]Deploy, error)
	// ApproveDeploy moves the deploy awaiting approval that dec decides to queued with its
	// targets, approved by dec.Person at dec.DecidedAt, and records dec in the same
	// transaction; false (nothing recorded) when it no longer awaited approval.
	ApproveDeploy(ctx context.Context, dec Decision, targets []string) (bool, error)
	// DenyDeploy ends the deploy awaiting approval that dec decides canceled with reason,
	// records dec and evs in the same transaction; false (nothing recorded) when it no
	// longer awaited approval.
	DenyDeploy(ctx context.Context, dec Decision, reason string, evs ...Event) (bool, error)
	// ListDecisions returns people's decisions on deploys, newest first.
	ListDecisions(ctx context.Context, f DecisionFilter) ([]Decision, error)
	// StartDeploy records the release the environment ran when the deploy's first target
	// started (once) and moves the deploy from queued to applying.
	StartDeploy(ctx context.Context, id, previousReleaseID string, at time.Time) error
	// SetDeployState moves a deploy that has not ended to state (applying, health_check).
	SetDeployState(ctx context.Context, id string, state protocol.DeployState) error
	// SetDeployGitOps records what a gitops deploy did in its manifests repo.
	SetDeployGitOps(ctx context.Context, id string, g GitOpsApply) error
	// FinishDeploy ends a deploy that has not ended and records evs in the same
	// transaction; its targets that have not ended end canceled. False (nothing recorded)
	// when it had ended already.
	FinishDeploy(ctx context.Context, id string, state protocol.DeployState, errMsg string, at time.Time, evs ...Event) (bool, error)

	// ClaimTarget moves a queued target to applying; false when it was not queued.
	ClaimTarget(ctx context.Context, deployID, machineID string, at time.Time) (bool, error)
	// RequeueTarget returns an applying target to queued, with note.
	RequeueTarget(ctx context.Context, deployID, machineID, note string) error
	// UpdateTarget records a progress report of a target that has not ended (state
	// applying or health_check, its note).
	UpdateTarget(ctx context.Context, deployID, machineID string, state protocol.DeployState, note string) error
	// FinishTarget records how a target ended: a target that had not ended, or a
	// succeeded one the hub asked to roll back. False when neither.
	FinishTarget(ctx context.Context, t Target, at time.Time) (bool, error)
	// SetTargetRollback records that the hub asked a succeeded target to roll back.
	SetTargetRollback(ctx context.Context, deployID, machineID string) error
	// ListTargets returns the targets in these states (any for none), by deploy.
	ListTargets(ctx context.Context, machineID string, states ...protocol.DeployState) ([]Target, error)

	// DeleteDeploys deletes deploys (with their targets) by id; DeleteReleases releases
	// (with their deploys). Each returns how many rows went.
	DeleteDeploys(ctx context.Context, ids []string) (int, error)
	DeleteReleases(ctx context.Context, ids []string) (int, error)

	// DeleteProject deletes everything of a project; DeleteRepo a repo's heads and
	// release gates.
	DeleteProject(ctx context.Context, projectID string) error
	DeleteRepo(ctx context.Context, repoID string) error
}
