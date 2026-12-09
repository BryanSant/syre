package alert

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/ratelimit"
	"github.com/BryanSant/syre/internal/textutil"
)

// AlertSource is a configured alerting system a project's alerts are polled from.
type AlertSource struct {
	ID        string `json:"id"`
	SID       string `json:"sid"`
	ProjectID string `json:"project_id"`
	// EnvironmentID is the environment its alerts are in unless a route says ("" none:
	// every route names one).
	EnvironmentID string     `json:"environment_id,omitempty"`
	Name          string     `json:"name"`
	Kind          SourceKind `json:"kind"`
	URL           string     `json:"url"`
	// Username is Alertmanager's Basic user (not a secret); HasSecret says credentials
	// are stored (sealed, never shown).
	Username  string `json:"username,omitempty"`
	HasSecret bool   `json:"has_secret"`
	Sealed    string `json:"-"`
	// IntervalMS is how often it is polled; an incident it opens resolves after
	// resolve_after of these.
	IntervalMS int64   `json:"interval_ms"`
	Routes     []Route `json:"routes"`
	Enabled    bool    `json:"enabled"`
	// The latest poll: when, whether it worked (LastError), what fired (Firing mapped to
	// a service, Unmapped not), and while it fails, how many times in a row and until
	// when it is left alone.
	LastPollAt   *time.Time `json:"last_poll_at,omitzero"`
	LastOKAt     *time.Time `json:"last_ok_at,omitzero"`
	LastError    string     `json:"last_error,omitempty"`
	Firing       int        `json:"firing"`
	Unmapped     int        `json:"unmapped"`
	Failures     int        `json:"failures,omitzero"`
	BackoffUntil *time.Time `json:"backoff_until,omitzero"`
	CreatedBy    string     `json:"created_by,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// Interval is how often the source is polled.
func (s AlertSource) Interval() time.Duration { return time.Duration(s.IntervalMS) * time.Millisecond }

// Poll intervals.
const (
	DefaultInterval = time.Minute
	MinInterval     = 15 * time.Second
	MaxInterval     = time.Hour
	// maxBackoff bounds how long a failing source is left alone.
	maxBackoff = 30 * time.Minute
)

// Firing is an alert a source reported firing to the incident domain, kept until it
// stops (so a restarted hub reports neither twice).
type Firing struct {
	SourceID      string            `json:"source_id"`
	Key           string            `json:"key"`
	EnvironmentID string            `json:"environment_id"`
	Service       string            `json:"service"`
	Labels        map[string]string `json:"labels"`
	Detail        string            `json:"detail,omitempty"`
	// IncidentID is the incident it reported to.
	IncidentID string    `json:"incident_id,omitempty"`
	Since      time.Time `json:"since"`
	LastSeen   time.Time `json:"last_seen"`
}

// Filter selects sources, oldest first.
type Filter struct {
	ProjectID string
	// Enabled: only enabled sources.
	Enabled bool
}

// Store keeps the sources and what fires (alertsql). Errors wrap ErrNotFound for what
// does not exist.
type Store interface {
	// CreateSource inserts a source, minting its id and sid.
	CreateSource(ctx context.Context, s AlertSource) (AlertSource, error)
	GetSource(ctx context.Context, id string) (AlertSource, error)
	// ResolveSource returns the id of the source ref names (its id or sid).
	ResolveSource(ctx context.Context, ref string) (string, error)
	ListSources(ctx context.Context, f Filter) ([]AlertSource, error)
	UpdateSource(ctx context.Context, s AlertSource) error
	// DeleteSource deletes a source and what it had firing.
	DeleteSource(ctx context.Context, id string) error
	Firing(ctx context.Context, sourceID string) ([]Firing, error)
	PutFiring(ctx context.Context, f Firing) error
	DeleteFiring(ctx context.Context, sourceID, key string) error
}

// Incidents is the incident domain's path an alert takes: the incident domain's Service.
type Incidents interface {
	ReportAlert(ctx context.Context, a incident.AlertReport) (incident.Incident, error)
}

// Projects resolves a project and its environments (the composition root adapts the
// legacy core's projects and the deploy domain's environments). Errors wrap ErrNotFound.
type Projects interface {
	// FindProject returns a project's id and name by id, sid or name.
	FindProject(ctx context.Context, ref string) (id, name string, err error)
	// Environment returns the id and name of a project's environment by id, sid or name.
	Environment(ctx context.Context, projectID, ref string) (id, name string, err error)
}

// Sealer seals and opens a source's credentials, bound to its id (the hub's secret key).
type Sealer interface {
	Seal(sourceID, plaintext string) (string, error)
	Open(sourceID, sealed string) (string, error)
}

// Updates tells browsers about sources (a fleet.update of kind "alert_source").
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Deps is what a Service is built from.
type Deps struct {
	Store     Store
	Incidents Incidents
	Projects  Projects
	Sealer    Sealer
	Updates   Updates
	// HTTP polls the sources (nil: a client that keeps to their rate limits).
	HTTP   *http.Client
	Logger *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// Service is the alert domain's contract: its REST handler (alerthttp) and the
// composition root call these methods only.
type Service struct {
	store     Store
	incidents Incidents
	projects  Projects
	sealer    Sealer
	updates   Updates
	http      *http.Client
	logger    *slog.Logger
	now       func() time.Time
	kick      chan struct{}

	// mu serializes polls and changes of a source's firing alerts.
	mu sync.Mutex
}

// New builds the Service.
func New(d Deps) *Service {
	s := &Service{store: d.Store, incidents: d.Incidents, projects: d.Projects, sealer: d.Sealer, updates: d.Updates, http: d.HTTP,
		logger: cmp.Or(d.Logger, slog.Default()), now: d.Now, kick: make(chan struct{}, 1)}
	if s.http == nil {
		s.http = ratelimit.Client(30 * time.Second)
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// --- configuring sources ----------------------------------------------------------------

// SourceInput makes or changes a source; nil fields are left as they are (a new source's:
// defaults). Credentials left empty keep the stored ones.
type SourceInput struct {
	Project     string      `json:"project,omitempty"`
	Environment *string     `json:"environment,omitempty"`
	Name        *string     `json:"name,omitempty"`
	Kind        *SourceKind `json:"kind,omitempty"`
	URL         *string     `json:"url,omitempty"`
	// Interval is how often to poll ("60s", "2m").
	Interval *string  `json:"interval,omitempty"`
	Routes   *[]Route `json:"routes,omitempty"`
	Enabled  *bool    `json:"enabled,omitempty"`
	Username *string  `json:"username,omitempty"`
	// Secrets: Alertmanager's password or token, Grafana's token, Datadog's keys.
	Password string `json:"password,omitempty"`
	Token    string `json:"token,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
	AppKey   string `json:"app_key,omitempty"`
	// ClearCredentials forgets the stored credentials.
	ClearCredentials bool `json:"clear_credentials,omitzero"`
}

