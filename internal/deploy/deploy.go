// Package deploy is the deploy domain (docs/design/factory.md, "Deploys";
// docs/design/modules.md): a project's environments with their target machines and
// secret sets, the releases built from its repos' passing pipeline runs, and the deploys
// that apply a release to an environment. The deploy file itself is
// internal/deploy/spec; the applier on a target machine is internal/worker/deploy.
//
//   - Environments, targets and secret sets span repos and name machines, so they live in
//     the hub (Settings → Environments), never in a repo. A production environment
//     accepts only machines with the serving role; every target must allow deploy work.
//     Secret values are sealed at rest and write-only: the API lists names and keys.
//   - When a repo's run on its default branch ends (pipeline.RunFinished), the domain
//     records it as the repo's head. Once every repo of the project whose head carries a
//     deploy file passed, it builds a release: each service of each deploy file pinned to
//     its commit and its artifact's digest (found through Artifacts), with the deploy file's
//     content, so a deploy never reads the repo again.
//   - A new release is deployed to the project's first environment by itself; a deploy
//     that succeeded is promoted to the next environment. An environment that requires
//     approval (production, by default) waits for a person's Approve in Decisions; no MCP
//     tool approves, and MCP credentials never reach the REST route that does.
//   - A queued deploy is placed on each of its environment's targets as work of class
//     deploy through the fleet.Dispatcher. The target's syred gets deploy.apply (with the
//     secret values decrypted for that apply only), fetches the artifacts over its link,
//     applies, gates on health, rolls back by itself when the gate fails, and reports
//     deploy.status and deploy.result (spooled).
//
// The package knows nothing of the hub's links, store or controller: it reaches the
// legacy core through Projects and Machines, artifacts through Artifacts, machines
// through fleet.Dispatcher, browsers through Updates, and other domains through events.
package deploy

import (
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// Errors of the Service. Wrapped errors say what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid deploy request")
	// ErrConflict: the record is not in a state that allows the change (a deploy already
	// decided, an environment name taken).
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
)

// EnvironmentKind is what an environment is for.
type EnvironmentKind string

const (
	KindStaging    EnvironmentKind = "staging"
	KindProduction EnvironmentKind = "production"
)

// Valid reports whether k is an environment kind.
func (k EnvironmentKind) Valid() bool {
	switch k {
	case KindStaging, KindProduction:
		return true
	}
	return false
}

// Trigger is why a deploy was asked for.
type Trigger string

const (
	// TriggerRelease: a new release is deployed to the project's first environment.
	TriggerRelease Trigger = "release"
	// TriggerPromote: a release that succeeded in one environment goes to the next (by
	// itself, or asked for by a person or the Orchestrator).
	TriggerPromote Trigger = "promote"
	// TriggerRollback: an environment goes back to the release it ran before (asked for).
	TriggerRollback Trigger = "rollback"
)

// Requesters that are not a person.
const (
	// RequesterSyre: the domain asked by itself (a new release, a promotion).
	RequesterSyre = "syre"
	// RequesterOrchestrator: manage_work action=promote|rollback.
	RequesterOrchestrator = "orchestrator"
)

