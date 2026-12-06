package incident_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/incident/incidentsql"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The incident domain against fakes of the deploy domain and the issue tracker, over
// its own SQLite store: no hub runs.

const secretValue = "s3cret-db-pw-9f2e"

type rollbackCall struct{ ref, requester, key string }

// fakeDeploys is the deploy domain as incidents need it.
type fakeDeploys struct {
	mu        sync.Mutex
	releases  map[string]deploy.Release
	deploys   []deploy.Deploy // the environment's, newest first
	rollbacks []rollbackCall
	refuse    error
}

func (f *fakeDeploys) FindProject(_ context.Context, ref string) (deploy.Project, error) {
	if ref == "proj-1" || ref == "shop" {
		return deploy.Project{ID: "proj-1", Name: "shop"}, nil
	}
	return deploy.Project{}, fmt.Errorf("%w: project %s", deploy.ErrNotFound, ref)
}

func (f *fakeDeploys) Environment(_ context.Context, project, ref string) (deploy.Environment, error) {
	if (project == "proj-1" || project == "shop") && (ref == "staging" || ref == "env-stg") || ref == "env-stg" {
		return deploy.Environment{ID: "env-stg", Name: "staging", ProjectID: "proj-1", Kind: deploy.KindStaging}, nil
	}
	return deploy.Environment{}, fmt.Errorf("%w: environment %s", deploy.ErrNotFound, ref)
}

func (f *fakeDeploys) Release(_ context.Context, ref string) (deploy.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.releases {
		if r.ID == ref || r.SID == ref {
			return r, nil
		}
	}
	return deploy.Release{}, fmt.Errorf("%w: release %s", deploy.ErrNotFound, ref)
}

func (f *fakeDeploys) Deploys(_ context.Context, flt deploy.DeployFilter) ([]deploy.Deploy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.deploys)
	if flt.Limit > 0 && len(out) > flt.Limit {
		out = out[:flt.Limit]
	}
	return out, nil
}

func (f *fakeDeploys) RollbackDeploy(_ context.Context, ref, requester, key string) (deploy.Deploy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse != nil {
		return deploy.Deploy{}, f.refuse
	}
	for _, c := range f.rollbacks {
		if c.key == key {
			return deploy.Deploy{ID: "rb-" + c.ref, SID: "dprb" + c.ref}, nil
		}
	}
	f.rollbacks = append(f.rollbacks, rollbackCall{ref, requester, key})
	return deploy.Deploy{ID: "rb-" + ref, SID: "dprb" + ref}, nil
}

func (f *fakeDeploys) Redactor(context.Context, string, string) func(string) string {
	return func(s string) string { return strings.ReplaceAll(s, secretValue, deploy.Redacted) }
}

func (f *fakeDeploys) calls() []rollbackCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.rollbacks)
}

// fakeIssues is the issue tracker as incidents need it.
type fakeIssues struct {
	mu       sync.Mutex
	issues   map[string]*incident.Issue
	bugs     []incident.Bug
	comments map[string][]string
	holds    map[string]string
	reopened []string
	// others is how many open incident issues the project has besides the ones filed here.
	others int
}

func newFakeIssues() *fakeIssues {
	return &fakeIssues{issues: map[string]*incident.Issue{}, comments: map[string][]string{}, holds: map[string]string{}}
}

func (f *fakeIssues) File(_ context.Context, bug incident.Bug) (incident.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, b := range f.bugs {
		if b.Marker == bug.Marker {
			return *f.issues[fmt.Sprintf("iss-%d", i+1)], nil
		}
	}
	f.bugs = append(f.bugs, bug)
	id := fmt.Sprintf("iss-%d", len(f.bugs))
	iss := &incident.Issue{ID: id, Ref: fmt.Sprintf("I%dABCD", len(f.bugs)), Status: incident.IssueActive}
	f.issues[id] = iss
	return *iss, nil
}

func (f *fakeIssues) Issue(_ context.Context, id string) (incident.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if iss, ok := f.issues[id]; ok {
		return *iss, nil
	}
	return incident.Issue{}, fmt.Errorf("%w: issue %s", incident.ErrNotFound, id)
}

func (f *fakeIssues) Comment(_ context.Context, id, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments[id] = append(f.comments[id], body)
	return nil
}