// CreateSource makes a project's source.
func (s *Service) CreateSource(ctx context.Context, in SourceInput, by string) (AlertSource, error) {
	pid, _, err := s.projects.FindProject(ctx, in.Project)
	if err != nil {
		return AlertSource{}, err
	}
	now := s.now().UTC()
	src := AlertSource{ProjectID: pid, Kind: KindAlertmanager, IntervalMS: DefaultInterval.Milliseconds(), Routes: DefaultRoutes, Enabled: true,
		CreatedBy: by, CreatedAt: now, UpdatedAt: now}
	if in.Kind == nil || in.URL == nil || in.Name == nil {
		return AlertSource{}, fmt.Errorf("%w: a source needs a name, a kind (%s) and a url", ErrInvalid, kindList())
	}
	creds, err := s.apply(ctx, &src, in, Credentials{})
	if err != nil {
		return AlertSource{}, err
	}
	// The id binds the sealed credentials: mint it, then seal.
	if src, err = s.store.CreateSource(ctx, src); err != nil {
		return AlertSource{}, err
	}
	if err := s.seal(&src, creds); err != nil {
		_ = s.store.DeleteSource(ctx, src.ID) //nolint:errcheck // the sealing error is the one to report
		return AlertSource{}, err
	}
	if err := s.store.UpdateSource(ctx, src); err != nil {
		return AlertSource{}, err
	}
	s.logger.Info("alert source added", "source", src.SID, "kind", src.Kind, "project", src.ProjectID)
	s.broadcast(src)
	s.Kick()
	return src, nil
}

