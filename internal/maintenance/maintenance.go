// Package maintenance is the scheduled maintenance domain (docs/design/maintenance.md;
// docs/design/modules.md): deterministic checks with thresholds, run on a schedule by
// hub timers, that file an issue when a threshold trips. No model watches a clock.
//
//   - A schedule is one check of a closed set of kinds (protocol.MaintenanceKind: disk,
//     tls, backup, updates, drift) with typed parameters and warn and fail thresholds,
//     in a project, run on the hub or on a machine every interval.
//   - The hub's timers (Run, Tick) start each schedule that is due once, whatever was
//     missed: a hub that slept through ten intervals runs it once on waking, and the next
//     run keeps the schedule's phase. When a schedule runs next is in the database,
//     moved in the transaction that starts the run, so a restart neither loses nor
//     repeats one.
//   - A check of a machine goes to its syred through fleet.Dispatcher
//     (maintenance.check) and comes back spooled (maintenance.result). One run of a
//     schedule is outstanding at a time; it is sent again whenever its machine links.
//   - The hub judges each measurement against the schedule's thresholds: ok, warn, fail,
//     or error (nothing could be measured; it trips nothing).
//   - A schedule that trips (warn or fail) files one issue: one open issue per schedule,
//     that is per check and target, with the measurement and the recent results in its
//     body. While it stays tripped its count goes up and nothing else happens; going from
//     warn to fail adds a note. When it recovers its issue gets a note and is never
//     closed by Syre. A project holds at most a few open maintenance issues; beyond
//     that a trip is recorded and waits for a person.
//
// The package knows nothing of the hub's links, store or controller: it reaches the
// legacy core's projects, machines and issues through Projects, Machines and IssueFiler,
// the runbook domain through Runbooks, the git host through Mirrors, machines through
// fleet.Dispatcher and browsers through Updates.
package maintenance

import (
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// Errors of the Service. Wrapped errors say what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid maintenance request")
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
	// ErrStale: a schedule's row was written between the read a write was based on and
	// the write (MutateSchedule retries it).
	ErrStale = hubapi.NewError(hubapi.Conflict, "maintenance schedule changed since it was read")
)

// Label is the label of the issues maintenance files.
const Label = "maintenance"

// Verdict is how a measurement compares with its schedule's thresholds.
type Verdict string

const (
	VerdictOK   Verdict = "ok"
	VerdictWarn Verdict = "warn"
	VerdictFail Verdict = "fail"
	// VerdictError: nothing could be measured (the check could not run, the server did
	// not answer). It neither trips nor recovers a schedule.
	VerdictError Verdict = "error"
)

// Valid reports whether v is a verdict.
func (v Verdict) Valid() bool {
	switch v {
	case VerdictOK, VerdictWarn, VerdictFail, VerdictError:
		return true
	}
	return false
}

// Trips reports whether v trips a schedule (warn or fail).
func (v Verdict) Trips() bool {
	switch v {
	case VerdictWarn, VerdictFail:
		return true
	case VerdictOK, VerdictError:
		return false
	}
	return false
}

// Decision is what a tripped schedule waits for a person to decide.
type Decision string

const (
	// DecisionNone: nothing waits.
	DecisionNone Decision = ""
	// DecisionCapped: its issue was not filed because the project had as many open
	// maintenance issues as it may; a person files it (or not).
	DecisionCapped Decision = "capped"
)

// RunState is where a run of a schedule is.
type RunState string

const (
	// RunPending: asked for; a machine's check waits for its answer (sent again when the
	// machine links).
	RunPending RunState = "pending"
	// RunDone: measured (or not: Verdict error) and judged.
	RunDone RunState = "done"
)

// Schedule is one maintenance check run on an interval. Its definition (kind, where,
// parameters, interval) is a person's; the rest is its state.
type Schedule struct {
	ID        string                   `json:"id"`
	SID       string                   `json:"sid"`
	ProjectID string                   `json:"project_id"`
	Kind      protocol.MaintenanceKind `json:"kind"`
	// MachineID is the machine it runs on ("" the hub).
	MachineID string `json:"machine_id,omitempty"`
	// Subject is what it checks, the key that makes it one per project, kind and machine
	// (a path, an address, a directory or repo, an environment and repo; "" for updates).
	Subject string `json:"subject"`
	// Params are its kind's parameters and thresholds: exactly the field of Kind is set.
	Params `json:",inline"`
	// IntervalMS is how often it runs.
	IntervalMS int64 `json:"interval_ms"`
	Enabled    bool  `json:"enabled"`
	// NextDue is when it runs next.
	NextDue time.Time `json:"next_due"`

	// Verdict and Summary are its latest judged result's ("" before the first);
	// LastRunAt when that was measured.
	Verdict   Verdict    `json:"verdict,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	LastRunAt *time.Time `json:"last_run_at,omitzero"`
	// TrippedAt is when it tripped (nil while it is not); Level the worst verdict since,
	// Count its results since that tripped (the repeats); Trips how many times it
	// tripped in all.
	TrippedAt *time.Time `json:"tripped_at,omitzero"`
	Level     Verdict    `json:"level,omitempty"`
	Count     int        `json:"count"`
	Trips     int        `json:"trips"`
	// Responded is the latest trip whose issue was dealt with.
	Responded int `json:"-"`
	// IssueID is its issue ("" none); IssueRef how people name it.
	IssueID   string    `json:"issue_id,omitempty"`
	IssueRef  string    `json:"issue_ref,omitempty"`
	Decision  Decision  `json:"decision,omitempty"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Version counts the row's writes: every write adds one, and a tick starts or defers
	// a run only over the version it read the schedule at. Never derived from a clock.
	Version int64 `json:"-"`
}