// Environment is a named place a project runs.
type Environment struct {
	ID        string          `json:"id"`
	SID       string          `json:"sid"`
	ProjectID string          `json:"project_id"`
	Name      string          `json:"name"`
	Kind      EnvironmentKind `json:"kind"`
	// RequiresApproval: a deploy here waits for a person's Approve (default: production
	// yes, staging no).
	RequiresApproval bool `json:"requires_approval"`
	// Position orders promotion: a release goes to the lowest first, then to the next.
	Position int `json:"position"`
	// Targets are the machines (ids) a deploy here is applied to (a syred environment's).
	Targets []string `json:"targets"`
	// Deployer is how a deploy here is applied: by the targets' syred, or by a commit to
	// the manifests repo GitOps names (docs/design/gitops.md).
	Deployer  Deployer  `json:"deployer"`
	GitOps    *GitOps   `json:"gitops,omitzero"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SecretSet is an environment's named set of secret values. Sealed holds the values (a
// JSON object, sealed as one with the set's id); it never leaves the domain.
type SecretSet struct {
	ID            string    `json:"id"`
	EnvironmentID string    `json:"environment_id"`
	Name          string    `json:"name"`
	Keys          []string  `json:"keys"`
	Sealed        string    `json:"-"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Release is a project's services pinned to commits and artifact (or image) digests.
type Release struct {
	ID        string `json:"id"`
	SID       string `json:"sid"`
	ProjectID string `json:"project_id"`
	// Key is the release's content (its repos' commits and pinned services): a release
	// with the same content is not built twice.
	Key string `json:"-"`
	// Repos are the project's repos with a deploy file, at the commit their latest
	// default-branch run passed.
	Repos []ReleaseRepo `json:"repos"`
	// Services are every service of those deploy files, as deploy.apply sends them
	// (without secret values), by name.
	Services  []protocol.DeployService `json:"services"`
	CreatedAt time.Time                `json:"created_at"`
}

// ReleaseRepo is one repo of a release: the commit and the pipeline run that passed it.
type ReleaseRepo struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	SHA    string `json:"sha"`
	RunID  string `json:"run_id"`
	RunSID string `json:"run_sid"`
	// External is ExternalPassed when the repo's release gate required its external CI
	// (and so it passed), else empty. Not part of the release's content (Key).
	External ExternalState `json:"external,omitempty"`
}

// ExternalState is a commit's external CI (the repo's forge's checks: GitHub Actions,
// GitLab CI, Bitbucket Pipelines, any CI reporting statuses) as the release gate reads it.
type ExternalState string

const (
	// ExternalNotRequired: the repo's release gate does not ask.
	ExternalNotRequired ExternalState = ""
	// ExternalNone: no CI reported on the commit yet; the gate waits.
	ExternalNone ExternalState = "none"
	// ExternalPending: a check still runs; the gate waits.
	ExternalPending ExternalState = "pending"
	// ExternalPassed: every check passed.
	ExternalPassed ExternalState = "passed"
	// ExternalFailed: a check failed; the gate holds the head (a re-run that passes
	// releases it).
	ExternalFailed ExternalState = "failed"
	// ExternalUnknown: the forge could not be asked (no external remote, no credential, an
	// error); the gate holds the head and asks again.
	ExternalUnknown ExternalState = "unknown"
)

// Waiting reports whether the gate holds a head in state e and asks again later.
func (e ExternalState) Waiting() bool {
	switch e {
	case ExternalNone, ExternalPending, ExternalFailed, ExternalUnknown:
		return true
	case ExternalNotRequired, ExternalPassed:
		return false
	}
	return false
}

// ExternalCheck is a commit's external CI as the repo's forge reports it.
type ExternalCheck struct {
	State ExternalState `json:"state"`
	// Summary says what runs or failed ("2 of 5 checks running", "failed: test, lint").
	Summary string `json:"summary,omitempty"`
	// URL is the failed (or a running) check's page.
	URL string `json:"url,omitempty"`
	// Digest is the failed CI job's log tail as a digest's text (at most 250 tokens),
	// where the forge serves CI logs (GitHub Actions, GitLab CI).
	Digest string `json:"digest,omitempty"`
}