// UpdateSource changes a source.
func (s *Service) UpdateSource(ctx context.Context, ref string, in SourceInput) (AlertSource, error) {
	src, err := s.Source(ctx, ref)
	if err != nil {
		return src, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	creds, err := s.credentials(src)
	if err != nil {
		return src, err
	}
	if in.ClearCredentials {
		creds = Credentials{}
	}
	wasEnabled := src.Enabled
	if creds, err = s.apply(ctx, &src, in, creds); err != nil {
		return src, err
	}
	if err := s.seal(&src, creds); err != nil {
		return src, err
	}
	src.UpdatedAt, src.Failures, src.BackoffUntil = s.now().UTC(), 0, nil
	if err := s.store.UpdateSource(ctx, src); err != nil {
		return src, err
	}
	if wasEnabled && !src.Enabled {
		s.stopAll(ctx, src, "the source was disabled")
	}
	s.broadcast(src)
	s.Kick()
	return src, nil
}

// DeleteSource deletes a source; what it had firing is reported ok (its incidents resolve
// by the usual rule).
func (s *Service) DeleteSource(ctx context.Context, ref string) error {
	src, err := s.Source(ctx, ref)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopAll(ctx, src, "the source was deleted")
	return s.store.DeleteSource(ctx, src.ID)
}

// apply validates in and applies it to src, returning the credentials to seal.
func (s *Service) apply(ctx context.Context, src *AlertSource, in SourceInput, creds Credentials) (Credentials, error) {
	if in.Name != nil {
		if src.Name = strings.TrimSpace(*in.Name); src.Name == "" || len(src.Name) > 100 {
			return creds, fmt.Errorf("%w: a source's name is 1 to 100 characters", ErrInvalid)
		}
	}
	if in.Kind != nil {
		if !in.Kind.Valid() {
			return creds, fmt.Errorf("%w: unknown kind %q (%s)", ErrInvalid, *in.Kind, kindList())
		}
		src.Kind = *in.Kind
	}
	if in.URL != nil {
		src.URL = strings.TrimRight(strings.TrimSpace(*in.URL), "/")
	}
	if in.Environment != nil {
		src.EnvironmentID = ""
		if ref := strings.TrimSpace(*in.Environment); ref != "" {
			id, _, err := s.projects.Environment(ctx, src.ProjectID, ref)
			if err != nil {
				return creds, err
			}
			src.EnvironmentID = id
		}
	}
	if in.Interval != nil {
		d, err := time.ParseDuration(strings.TrimSpace(*in.Interval))
		if err != nil || d < MinInterval || d > MaxInterval {
			return creds, fmt.Errorf("%w: interval %q is a duration from %s to %s", ErrInvalid, *in.Interval, MinInterval, MaxInterval)
		}
		src.IntervalMS = d.Milliseconds()
	}
	if in.Routes != nil {
		src.Routes = *in.Routes
		if len(src.Routes) == 0 {
			src.Routes = DefaultRoutes
		}
	}
	if in.Enabled != nil {
		src.Enabled = *in.Enabled
	}
	if in.Username != nil {
		creds.Username = strings.TrimSpace(*in.Username)
	}
	set := func(dst *string, v string) {
		if v = strings.TrimSpace(v); v != "" {
			*dst = v
		}
	}
	set(&creds.Password, in.Password)
	set(&creds.Token, in.Token)
	set(&creds.APIKey, in.APIKey)
	set(&creds.AppKey, in.AppKey)
	src.Username = creds.Username
	if len(src.Routes) > 20 {
		return creds, fmt.Errorf("%w: at most 20 routes", ErrInvalid)
	}
	for i := range src.Routes {
		r := &src.Routes[i]
		for j := range r.Match {
			if err := r.Match[j].compile(); err != nil {
				return creds, fmt.Errorf("%w: route %d: %w", ErrInvalid, i+1, err)
			}
		}
		if r.Environment != "" {
			if _, _, err := s.projects.Environment(ctx, src.ProjectID, r.Environment); err != nil {
				return creds, fmt.Errorf("route %d: %w", i+1, err)
			}
		} else if src.EnvironmentID == "" {
			return creds, fmt.Errorf("%w: route %d names no environment and the source has none", ErrInvalid, i+1)
		}
	}
	// The source must be one that can poll: its URL and credentials checked now.
	if _, err := NewSource(src.Kind, src.URL, creds, s.http); err != nil {
		return creds, err
	}
	return creds, nil
}

func kindList() string {
	out := make([]string, len(SourceKinds))
	for i, k := range SourceKinds {
		out[i] = string(k)
	}
	return strings.Join(out, ", ")
}

// seal stores creds sealed on src (none: nothing stored).
func (s *Service) seal(src *AlertSource, creds Credentials) error {
	src.Sealed, src.HasSecret = "", false
	if creds.Password == "" && creds.Token == "" && creds.APIKey == "" && creds.AppKey == "" {
		return nil
	}
	if s.sealer == nil {
		return errors.New("this hub has no secret key to keep an alert source's credentials")
	}
	raw, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	if src.Sealed, err = s.sealer.Seal(src.ID, string(raw)); err != nil {
		return fmt.Errorf("seal the source's credentials: %w", err)
	}
	src.HasSecret = true
	return nil
}

// credentials opens src's credentials.
func (s *Service) credentials(src AlertSource) (Credentials, error) {
	creds := Credentials{Username: src.Username}
	if src.Sealed == "" {
		return creds, nil
	}
	if s.sealer == nil {
		return creds, errors.New("this hub has no secret key to open the source's credentials")
	}
	plain, err := s.sealer.Open(src.ID, src.Sealed)
	if err != nil {
		return creds, fmt.Errorf("open the source's credentials: %w", err)
	}
	if err := json.Unmarshal([]byte(plain), &creds); err != nil {
		return creds, fmt.Errorf("read the source's credentials: %w", err)
	}
	return creds, nil
}

// Source returns a source by id or sid.
func (s *Service) Source(ctx context.Context, ref string) (AlertSource, error) {
	id, err := s.store.ResolveSource(ctx, strings.TrimSpace(ref))
	if err != nil {
		return AlertSource{}, err
	}
	return s.store.GetSource(ctx, id)
}

// Sources lists sources, oldest first.
func (s *Service) Sources(ctx context.Context, f Filter) ([]AlertSource, error) {
	return s.store.ListSources(ctx, f)
}

// FiringOf lists what a source has firing now (as last reported).
func (s *Service) FiringOf(ctx context.Context, sourceID string) ([]Firing, error) {
	return s.store.Firing(ctx, sourceID)
}

// FindProject resolves the project a request names.
func (s *Service) FindProject(ctx context.Context, ref string) (string, error) {
	id, _, err := s.projects.FindProject(ctx, ref)
	return id, err
}

// OnProjectDeleted forgets a deleted project's sources (its incidents went with it).
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	if ev.ProjectID == "" {
		return nil
	}
	srcs, err := s.store.ListSources(ctx, Filter{ProjectID: ev.ProjectID})
	if err != nil {
		return err
	}
	for _, src := range srcs {
		if err := s.store.DeleteSource(ctx, src.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *Service) broadcast(src AlertSource) {
	if s.updates != nil {
		s.updates.Broadcast(protocol.FleetKindAlertSource, src)
	}
}

// --- polling --------------------------------------------------------------------------------

// Kick asks the poll loop to look now.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// pollEvery is how often Run looks for sources due.
const pollEvery = 5 * time.Second

// Run polls every enabled source when it is due, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		s.PollDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kick:
		}
	}
}

