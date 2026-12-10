package maintenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/maintenance/probe"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// Project is a project as the domain needs it (the legacy core's).
type Project struct {
	ID   string
	Name string
}

// Projects is what the domain needs of the legacy core's projects. Errors wrap
// ErrNotFound for a project that does not exist.
type Projects interface {
	Project(ctx context.Context, id string) (Project, error)
	// FindProject finds a project by id, sid or name.
	FindProject(ctx context.Context, ref string) (Project, error)
}

// Machine is a machine as the domain needs it: its OS ("linux", "windows", "darwin";
// "" unknown).
type Machine struct {
	ID   string
	Name string
	OS   string
}

// Machines finds the fleet's machines (the legacy core's). Errors wrap ErrNotFound.
type Machines interface {
	// Machine finds a machine by id, sid or name.
	Machine(ctx context.Context, ref string) (Machine, error)
}

// IssueStatus is where an issue is, as the domain needs to know it.
type IssueStatus string

const (
	// IssueActive: not finished.
	IssueActive IssueStatus = "active"
	// IssueDone: delivered or marked done.
	IssueDone IssueStatus = "done"
	// IssueCanceled: a person canceled it.
	IssueCanceled IssueStatus = "canceled"
)

// Issue is an issue as the domain needs it.
type Issue struct {
	ID string
	// Ref is how people and the Orchestrator name it (I7QK3M).
	Ref    string
	Status IssueStatus
}

// Chore is an issue to file for a tripped schedule.
type Chore struct {
	ProjectID string
	Title     string
	Body      string
	// Urgent: the schedule failed (not only warned).
	Urgent bool
	// Marker is a line of Body only this trip's issue holds: filing again with it returns
	// the issue filed before (a response repeated after a restart).
	Marker string
}

// IssueFiler is what the domain needs of the hub's issue tracker (the composition root
// adapts the legacy core's issues, as it does for the incident domain). Errors wrap
// ErrNotFound for an issue that does not exist.
type IssueFiler interface {
	// File files a chore labelled Label in the project's backlog (a person or the
	// Orchestrator decides who acts on a host: no agent gets a shell there); an issue that
	// already holds chore.Marker is returned instead.
	File(ctx context.Context, chore Chore) (Issue, error)
	// Issue returns an issue.
	Issue(ctx context.Context, id string) (Issue, error)
	// Comment adds a note to an issue (by Syre).
	Comment(ctx context.Context, issueID, body string) error
	// OpenIssues counts a project's issues labelled Label that are not done or canceled.
	OpenIssues(ctx context.Context, projectID string) (int, error)
}

// Runbook is a runbook revision as a drift check needs it.
type Runbook struct {
	Repo        string
	SHA         string
	Digest      string
	Environment string
	Steps       []protocol.RunbookStep
}

// Runbooks is what the domain needs of the runbook domain. Errors wrap ErrNotFound.
type Runbooks interface {
	// Applied returns the runbook of a project's repo (id, sid or name) last applied with
	// success to its environment (id, sid or name).
	Applied(ctx context.Context, projectID, repoRef, envRef string) (Runbook, error)
}

// MirrorStatus is a hosted repo's mirror as a backup check needs it.
type MirrorStatus struct {
	Repo    string
	Machine string
	// InSync: the mirror confirmed the refs the hub last asked for.
	InSync bool
	Error  string
	// RequestedAt is when the hub last asked it to catch up; SyncedAt when it last did.
	RequestedAt time.Time
	SyncedAt    time.Time
}

// Mirrors is what the domain needs of the git host. Errors wrap ErrNotFound (the repo is
// not hosted, or has no mirror).
type Mirrors interface {
	Mirror(ctx context.Context, projectID, repoRef string) (MirrorStatus, error)
}

// Updates tells browsers about the domain's records (a fleet.update of kind
// "maintenance").
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Config tunes the domain (hub.toml [maintenance]).
type Config struct {
	// MaxOpenIssues is how many open maintenance issues a project holds before trips are
	// recorded without one (0: DefaultMaxOpenIssues).
	MaxOpenIssues int
}

// DefaultMaxOpenIssues is a project's cap of open maintenance issues.
const DefaultMaxOpenIssues = 5

