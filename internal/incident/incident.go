// Package incident is the incident domain (docs/design/factory.md, "Checks and
// incidents"; docs/design/modules.md): it turns the check states deploy targets report
// (check.state, from internal/worker/check) into incidents, rolls a deploy back when an
// incident opens in its watch window, files one bug issue per incident, and resolves an
// incident once its check stayed green for a while.
//
//   - An incident is keyed by its fingerprint: the project, the environment, the
//     service, the check's kind and, for a log check, the normalized matching line
//     (internal/incident/signature). The same failure reported again, by the same machine
//     or another target, is the same incident: while it is open its count goes up and
//     nothing else happens.
//   - A new incident (or one that reopens) inside a deploy's watch window rolls that
//     deploy back first, through the deploy domain, with no approval, and then files its
//     issue: label incident, kind bug, the service's repo bound, a body with the check,
//     the redacted log tail and the environment's recent deploys with their commits.
//     A project holds at most a few open incident issues at once; beyond that an
//     incident is recorded and waits for a person instead.
//   - An incident that reopens on a release that claims to fix it (the release carries the
//     commit that delivered its issue) does not go back to Autopilot: its issue is held
//     and a person decides (the auto-fix loop guard).
//   - An incident resolves once every machine that reported it failing reports it ok and
//     it stayed so for a number of the check's intervals. Its issue gets a note and is
//     never closed by Syre.
//
// The package knows nothing of the hub's links, store or controller: it reaches the
// deploy domain through Deploys, the issue tracker through IssueFiler, machines through
// fleet.Dispatcher, browsers through Updates, and other domains through events.
package incident

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// Errors of the Service. Wrapped errors say what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid incident request")
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
)

// Label is the label of the bug issues incidents file.
const Label = "incident"

// State is an incident's state.
type State string

const (
	StateOpen     State = "open"
	StateResolved State = "resolved"
)

// Valid reports whether s is an incident state.
func (s State) Valid() bool {
	switch s {
	case StateOpen, StateResolved:
		return true
	}
	return false
}

// Decision is what an incident waits for a person to decide.
type Decision string

const (
	// DecisionNone: nothing waits.
	DecisionNone Decision = ""
	// DecisionCapped: its issue was not filed because the project had as many open
	// incident issues as it may; a person files it (or not).
	DecisionCapped Decision = "capped"
	// DecisionLoopGuard: it reopened on a release that claims to fix it; its issue is
	// held from Autopilot until a person releases the hold.
	DecisionLoopGuard Decision = "loop_guard"
)

// TimelineKind is what an entry of an incident's timeline records.
type TimelineKind string

const (
	TimelineOpened   TimelineKind = "opened"
	TimelineReopened TimelineKind = "reopened"
	// TimelineRolledBack: the deploy in whose watch window it opened was rolled back;
	// TimelineNoRollback: it could not be.
	TimelineRolledBack TimelineKind = "rolled_back"
	TimelineNoRollback TimelineKind = "no_rollback"
	TimelineFiled      TimelineKind = "filed"
	TimelineCapped     TimelineKind = "capped"
	// TimelineCommented: its issue got a note (it reopened while the issue was open).
	TimelineCommented TimelineKind = "commented"
	// TimelineIssueReopened: its finished issue went back to the queue.
	TimelineIssueReopened TimelineKind = "issue_reopened"
	// TimelineHeld: the loop guard held its issue from Autopilot.
	TimelineHeld TimelineKind = "held"
	// TimelineFixLanded: a merge delivered its issue.
	TimelineFixLanded TimelineKind = "fix_landed"
	TimelineResolved  TimelineKind = "resolved"
)