func (f *fakeIssues) Reopen(_ context.Context, id, note string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues[id].Status = incident.IssueActive
	f.reopened = append(f.reopened, id)
	f.comments[id] = append(f.comments[id], note)
	return nil
}

func (f *fakeIssues) Hold(_ context.Context, id, summary string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds[id] = summary
	f.issues[id].Status = incident.IssueActive
	return nil
}

func (f *fakeIssues) OpenIncidentIssues(context.Context, string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.others
	for _, iss := range f.issues {
		if iss.Status == incident.IssueActive {
			n++
		}
	}
	return n, nil
}

func (f *fakeIssues) setStatus(id string, st incident.IssueStatus) {
	f.mu.Lock()
	f.issues[id].Status = st
	f.mu.Unlock()
}

type world struct {
	svc     *incident.Service
	deploys *fakeDeploys
	issues  *fakeIssues
	bus     *events.Bus
	now     time.Time

	mu        sync.Mutex
	responded []incident.IncidentResponded
	resolved  []incident.IncidentResolved
}

var t0 = time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

func newWorld(t *testing.T, cfg incident.Config) *world {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	bus := events.New(ob, slog.New(slog.DiscardHandler))
	w := &world{bus: bus, issues: newFakeIssues(), now: t0, deploys: &fakeDeploys{releases: map[string]deploy.Release{
		"rel-1": {ID: "rel-1", SID: "rl1", ProjectID: "proj-1", CreatedAt: time.Now().Add(-2 * time.Hour),
			Repos:    []deploy.ReleaseRepo{{RepoID: "repo-api", Repo: "api", SHA: "1111111111111111111111111111111111111111"}},
			Services: []protocol.DeployService{{Name: "api", Repo: "api"}}},
		"rel-2": {ID: "rel-2", SID: "rl2", ProjectID: "proj-1", CreatedAt: time.Now().Add(-time.Hour), // before any fix lands (events are stamped with the wall clock)
			Repos:    []deploy.ReleaseRepo{{RepoID: "repo-api", Repo: "api", SHA: "2222222222222222222222222222222222222222"}},
			Services: []protocol.DeployService{{Name: "api", Repo: "api"}}},
	}}}
	w.svc = incident.New(incident.Deps{Store: incidentsql.New(db.DB(), ob), Deploys: w.deploys, Issues: w.issues, Events: bus,
		Config: cfg, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.now
		}})
	events.On(bus, "incident.respond-opened", w.svc.OnIncidentOpened)
	events.On(bus, "incident.note-resolved", w.svc.OnIncidentResolved)
	events.On(bus, "incident.record-fix", w.svc.OnMergeLanded)
	events.On(bus, "test.responded", func(_ context.Context, _ events.Meta, ev incident.IncidentResponded) error {
		w.mu.Lock()
		w.responded = append(w.responded, ev)
		w.mu.Unlock()
		return nil
	})
	events.On(bus, "test.resolved", func(_ context.Context, _ events.Meta, ev incident.IncidentResolved) error {
		w.mu.Lock()
		w.resolved = append(w.resolved, ev)
		w.mu.Unlock()
		return nil
	})
	return w
}

func (w *world) at(d time.Duration) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = t0.Add(d)
	return w.now
}