// ReleaseGate is what a repo's head needs besides a passed pipeline run to be released.
type ReleaseGate struct {
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	Repo      string `json:"repo,omitempty"`
	// ExternalChecks: the head commit's external CI must have passed too (alongside
	// Syre's own pipeline run, which builds the artifacts a release pins).
	ExternalChecks bool      `json:"external_checks"`
	UpdatedBy      string    `json:"updated_by,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Repo returns the release's entry for repoID.
func (r Release) Repo(repoID string) (ReleaseRepo, bool) {
	for _, rr := range r.Repos {
		if rr.RepoID == repoID {
			return rr, true
		}
	}
	return ReleaseRepo{}, false
}

// Deploy is one release applied to one environment. States are the protocol.Deploy*
// constants.
type Deploy struct {
	ID            string               `json:"id"`
	SID           string               `json:"sid"`
	ProjectID     string               `json:"project_id"`
	ReleaseID     string               `json:"release_id"`
	EnvironmentID string               `json:"environment_id"`
	State         protocol.DeployState `json:"state"`
	// Trigger is why it was asked for; Key makes asking idempotent ("release:<release
	// id>", "promote:<deploy id>").
	Trigger Trigger `json:"trigger"`
	Key     string  `json:"-"`
	// Requester asked for it (a person, RequesterSyre, RequesterOrchestrator); Approver
	// approved it ("" when the environment needs no approval).
	Requester string `json:"requester"`
	Approver  string `json:"approver,omitempty"`
	// PreviousReleaseID is the release the environment ran when the deploy started ("":
	// none): the targets return to it on a rollback.
	PreviousReleaseID string     `json:"previous_release_id,omitempty"`
	Error             string     `json:"error,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	ApprovedAt        *time.Time `json:"approved_at,omitzero"`
	StartedAt         *time.Time `json:"started_at,omitzero"`
	FinishedAt        *time.Time `json:"finished_at,omitzero"`
	UpdatedAt         time.Time  `json:"updated_at"`
	// Targets are filled by Store.GetDeploy only (none until the deploy is queued; none
	// for a gitops environment's deploy).
	Targets []Target `json:"targets,omitempty"`
	// GitOps is what a gitops environment's deploy did in its manifests repo.
	GitOps *GitOpsApply `json:"gitops,omitzero"`
}

