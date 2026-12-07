package maintenance_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/maintenance/maintenancesql"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The maintenance domain against fakes of everything outside it (the legacy core's
// projects, machines and issues, the runbook domain, the fleet), over its own SQLite
// store, on a fake clock.

type sent struct {
	machine string
	check   protocol.MaintenanceCheck
}

type fakeFleet struct {
	mu       sync.Mutex
	handlers map[string]fleet.Handler
	watchers []fleet.Watcher
	offline  map[string]bool
	sent     []sent
}

func (f *fakeFleet) AddQueue(fleet.Queue) {}
func (f *fakeFleet) Kick()                {}
func (f *fakeFleet) Send(machine, msgType string, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offline[machine] {
		return fleet.ErrNoLink
	}
	if msgType == protocol.MsgMaintenanceCheck {
		f.sent = append(f.sent, sent{machine, payload.(protocol.MaintenanceCheck)})
	}
	return nil
}
func (f *fakeFleet) Reply(context.Context, fleet.Link, string, any) error { return nil }
func (f *fakeFleet) ReplyFrame(context.Context, fleet.Link, []byte) error { return nil }
func (f *fakeFleet) Handle(msgType string, h fleet.Handler)               { f.handlers[msgType] = h }
func (f *fakeFleet) HandleFrame(byte, fleet.FrameHandler)                 {}
func (f *fakeFleet) Watch(_ string, w fleet.Watcher)                      { f.watchers = append(f.watchers, w) }
func (f *fakeFleet) Machine(_ context.Context, id string) (fleet.Machine, bool) {
	return fleet.Machine{ID: id, Name: strings.TrimPrefix(id, "m-")}, true
}

func (f *fakeFleet) take() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

// link brings a machine online and tells the watchers it caught up.
func (f *fakeFleet) link(machine string) {
	f.mu.Lock()
	delete(f.offline, machine)
	f.mu.Unlock()
	for _, w := range f.watchers {
		if w.Current != nil {
			w.Current(context.Background(), fleet.Link{Machine: machine, Seq: 2})
		}
	}
}

type fakeProjects struct{}

func (fakeProjects) Project(_ context.Context, id string) (maintenance.Project, error) {
	if id != "proj-1" {
		return maintenance.Project{}, fmt.Errorf("%w: project %s", maintenance.ErrNotFound, id)
	}
	return maintenance.Project{ID: id, Name: "Factory"}, nil
}
func (p fakeProjects) FindProject(ctx context.Context, ref string) (maintenance.Project, error) {
	if ref == "Factory" {
		ref = "proj-1"
	}
	return p.Project(ctx, ref)
}

type fakeMachines struct{}

func (fakeMachines) Machine(_ context.Context, ref string) (maintenance.Machine, error) {
	switch strings.TrimPrefix(ref, "m-") {
	case "vps", "db":
		return maintenance.Machine{ID: "m-" + strings.TrimPrefix(ref, "m-"), Name: strings.TrimPrefix(ref, "m-"), OS: "linux"}, nil
	case "desk":
		return maintenance.Machine{ID: "m-desk", Name: "desk", OS: "windows"}, nil
	}
	return maintenance.Machine{}, fmt.Errorf("%w: machine %s", maintenance.ErrNotFound, ref)
}

type fakeIssue struct {
	issue    maintenance.Issue
	chore    maintenance.Chore
	comments []string
}

type fakeIssues struct {
	mu     sync.Mutex
	issues []*fakeIssue
}

func (f *fakeIssues) File(_ context.Context, c maintenance.Chore) (maintenance.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, i := range f.issues {
		if strings.Contains(i.chore.Body, c.Marker) {
			return i.issue, nil
		}
	}
	i := &fakeIssue{issue: maintenance.Issue{ID: fmt.Sprintf("iss-%d", len(f.issues)+1), Ref: fmt.Sprintf("I%d", len(f.issues)+1),
		Status: maintenance.IssueActive}, chore: c}
	f.issues = append(f.issues, i)
	return i.issue, nil
}
func (f *fakeIssues) get(id string) *fakeIssue {
	for _, i := range f.issues {
		if i.issue.ID == id {
			return i
		}
	}
	return nil
}
func (f *fakeIssues) Issue(_ context.Context, id string) (maintenance.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := f.get(id); i != nil {
		return i.issue, nil
	}
	return maintenance.Issue{}, fmt.Errorf("%w: issue %s", maintenance.ErrNotFound, id)
}
func (f *fakeIssues) Comment(_ context.Context, id, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := f.get(id); i != nil {
		i.comments = append(i.comments, body)
		return nil
	}
	return fmt.Errorf("%w: issue %s", maintenance.ErrNotFound, id)
}
func (f *fakeIssues) OpenIssues(context.Context, string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, i := range f.issues {
		if i.issue.Status == maintenance.IssueActive {
			n++
		}
	}
	return n, nil
}
func (f *fakeIssues) finish(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.get(id).issue.Status = maintenance.IssueDone
}