// PollDue polls the enabled sources whose interval has passed and that are not backing
// off.
func (s *Service) PollDue(ctx context.Context) {
	srcs, err := s.store.ListSources(ctx, Filter{Enabled: true})
	if err != nil {
		s.logger.Warn("list alert sources failed", "err", err)
		return
	}
	now := s.now().UTC()
	for _, src := range srcs {
		if ctx.Err() != nil {
			return
		}
		if src.BackoffUntil != nil && now.Before(*src.BackoffUntil) {
			continue
		}
		if src.LastPollAt != nil && now.Sub(*src.LastPollAt) < src.Interval() {
			continue
		}
		if _, err := s.Poll(ctx, src.ID); err != nil {
			s.logger.Debug("poll an alert source failed", "source", src.SID, "err", err)
		}
	}
}

// pollTimeout bounds one poll.
const pollTimeout = 30 * time.Second

// Poll asks a source what fires now and reports what changed: an alert that started
// firing (mapped to a service by the routes) failing, one that stopped ok. An error
// changes nothing that fires: the source backs off (doubling from its interval to 30
// minutes, or until a rate limit ends) and is asked again.
func (s *Service) Poll(ctx context.Context, ref string) (AlertSource, error) {
	src, err := s.Source(ctx, ref)
	if err != nil {
		return src, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	src.LastPollAt = &now
	alerts, err := s.read(ctx, src)
	if err != nil {
		s.failed(ctx, &src, now, err)
		return src, err
	}
	routes := src.Routes
	for i := range routes {
		for j := range routes[i].Match {
			_ = routes[i].Match[j].compile() //nolint:errcheck // checked when the route was set
		}
	}
	type mapped struct {
		a        Alert
		env, svc string
	}
	cur := map[string]mapped{}
	unmapped := 0
	for _, a := range alerts {
		env, svc, ok := s.route(ctx, src, routes, a.Labels)
		if !ok {
			unmapped++
			continue
		}
		cur[a.Key] = mapped{a, env, svc}
	}
	prev, err := s.store.Firing(ctx, src.ID)
	if err != nil {
		return src, err
	}
	had := map[string]Firing{}
	for _, f := range prev {
		had[f.Key] = f
	}
	var errs []error
	// What stopped firing (or now maps elsewhere) is ok.
	for key, f := range had {
		if m, ok := cur[key]; ok && m.env == f.EnvironmentID && m.svc == f.Service && labelsKey(m.a.Labels) == labelsKey(f.Labels) {
			continue
		}
		if err := s.stop(ctx, src, f, now); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(had, key)
	}
	// What started firing is failing.
	for key, m := range cur {
		if _, ok := had[key]; ok {
			continue
		}
		since := m.a.Since
		if since.IsZero() || since.After(now) {
			since = now
		}
		inc, err := s.incidents.ReportAlert(ctx, incident.AlertReport{ProjectID: src.ProjectID, EnvironmentID: m.env, Service: m.svc,
			Source: src.SID, Labels: m.a.Labels, State: protocol.CheckFailing, Detail: m.a.Detail(src.Name), IntervalMS: src.IntervalMS,
			ObservedAt: now})
		if err != nil {
			errs = append(errs, fmt.Errorf("report %s: %w", m.a.Name, err))
			continue
		}
		if err := s.store.PutFiring(ctx, Firing{SourceID: src.ID, Key: key, EnvironmentID: m.env, Service: m.svc, Labels: m.a.Labels,
			Detail: m.a.Detail(src.Name), IncidentID: inc.ID, Since: since, LastSeen: now}); err != nil {
			errs = append(errs, err)
		}
	}
	src.LastOKAt, src.LastError, src.Failures, src.BackoffUntil = &now, "", 0, nil
	src.Firing, src.Unmapped = len(cur), unmapped
	if err := errors.Join(errs...); err != nil {
		src.LastError = textutil.EllipsizeBytes(err.Error(), 500)
	}
	if err := s.store.UpdateSource(ctx, src); err != nil {
		return src, err
	}
	s.broadcast(src)
	return src, errors.Join(errs...)
}

// read polls src's system.
func (s *Service) read(ctx context.Context, src AlertSource) ([]Alert, error) {
	creds, err := s.credentials(src)
	if err != nil {
		return nil, err
	}
	p, err := NewSource(src.Kind, src.URL, creds, s.http)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	return p.Firing(ctx)
}

// failed records a failed poll and backs the source off.
func (s *Service) failed(ctx context.Context, src *AlertSource, now time.Time, err error) {
	src.Failures++
	src.LastError = textutil.EllipsizeBytes(err.Error(), 500)
	until := now.Add(min(src.Interval()<<min(src.Failures-1, 10), maxBackoff))
	var limited *ratelimit.Error
	if errors.As(err, &limited) && limited.Until.After(until) {
		until = limited.Until
	}
	src.BackoffUntil = &until
	if uerr := s.store.UpdateSource(ctx, *src); uerr != nil {
		s.logger.Warn("record a failed poll failed", "source", src.SID, "err", uerr)
	}
	s.logger.Info("polling an alert source failed", "source", src.SID, "kind", src.Kind, "failures", src.Failures, "until", until, "err", err)
	s.broadcast(*src)
}

// route maps an alert's labels to an environment and a service by the first route whose
// matchers hold; ok false when none does or it names no service.
func (s *Service) route(ctx context.Context, src AlertSource, routes []Route, labels map[string]string) (string, string, bool) {
	for _, r := range routes {
		all := true
		for _, m := range r.Match {
			if !m.Matches(labels) {
				all = false
				break
			}
		}
		if !all {
			continue
		}
		env := src.EnvironmentID
		if r.Environment != "" {
			id, _, err := s.projects.Environment(ctx, src.ProjectID, r.Environment)
			if err != nil {
				return "", "", false
			}
			env = id
		}
		svc := strings.TrimSpace(r.Service)
		if svc == "" {
			svc = strings.TrimSpace(labels[cmp.Or(r.ServiceLabel, DefaultServiceLabel)])
		}
		return env, svc, env != "" && svc != ""
	}
	return "", "", false
}

// stop reports an alert that stopped firing ok and forgets it.
func (s *Service) stop(ctx context.Context, src AlertSource, f Firing, now time.Time) error {
	_, err := s.incidents.ReportAlert(ctx, incident.AlertReport{ProjectID: src.ProjectID, EnvironmentID: f.EnvironmentID, Service: f.Service,
		Source: src.SID, Labels: f.Labels, State: protocol.CheckOK, IntervalMS: src.IntervalMS, ObservedAt: now})
	if err != nil && !errors.Is(err, incident.ErrNotFound) && !errors.Is(err, incident.ErrInvalid) {
		return fmt.Errorf("report %s stopped: %w", f.Labels["alertname"], err)
	}
	return s.store.DeleteFiring(ctx, f.SourceID, f.Key)
}

// stopAll reports everything a source has firing ok (it was disabled or deleted).
func (s *Service) stopAll(ctx context.Context, src AlertSource, why string) {
	fs, err := s.store.Firing(ctx, src.ID)
	if err != nil {
		s.logger.Warn("list an alert source's firing alerts failed", "source", src.SID, "err", err)
		return
	}
	now := s.now().UTC()
	for _, f := range fs {
		if err := s.stop(ctx, src, f, now); err != nil {
			s.logger.Warn("report an alert stopped failed", "source", src.SID, "why", why, "err", err)
		}
	}
}
