package incident

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/incident/signature"
	"github.com/BryanSant/syre/internal/protocol"
)

// Deploys is what the domain needs of the deploy domain: the deploy domain's Service.
// Errors wrap deploy.ErrNotFound for what does not exist.
type Deploys interface {
	// FindProject finds a project by id, sid or name.
	FindProject(ctx context.Context, ref string) (deploy.Project, error)
	// Environment finds an environment by id, sid, or name within a project.
	Environment(ctx context.Context, projectRef, ref string) (deploy.Environment, error)
	// Release finds a release by id or sid.
	Release(ctx context.Context, ref string) (deploy.Release, error)
	// Deploys lists deploys, newest first.
	Deploys(ctx context.Context, f deploy.DeployFilter) ([]deploy.Deploy, error)
	// RollbackDeploy rolls back a deploy that succeeded and is what its environment
	// runs, with no approval (idempotent by key).
	RollbackDeploy(ctx context.Context, ref, requester, key string) (deploy.Deploy, error)
	// Redactor scrubs an environment's secret values from what a machine reported.
	Redactor(ctx context.Context, envID, releaseID string) func(string) string
}

// IssueStatus is where an issue is, as the domain needs to know it.
type IssueStatus string

const (
	// IssueActive: not finished (in the backlog, queued, running, in review, failed).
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

// Bug is a bug issue to file.
type Bug struct {
	ProjectID string
	// RepoID is bound to the issue ("" none known: the issue is filed unbound).
	RepoID     string
	Title      string
	Body       string
	Acceptance []string
	// Marker is a line of Body that only this incident's issue holds: filing again with
	// it returns the issue filed before (a response repeated after a restart).
	Marker string
}

// IssueFiler is what the domain needs of the hub's issue tracker (the composition root
// adapts the legacy core's issues). Errors wrap ErrNotFound for an issue that does not
// exist.
type IssueFiler interface {
	// File files a bug issue labelled Label, ready for Autopilot, with bug.RepoID bound;
	// an issue that already holds bug.Marker is returned instead.
	File(ctx context.Context, bug Bug) (Issue, error)
	// Issue returns an issue.
	Issue(ctx context.Context, id string) (Issue, error)
	// Comment adds a note to an issue (by Syre).
	Comment(ctx context.Context, issueID, body string) error
	// Reopen puts a finished issue back in the queue (ready: Autopilot takes it).
	Reopen(ctx context.Context, issueID, note string) error
	// Hold keeps Autopilot off an issue until a person releases the hold (a hold on the
	// issue, shown in Decisions with summary), and puts it back in the queue when it was
	// finished, so releasing the hold is all a person does to send it to Autopilot.
	Hold(ctx context.Context, issueID, summary string) error
	// OpenIncidentIssues counts a project's issues labelled Label that are not done or
	// canceled.
	OpenIncidentIssues(ctx context.Context, projectID string) (int, error)
}

// Updates tells browsers about the domain's records (a fleet.update of kind "incident").
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Config tunes the domain (hub.toml [incidents]).
type Config struct {
	// WatchWindow is how long after a deploy succeeded an incident that opens rolls it
	// back (0: DefaultWatchWindow; negative: never).
	WatchWindow time.Duration
	// ResolveAfter is how many of its check's intervals an incident's check must stay ok
	// before it resolves (0: DefaultResolveAfter).
	ResolveAfter int
	// MaxOpenIssues is how many open incident issues a project holds before incidents are
	// recorded without one (0: DefaultMaxOpenIssues).
	MaxOpenIssues int
}

// Defaults of Config.
const (
	DefaultWatchWindow   = 10 * time.Minute
	DefaultResolveAfter  = 3
	DefaultMaxOpenIssues = 5
)

func (c Config) withDefaults() Config {
	if c.WatchWindow == 0 {
		c.WatchWindow = DefaultWatchWindow
	}
	if c.ResolveAfter <= 0 {
		c.ResolveAfter = DefaultResolveAfter
	}
	if c.MaxOpenIssues <= 0 {
		c.MaxOpenIssues = DefaultMaxOpenIssues
	}
	return c
}

// Deps is what a Service is built from.
type Deps struct {
	Store   Store
	Deploys Deploys
	Issues  IssueFiler
	// Fleet receives check.state; nil in tests that call Report themselves.
	Fleet   fleet.Dispatcher
	Updates Updates
	// Events is kicked after a change put an event in the outbox.
	Events *events.Bus
	Config Config
	Logger *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// Service is the incident domain's contract: the REST handler (incidenthttp), the
// controller's inspect and pulse, and other domains call these methods only.
type Service struct {
	store   Store
	deploys Deploys
	issues  IssueFiler
	fleet   fleet.Dispatcher
	updates Updates
	bus     *events.Bus
	cfg     Config
	logger  *slog.Logger
	now     func() time.Time

	// mu serializes changes to incidents (reports from several machines, the response,
	// the sweep).
	mu sync.Mutex
}

// New builds the Service and, with d.Fleet, attaches it: it handles check.state.
func New(d Deps) *Service {
	s := &Service{store: d.Store, deploys: d.Deploys, issues: d.Issues, fleet: d.Fleet, updates: d.Updates, bus: d.Events,
		cfg: d.Config.withDefaults(), logger: cmp.Or(d.Logger, slog.Default()), now: d.Now}
	if s.now == nil {
		s.now = time.Now
	}
	if d.Fleet != nil {
		d.Fleet.Handle(protocol.MsgCheckState, s.onCheckState)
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

// onCheckState records a machine's check.state.
func (s *Service) onCheckState(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	rep, err := protocol.DecodePayload[protocol.CheckReport](env)
	if err != nil {
		s.logger.Warn("decode check.state failed", "machine", from.Machine, "err", err)
		return
	}
	if _, err := s.Report(ctx, from.Machine, rep); err != nil {
		s.logger.Warn("record a check's state failed", "machine", from.Machine, "service", rep.Service, "kind", rep.Kind, "err", err)
	}
}

// maxText bounds a report's detail and log tail as stored.
const maxText = protocol.CheckTailMax

// Report records a check's state as machine reported it and returns the incident it
// changed (the zero Incident for an ok report of a check that has none). A failing check
// opens an incident, counts as a repeat of the open one, or reopens a resolved one; an
// ok report counts toward resolving the open one.
func (s *Service) Report(ctx context.Context, machine string, rep protocol.CheckReport) (Incident, error) {
	if !rep.Kind.Valid() || !rep.State.Valid() {
		return Incident{}, fmt.Errorf("%w: check kind %q, state %q", ErrInvalid, rep.Kind, rep.State)
	}
	if rep.Kind == protocol.CheckAlert {
		return Incident{}, fmt.Errorf("%w: a machine does not report alerts (the hub's alert sources do)", ErrInvalid)
	}
	return s.report(ctx, machine, rep)
}

// report is Report for any kind: a machine's check or an alert source's alert.
func (s *Service) report(ctx context.Context, machine string, rep protocol.CheckReport) (Incident, error) {
	proj, err := s.deploys.FindProject(ctx, rep.Project)
	if err != nil {
		return Incident{}, fmt.Errorf("project %q: %w", rep.Project, err)
	}
	env, err := s.deploys.Environment(ctx, proj.ID, rep.Environment)
	if err != nil {
		return Incident{}, fmt.Errorf("environment %q of %s: %w", rep.Environment, proj.Name, err)
	}
	sig := ""
	switch rep.Kind {
	case protocol.CheckLog:
		if sig = signature.Normalize(rep.Signature); sig == "" {
			return Incident{}, fmt.Errorf("%w: a log check without a signature", ErrInvalid)
		}
	case protocol.CheckAlert:
		if sig = rep.Signature; sig == "" {
			return Incident{}, fmt.Errorf("%w: an alert without labels", ErrInvalid)
		}
	case protocol.CheckHealth, protocol.CheckUnit:
	}
	now := s.now().UTC()
	at := rep.ObservedAt.UTC()
	// A report observed while the hub slept counts from when it was observed; a clock far
	// off does not.
	if at.IsZero() || at.After(now.Add(time.Minute)) || at.Before(now.Add(-24*time.Hour)) {
		at = now
	}
	fp := Fingerprint(proj.ID, env.ID, rep.Service, rep.Kind, sig)

	s.mu.Lock()
	defer s.mu.Unlock()
	inc, err := s.store.ByFingerprint(ctx, fp)
	found := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Incident{}, err
	}
	machineState := MachineState{MachineID: machine, State: rep.State, At: at}
	if rep.State == protocol.CheckOK {
		if !found || inc.State != StateOpen {
			return Incident{}, nil
		}
		ms, err := s.store.Machines(ctx, inc.ID)
		if err != nil {
			return inc, err
		}
		green := true
		for _, m := range ms {
			if m.MachineID != machine && m.State == protocol.CheckFailing {
				green = false
			}
		}
		if green && inc.GreenSince == nil {
			inc.GreenSince = &at
		}
		inc.UpdatedAt = now
		if err := s.store.Update(ctx, inc, &machineState, nil); err != nil {
			return inc, err
		}
		s.broadcast(inc)
		return inc, nil
	}

	redact := s.deploys.Redactor(ctx, env.ID, rep.ReleaseID)
	detail, tail := clip(redact(rep.Detail), maxText), clip(redact(rep.LogTail), maxText)
	if !found {
		inc = Incident{Fingerprint: fp, ProjectID: proj.ID, EnvironmentID: env.ID, Environment: env.Name, Service: rep.Service,
			RepoID: s.repoOf(ctx, rep), Kind: rep.Kind, Signature: sig, State: StateOpen, Count: 1, Opens: 1, Detail: detail,
			LogTail: tail, IntervalMS: rep.IntervalMS, Flapping: rep.Flapping, ReleaseID: rep.ReleaseID, ReleaseSID: rep.ReleaseSID,
			MachineID: machine, FirstSeen: at, LastSeen: at, OpenedAt: at, UpdatedAt: now}
		inc, err = s.store.Create(ctx, inc, machineState, TimelineEntry{At: at, Kind: TimelineOpened, Note: openedNote(inc, rep)},
			func(i Incident) []Event { return []Event{openedEvent(i)} })
		if err != nil {
			return inc, err
		}
		s.kick()
		s.logger.Info("incident opened", "incident", inc.SID, "service", inc.Service, "env", inc.Environment, "kind", inc.Kind, "machine", machine)
		s.broadcast(inc)
		return inc, nil
	}
	inc.Count++
	inc.LastSeen, inc.UpdatedAt = at, now
	inc.Detail, inc.LogTail, inc.Flapping, inc.MachineID = detail, tail, rep.Flapping, machine
	inc.IntervalMS = cmp.Or(rep.IntervalMS, inc.IntervalMS)
	inc.GreenSince = nil
	if inc.RepoID == "" {
		inc.RepoID = s.repoOf(ctx, rep)
	}
	if inc.State == StateOpen {
		// A repeat: counted, and nothing else.
		if err := s.store.Update(ctx, inc, &machineState, nil); err != nil {
			return inc, err
		}
		s.broadcast(inc)
		return inc, nil
	}
	inc.State, inc.Opens, inc.OpenedAt, inc.ResolvedAt, inc.Decision = StateOpen, inc.Opens+1, at, nil, DecisionNone
	inc.ReleaseID, inc.ReleaseSID = rep.ReleaseID, rep.ReleaseSID
	inc.RolledBackID, inc.RolledBackSID, inc.RollbackID, inc.RollbackSID = "", "", "", ""
	if err := s.store.Update(ctx, inc, &machineState, []TimelineEntry{{At: at, Kind: TimelineReopened, Note: openedNote(inc, rep)}},
		openedEvent(inc)); err != nil {
		return inc, err
	}
	s.kick()
	s.logger.Info("incident reopened", "incident", inc.SID, "service", inc.Service, "env", inc.Environment, "kind", inc.Kind, "opens", inc.Opens)
	s.broadcast(inc)
	return inc, nil
}

func openedEvent(i Incident) IncidentOpened {
	return IncidentOpened{IncidentID: i.ID, IncidentSID: i.SID, ProjectID: i.ProjectID, EnvironmentID: i.EnvironmentID,
		Environment: i.Environment, Service: i.Service, Kind: i.Kind, Signature: i.Signature, Reopened: i.Opens > 1, Opens: i.Opens,
		MachineID: i.MachineID, ReleaseID: i.ReleaseID, ReleaseSID: i.ReleaseSID, At: i.OpenedAt}
}

// openedNote is what an opening's timeline entry says.
func openedNote(i Incident, rep protocol.CheckReport) string {
	note := i.Detail
	if rep.ReleaseSID != "" {
		note = strings.TrimSpace("on " + rep.ReleaseSID + ": " + note)
	}
	if rep.Flapping {
		note += " (flapping)"
	}
	return clip(note, 300)
}

// repoOf is the repo of the reported service's code, from the release it runs ("" when
// the release does not say).
func (s *Service) repoOf(ctx context.Context, rep protocol.CheckReport) string {
	rel, err := s.deploys.Release(ctx, cmp.Or(rep.ReleaseID, rep.ReleaseSID))
	if err != nil {
		return ""
	}
	for _, sv := range rel.Services {
		if sv.Name != rep.Service {
			continue
		}
		for _, r := range rel.Repos {
			if r.Repo == sv.Repo {
				return r.RepoID
			}
		}
	}
	return ""
}

// Sweep resolves every open incident whose check stayed ok on every machine for
// Config.ResolveAfter of its intervals by now.
func (s *Service) Sweep(ctx context.Context, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	open, err := s.store.List(ctx, Filter{States: []State{StateOpen}})
	if err != nil {
		s.logger.Warn("list open incidents failed", "err", err)
		return
	}
	for _, inc := range open {
		if inc.GreenSince == nil || now.Sub(*inc.GreenSince) < time.Duration(s.cfg.ResolveAfter)*inc.Interval() {
			continue
		}
		green := now.Sub(*inc.GreenSince).Round(time.Second)
		if err := s.resolve(ctx, inc, now, "", fmt.Sprintf("its check has been ok for %s (%d intervals)", green, s.cfg.ResolveAfter)); err != nil {
			s.logger.Warn("resolve an incident failed", "incident", inc.SID, "err", err)
		}
	}
}

// resolve resolves an open incident. Callers hold s.mu.
func (s *Service) resolve(ctx context.Context, inc Incident, now time.Time, by, note string) error {
	return s.resolveWith(ctx, inc, now, by, note, "")
}

// resolveWith is resolve; why (when not "") is the issue note's reason (the check did
// not turn green: its service went). Callers hold s.mu.
func (s *Service) resolveWith(ctx context.Context, inc Incident, now time.Time, by, note, why string) error {
	green := now
	if inc.GreenSince != nil {
		green = *inc.GreenSince
	}
	inc.State, inc.ResolvedAt, inc.UpdatedAt, inc.Decision = StateResolved, &now, now, DecisionNone
	if err := s.store.Update(ctx, inc, nil, []TimelineEntry{{At: now, Kind: TimelineResolved, Note: note}}, IncidentResolved{
		IncidentID: inc.ID, IncidentSID: inc.SID, ProjectID: inc.ProjectID, Environment: inc.Environment, Service: inc.Service,
		Kind: inc.Kind, IssueID: inc.IssueID, IssueRef: inc.IssueRef, ReleaseSID: inc.ReleaseSID, GreenSince: green, By: by, Note: why, At: now,
	}); err != nil {
		return err
	}
	s.kick()
	s.logger.Info("incident resolved", "incident", inc.SID, "service", inc.Service, "env", inc.Environment, "kind", inc.Kind, "by", cmp.Or(by, "syre"))
	s.broadcast(inc)
	return nil
}

// sweepEvery is how often Run looks for incidents to resolve.
const sweepEvery = 5 * time.Second

// Run sweeps for incidents to resolve until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep(ctx, s.now().UTC())
		}
	}
}