// Target is a deploy on one machine.
type Target struct {
	DeployID  string `json:"deploy_id"`
	MachineID string `json:"machine_id"`
	// State is queued, applying, health_check or a final deploy state.
	State protocol.DeployState `json:"state"`
	// Health is the health gate's verdict.
	Health     protocol.HealthVerdict `json:"health,omitempty"`
	RolledBack bool                   `json:"rolled_back,omitzero"`
	// Rollback: the hub asked the machine to return to its previous release (another
	// target failed) and waits for its answer.
	Rollback bool `json:"rollback,omitzero"`
	// Note is the machine's last progress note; Error why it failed.
	Note       string     `json:"note,omitempty"`
	Error      string     `json:"error,omitempty"`
	LogTail    string     `json:"log_tail,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
}

// Verdict is how a person decided a deploy that waited for approval.
type Verdict string

const (
	VerdictApproved Verdict = "approved"
	VerdictDenied   Verdict = "denied"
)

// Decision is a person's decision on a deploy that waited for approval, kept for the
// decision timing (docs/design/factory.md, "Decision timing"): when the deploy became
// available to decide (it was asked for), when it was decided, and how. Decisions are
// kept when retention deletes their deploy.
type Decision struct {
	DeployID        string          `json:"deploy_id"`
	ProjectID       string          `json:"project_id"`
	EnvironmentID   string          `json:"environment_id"`
	EnvironmentKind EnvironmentKind `json:"environment_kind"`
	Verdict         Verdict         `json:"verdict"`
	Person          string          `json:"person"`
	AvailableAt     time.Time       `json:"available_at"`
	DecidedAt       time.Time       `json:"decided_at"`
}

// DecisionFilter selects decisions made at or after Since, newest first.
type DecisionFilter struct {
	ProjectID string
	Since     time.Time
	Limit     int
}

// DeployFilter selects deploys, newest first.
type DeployFilter struct {
	ProjectID     string
	EnvironmentID string
	ReleaseID     string
	// States limits the deploys to these states (none: any).
	States []protocol.DeployState
	Limit  int
}

// Head is a repo's latest run on its default branch, as the domain saw it end: what a
// release is built from.
type Head struct {
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	Repo      string `json:"repo"`
	RunID     string `json:"run_id"`
	RunSID    string `json:"run_sid"`
	SHA       string `json:"sha"`
	// Passed: the run passed (else it failed; runs that say nothing about the code are
	// not heads).
	Passed bool `json:"passed"`
	// DeployFile is the repo's .syre/deploy.toml at that commit ("" none); ComposeFiles
	// the compose files its compose services name, from the commit too (path → text).
	DeployFile   string            `json:"-"`
	ComposeFiles map[string]string `json:"-"`
	// Problem says why the head cannot be released (its deploy file does not parse, an
	// artifact it names is missing, its external CI has not passed).
	Problem string `json:"problem,omitempty"`
	// External is the head commit's external CI as the release gate last read it (state
	// ExternalNotRequired when the repo's gate does not ask).
	External   ExternalCheck `json:"external,omitzero"`
	FinishedAt time.Time     `json:"finished_at"`
}

// Event is an event the deploy domain publishes: the store records only these, in the
// transaction of the change they report.
//
//sumtype:decl
type Event interface {
	events.Event
	isDeployEvent()
}

func (ReleaseCreated) isDeployEvent()  {}
func (DeployRequested) isDeployEvent() {}
func (DeployFinished) isDeployEvent()  {}

// ReleaseCreated is published once when a release is built, in the transaction that
// records it.
type ReleaseCreated struct {
	ReleaseID  string        `json:"release_id"`
	ReleaseSID string        `json:"release_sid"`
	ProjectID  string        `json:"project_id"`
	Repos      []ReleaseRepo `json:"repos"`
	Services   []string      `json:"services"`
	CreatedAt  time.Time     `json:"created_at"`
}

func (ReleaseCreated) EventType() string { return "deploy.release_created" }

// DeployRequested is published once when a deploy is asked for, in the transaction that
// records it. State is awaiting_approval (a pulse trigger) or queued.
type DeployRequested struct {
	DeployID      string               `json:"deploy_id"`
	DeploySID     string               `json:"deploy_sid"`
	ProjectID     string               `json:"project_id"`
	EnvironmentID string               `json:"environment_id"`
	Environment   string               `json:"environment"`
	ReleaseID     string               `json:"release_id"`
	ReleaseSID    string               `json:"release_sid"`
	State         protocol.DeployState `json:"state"`
	Trigger       Trigger              `json:"trigger"`
	Requester     string               `json:"requester"`
}

func (DeployRequested) EventType() string { return "deploy.requested" }

// AwaitsApproval reports whether the deploy waits for a person.
func (e DeployRequested) AwaitsApproval() bool { return e.State == protocol.DeployAwaitingApproval }

// DeployFinished is published once when a deploy ends, in the transaction that ends it.
type DeployFinished struct {
	DeployID        string               `json:"deploy_id"`
	DeploySID       string               `json:"deploy_sid"`
	ProjectID       string               `json:"project_id"`
	EnvironmentID   string               `json:"environment_id"`
	Environment     string               `json:"environment"`
	EnvironmentKind EnvironmentKind      `json:"environment_kind"`
	ReleaseID       string               `json:"release_id"`
	ReleaseSID      string               `json:"release_sid"`
	Trigger         Trigger              `json:"trigger"`
	State           protocol.DeployState `json:"state"`
	Error           string               `json:"error,omitempty"`
	FinishedAt      time.Time            `json:"finished_at"`
}

// Outcome is how a deploy ends: the final state and what it carries.
//
//sumtype:decl
type Outcome interface{ isOutcome() }

// Succeeded: every target runs the release.
type Succeeded struct{}

// Failed: a target could not apply the release (or the hub could not send it); Error
// says why. Every target is back on its previous release.
type Failed struct{ Error string }

// RolledBack: a health gate failed; every target is back on its previous release.
type RolledBack struct{ Reason string }

// Canceled: denied, superseded, or ended before a target started.
type Canceled struct{ Reason string }

func (Succeeded) isOutcome()  {}
func (Failed) isOutcome()     {}
func (RolledBack) isOutcome() {}
func (Canceled) isOutcome()   {}

// outcomeState is an outcome's final state and message.
func outcomeState(o Outcome) (protocol.DeployState, string) {
	switch o := o.(type) {
	case Succeeded:
		return protocol.DeploySucceeded, ""
	case Failed:
		return protocol.DeployFailed, o.Error
	case RolledBack:
		return protocol.DeployRolledBack, o.Reason
	case Canceled:
		return protocol.DeployCanceled, o.Reason
	}
	panic("deploy: unknown outcome")
}

func (DeployFinished) EventType() string { return "deploy.finished" }
