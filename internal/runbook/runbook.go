// Package runbook is the runbook domain (docs/design/runbooks.md; docs/design/modules.md):
// a repo's .syre/host.toml, recorded at the reviewed commits of its default branch, proven
// on disposable guests, and applied to an environment's machines by their syred.
//
//   - Revisions. The machine that runs a repo's pipeline at a commit reads the runbook and
//     the scripts it names from the commit itself and sends them with the run's end, as it
//     does the deploy file. When a run on the default branch passed (or had no pipeline),
//     the domain records them as a revision, pinned by digest: the runbook's own and every
//     script's. The hub never runs a script.
//   - Proofs. Before a revision is applied to a real machine it is proven on a disposable
//     guest of that machine's OS (internal/guest): the same apply, twice, on a fresh guest;
//     the second pass must find every step satisfied. A proof runs on a machine that can
//     make guests, as work of class pipeline (it runs a repo's code). Without such a
//     machine the proof is unavailable, never passed: a person then decides.
//   - Applications. A person (or the Orchestrator) asks for a runbook in an environment.
//     It waits for its proofs, then for a person's approval when it has privileged steps
//     and no grant covers it in that environment, when the environment requires approval
//     (production), or when a proof was unavailable. Approving grants the environment that
//     runbook's exact digest; any change needs a new approval. Each target is placed as
//     work of class deploy and gets runbook.apply; its syred checks, applies and checks
//     again, and the first failure stops it.
//
// The package knows nothing of the hub's links, store or controller: it reaches the
// legacy core through Projects and Machines, environments through Environments (the
// deploy domain's), machines through fleet.Dispatcher, browsers through Updates.
package runbook

import (
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// Errors of the Service. Wrapped errors say what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid runbook request")
	// ErrConflict: the record is not in a state that allows the change (an application
	// already decided).
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
)

// Script is one script a revision's steps name, pinned by its digest. Content is left
// out of lists and views.
type Script struct {
	Path    string `json:"path"`
	Digest  string `json:"digest"`
	Size    int    `json:"size"`
	Content string `json:"content,omitempty"`
}

// Revision is a repo's runbook at one commit of its default branch.
type Revision struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	Repo      string `json:"repo"`
	SHA       string `json:"sha"`
	RunID     string `json:"run_id"`
	RunSID    string `json:"run_sid"`
	// Digest pins the runbook: its file and every script (Digest of their digests).
	Digest string `json:"digest"`
	// HostFile is .syre/host.toml at the commit.
	HostFile string   `json:"-"`
	Scripts  []Script `json:"scripts"`
	// Steps are the parsed steps (none when Problem is set).
	Steps      []protocol.RunbookStep `json:"steps"`
	Privileged bool                   `json:"privileged"`
	// Problem says why the revision cannot be applied (the file does not parse, a script
	// is missing at the commit or too large).
	Problem   string    `json:"problem,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Proof is one proof of a runbook (by digest) on a disposable guest of one OS image.
type Proof struct {
	ID         string `json:"id"`
	SID        string `json:"sid"`
	ProjectID  string `json:"project_id"`
	RepoID     string `json:"repo_id"`
	RevisionID string `json:"revision_id"`
	Digest     string `json:"digest"`
	// Image and Arch are the guest's OS (the targets').
	Image string              `json:"image"`
	Arch  string              `json:"arch"`
	State protocol.ProofState `json:"state"`
	// MachineID ran it; Backend is the guest runtime it used.
	MachineID string `json:"machine_id,omitempty"`
	Backend   string `json:"backend,omitempty"`
	Error     string `json:"error,omitempty"`
	// Refusals counts machines that did not take it.
	Refusals   int                          `json:"refusals,omitzero"`
	First      []protocol.RunbookStepReport `json:"first,omitempty"`
	Second     []protocol.RunbookStepReport `json:"second,omitempty"`
	CreatedAt  time.Time                    `json:"created_at"`
	StartedAt  *time.Time                   `json:"started_at,omitzero"`
	FinishedAt *time.Time                   `json:"finished_at,omitzero"`
}

// State is where an application is.
type State string

const (
	// StateProving: waiting for the proofs of its targets' OS images.
	StateProving State = "proving"
	// StatePlanning: it has tofu steps and waits for a person: first each target plans
	// (runs every check, keeps each tofu step's plan), so the person sees the plans.
	StatePlanning State = "planning"
	// StateAwaitingApproval: a person's Approve in Decisions.
	StateAwaitingApproval State = "awaiting_approval"
	// StateQueued: its targets wait to be placed (offline, busy, held).
	StateQueued State = "queued"
	// StateApplying: a target got runbook.apply.
	StateApplying State = "applying"
	// StateSucceeded: every target ran every step that is for it.
	StateSucceeded State = "succeeded"
	// StateFailed: a proof failed, or a step failed on a target (the steps after it did not
	// run there; runbooks do not roll back).
	StateFailed State = "failed"
	// StateCanceled: denied, or superseded while it waited.
	StateCanceled State = "canceled"
)

// Final reports whether s is a state an application ends in.
func (s State) Final() bool {
	switch s {
	case StateSucceeded, StateFailed, StateCanceled:
		return true
	case StateProving, StatePlanning, StateAwaitingApproval, StateQueued, StateApplying:
		return false
	}
	return false
}

// Valid reports whether s is an application state.
func (s State) Valid() bool {
	switch s {
	case StateProving, StatePlanning, StateAwaitingApproval, StateQueued, StateApplying, StateSucceeded, StateFailed, StateCanceled:
		return true
	}
	return false
}

// TargetState is where an application is on one machine.
type TargetState string

const (
	// TargetWaiting: the application is proving or awaiting approval.
	TargetWaiting  TargetState = "waiting"
	TargetQueued   TargetState = "queued"
	TargetApplying TargetState = "applying"
	// TargetPlanned: its plan pass ended (the application waits for its other targets'
	// plans, then for a person).
	TargetPlanned   TargetState = "planned"
	TargetSucceeded TargetState = "succeeded"
	TargetFailed    TargetState = "failed"
	TargetCanceled  TargetState = "canceled"
)

// Final reports whether s is a state a target ends in.
func (s TargetState) Final() bool {
	switch s {
	case TargetSucceeded, TargetFailed, TargetCanceled:
		return true
	case TargetWaiting, TargetQueued, TargetApplying, TargetPlanned:
		return false
	}
	return false
}

// Reason is why an application waits for a person.
type Reason string

const (
	// ReasonPrivileged: it has steps that run as root and no grant of the environment
	// covers its digest.
	ReasonPrivileged Reason = "privileged"
	// ReasonEnvironment: the environment requires approval (production by default) and
	// no grant covers its digest.
	ReasonEnvironment Reason = "environment"
	// ReasonUnproven: a proof was unavailable (no machine can make a guest, or a target's
	// OS is unknown).
	ReasonUnproven Reason = "unproven"
)

// Requesters that are not a person.
const RequesterOrchestrator = "orchestrator"

// Application is one runbook revision applied to one environment's machines.
type Application struct {
	ID            string `json:"id"`
	SID           string `json:"sid"`
	ProjectID     string `json:"project_id"`
	RepoID        string `json:"repo_id"`
	RevisionID    string `json:"revision_id"`
	Digest        string `json:"digest"`
	EnvironmentID string `json:"environment_id"`
	State         State  `json:"state"`
	// Reasons say why it waited for a person (none: it did not).
	Reasons   []Reason `json:"reasons,omitempty"`
	Requester string   `json:"requester"`
	Approver  string   `json:"approver,omitempty"`
	// Key makes asking idempotent.
	Key        string     `json:"-"`
	Error      string     `json:"error,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ApprovedAt *time.Time `json:"approved_at,omitzero"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
	UpdatedAt  time.Time  `json:"updated_at"`
	Targets    []Target   `json:"targets,omitempty"`
}

