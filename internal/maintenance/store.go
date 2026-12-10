package maintenance

import (
	"context"
	"time"
)

// Store persists schedules and their results (maintenancesql is the hub's). Its tables
// are the domain's own: other domains' records (projects, machines, issues, repos,
// environments) are named by id only, never joined.
type Store interface {
	// CreateSchedule inserts a schedule (id and sid minted). A schedule of the same
	// project, kind, machine and subject exists already: ErrConflict.
	CreateSchedule(ctx context.Context, s Schedule) (Schedule, error)
	// GetSchedule returns a schedule.
	GetSchedule(ctx context.Context, id string) (Schedule, error)
	// ResolveSchedule returns the id of the schedule ref names (its id or sid).
	ResolveSchedule(ctx context.Context, ref string) (string, error)
	// ListSchedules returns schedules, oldest created first.
	ListSchedules(ctx context.Context, f Filter) ([]Schedule, error)
	// UpdateSchedule replaces a schedule's row (its definition and its state) and records
	// evs, in one transaction. A change that makes it another's duplicate: ErrConflict.
	UpdateSchedule(ctx context.Context, s Schedule, evs ...Event) error
	// DeleteSchedule deletes a schedule and its results.
	DeleteSchedule(ctx context.Context, id string) error

	// StartRun moves a schedule still at version (Schedule.Version as the tick read it) to
	// next and inserts r (pending), in one transaction; false (nothing changed) when the
	// schedule was written since: another tick, or a restart, ran it already, or it was
	// edited.
	StartRun(ctx context.Context, r Result, scheduleID string, version int64, next time.Time) (Result, bool, error)
	// Defer moves a schedule still at version to next without a run (one is still
	// pending); false when it was written since.
	Defer(ctx context.Context, scheduleID string, version int64, next time.Time) (bool, error)
	// GetResult returns a result.
	GetResult(ctx context.Context, id string) (Result, error)
	// Pending returns the pending results of a schedule ("" any) on a machine ("" any),
	// oldest first.
	Pending(ctx context.Context, scheduleID, machineID string) ([]Result, error)
	// FinishRun records a pending result's measurement and verdict and replaces its
	// schedule's row with s, with evs, in one transaction; false when it had finished.
	FinishRun(ctx context.Context, r Result, s Schedule, evs ...Event) (bool, error)
	// Results returns a schedule's results, newest first.
	Results(ctx context.Context, scheduleID string, limit int) ([]Result, error)
	// CompactResults deletes at most limit finished results beyond each schedule's newest
	// keep and returns how many went and whether none is left to delete.
	CompactResults(ctx context.Context, keep, limit int) (int, bool, error)
	// DeleteProject deletes a project's schedules and results.
	DeleteProject(ctx context.Context, projectID string) error
}