type fakeRunbooks map[string]maintenance.Runbook

func (r fakeRunbooks) Applied(_ context.Context, _, repo, env string) (maintenance.Runbook, error) {
	if rb, ok := r[env+"/"+repo]; ok {
		return rb, nil
	}
	return maintenance.Runbook{}, fmt.Errorf("%w: %s's runbook was never applied with success in %s", maintenance.ErrNotFound, repo, env)
}

// clock is the fake clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

var t0 = time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

type world struct {
	db        *sqlite.SQLiteStore
	ob        *eventsql.Outbox
	bus       *events.Bus
	svc       *maintenance.Service
	fleet     *fakeFleet
	issues    *fakeIssues
	clock     *clock
	cfg       maintenance.Config
	mu        sync.Mutex
	responded []maintenance.CheckResponded
}

func newWorld(t *testing.T, cfg maintenance.Config) *world {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	w := &world{db: db, ob: ob, bus: events.New(ob, nil), issues: &fakeIssues{}, clock: &clock{t: t0}, cfg: cfg,
		fleet: &fakeFleet{handlers: map[string]fleet.Handler{}, offline: map[string]bool{}}}
	w.svc = w.service()
	events.On(w.bus, "maintenance.respond-tripped", w.svc.OnTripped)
	events.On(w.bus, "maintenance.note-recovered", w.svc.OnRecovered)
	events.On(w.bus, "test.responded", func(_ context.Context, _ events.Meta, ev maintenance.CheckResponded) error {
		w.mu.Lock()
		w.responded = append(w.responded, ev)
		w.mu.Unlock()
		return nil
	})
	return w
}

// service builds a Service over the world's database: a second one is the hub after a
// restart.
func (w *world) service() *maintenance.Service {
	return maintenance.New(maintenance.Deps{Store: maintenancesql.New(w.db.DB(), w.ob), Projects: fakeProjects{}, Machines: fakeMachines{},
		Issues: w.issues, Runbooks: fakeRunbooks{"production/infra": {Repo: "infra", SHA: "abc123", Digest: "sha256:d", Environment: "production",
			Steps: []protocol.RunbookStep{{Kind: protocol.RunbookStepScript, Name: "caddy", Check: "true"}, {Kind: protocol.RunbookStepScript, Name: "ufw", Check: "ufw status", Privileged: true}}}},
		Fleet: w.fleet, Events: w.bus, Config: w.cfg, Now: w.clock.now})
}