// Target is an application on one machine, with the OS image its proof is of.
type Target struct {
	ApplicationID string                       `json:"application_id"`
	MachineID     string                       `json:"machine_id"`
	Image         string                       `json:"image"`
	Arch          string                       `json:"arch"`
	State         TargetState                  `json:"state"`
	Steps         []protocol.RunbookStepReport `json:"steps,omitempty"`
	// Plan is its plan pass's steps (each tofu step's plan in its report), what a person
	// approved; kept after the apply.
	Plan       []protocol.RunbookStepReport `json:"plan,omitempty"`
	Error      string                       `json:"error,omitempty"`
	StartedAt  *time.Time                   `json:"started_at,omitzero"`
	FinishedAt *time.Time                   `json:"finished_at,omitzero"`
}

// HasTofu reports whether rev has a tofu step.
func HasTofu(rev Revision) bool {
	for _, st := range rev.Steps {
		if st.Kind == protocol.RunbookStepTofu {
			return true
		}
	}
	return false
}

// Grant lets an environment's machines run a runbook's exact digest with no new approval:
// recorded when a person approves an application.
type Grant struct {
	EnvironmentID string    `json:"environment_id"`
	RepoID        string    `json:"repo_id"`
	Digest        string    `json:"digest"`
	Privileged    bool      `json:"privileged"`
	Scripts       []Script  `json:"scripts"`
	Approver      string    `json:"approver"`
	ApplicationID string    `json:"application_id"`
	ApprovedAt    time.Time `json:"approved_at"`
}

// ApplicationFilter selects applications, newest first.
type ApplicationFilter struct {
	ProjectID     string
	EnvironmentID string
	RepoID        string
	States        []State
	Limit         int
}

// Event is an event the runbook domain publishes, in the transaction of the change.
//
//sumtype:decl
type Event interface {
	events.Event
	isRunbookEvent()
}

func (ApplicationRequested) isRunbookEvent() {}
func (ApplicationFinished) isRunbookEvent()  {}

// ApplicationRequested is published once when an application waits for a person.
type ApplicationRequested struct {
	ApplicationID  string   `json:"application_id"`
	ApplicationSID string   `json:"application_sid"`
	ProjectID      string   `json:"project_id"`
	RepoID         string   `json:"repo_id"`
	EnvironmentID  string   `json:"environment_id"`
	Reasons        []Reason `json:"reasons"`
}

func (ApplicationRequested) EventType() string { return "runbook.approval_requested" }

// ApplicationFinished is published once when an application ends.
type ApplicationFinished struct {
	ApplicationID  string    `json:"application_id"`
	ApplicationSID string    `json:"application_sid"`
	ProjectID      string    `json:"project_id"`
	RepoID         string    `json:"repo_id"`
	EnvironmentID  string    `json:"environment_id"`
	State          State     `json:"state"`
	Error          string    `json:"error,omitempty"`
	FinishedAt     time.Time `json:"finished_at"`
}

func (ApplicationFinished) EventType() string { return "runbook.application_finished" }