// --- queries and a person's actions -------------------------------------------------

// Get returns an incident by id or sid.
func (s *Service) Get(ctx context.Context, ref string) (Incident, error) {
	id, err := s.store.Resolve(ctx, strings.TrimSpace(ref))
	if err != nil {
		return Incident{}, err
	}
	return s.store.Get(ctx, id)
}

// List returns incidents, newest opened first.
func (s *Service) List(ctx context.Context, f Filter) ([]Incident, error) {
	return s.store.List(ctx, f)
}

// FindProject resolves the project a request names (id, sid or name).
func (s *Service) FindProject(ctx context.Context, ref string) (deploy.Project, error) {
	p, err := s.deploys.FindProject(ctx, strings.TrimSpace(ref))
	if errors.Is(err, deploy.ErrNotFound) {
		return p, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return p, err
}

// Environment resolves an environment by id or sid, or by name within a project.
func (s *Service) Environment(ctx context.Context, projectRef, ref string) (deploy.Environment, error) {
	e, err := s.deploys.Environment(ctx, strings.TrimSpace(projectRef), strings.TrimSpace(ref))
	if errors.Is(err, deploy.ErrNotFound) {
		return e, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return e, err
}

// Timeline returns an incident's latest timeline entries, oldest first.
func (s *Service) Timeline(ctx context.Context, id string, limit int) ([]TimelineEntry, error) {
	return s.store.Timeline(ctx, id, limit)
}

// Machines returns how each machine last reported an incident.
func (s *Service) Machines(ctx context.Context, id string) ([]MachineState, error) {
	return s.store.Machines(ctx, id)
}

// Fixes returns the merges that claim to fix an incident.
func (s *Service) Fixes(ctx context.Context, id string) ([]Fix, error) { return s.store.Fixes(ctx, id) }

// FileIssue files an incident's issue now, whatever the project's cap (a person's
// decision on an incident that waits for one), or returns the issue it has.
func (s *Service) FileIssue(ctx context.Context, ref string) (Incident, error) {
	inc, err := s.Get(ctx, ref)
	if err != nil {
		return inc, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if inc, err = s.store.Get(ctx, inc.ID); err != nil {
		return inc, err
	}
	if inc.IssueID != "" {
		return inc, nil
	}
	var entries []TimelineEntry
	if _, err := s.fileIssue(ctx, &inc, true, &entries); err != nil {
		return inc, err
	}
	inc.UpdatedAt = s.now().UTC()
	if err := s.store.Update(ctx, inc, nil, entries); err != nil {
		return inc, err
	}
	s.broadcast(inc)
	return inc, nil
}

// ResolveByPerson resolves an open incident a person says is over (its service was
// removed, or the check cannot recover by itself). Its issue gets a note.
func (s *Service) ResolveByPerson(ctx context.Context, ref, person string) (Incident, error) {
	person = strings.TrimSpace(person)
	if person == "" {
		return Incident{}, fmt.Errorf("%w: only a person resolves an incident by hand", ErrInvalid)
	}
	inc, err := s.Get(ctx, ref)
	if err != nil {
		return inc, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if inc, err = s.store.Get(ctx, inc.ID); err != nil {
		return inc, err
	}
	if inc.State != StateOpen {
		return inc, fmt.Errorf("%w: incident %s is %s", ErrConflict, inc.SID, inc.State)
	}
	if err := s.resolve(ctx, inc, s.now().UTC(), person, "resolved by "+person); err != nil {
		return inc, err
	}
	return s.store.Get(ctx, inc.ID)
}

// broadcast tells browsers about an incident.
func (s *Service) broadcast(inc Incident) {
	if s.updates != nil {
		s.updates.Broadcast(protocol.FleetKindIncident, inc)
	}
}

// clip cuts s to its last n bytes (a log tail's end), at a line or character start.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		return s[i+1:]
	}
	for i := 0; i < len(s) && i < 4; i++ {
		if s[i]&0xC0 != 0x80 {
			return s[i:]
		}
	}
	return s
}