func (w *world) flush(t *testing.T) {
	t.Helper()
	for range 4 { // a handler's event is delivered on the next flush
		if err := w.bus.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// report is a check.state of service api in staging.
func report(state protocol.CheckState, release string, at time.Time) protocol.CheckReport {
	return protocol.CheckReport{Project: "shop", Environment: "staging", Service: "api", ReleaseID: "rel-" + release, ReleaseSID: "rl" + release,
		Kind: protocol.CheckHealth, State: state, Detail: "GET http://127.0.0.1:8080/healthz answered 500 (db password " + secretValue + ")",
		LogTail: "starting\npanic: dial db: password " + secretValue + " rejected\n", IntervalMS: 10_000, ObservedAt: at}
}

func (w *world) report(t *testing.T, machine string, rep protocol.CheckReport) incident.Incident {
	t.Helper()
	inc, err := w.svc.Report(context.Background(), machine, rep)
	if err != nil {
		t.Fatal(err)
	}
	w.flush(t)
	if inc.ID == "" {
		return inc
	}
	cur, err := w.svc.Get(context.Background(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	return cur
}

func TestFingerprint(t *testing.T) {
	a := incident.Fingerprint("p", "e", "api", protocol.CheckLog, "panic: boom")
	if a != incident.Fingerprint("p", "e", "api", protocol.CheckLog, "panic: boom") || len(a) != 64 {
		t.Fatalf("fingerprint %q is not stable", a)
	}
	for _, other := range []string{
		incident.Fingerprint("p", "e", "api", protocol.CheckLog, "panic: other"),
		incident.Fingerprint("p", "e", "api", protocol.CheckHealth, ""),
		incident.Fingerprint("p", "e", "web", protocol.CheckLog, "panic: boom"),
		incident.Fingerprint("p", "e2", "api", protocol.CheckLog, "panic: boom"),
		incident.Fingerprint("p2", "e", "api", protocol.CheckLog, "panic: boom"),
	} {
		if other == a {
			t.Fatal("two checks share a fingerprint")
		}
	}
}

// A failing check opens an incident and files one bug issue (label incident, the
// service's repo bound, the check, the redacted log tail and the recent deploys with
// their commits); a repeat, from that machine or another, counts and files nothing; once
// every machine reports it ok for 3 intervals it resolves and its issue gets a note.
func TestIncidentOpensRepeatsAndResolves(t *testing.T) {
	w := newWorld(t, incident.Config{})
	fin := t0.Add(-40 * time.Minute)
	w.deploys.deploys = []deploy.Deploy{{ID: "d2", SID: "dp2", ReleaseID: "rel-2", State: protocol.DeploySucceeded, Trigger: deploy.TriggerRelease,
		FinishedAt: &fin, CreatedAt: fin}}
	inc := w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(0)))
	if inc.State != incident.StateOpen || inc.Count != 1 || inc.Opens != 1 || inc.Responded != 1 || inc.RepoID != "repo-api" ||
		inc.IssueID != "iss-1" || inc.IssueRef != "I1ABCD" || inc.RolledBackID != "" {
		t.Fatalf("opened %+v", inc)
	}
	if strings.Contains(inc.Detail+inc.LogTail, secretValue) || !strings.Contains(inc.LogTail, deploy.Redacted) {
		t.Fatalf("a secret value was stored: %+v", inc)
	}
	if len(w.deploys.calls()) != 0 {
		t.Fatal("a deploy 40 minutes old was rolled back")
	}
	if len(w.issues.bugs) != 1 {
		t.Fatalf("bugs %+v", w.issues.bugs)
	}
	bug := w.issues.bugs[0]
	if bug.ProjectID != "proj-1" || bug.RepoID != "repo-api" || bug.Title != "Incident: api health check failing in staging" || len(bug.Acceptance) != 1 {
		t.Fatalf("bug %+v", bug)
	}
	for _, want := range []string{"Syre filed this issue for incident " + inc.SID + ".", "Check: health of service `api` in staging: GET http://127.0.0.1:8080/healthz answered 500",
		"## Log tail (redacted)", "panic: dial db: password " + deploy.Redacted, "## Recent deploys of staging", "dp2: release rl2 (api@222222222222), succeeded (release)"} {
		if !strings.Contains(bug.Body, want) {
			t.Fatalf("issue body lacks %q:\n%s", want, bug.Body)
		}
	}
	if strings.Contains(bug.Body, secretValue) {
		t.Fatalf("a secret value reached the issue:\n%s", bug.Body)
	}

	// Repeats, from another target too: counted, nothing filed.
	inc = w.report(t, "m2", report(protocol.CheckFailing, "2", w.at(time.Minute)))
	inc = w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(2*time.Minute)))
	if inc.Count != 3 || inc.Opens != 1 || len(w.issues.bugs) != 1 || len(w.responded) != 1 {
		t.Fatalf("after repeats %+v, bugs %d, responses %d", inc, len(w.issues.bugs), len(w.responded))
	}

	// Ok on one machine is not green; on both it is, from the later report.
	inc = w.report(t, "m1", report(protocol.CheckOK, "2", w.at(3*time.Minute)))
	if inc.GreenSince != nil {
		t.Fatal("green while another machine reports it failing")
	}
	green := w.at(4 * time.Minute)
	inc = w.report(t, "m2", report(protocol.CheckOK, "2", green))
	if inc.GreenSince == nil || !inc.GreenSince.Equal(green) {
		t.Fatalf("green since %v", inc.GreenSince)
	}
	w.svc.Sweep(context.Background(), green.Add(29*time.Second))
	if cur, _ := w.svc.Get(context.Background(), inc.ID); cur.State != incident.StateOpen {
		t.Fatal("resolved before 3 intervals")
	}
	w.svc.Sweep(context.Background(), green.Add(30*time.Second))
	w.flush(t)
	cur, _ := w.svc.Get(context.Background(), inc.ID)
	if cur.State != incident.StateResolved || cur.ResolvedAt == nil || len(w.resolved) != 1 {
		t.Fatalf("after 3 green intervals %+v", cur)
	}
	notes := w.issues.comments["iss-1"]
	if len(notes) != 1 || !strings.Contains(notes[0], "Incident "+inc.SID+" resolved") || !strings.Contains(notes[0], "does not close this issue") {
		t.Fatalf("resolution notes %q", notes)
	}
	if st := w.issues.issues["iss-1"].Status; st != incident.IssueActive {
		t.Fatalf("the issue was closed: %s", st)
	}
	// An ok report of a check with no incident changes nothing.
	if got, err := w.svc.Report(context.Background(), "m1", protocol.CheckReport{Project: "shop", Environment: "staging", Service: "web",
		Kind: protocol.CheckUnit, State: protocol.CheckOK}); err != nil || got.ID != "" {
		t.Fatalf("ok without an incident: %+v %v", got, err)
	}
}