func (w *world) flush(t *testing.T) {
	t.Helper()
	for range 3 {
		if err := w.bus.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func (w *world) create(t *testing.T, r maintenance.Request) maintenance.ScheduleView {
	t.Helper()
	r.Project = "Factory"
	v, err := w.svc.Create(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// tickAt ticks at t and returns the checks sent.
func (w *world) tickAt(at time.Time) []sent {
	w.clock.set(at)
	w.svc.Tick(context.Background(), at)
	return w.fleet.take()
}

// answer reports a machine's measurement of a check.
func (w *world) answer(t *testing.T, s sent, m protocol.MaintenanceMeasure, errMsg string) maintenance.Result {
	t.Helper()
	r, err := w.svc.Report(context.Background(), s.machine, protocol.MaintenanceResult{RunID: s.check.RunID, Kind: s.check.Kind, Measure: m,
		Error: errMsg, ObservedAt: w.clock.now()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (w *world) schedule(t *testing.T, ref string) maintenance.Schedule {
	t.Helper()
	s, err := w.svc.Get(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func updates(n int) protocol.MaintenanceMeasure {
	return protocol.MaintenanceMeasure{Updates: &protocol.UpdatesMeasure{Security: n, Total: n + 5, Source: "apt-check"}}
}

// TestTicksRunOnceAfterAGapAndSurviveARestart: a schedule runs at its first tick, not
// again before its interval, once (not once per missed tick) after the hub slept through
// five intervals, keeping its phase, and a restarted hub neither repeats nor loses a run.
func TestTicksRunOnceAfterAGapAndSurviveARestart(t *testing.T) {
	w := newWorld(t, maintenance.Config{})
	v := w.create(t, maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "vps", Interval: "1h"})
	if v.Interval != "1h" || v.MachineID != "m-vps" || v.Machine != "vps" || !v.NextDue.Equal(t0) || v.What != "security updates on vps" {
		t.Fatalf("created = %+v", v)
	}
	s := w.tickAt(t0)
	if len(s) != 1 || s[0].machine != "m-vps" || s[0].check.Kind != protocol.MaintenanceUpdates {
		t.Fatalf("first tick sent %+v", s)
	}
	w.answer(t, s[0], updates(0), "")
	if got := w.tickAt(t0.Add(30 * time.Minute)); len(got) != 0 {
		t.Fatalf("ran before its interval: %+v", got)
	}
	// The hub slept from +30m to +5h30m: one run, and the next is on the hour's phase.
	s = w.tickAt(t0.Add(5*time.Hour + 30*time.Minute))
	if len(s) != 1 {
		t.Fatalf("after the gap: %d runs, want 1", len(s))
	}
	if next := w.schedule(t, v.SID).NextDue; !next.Equal(t0.Add(6 * time.Hour)) {
		t.Fatalf("next due %s, want +6h", next.Sub(t0))
	}
	w.answer(t, s[0], updates(0), "")
	if got := w.tickAt(t0.Add(5*time.Hour + 45*time.Minute)); len(got) != 0 {
		t.Fatalf("ran twice in one interval: %+v", got)
	}
	// A restart: the next run is where the database says.
	w.svc = w.service()
	if got := w.tickAt(t0.Add(5*time.Hour + 50*time.Minute)); len(got) != 0 {
		t.Fatalf("a restarted hub ran early: %+v", got)
	}
	s = w.tickAt(t0.Add(6 * time.Hour))
	if len(s) != 1 {
		t.Fatalf("a restarted hub at the due time: %d runs, want 1", len(s))
	}
	w.answer(t, s[0], updates(0), "")
	// Two hubs (or a tick racing a restart) on one database run it once.
	other := w.service()
	at := t0.Add(7 * time.Hour)
	w.clock.set(at)
	var wg sync.WaitGroup
	for _, svc := range []*maintenance.Service{w.svc, other} {
		wg.Go(func() { svc.Tick(context.Background(), at) })
	}
	wg.Wait()
	if got := w.fleet.take(); len(got) != 1 {
		t.Fatalf("two ticks at once sent %d, want 1", len(got))
	}
	rs, _ := w.svc.Results(context.Background(), v.SID, 50)
	if len(rs) != 4 || rs[0].State != maintenance.RunPending || rs[1].Verdict != maintenance.VerdictOK {
		t.Fatalf("results = %+v", rs)
	}
	// Disabled: no run.
	off := false
	if _, err := w.svc.Update(context.Background(), v.SID, maintenance.Change{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if got := w.tickAt(t0.Add(30 * time.Hour)); len(got) != 0 {
		t.Fatalf("a disabled schedule ran: %+v", got)
	}
}

// TestAnOfflineMachineIsAskedOnceWhenItLinks: a check of a machine that is away waits;
// due again meanwhile it is not asked twice; it is sent when the machine catches up.
func TestAnOfflineMachineIsAskedOnceWhenItLinks(t *testing.T) {
	w := newWorld(t, maintenance.Config{})
	w.fleet.offline["m-vps"] = true
	v := w.create(t, maintenance.Request{Kind: protocol.MaintenanceDisk, Machine: "vps", Interval: "1h", Params: maintenance.Params{Disk: &maintenance.DiskParams{Path: "/srv"}}})
	w.tickAt(t0)
	w.tickAt(t0.Add(3 * time.Hour))
	rs, _ := w.svc.Results(context.Background(), v.SID, 10)
	if len(rs) != 1 || rs[0].State != maintenance.RunPending {
		t.Fatalf("while away: %+v", rs)
	}
	w.fleet.link("m-vps")
	s := w.fleet.take()
	if len(s) != 1 || s[0].check.RunID != rs[0].ID || s[0].check.Disk == nil || s[0].check.Disk.Path != "/srv" {
		t.Fatalf("on linking: %+v", s)
	}
	r := w.answer(t, s[0], protocol.MaintenanceMeasure{Disk: &protocol.DiskMeasure{Path: "/srv", TotalBytes: 100 << 30, FreeBytes: 50 << 30}}, "")
	if r.Verdict != maintenance.VerdictOK || !strings.Contains(r.Summary, "/srv 50.0% used") {
		t.Fatalf("result = %+v", r)
	}
	// A late repeat of the answer, or one from another machine, changes nothing.
	if _, err := w.svc.Report(context.Background(), "m-vps", protocol.MaintenanceResult{RunID: rs[0].ID}); !errors.Is(err, maintenance.ErrConflict) {
		t.Fatalf("a repeated answer: %v", err)
	}
	// Moved to another machine while a run was outstanding: that run ends in error and
	// the new machine is asked afresh.
	w.fleet.offline["m-vps"] = true
	w.tickAt(t0.Add(4 * time.Hour))
	db := "db"
	if _, err := w.svc.Update(context.Background(), v.SID, maintenance.Change{Machine: &db}); err != nil {
		t.Fatal(err)
	}
	s = w.tickAt(t0.Add(5 * time.Hour))
	rs, _ = w.svc.Results(context.Background(), v.SID, 10)
	if len(s) != 1 || s[0].machine != "m-db" || len(rs) != 3 || rs[0].MachineID != "m-db" || rs[1].Verdict != maintenance.VerdictError ||
		!strings.Contains(rs[1].Summary, "moved to db before vps answered") {
		t.Fatalf("moved: sent %+v, results %+v", s, rs)
	}
	if _, err := w.svc.Report(context.Background(), "m-vps", protocol.MaintenanceResult{RunID: rs[1].ID}); !errors.Is(err, maintenance.ErrConflict) {
		t.Fatalf("the old machine's late answer: %v", err)
	}
}

// TestHubRunsItsOwnChecks: a backup check reads the hub's archives itself.
func TestHubRunsItsOwnChecks(t *testing.T) {
	w := newWorld(t, maintenance.Config{})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "syre-backup-20261204T030000Z.tar.gz"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := w.create(t, maintenance.Request{Kind: protocol.MaintenanceBackup, Params: maintenance.Params{Backup: &maintenance.BackupParams{Dir: dir}}})
	if v.MachineID != "" || v.Backup.WarnHours != 26 || v.Backup.FailHours != 50 {
		t.Fatalf("created = %+v", v)
	}
	w.tickAt(t0) // 54 hours after the archive
	s := w.schedule(t, v.SID)
	if s.Verdict != maintenance.VerdictFail || s.TrippedAt == nil || !strings.Contains(s.Summary, "is 54h old (1 archives)") {
		t.Fatalf("after the tick: %+v", s)
	}
	w.flush(t)
	if len(w.issues.issues) != 1 || !strings.Contains(w.issues.issues[0].chore.Title, "backups in") || !w.issues.issues[0].chore.Urgent {
		t.Fatalf("issues = %+v", w.issues.issues)
	}
	// An empty directory fails too; a missing one is an error (it trips nothing).
	if _, err := w.svc.Update(context.Background(), v.SID, maintenance.Change{Params: &maintenance.Params{Backup: &maintenance.BackupParams{Dir: filepath.Join(dir, "gone")}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.RunNow(context.Background(), v.SID); err != nil {
		t.Fatal(err)
	}
	w.tickAt(t0.Add(time.Minute))
	if s := w.schedule(t, v.SID); s.Verdict != maintenance.VerdictError || s.TrippedAt == nil || s.Count != 1 {
		t.Fatalf("an error neither recovers nor counts: %+v", s)
	}
}

// TestOneIssuePerTripNotedOnRecovery: a check that trips files one issue; repeats bump
// its count and nothing else; warn to fail notes it; recovery notes it and never closes
// it; a trip while it is open notes it; a trip after a person finished it files a new one.
func TestOneIssuePerTripNotedOnRecovery(t *testing.T) {
	w := newWorld(t, maintenance.Config{})
	v := w.create(t, maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "vps", Interval: "1h"})
	step := 0
	run := func(m protocol.MaintenanceMeasure) maintenance.Schedule {
		t.Helper()
		s := w.tickAt(t0.Add(time.Duration(step) * time.Hour))
		step++
		if len(s) != 1 {
			t.Fatalf("tick %d sent %d", step, len(s))
		}
		w.answer(t, s[0], m, "")
		w.flush(t)
		return w.schedule(t, v.SID)
	}
	s := run(updates(2))
	if s.Verdict != maintenance.VerdictWarn || s.Level != maintenance.VerdictWarn || s.Count != 1 || s.Trips != 1 || s.IssueRef != "I1" {
		t.Fatalf("tripped: %+v", s)
	}
	iss := w.issues.issues[0]
	if iss.chore.Urgent || !strings.Contains(iss.chore.Title, "Maintenance: security updates on vps warns") ||
		!strings.Contains(iss.chore.Body, "2 security updates pending (7 in all), by apt-check; warn at 1, fail at 20") ||
		!strings.Contains(iss.chore.Body, "## Recent results") || !strings.Contains(iss.chore.Body, v.SID+" (trip 1)") {
		t.Fatalf("issue = %+v", iss.chore)
	}
	s = run(updates(3))
	if s.Count != 2 || len(w.issues.issues) != 1 || len(iss.comments) != 0 {
		t.Fatalf("a repeat: %+v, issues %d, comments %v", s, len(w.issues.issues), iss.comments)
	}
	s = run(updates(25))
	if s.Level != maintenance.VerdictFail || s.Count != 3 || len(w.issues.issues) != 1 || len(iss.comments) != 1 ||
		!strings.Contains(iss.comments[0], "now fails: 25 security updates") {
		t.Fatalf("warn to fail: %+v, comments %v", s, iss.comments)
	}
	s = run(updates(0))
	if s.TrippedAt != nil || s.Count != 0 || s.IssueRef != "I1" || len(iss.comments) != 2 || !strings.Contains(iss.comments[1], "recovered") ||
		!strings.Contains(iss.comments[1], "does not close this issue") || iss.issue.Status != maintenance.IssueActive {
		t.Fatalf("recovered: %+v, comments %v", s, iss.comments)
	}
	// Tripped again while its issue is open: a note, no second issue.
	s = run(updates(1))
	if s.Trips != 2 || len(w.issues.issues) != 1 || len(iss.comments) != 3 || !strings.Contains(iss.comments[2], "tripped again") {
		t.Fatalf("second trip: %+v, comments %v", s, iss.comments)
	}
	// A person closed it; it recovers and trips again: a new issue.
	w.issues.finish(iss.issue.ID)
	run(updates(0))
	s = run(updates(4))
	if s.Trips != 3 || len(w.issues.issues) != 2 || s.IssueRef != "I2" {
		t.Fatalf("after the issue was done: %+v, issues %d", s, len(w.issues.issues))
	}
	// Redelivering a trip's event files nothing twice.
	if err := w.svc.OnTripped(context.Background(), events.Meta{}, maintenance.CheckTripped{ScheduleID: s.ID, Trip: 3}); err != nil {
		t.Fatal(err)
	}
	if len(w.issues.issues) != 2 {
		t.Fatalf("a redelivered trip filed again: %d", len(w.issues.issues))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var outcomes []maintenance.IssueOutcome
	for _, r := range w.responded {
		outcomes = append(outcomes, r.Issue)
	}
	if fmt.Sprint(outcomes) != "[filed noted noted filed]" {
		t.Fatalf("responses = %v", outcomes)
	}
}

// TestTheCapAndAPersonsFiling: a project at its cap of open maintenance issues records a
// trip without one; a person files it.
func TestTheCapAndAPersonsFiling(t *testing.T) {
	w := newWorld(t, maintenance.Config{MaxOpenIssues: 1})
	a := w.create(t, maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "vps"})
	b := w.create(t, maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "db"})
	for _, s := range w.tickAt(t0) {
		w.answer(t, s, updates(30), "")
	}
	w.flush(t)
	sa, sb := w.schedule(t, a.SID), w.schedule(t, b.SID)
	if sa.IssueRef != "I1" || sb.IssueRef != "" || sb.Decision != maintenance.DecisionCapped || len(w.issues.issues) != 1 {
		t.Fatalf("capped: %+v / %+v", sa, sb)
	}
	got, err := w.svc.FileIssue(context.Background(), b.SID)
	if err != nil || got.IssueRef != "I2" || got.Decision != maintenance.DecisionNone {
		t.Fatalf("a person files it: %+v %v", got, err)
	}
	if _, err := w.svc.FileIssue(context.Background(), b.SID); err != nil || len(w.issues.issues) != 2 {
		t.Fatalf("filing twice: %v, %d issues", err, len(w.issues.issues))
	}
}

// TestDriftChecksTheRunbookLastApplied: a drift check sends the checks of the runbook
// last applied to the environment; one without such a runbook ends in error at once.
func TestDriftChecksTheRunbookLastApplied(t *testing.T) {
	w := newWorld(t, maintenance.Config{})
	w.create(t, maintenance.Request{Kind: protocol.MaintenanceDrift, Machine: "vps",
		Params: maintenance.Params{Drift: &maintenance.DriftParams{Repo: "infra", Environment: "production"}}})
	s := w.tickAt(t0)
	if len(s) != 1 || s[0].check.Drift == nil || s[0].check.Drift.SHA != "abc123" || len(s[0].check.Drift.Steps) != 2 {
		t.Fatalf("sent %+v", s)
	}
	steps := []protocol.RunbookStepReport{{Name: "caddy", Outcome: protocol.RunbookStepSatisfied}, {Name: "ufw", Outcome: protocol.RunbookStepFailed}}
	r := w.answer(t, s[0], protocol.MaintenanceMeasure{Drift: &protocol.DriftMeasure{Repo: "infra", SHA: "abc123", Environment: "production", Steps: steps}}, "")
	if r.Verdict != maintenance.VerdictFail || !strings.Contains(r.Summary, "no longer hold: ufw") {
		t.Fatalf("drift = %+v", r)
	}
	none := w.create(t, maintenance.Request{Kind: protocol.MaintenanceDrift, Machine: "db",
		Params: maintenance.Params{Drift: &maintenance.DriftParams{Repo: "infra", Environment: "staging"}}})
	if got := w.tickAt(t0.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("sent a drift check with no runbook: %+v", got)
	}
	if sch := w.schedule(t, none.SID); sch.Verdict != maintenance.VerdictError || !strings.Contains(sch.Summary, "never applied") {
		t.Fatalf("no runbook = %+v", sch)
	}
}

func TestCreateRefuses(t *testing.T) {
	w := newWorld(t, maintenance.Config{})
	w.create(t, maintenance.Request{Kind: protocol.MaintenanceDisk, Machine: "vps"})
	for _, c := range []struct {
		r    maintenance.Request
		want error
		msg  string
	}{
		{maintenance.Request{Kind: protocol.MaintenanceDisk, Machine: "m-vps"}, maintenance.ErrConflict, "already"},
		{maintenance.Request{Kind: protocol.MaintenanceUpdates}, maintenance.ErrInvalid, "runs on a machine"},
		{maintenance.Request{Kind: protocol.MaintenanceUpdates, Machine: "desk"}, maintenance.ErrInvalid, "Linux machine"},
		{maintenance.Request{Kind: protocol.MaintenanceBackup, Machine: "vps", Params: maintenance.Params{Backup: &maintenance.BackupParams{Repo: "api"}}},
			maintenance.ErrInvalid, "runs on the hub"},
		{maintenance.Request{Kind: protocol.MaintenanceDisk, Machine: "nowhere"}, maintenance.ErrNotFound, "nowhere"},
		{maintenance.Request{Kind: protocol.MaintenanceDisk, Machine: "db", Interval: "10s"}, maintenance.ErrInvalid, "between"},
		{maintenance.Request{Kind: "ping"}, maintenance.ErrInvalid, "unknown kind"},
	} {
		c.r.Project = "Factory"
		if _, err := w.svc.Create(context.Background(), c.r); !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%+v: %v, want %v %q", c.r, err, c.want, c.msg)
		}
	}
	if _, err := w.svc.Create(context.Background(), maintenance.Request{Project: "Elsewhere", Kind: protocol.MaintenanceDisk}); !errors.Is(err, maintenance.ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
}