// Deps is what a Service is built from.
type Deps struct {
	Store    Store
	Projects Projects
	Machines Machines
	Issues   IssueFiler
	Runbooks Runbooks
	Mirrors  Mirrors
	// Fleet sends machines their checks and receives the results; nil in tests that
	// call Report themselves.
	Fleet   fleet.Dispatcher
	Updates Updates
	// Events is kicked after a change put an event in the outbox.
	Events *events.Bus
	Config Config
	// HubDir is the hub's data directory: what a disk check on the hub with no path
	// measures.
	HubDir string
	Logger *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// Service is the maintenance domain's contract: the REST handler (maintenancehttp), the
// controller's pulse and other domains call these methods only.
type Service struct {
	store    Store
	projects Projects
	machines Machines
	issues   IssueFiler
	runbooks Runbooks
	mirrors  Mirrors
	fleet    fleet.Dispatcher
	updates  Updates
	bus      *events.Bus
	cfg      Config
	hubDir   string
	logger   *slog.Logger
	now      func() time.Time

	// mu serializes changes to schedules (results from machines, the hub's own runs, a
	// person's edits, the issue responses).
	mu sync.Mutex
	// wake asks Run for a tick now (a schedule was made due).
	wake chan struct{}
}

// New builds the Service and, with d.Fleet, attaches it: it handles maintenance.result
// and sends a machine its outstanding checks once the machine caught up.
func New(d Deps) *Service {
	cfg := d.Config
	if cfg.MaxOpenIssues <= 0 {
		cfg.MaxOpenIssues = DefaultMaxOpenIssues
	}
	s := &Service{store: d.Store, projects: d.Projects, machines: d.Machines, issues: d.Issues, runbooks: d.Runbooks, mirrors: d.Mirrors,
		fleet: d.Fleet, updates: d.Updates, bus: d.Events, cfg: cfg, hubDir: d.HubDir, logger: cmp.Or(d.Logger, slog.Default()),
		now: d.Now, wake: make(chan struct{}, 1)}
	if s.now == nil {
		s.now = time.Now
	}
	if d.Fleet != nil {
		d.Fleet.Handle(protocol.MsgMaintenanceResult, s.onResult)
		d.Fleet.Watch("", fleet.Watcher{Current: s.onCurrent})
	}
	return s
}

// Config is the domain's configuration, defaults filled in.
func (s *Service) Config() Config { return s.cfg }

func (s *Service) kick() {
	if s.bus != nil {
		s.bus.Kick()
	}
}

// --- schedules: a person's ------------------------------------------------------------

// Request asks for a schedule.
type Request struct {
	Project string                   `json:"project"`
	Kind    protocol.MaintenanceKind `json:"kind"`
	// Machine is where it runs: a machine's id, sid or name ("" or "hub": the hub).
	Machine string `json:"machine,omitempty"`
	// Interval is how often ("6h", "90m", "7d"; "" the kind's default).
	Interval string `json:"interval,omitempty"`
	// Enabled (nil: true).
	Enabled *bool `json:"enabled,omitempty"`
	Params  `json:",inline"`
	// CreatedBy is the person asking.
	CreatedBy string `json:"-"`
}

// Change changes a schedule: nil fields stay as they are.
type Change struct {
	Machine  *string `json:"machine,omitempty"`
	Interval *string `json:"interval,omitempty"`
	Enabled  *bool   `json:"enabled,omitempty"`
	// Params replaces the parameters (the schedule's kind's field only).
	Params *Params `json:"-"`
}

// Create makes a schedule. It runs at the next tick, and then every interval.
func (s *Service) Create(ctx context.Context, r Request) (ScheduleView, error) {
	proj, err := s.FindProject(ctx, r.Project)
	if err != nil {
		return ScheduleView{}, err
	}
	if !r.Kind.Valid() {
		return ScheduleView{}, fmt.Errorf("%w: unknown kind %q (one of disk, tls, backup, updates, drift)", ErrInvalid, r.Kind)
	}
	sch := Schedule{ProjectID: proj.ID, Kind: r.Kind, Enabled: r.Enabled == nil || *r.Enabled, CreatedBy: cmp.Or(strings.TrimSpace(r.CreatedBy), "unknown")}
	if err := s.define(ctx, &sch, r.Machine, r.Interval, r.Params); err != nil {
		return ScheduleView{}, err
	}
	now := s.now().UTC()
	sch.NextDue, sch.CreatedAt, sch.UpdatedAt = now, now, now
	s.mu.Lock()
	sch, err = s.store.CreateSchedule(ctx, sch)
	s.mu.Unlock()
	if err != nil {
		return ScheduleView{}, err
	}
	s.logger.Info("maintenance schedule created", "schedule", sch.SID, "kind", sch.Kind, "machine", sch.MachineID, "subject", sch.Subject)
	s.Wake()
	return s.broadcast(ctx, sch), nil
}

// define sets a schedule's machine, interval and parameters, checked.
func (s *Service) define(ctx context.Context, sch *Schedule, machine, interval string, p Params) error {
	norm, subject, err := p.normalize(sch.Kind)
	if err != nil {
		return err
	}
	sch.Params, sch.Subject = norm, subject
	hub, onMachine := runsOn(sch.Kind)
	machine = strings.TrimSpace(machine)
	if machine == "" || strings.EqualFold(machine, "hub") {
		if !hub {
			return fmt.Errorf("%w: a %s check runs on a machine: name one", ErrInvalid, sch.Kind)
		}
		sch.MachineID = ""
	} else {
		if !onMachine {
			return fmt.Errorf("%w: a %s check runs on the hub (it reads the hub's backups or mirrors)", ErrInvalid, sch.Kind)
		}
		m, err := s.machines.Machine(ctx, machine)
		if err != nil {
			return err
		}
		if (sch.Kind == protocol.MaintenanceUpdates || sch.Kind == protocol.MaintenanceDrift) && m.OS != "" && m.OS != "linux" {
			return fmt.Errorf("%w: a %s check runs on a Linux machine; %s runs %s", ErrInvalid, sch.Kind, m.Name, m.OS)
		}
		sch.MachineID = m.ID
	}
	d := DefaultInterval(sch.Kind)
	if strings.TrimSpace(interval) != "" {
		if d, err = ParseInterval(interval); err != nil {
			return err
		}
	}
	sch.IntervalMS = d.Milliseconds()
	return nil
}

// Update changes a schedule's machine, interval, parameters or whether it runs. A
// schedule that changes what it checks keeps its state: the next result judges it.
func (s *Service) Update(ctx context.Context, ref string, c Change) (ScheduleView, error) {
	sch, err := s.Get(ctx, ref)
	if err != nil {
		return ScheduleView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sch, _, err = MutateSchedule(ctx, s.store, sch.ID, func(sch *Schedule) (bool, error) {
		machine := sch.MachineID
		if c.Machine != nil {
			machine = *c.Machine
		}
		interval := FormatInterval(sch.Interval())
		if c.Interval != nil {
			interval = *c.Interval
		}
		p := sch.Params
		if c.Params != nil {
			p = *c.Params
		}
		if err := s.define(ctx, sch, machine, interval, p); err != nil {
			return false, err
		}
		if c.Enabled != nil {
			sch.Enabled = *c.Enabled
		}
		sch.UpdatedAt = s.now().UTC()
		return true, nil
	}, s.updateSchedule(ctx))
	if err != nil {
		return ScheduleView{}, err
	}
	return s.broadcast(ctx, sch), nil
}

// updateSchedule is MutateSchedule's write of a schedule's row (with evs).
func (s *Service) updateSchedule(ctx context.Context, evs ...Event) func(Schedule) error {
	return func(sch Schedule) error { return s.store.UpdateSchedule(ctx, sch, evs...) }
}

// Delete deletes a schedule and its results; its issue stays.
func (s *Service) Delete(ctx context.Context, ref string) error {
	sch, err := s.Get(ctx, ref)
	if err != nil {
		return err
	}
	s.mu.Lock()
	err = s.store.DeleteSchedule(ctx, sch.ID)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if s.updates != nil {
		s.updates.Broadcast(protocol.FleetKindMaintenance, map[string]any{"deleted": sch.ID})
	}
	return nil
}

// RunNow makes a schedule due now (an outstanding run of a machine is sent again
// instead of a second one).
func (s *Service) RunNow(ctx context.Context, ref string) (ScheduleView, error) {
	sch, err := s.Get(ctx, ref)
	if err != nil {
		return ScheduleView{}, err
	}
	s.mu.Lock()
	sch, _, err = MutateSchedule(ctx, s.store, sch.ID, func(sch *Schedule) (bool, error) {
		sch.NextDue, sch.UpdatedAt = s.now().UTC(), s.now().UTC()
		return true, nil
	}, s.updateSchedule(ctx))
	s.mu.Unlock()
	if err != nil {
		return ScheduleView{}, err
	}
	s.Wake()
	return s.View(ctx, sch, false), nil
}

// Get returns a schedule by id or sid.
func (s *Service) Get(ctx context.Context, ref string) (Schedule, error) {
	id, err := s.store.ResolveSchedule(ctx, strings.TrimSpace(ref))
	if err != nil {
		return Schedule{}, err
	}
	return s.store.GetSchedule(ctx, id)
}

// List returns schedules, oldest first.
func (s *Service) List(ctx context.Context, f Filter) ([]Schedule, error) {
	return s.store.ListSchedules(ctx, f)
}

// Results returns a schedule's results, newest first.
func (s *Service) Results(ctx context.Context, ref string, limit int) ([]Result, error) {
	sch, err := s.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return s.store.Results(ctx, sch.ID, limit)
}

// FindProject resolves the project a request names (id, sid or name).
func (s *Service) FindProject(ctx context.Context, ref string) (Project, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Project{}, fmt.Errorf("%w: no project named", ErrInvalid)
	}
	return s.projects.FindProject(ctx, ref)
}

// --- the timers -------------------------------------------------------------------------

// tickEvery is how often Run looks for due schedules.
const tickEvery = 15 * time.Second

// Run starts due schedules until ctx ends: once at once (what came due while the hub was
// down runs now, once), then every tickEvery and whenever Wake asks.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		s.Tick(ctx, s.now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}

// Wake asks Run for a tick now.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// NextDue is when a schedule due at due runs next, ticked at now: the first time after now
// on its phase (due plus whole intervals). However many intervals were missed (the hub
// slept, or was down), it runs once.
func NextDue(due time.Time, interval time.Duration, now time.Time) time.Time {
	if interval <= 0 {
		interval = time.Hour
	}
	next := due.Add(interval)
	if !next.After(now) {
		next = due.Add((now.Sub(due)/interval + 1) * interval)
	}
	return next
}

// Tick starts every enabled schedule due at now: once each, the next run moved in the
// same transaction. A schedule whose last run on a machine is still outstanding sends it
// again rather than asking twice. The hub's own checks are measured before Tick returns.
func (s *Service) Tick(ctx context.Context, now time.Time) {
	due, err := s.store.ListSchedules(ctx, Filter{Due: now})
	if err != nil {
		s.logger.Warn("list due maintenance schedules failed", "err", err)
		return
	}
	type run struct {
		sch Schedule
		r   Result
	}
	var onHub []run
	for _, sch := range due {
		if ctx.Err() != nil {
			return
		}
		pending, err := s.store.Pending(ctx, sch.ID, "")
		if err != nil {
			continue
		}
		if len(pending) > 0 && pending[0].MachineID != sch.MachineID {
			// It moved to another machine (or to the hub) before the last one answered:
			// that run can no longer be answered, and the new place is asked afresh.
			s.finish(ctx, pending[0], protocol.MaintenanceMeasure{}, "the check moved to "+s.machineName(ctx, sch.MachineID)+
				" before "+s.machineName(ctx, pending[0].MachineID)+" answered", now)
			pending = nil
			// finish wrote the schedule: the run starts over the version it wrote.
			if sch, err = s.store.GetSchedule(ctx, sch.ID); err != nil {
				continue
			}
		}
		next := NextDue(sch.NextDue, sch.Interval(), now)
		if len(pending) > 0 {
			ok, err := s.store.Defer(ctx, sch.ID, sch.Version, next)
			if err != nil || !ok {
				continue
			}
			if sch.OnHub() {
				onHub = append(onHub, run{sch, pending[0]}) // the hub stopped while measuring it
			} else {
				s.send(ctx, sch, pending[0])
			}
			continue
		}
		r, ok, err := s.store.StartRun(ctx, Result{ScheduleID: sch.ID, ProjectID: sch.ProjectID, Kind: sch.Kind, MachineID: sch.MachineID,
			State: RunPending, CreatedAt: now}, sch.ID, sch.Version, next)
		if err != nil {
			s.logger.Warn("start a maintenance run failed", "schedule", sch.SID, "err", err)
			continue
		}
		if !ok {
			continue
		}
		if sch.OnHub() {
			onHub = append(onHub, run{sch, r})
		} else {
			s.send(ctx, sch, r)
		}
	}
	var wg sync.WaitGroup
	for _, x := range onHub {
		wg.Go(func() {
			mctx, cancel := probe.Context(ctx)
			defer cancel()
			m, errMsg := s.measureOnHub(mctx, x.sch)
			s.finish(ctx, x.r, m, errMsg, s.now().UTC())
		})
	}
	wg.Wait()
}

// measureOnHub measures a check the hub runs itself.
func (s *Service) measureOnHub(ctx context.Context, sch Schedule) (protocol.MaintenanceMeasure, string) {
	fail := func(err error) (protocol.MaintenanceMeasure, string) {
		return protocol.MaintenanceMeasure{}, err.Error()
	}
	switch sch.Kind {
	case protocol.MaintenanceDisk:
		path := ""
		if sch.Disk != nil {
			path = sch.Disk.Path
		}
		d, err := probe.Disk(cmp.Or(path, s.hubDir))
		if err != nil {
			return fail(err)
		}
		return protocol.MaintenanceMeasure{Disk: &d}, ""
	case protocol.MaintenanceTLS:
		if sch.TLS == nil {
			return fail(errors.New("no address"))
		}
		t, err := probe.TLS(ctx, sch.TLS.Address, sch.TLS.ServerName)
		if err != nil {
			return fail(err)
		}
		return protocol.MaintenanceMeasure{TLS: &t}, ""
	case protocol.MaintenanceBackup:
		if sch.Backup == nil {
			return fail(errors.New("no dir or repo"))
		}
		if sch.Backup.Dir != "" {
			b, err := probe.Archives(sch.Backup.Dir)
			if err != nil && !errors.Is(err, probe.ErrNoArchive) {
				return fail(err)
			}
			return protocol.MaintenanceMeasure{Backup: &b}, ""
		}
		if s.mirrors == nil {
			return fail(errors.New("this hub keeps no mirrors"))
		}
		ms, err := s.mirrors.Mirror(ctx, sch.ProjectID, sch.Backup.Repo)
		if err != nil {
			return fail(err)
		}
		b := protocol.BackupMeasure{Repo: ms.Repo, Machine: ms.Machine, InSync: ms.InSync, MirrorError: ms.Error, At: ms.SyncedAt}
		if !ms.InSync {
			since := ms.RequestedAt
			if since.IsZero() {
				since = ms.SyncedAt
			}
			b.BehindSince = &since
		}
		return protocol.MaintenanceMeasure{Backup: &b}, ""
	case protocol.MaintenanceUpdates, protocol.MaintenanceDrift:
	}
	return fail(fmt.Errorf("a %s check runs on a machine, not the hub", sch.Kind))
}

// send sends a machine its check. A machine that is not linked gets it when it links (and
// caught up). A drift check whose runbook cannot be found ends at once in error.
func (s *Service) send(ctx context.Context, sch Schedule, r Result) {
	msg := protocol.MaintenanceCheck{RunID: r.ID, Kind: sch.Kind}
	switch sch.Kind {
	case protocol.MaintenanceDisk:
		msg.Disk = &protocol.DiskProbe{}
		if sch.Disk != nil {
			msg.Disk.Path = sch.Disk.Path
		}
	case protocol.MaintenanceTLS:
		if sch.TLS != nil {
			msg.TLS = &protocol.TLSProbe{Address: sch.TLS.Address, ServerName: sch.TLS.ServerName}
		}
	case protocol.MaintenanceDrift:
		if sch.Drift == nil || s.runbooks == nil {
			s.finish(ctx, r, protocol.MaintenanceMeasure{}, "no runbook to check", s.now().UTC())
			return
		}
		rb, err := s.runbooks.Applied(ctx, sch.ProjectID, sch.Drift.Repo, sch.Drift.Environment)
		if err != nil {
			s.finish(ctx, r, protocol.MaintenanceMeasure{}, "no runbook to check: "+err.Error(), s.now().UTC())
			return
		}
		msg.Drift = &protocol.DriftProbe{Repo: rb.Repo, SHA: rb.SHA, Digest: rb.Digest, Environment: rb.Environment, Steps: rb.Steps}
	case protocol.MaintenanceUpdates:
	case protocol.MaintenanceBackup:
		s.finish(ctx, r, protocol.MaintenanceMeasure{}, "a backup check runs on the hub", s.now().UTC())
		return
	}
	if s.fleet == nil {
		return
	}
	if err := s.fleet.Send(sch.MachineID, protocol.MsgMaintenanceCheck, msg); err != nil {
		s.logger.Debug("maintenance check waits for its machine", "schedule", sch.SID, "machine", sch.MachineID, "err", err)
	}
}

// onCurrent sends a machine that caught up the checks still outstanding on it (sent while
// it was away, or lost with a syred that restarted).
func (s *Service) onCurrent(ctx context.Context, link fleet.Link) {
	pending, err := s.store.Pending(ctx, "", link.Machine)
	if err != nil {
		return
	}
	for _, r := range pending {
		sch, err := s.store.GetSchedule(ctx, r.ScheduleID)
		if err != nil || sch.MachineID != link.Machine {
			continue
		}
		s.send(ctx, sch, r)
	}
}

// onResult records what a machine measured.
func (s *Service) onResult(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.MaintenanceResult](env)
	if err != nil || p.RunID == "" {
		s.logger.Warn("decode maintenance.result failed", "machine", from.Machine, "err", err)
		return
	}
	if _, err := s.Report(ctx, from.Machine, p); err != nil {
		s.logger.Warn("record a maintenance result failed", "machine", from.Machine, "run", p.RunID, "err", err)
	}
}