// The watch window: an incident that opens within it after the deploy that brought the
// failing release rolls that deploy back first, then files its issue, which says so.
func TestWatchWindowRollsBackFirst(t *testing.T) {
	w := newWorld(t, incident.Config{WatchWindow: 10 * time.Minute})
	fin := t0.Add(-3 * time.Minute)
	w.deploys.deploys = []deploy.Deploy{{ID: "d2", SID: "dp2", ReleaseID: "rel-2", State: protocol.DeploySucceeded,
		Trigger: deploy.TriggerPromote, FinishedAt: &fin, CreatedAt: fin}}
	inc := w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(0)))
	calls := w.deploys.calls()
	if len(calls) != 1 || calls[0].ref != "d2" || calls[0].requester != "incident "+inc.SID || calls[0].key != "incident:"+inc.ID+":1" {
		t.Fatalf("rollbacks %+v", calls)
	}
	if inc.RolledBackSID != "dp2" || inc.RollbackSID != "dprbd2" || inc.IssueID == "" {
		t.Fatalf("incident %+v", inc)
	}
	if !strings.Contains(w.issues.bugs[0].Body, "Rolled back: deploy dp2, in its watch window") {
		t.Fatalf("body:\n%s", w.issues.bugs[0].Body)
	}
	if len(w.responded) != 1 || w.responded[0].RolledBackSID != "dp2" || w.responded[0].Issue != incident.IssueFiled {
		t.Fatalf("responded %+v", w.responded)
	}
	tl, _ := w.svc.Timeline(context.Background(), inc.ID, 10)
	var kinds []incident.TimelineKind
	for _, e := range tl {
		kinds = append(kinds, e.Kind)
	}
	if !slices.Equal(kinds, []incident.TimelineKind{incident.TimelineOpened, incident.TimelineRolledBack, incident.TimelineFiled}) {
		t.Fatalf("timeline %v", kinds)
	}
	// A response delivered again changes nothing twice.
	if err := w.svc.OnIncidentOpened(context.Background(), events.Meta{}, incident.IncidentOpened{IncidentID: inc.ID, Opens: 1,
		ReleaseID: "rel-2", At: t0}); err != nil {
		t.Fatal(err)
	}
	if len(w.deploys.calls()) != 1 || len(w.issues.bugs) != 1 {
		t.Fatal("a repeated response rolled back or filed again")
	}

	// A deploy that cannot be rolled back (nothing ran before it) is said so; the issue is
	// filed anyway.
	w2 := newWorld(t, incident.Config{})
	w2.deploys.deploys = w.deploys.deploys
	w2.deploys.refuse = fmt.Errorf("%w: staging ran no release before deploy dp2", deploy.ErrInvalid)
	inc2 := w2.report(t, "m1", report(protocol.CheckFailing, "2", w2.at(0)))
	if inc2.RolledBackSID != "" || inc2.IssueID == "" || w2.responded[0].NoRollback == "" {
		t.Fatalf("no rollback: %+v %+v", inc2, w2.responded)
	}
}