// Incident is a deduplicated failing check of a deployed service.
type Incident struct {
	ID          string `json:"id"`
	SID         string `json:"sid"`
	Fingerprint string `json:"fingerprint"`
	ProjectID   string `json:"project_id"`
	// EnvironmentID and Environment (its name) say where; Service which service;
	// RepoID the repo its code came from ("" unknown).
	EnvironmentID string             `json:"environment_id"`
	Environment   string             `json:"environment"`
	Service       string             `json:"service"`
	RepoID        string             `json:"repo_id,omitempty"`
	Kind          protocol.CheckKind `json:"kind"`
	// Signature is a log check's normalized matching line ("" for health and unit).
	Signature string `json:"signature,omitempty"`
	State     State  `json:"state"`
	// Count is how many failing reports it had (every opening and every repeat); Opens
	// how many times it opened.
	Count int `json:"count"`
	Opens int `json:"opens"`
	// Detail and LogTail are the latest failing report's (redacted).
	Detail     string `json:"detail,omitempty"`
	LogTail    string `json:"log_tail,omitempty"`
	IntervalMS int64  `json:"interval_ms"`
	Flapping   bool   `json:"flapping,omitzero"`
	// ReleaseID and ReleaseSID are the release the failing machine ran when it last
	// opened.
	ReleaseID  string `json:"release_id,omitempty"`
	ReleaseSID string `json:"release_sid,omitempty"`
	// MachineID is the machine that reported it failing last.
	MachineID string `json:"machine_id,omitempty"`
	// IssueID is its bug issue ("" none yet); IssueRef how people name it.
	IssueID  string   `json:"issue_id,omitempty"`
	IssueRef string   `json:"issue_ref,omitempty"`
	Decision Decision `json:"decision,omitempty"`
	// RolledBack is the deploy its watch window rolled back ("" none) and Rollback the
	// deploy that rolled it back (ids and sids).
	RolledBackID  string `json:"rolled_back_id,omitempty"`
	RolledBackSID string `json:"rolled_back_sid,omitempty"`
	RollbackID    string `json:"rollback_id,omitempty"`
	RollbackSID   string `json:"rollback_sid,omitempty"`
	// Responded is the latest opening whose response (rollback, issue) is done.
	Responded int       `json:"-"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	OpenedAt  time.Time `json:"opened_at"`
	// GreenSince is when every machine reported it ok (nil while one reports it failing).
	GreenSince *time.Time `json:"green_since,omitzero"`
	ResolvedAt *time.Time `json:"resolved_at,omitzero"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// Interval is how often its check runs.
func (i Incident) Interval() time.Duration {
	if i.IntervalMS > 0 {
		return time.Duration(i.IntervalMS) * time.Millisecond
	}
	return defaultInterval
}

// defaultInterval is a check's interval when a report did not say (the deploy file's).
const defaultInterval = 30 * time.Second

// Fingerprint keys an incident: the project, the environment, the service, the check's
// kind and its signature ("" for health and unit checks).
func Fingerprint(projectID, environmentID, service string, kind protocol.CheckKind, signature string) string {
	sum := sha256.Sum256([]byte(projectID + "\x00" + environmentID + "\x00" + service + "\x00" + string(kind) + "\x00" + signature))
	return hex.EncodeToString(sum[:])
}

// TimelineEntry is one thing that happened to an incident.
type TimelineEntry struct {
	At   time.Time    `json:"at"`
	Kind TimelineKind `json:"kind"`
	Note string       `json:"note,omitempty"`
}

// MachineState is how one machine last reported an incident's check.
type MachineState struct {
	MachineID string              `json:"machine_id"`
	State     protocol.CheckState `json:"state"`
	At        time.Time           `json:"at"`
}

// Fix is a merge that delivered an incident's issue: the commit that claims to fix it.
type Fix struct {
	RepoID   string    `json:"repo_id"`
	SHA      string    `json:"sha,omitempty"`
	LandedAt time.Time `json:"landed_at"`
}

// Filter selects incidents, newest opened first.
type Filter struct {
	ProjectID     string
	EnvironmentID string
	// States limits the incidents to these states (none: any).
	States []State
	Limit  int
}

// Event is an event the incident domain publishes: the store records only these, in
// the transaction of the change they report.
//
//sumtype:decl
type Event interface {
	events.Event
	isIncidentEvent()
}

func (IncidentOpened) isIncidentEvent()    {}
func (IncidentResponded) isIncidentEvent() {}
func (IncidentResolved) isIncidentEvent()  {}

// IncidentOpened is published when an incident opens, new or again (Reopened), in the
// transaction that records it. The domain's own subscriber responds: the watch window's
// rollback, then the issue.
type IncidentOpened struct {
	IncidentID    string             `json:"incident_id"`
	IncidentSID   string             `json:"incident_sid"`
	ProjectID     string             `json:"project_id"`
	EnvironmentID string             `json:"environment_id"`
	Environment   string             `json:"environment"`
	Service       string             `json:"service"`
	Kind          protocol.CheckKind `json:"kind"`
	Signature     string             `json:"signature,omitempty"`
	Reopened      bool               `json:"reopened,omitzero"`
	// Opens numbers the opening (1 the first time).
	Opens      int       `json:"opens"`
	MachineID  string    `json:"machine_id"`
	ReleaseID  string    `json:"release_id,omitempty"`
	ReleaseSID string    `json:"release_sid,omitempty"`
	At         time.Time `json:"at"`
}

func (IncidentOpened) EventType() string { return "incident.opened" }

// IncidentResponded is published once the domain responded to an opening: what was
// rolled back, the issue filed, commented, reopened or held, or why none was filed. It is
// what the Orchestrator's pulse reports.
type IncidentResponded struct {
	IncidentID  string             `json:"incident_id"`
	IncidentSID string             `json:"incident_sid"`
	ProjectID   string             `json:"project_id"`
	Environment string             `json:"environment"`
	Service     string             `json:"service"`
	Kind        protocol.CheckKind `json:"kind"`
	Reopened    bool               `json:"reopened,omitzero"`
	Opens       int                `json:"opens"`
	// RolledBackSID is the deploy rolled back ("" none); NoRollback says why a deploy in
	// the watch window could not be.
	RolledBackSID string `json:"rolled_back_sid,omitempty"`
	NoRollback    string `json:"no_rollback,omitempty"`
	// IssueRef is its issue ("" none); Issue what happened to it.
	IssueRef string       `json:"issue_ref,omitempty"`
	Issue    IssueOutcome `json:"issue"`
	Decision Decision     `json:"decision,omitempty"`
	At       time.Time    `json:"at"`
}

func (IncidentResponded) EventType() string { return "incident.responded" }

// IncidentResolved is published when an incident resolves, in the transaction that
// records it.
type IncidentResolved struct {
	IncidentID  string             `json:"incident_id"`
	IncidentSID string             `json:"incident_sid"`
	ProjectID   string             `json:"project_id"`
	Environment string             `json:"environment"`
	Service     string             `json:"service"`
	Kind        protocol.CheckKind `json:"kind"`
	IssueID     string             `json:"issue_id,omitempty"`
	IssueRef    string             `json:"issue_ref,omitempty"`
	ReleaseSID  string             `json:"release_sid,omitempty"`
	GreenSince  time.Time          `json:"green_since"`
	// By is the person who resolved it ("" Syre, after its check stayed green, or Note).
	By string `json:"by,omitempty"`
	// Note says why Syre resolved it when its check did not turn green (its service was
	// removed from what the environment runs).
	Note string    `json:"note,omitempty"`
	At   time.Time `json:"at"`
}

func (IncidentResolved) EventType() string { return "incident.resolved" }

// IssueOutcome is what responding to an opening did with its issue.
type IssueOutcome string

const (
	// IssueFiled: a bug issue was filed.
	IssueFiled IssueOutcome = "filed"
	// IssueCapped: none was filed: the project is at its cap of open incident issues.
	IssueCapped IssueOutcome = "capped"
	// IssueCommented: its open issue got a note.
	IssueCommented IssueOutcome = "commented"
	// IssueReopened: its finished issue went back to the queue (Autopilot takes it).
	IssueReopened IssueOutcome = "reopened"
	// IssueHeld: the loop guard held it from Autopilot; a person decides.
	IssueHeld IssueOutcome = "held"
	// IssueLeft: its issue was canceled by a person and stays so (a note says it
	// reopened).
	IssueLeft IssueOutcome = "left"
)