// Report records what machine measured for a run: the result is judged against its
// schedule and the schedule trips, stays tripped or recovers. A result for a run that is
// not outstanding on that machine changes nothing (ErrConflict).
func (s *Service) Report(ctx context.Context, machine string, p protocol.MaintenanceResult) (Result, error) {
	r, err := s.store.GetResult(ctx, p.RunID)
	if err != nil {
		return r, err
	}
	if r.State != RunPending || r.MachineID != machine {
		return r, fmt.Errorf("%w: run %s is not outstanding on %s", ErrConflict, p.RunID, machine)
	}
	now := s.now().UTC()
	at := p.ObservedAt.UTC()
	// A measurement taken while the hub slept counts from when it was taken; a clock far
	// off does not.
	if at.IsZero() || at.After(now.Add(time.Minute)) || at.Before(now.Add(-7*24*time.Hour)) {
		at = now
	}
	return s.finish(ctx, r, p.Measure, p.Error, at), nil
}

// finish judges a run's measurement and moves its schedule: it trips (warn or fail after
// a result that did not), escalates (warn to fail), counts a repeat, or recovers (ok
// after a trip). An error neither trips nor recovers.
func (s *Service) finish(ctx context.Context, r Result, m protocol.MaintenanceMeasure, errMsg string, at time.Time) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	var (
		judged   Result
		what     string
		evs      []Event
		finished bool // another finish recorded the result first
	)
	sch, _, err := MutateSchedule(ctx, s.store, r.ScheduleID, func(sch *Schedule) (bool, error) {
		judged, what, evs = r, s.What(ctx, *sch), nil
		v, sum := judge(*sch, m, errMsg, at)
		judged.State, judged.Verdict, judged.Summary, judged.Measure, judged.Error, judged.ObservedAt, judged.FinishedAt =
			RunDone, v, sum, m, textutil.EllipsizeBytes(errMsg, 1000), &at, &now
		sch.Verdict, sch.Summary, sch.LastRunAt, sch.UpdatedAt = v, sum, &at, now
		switch v {
		case VerdictWarn, VerdictFail:
			switch {
			case sch.TrippedAt == nil:
				sch.TrippedAt, sch.Level, sch.Count, sch.Trips = &at, v, 1, sch.Trips+1
				evs = append(evs, CheckTripped{ScheduleID: sch.ID, ScheduleSID: sch.SID, ProjectID: sch.ProjectID, Kind: sch.Kind, What: what,
					Verdict: v, Summary: sum, Trip: sch.Trips, At: at})
			case v == VerdictFail && sch.Level == VerdictWarn:
				sch.Level = VerdictFail
				sch.Count++
				evs = append(evs, CheckTripped{ScheduleID: sch.ID, ScheduleSID: sch.SID, ProjectID: sch.ProjectID, Kind: sch.Kind, What: what,
					Verdict: v, Summary: sum, Trip: sch.Trips, Escalated: true, At: at})
			default:
				sch.Count++ // a repeat: counted, and nothing else
			}
		case VerdictOK:
			if sch.TrippedAt != nil {
				evs = append(evs, CheckRecovered{ScheduleID: sch.ID, ScheduleSID: sch.SID, ProjectID: sch.ProjectID, Kind: sch.Kind, What: what,
					Summary: sum, IssueID: sch.IssueID, IssueRef: sch.IssueRef, TrippedAt: *sch.TrippedAt, At: at})
				sch.TrippedAt, sch.Level, sch.Count, sch.Decision = nil, "", 0, DecisionNone
			}
		case VerdictError:
		}
		return true, nil
	}, func(sch Schedule) error {
		ok, err := s.store.FinishRun(ctx, judged, sch, evs...)
		finished = err == nil && !ok
		return err
	})
	switch {
	case errors.Is(err, ErrNotFound):
		return r // deleted since: its results went with it
	case err != nil:
		s.logger.Warn("record a maintenance result failed", "run", r.ID, "err", err)
		return judged
	case finished:
		return judged
	}
	if len(evs) > 0 {
		s.kick()
	}
	s.logger.Info("maintenance check judged", "schedule", sch.SID, "what", what, "verdict", judged.Verdict, "summary", judged.Summary)
	s.broadcast(ctx, sch)
	return judged
}