func TestWatchedDeploy(t *testing.T) {
	at := t0
	ago := func(d time.Duration) *time.Time { x := at.Add(-d); return &x }
	succ := func(id, rel string, trig deploy.Trigger, fin *time.Time) deploy.Deploy {
		return deploy.Deploy{ID: id, ReleaseID: rel, State: protocol.DeploySucceeded, Trigger: trig, FinishedAt: fin}
	}
	for _, c := range []struct {
		name    string
		deploys []deploy.Deploy
		release string
		want    string
	}{
		{"in the window", []deploy.Deploy{succ("d2", "r2", deploy.TriggerRelease, ago(9*time.Minute))}, "r2", "d2"},
		{"past the window", []deploy.Deploy{succ("d2", "r2", deploy.TriggerRelease, ago(11*time.Minute))}, "r2", ""},
		{"another release fails", []deploy.Deploy{succ("d2", "r2", deploy.TriggerRelease, ago(time.Minute))}, "r1", ""},
		{"a rollback is not rolled back", []deploy.Deploy{succ("d3", "r1", deploy.TriggerRollback, ago(time.Minute))}, "r1", ""},
		{"waiting and failed deploys changed nothing", []deploy.Deploy{
			{ID: "d4", State: protocol.DeployAwaitingApproval}, {ID: "d3", State: protocol.DeployRolledBack, FinishedAt: ago(time.Minute)},
			succ("d2", "r2", deploy.TriggerPromote, ago(5*time.Minute))}, "r2", "d2"},
		{"a deploy under way", []deploy.Deploy{{ID: "d3", State: protocol.DeployHealthCheck}, succ("d2", "r2", deploy.TriggerRelease, ago(time.Minute))}, "r2", ""},
		{"the machine's clock a little behind", []deploy.Deploy{succ("d2", "r2", deploy.TriggerRelease, ago(-30*time.Second))}, "r2", "d2"},
		{"no deploys", nil, "r2", ""},
	} {
		d, ok := incident.Watched(c.deploys, c.release, at, 10*time.Minute)
		if got := map[bool]string{true: d.ID, false: ""}[ok]; got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// A project holds at most MaxOpenIssues open incident issues: beyond that an incident is
// recorded and waits for a person, who may file its issue.
func TestIssueCap(t *testing.T) {
	w := newWorld(t, incident.Config{MaxOpenIssues: 2})
	w.issues.others = 2
	inc := w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(0)))
	if inc.IssueID != "" || inc.Decision != incident.DecisionCapped || len(w.issues.bugs) != 0 {
		t.Fatalf("capped %+v", inc)
	}
	if len(w.responded) != 1 || w.responded[0].Issue != incident.IssueCapped {
		t.Fatalf("responded %+v", w.responded)
	}
	inc, err := w.svc.FileIssue(context.Background(), inc.SID)
	if err != nil || inc.IssueID == "" || inc.Decision != incident.DecisionNone || len(w.issues.bugs) != 1 {
		t.Fatalf("filed by a person: %+v %v", inc, err)
	}
}