// Interval is how often it runs.
func (s Schedule) Interval() time.Duration { return time.Duration(s.IntervalMS) * time.Millisecond }

// OnHub reports whether the hub runs it itself.
func (s Schedule) OnHub() bool { return s.MachineID == "" }

// Result is one run of a schedule: asked for, then measured and judged.
type Result struct {
	ID         string                   `json:"id"`
	ScheduleID string                   `json:"schedule_id"`
	ProjectID  string                   `json:"project_id"`
	Kind       protocol.MaintenanceKind `json:"kind"`
	MachineID  string                   `json:"machine_id,omitempty"`
	State      RunState                 `json:"state"`
	Verdict    Verdict                  `json:"verdict,omitempty"`
	// Summary says what was measured against what ("/ 91.2% used, 3.4 GiB free; warn at
	// 85%, fail at 95%").
	Summary string                      `json:"summary,omitempty"`
	Measure protocol.MaintenanceMeasure `json:"measure,omitzero"`
	Error   string                      `json:"error,omitempty"`
	// CreatedAt is when it was asked for, ObservedAt when it was measured, FinishedAt when
	// the hub judged it.
	CreatedAt  time.Time  `json:"created_at"`
	ObservedAt *time.Time `json:"observed_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
}

// Filter selects schedules.
type Filter struct {
	ProjectID string
	MachineID string
	// Due selects enabled schedules due at or before it (zero: any).
	Due time.Time
	// Verdicts limits the schedules to these latest verdicts (none: any).
	Verdicts []Verdict
}

// IssueOutcome is what responding to a trip did with its schedule's issue.
type IssueOutcome string

const (
	// IssueFiled: an issue was filed.
	IssueFiled IssueOutcome = "filed"
	// IssueCapped: none was filed: the project is at its cap of open maintenance issues.
	IssueCapped IssueOutcome = "capped"
	// IssueNoted: its open issue got a note (it tripped again, or went from warn to
	// fail).
	IssueNoted IssueOutcome = "noted"
)

// Event is an event the maintenance domain publishes: the store records only these, in
// the transaction of the change they report.
//
//sumtype:decl
type Event interface {
	events.Event
	isMaintenanceEvent()
}

func (CheckTripped) isMaintenanceEvent()   {}
func (CheckResponded) isMaintenanceEvent() {}
func (CheckRecovered) isMaintenanceEvent() {}

// CheckTripped is published when a schedule trips (its result crossed a threshold after
// one that did not) or escalates from warn to fail, in the transaction that records the
// result. The domain's own subscriber files or notes its issue.
type CheckTripped struct {
	ScheduleID  string                   `json:"schedule_id"`
	ScheduleSID string                   `json:"schedule_sid"`
	ProjectID   string                   `json:"project_id"`
	Kind        protocol.MaintenanceKind `json:"kind"`
	// What names the check and where it runs ("disk / on vps").
	What    string  `json:"what"`
	Verdict Verdict `json:"verdict"`
	Summary string  `json:"summary"`
	// Trip numbers the trip (1 the first time); Escalated says it went from warn to fail.
	Trip      int       `json:"trip"`
	Escalated bool      `json:"escalated,omitzero"`
	At        time.Time `json:"at"`
}

func (CheckTripped) EventType() string { return "maintenance.tripped" }

// CheckResponded is published once the domain dealt with a trip's issue: filed, noted,
// or not filed for the cap. It is what the Orchestrator's pulse reports.
type CheckResponded struct {
	ScheduleID  string                   `json:"schedule_id"`
	ScheduleSID string                   `json:"schedule_sid"`
	ProjectID   string                   `json:"project_id"`
	Kind        protocol.MaintenanceKind `json:"kind"`
	What        string                   `json:"what"`
	Verdict     Verdict                  `json:"verdict"`
	Summary     string                   `json:"summary"`
	Escalated   bool                     `json:"escalated,omitzero"`
	IssueRef    string                   `json:"issue_ref,omitempty"`
	Issue       IssueOutcome             `json:"issue"`
	At          time.Time                `json:"at"`
}

func (CheckResponded) EventType() string { return "maintenance.responded" }

// CheckRecovered is published when a tripped schedule's result is ok again, in the
// transaction that records it. The domain's subscriber notes it on the issue, which stays
// open.
type CheckRecovered struct {
	ScheduleID  string                   `json:"schedule_id"`
	ScheduleSID string                   `json:"schedule_sid"`
	ProjectID   string                   `json:"project_id"`
	Kind        protocol.MaintenanceKind `json:"kind"`
	What        string                   `json:"what"`
	Summary     string                   `json:"summary"`
	IssueID     string                   `json:"issue_id,omitempty"`
	IssueRef    string                   `json:"issue_ref,omitempty"`
	TrippedAt   time.Time                `json:"tripped_at"`
	At          time.Time                `json:"at"`
}

func (CheckRecovered) EventType() string { return "maintenance.recovered" }