// broadcast tells browsers about a schedule and returns its view.
func (s *Service) broadcast(ctx context.Context, sch Schedule) ScheduleView {
	v := s.View(ctx, sch, false)
	if s.updates != nil {
		s.updates.Broadcast(protocol.FleetKindMaintenance, map[string]any{"schedule": v})
	}
	return v
}

// machineName names a machine ("" is the hub).
func (s *Service) machineName(ctx context.Context, id string) string {
	if id == "" {
		return "the hub"
	}
	if s.fleet != nil {
		if m, ok := s.fleet.Machine(ctx, id); ok && m.Name != "" {
			return m.Name
		}
	}
	if s.machines != nil {
		if m, err := s.machines.Machine(ctx, id); err == nil && m.Name != "" {
			return m.Name
		}
	}
	return id
}

// What names a schedule's check and where it runs, for people: "disk / on vps",
// "certificate of example.com from the hub".
func (s *Service) What(ctx context.Context, sch Schedule) string {
	where := s.machineName(ctx, sch.MachineID)
	switch sch.Kind {
	case protocol.MaintenanceDisk:
		path := ""
		if sch.Disk != nil {
			path = sch.Disk.Path
		}
		if path == "" {
			if sch.OnHub() {
				path = "(data directory)"
			} else {
				path = "(root)"
			}
		}
		return "disk " + path + " on " + where
	case protocol.MaintenanceTLS:
		if sch.TLS != nil {
			return "certificate of " + sch.TLS.Address + " from " + where
		}
	case protocol.MaintenanceBackup:
		if sch.Backup != nil && sch.Backup.Repo != "" {
			return "mirror of " + sch.Backup.Repo
		}
		if sch.Backup != nil {
			return "backups in " + sch.Backup.Dir
		}
	case protocol.MaintenanceUpdates:
		return "security updates on " + where
	case protocol.MaintenanceDrift:
		if sch.Drift != nil {
			return "runbook " + sch.Drift.Repo + " (" + sch.Drift.Environment + ") on " + where
		}
	}
	return string(sch.Kind) + " on " + where
}