// The auto-fix loop guard: an incident that reopens on a release carrying the fix of its
// issue holds the issue for a person instead of sending it back to Autopilot. One that
// reopens on a release without the fix notes it; an issue done with no fix goes back to
// the queue.
func TestLoopGuard(t *testing.T) {
	w := newWorld(t, incident.Config{})
	ctx := context.Background()
	inc := w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(0)))
	w.report(t, "m1", report(protocol.CheckOK, "2", w.at(time.Minute)))
	w.svc.Sweep(ctx, w.at(2*time.Minute))
	w.flush(t)

	// Reopens with its issue done and no fix recorded: back in the queue.
	w.issues.setStatus(inc.IssueID, incident.IssueDone)
	inc = w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(3*time.Minute)))
	if inc.State != incident.StateOpen || inc.Opens != 2 || len(w.issues.reopened) != 1 || len(w.issues.holds) != 0 || len(w.issues.bugs) != 1 {
		t.Fatalf("reopened without a fix: %+v reopened %v", inc, w.issues.reopened)
	}

	// The fix lands (a merge that delivered the issue) and is released as rel-3.
	const fixSHA = "3333333333333333333333333333333333333333"
	if err := w.bus.Publish(ctx, events.MergeLanded{ProjectID: "proj-1", RepoID: "repo-api", IssueID: inc.IssueID, Branch: "main", SHA: fixSHA}); err != nil {
		t.Fatal(err)
	}
	w.flush(t)
	if fx, _ := w.svc.Fixes(ctx, inc.ID); len(fx) != 1 || fx[0].SHA != fixSHA {
		t.Fatalf("fixes %+v", fx)
	}
	w.deploys.mu.Lock()
	w.deploys.releases["rel-3"] = deploy.Release{ID: "rel-3", SID: "rl3", ProjectID: "proj-1", CreatedAt: time.Now().Add(time.Hour),
		Repos: []deploy.ReleaseRepo{{RepoID: "repo-api", Repo: "api", SHA: fixSHA}}, Services: []protocol.DeployService{{Name: "api", Repo: "api"}}}
	w.deploys.mu.Unlock()
	w.report(t, "m1", report(protocol.CheckOK, "3", w.at(4*time.Minute)))
	w.svc.Sweep(ctx, w.at(5*time.Minute))
	w.flush(t)
	w.issues.setStatus(inc.IssueID, incident.IssueDone)

	// It reopens on rel-2 again (the fix is not deployed here): noted, nothing else.
	w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(6*time.Minute)))
	if len(w.issues.reopened) != 1 || len(w.issues.holds) != 0 {
		t.Fatal("a reopening without the fix deployed sent the issue back")
	}
	if last := w.responded[len(w.responded)-1]; last.Issue != incident.IssueCommented {
		t.Fatalf("responded %+v", last)
	}
	w.report(t, "m1", report(protocol.CheckOK, "2", w.at(7*time.Minute)))
	w.svc.Sweep(ctx, w.at(8*time.Minute))
	w.flush(t)

	// It reopens on rel-3, which carries the fix: held for a person, not reopened.
	inc = w.report(t, "m1", report(protocol.CheckFailing, "3", w.at(9*time.Minute)))
	if inc.Decision != incident.DecisionLoopGuard || len(w.issues.holds) != 1 || len(w.issues.reopened) != 1 {
		t.Fatalf("loop guard: %+v holds %v", inc, w.issues.holds)
	}
	if h := w.issues.holds[inc.IssueID]; !strings.Contains(h, "reopened on release rl3, which carries its fix (commit 333333333333)") {
		t.Fatalf("hold summary %q", h)
	}
	if last := w.responded[len(w.responded)-1]; last.Issue != incident.IssueHeld || last.Decision != incident.DecisionLoopGuard {
		t.Fatalf("responded %+v", last)
	}
}

// Reports that name no known project or environment, or carry an unknown kind or
// state, are refused.
func TestReportRefusals(t *testing.T) {
	w := newWorld(t, incident.Config{})
	for _, rep := range []protocol.CheckReport{
		{Project: "nope", Environment: "staging", Service: "api", Kind: protocol.CheckUnit, State: protocol.CheckFailing},
		{Project: "shop", Environment: "nope", Service: "api", Kind: protocol.CheckUnit, State: protocol.CheckFailing},
		{Project: "shop", Environment: "staging", Service: "api", Kind: "disk", State: protocol.CheckFailing},
		{Project: "shop", Environment: "staging", Service: "api", Kind: protocol.CheckLog, State: protocol.CheckFailing},
	} {
		if _, err := w.svc.Report(context.Background(), "m1", rep); err == nil {
			t.Errorf("accepted %+v", rep)
		}
	}
	if _, err := w.svc.Report(context.Background(), "m1", protocol.CheckReport{Project: "shop", Environment: "staging", Service: "api",
		Kind: "unit", State: "sad"}); !errors.Is(err, incident.ErrInvalid) {
		t.Fatalf("an unknown state: %v", err)
	}
}

// A deploy that succeeded with a release that no longer has a service resolves the
// service's open incidents with a note on the issue: its check stopped with it and would
// never turn green. A release that still has it changes nothing.
func TestRemovedServiceResolvesItsIncident(t *testing.T) {
	w := newWorld(t, incident.Config{WatchWindow: -1})
	ctx := context.Background()
	inc := w.report(t, "m1", report(protocol.CheckFailing, "2", w.at(0)))
	if inc.State != incident.StateOpen || inc.IssueID == "" {
		t.Fatalf("incident %+v", inc)
	}
	w.deploys.mu.Lock()
	w.deploys.releases["rel-3"] = deploy.Release{ID: "rel-3", SID: "rl3", ProjectID: "proj-1", Services: []protocol.DeployService{{Name: "web", Repo: "web"}}}
	w.deploys.mu.Unlock()
	still := deploy.DeployFinished{DeployID: "d2", DeploySID: "dp2", ProjectID: "proj-1", EnvironmentID: "env-stg", Environment: "staging",
		ReleaseID: "rel-2", ReleaseSID: "rl2", State: protocol.DeploySucceeded}
	if err := w.svc.OnDeployFinished(ctx, events.Meta{}, still); err != nil {
		t.Fatal(err)
	}
	failed := still
	failed.ReleaseID, failed.State = "rel-3", protocol.DeployFailed
	if err := w.svc.OnDeployFinished(ctx, events.Meta{}, failed); err != nil {
		t.Fatal(err)
	}
	if cur, _ := w.svc.Get(ctx, inc.ID); cur.State != incident.StateOpen {
		t.Fatal("resolved while the environment still runs the service")
	}
	gone := still
	gone.DeployID, gone.DeploySID, gone.ReleaseID, gone.ReleaseSID = "d3", "dp3", "rel-3", "rl3"
	for range 2 { // a redelivered event resolves once
		if err := w.svc.OnDeployFinished(ctx, events.Meta{}, gone); err != nil {
			t.Fatal(err)
		}
	}
	w.flush(t)
	cur, _ := w.svc.Get(ctx, inc.ID)
	if cur.State != incident.StateResolved {
		t.Fatalf("incident %+v", cur)
	}
	tl, _ := w.svc.Timeline(ctx, inc.ID, 10)
	if last := tl[len(tl)-1]; last.Kind != incident.TimelineResolved || !strings.Contains(last.Note, "service removed: rl3 does not run it") {
		t.Fatalf("timeline %+v", tl)
	}
	w.issues.mu.Lock()
	notes := w.issues.comments[inc.IssueID]
	w.issues.mu.Unlock()
	if len(notes) != 1 || !strings.Contains(notes[0], "service `api` is no longer deployed to staging (release rl3, deploy dp3, does not have it)") {
		t.Fatalf("notes %q", notes)
	}
}

// Retention keeps every open incident and each project's last N resolved ones.
func TestIncidentRetention(t *testing.T) {
	w := newWorld(t, incident.Config{WatchWindow: -1})
	ctx := context.Background()
	var ids []string
	for i := range 4 {
		rep := report(protocol.CheckFailing, "2", w.at(time.Duration(i)*time.Hour))
		rep.Kind, rep.Signature = protocol.CheckLog, fmt.Sprintf("panic: case %c", 'a'+i)
		inc := w.report(t, "m1", rep)
		ids = append(ids, inc.ID)
		if i < 3 {
			if _, err := w.svc.ResolveByPerson(ctx, inc.ID, "bryan"); err != nil {
				t.Fatal(err)
			}
		}
	}
	n, done, err := w.svc.Compact(ctx, incident.Retention{Resolved: 1}, 100)
	if err != nil || n != 2 || !done {
		t.Fatalf("compact %d %v %v", n, done, err)
	}
	left, _ := w.svc.List(ctx, incident.Filter{})
	if len(left) != 2 || left[0].ID != ids[3] || left[1].ID != ids[2] {
		t.Fatalf("left %+v", left)
	}
}
