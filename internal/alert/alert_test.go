package alert_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/alert"
	"github.com/BryanSant/syre/internal/alert/alertsql"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The alert domain against recorded answers of each alerting API (testdata: the shapes
// of the public API documentation), a fake incident domain and its own SQLite store: no
// hub runs.

// fixture serves testdata/<file> at path when the request carries the credential check
// wants; status, when set, is answered instead.
type fixture struct {
	srv    *httptest.Server
	hits   atomic.Int32
	status atomic.Int32
	body   atomic.Value // string
}

func serveFixture(t *testing.T, path, file string, check func(r *http.Request) bool) *fixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{}
	f.body.Store(string(raw))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if code := f.status.Load(); code != 0 {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(int(code))
			return
		}
		if r.URL.Path != path || !check(r) {
			http.Error(w, "unauthorized or unknown path "+r.URL.Path, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(f.body.Load().(string)))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func byName(as []alert.Alert) map[string]alert.Alert {
	out := map[string]alert.Alert{}
	for _, a := range as {
		out[a.Name] = a
	}
	return out
}

func TestAlertmanagerFixture(t *testing.T) {
	f := serveFixture(t, "/am/api/v2/alerts", "alertmanager.json", func(r *http.Request) bool {
		u, p, ok := r.BasicAuth()
		q := r.URL.Query()
		return ok && u == "syre" && p == "am-pass" && q.Get("active") == "true" && q.Get("silenced") == "false" && q.Get("inhibited") == "false"
	})
	src, err := alert.NewSource(alert.KindAlertmanager, f.srv.URL+"/am/", alert.Credentials{Username: "syre", Password: "am-pass"}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	got, err := src.Firing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := byName(got)
	if len(got) != 2 || m["Flaky"].Key != "" {
		t.Fatalf("alerts %+v", got)
	}
	a := m["HighErrorRate"]
	if a.Key != "0a1b2c3d4e5f6071" || a.Labels["service"] != "api" || a.Summary != "api answers 5xx to more than 5% of requests" ||
		!strings.HasPrefix(a.URL, "http://prometheus:9090/graph") || !a.Since.Equal(time.Date(2026, 12, 6, 14, 58, 0, 0, time.UTC)) {
		t.Fatalf("HighErrorRate %+v", a)
	}
}

func TestDatadogFixture(t *testing.T) {
	f := serveFixture(t, "/api/v1/monitor", "datadog.json", func(r *http.Request) bool {
		return r.Header.Get("DD-API-KEY") == "dd-api" && r.Header.Get("DD-APPLICATION-KEY") == "dd-app" && r.URL.Query().Get("group_states") == "alert"
	})
	if _, err := alert.NewSource(alert.KindDatadog, f.srv.URL, alert.Credentials{APIKey: "dd-api"}, http.DefaultClient); !errors.Is(err, alert.ErrInvalid) {
		t.Fatalf("datadog without an application key: %v", err)
	}
	src, err := alert.NewSource(alert.KindDatadog, f.srv.URL, alert.Credentials{APIKey: "dd-api", AppKey: "dd-app"}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	got, err := src.Firing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := byName(got)
	if len(got) != 2 {
		t.Fatalf("alerts %+v", got)
	}
	lat := m["API p99 latency high"]
	if lat.Key != "12345678/service:api,env:production" || lat.Labels["service"] != "api" || lat.Labels["env"] != "production" ||
		lat.Labels["team"] != "api" || lat.Labels["monitor_id"] != "12345678" || lat.Labels["alertname"] != "API p99 latency high" ||
		lat.Summary != "p99 latency over 2s on {{service.name}}" || !strings.HasSuffix(lat.URL, "/monitors/12345678") || lat.Since.Unix() != 1796616000 {
		t.Fatalf("latency %+v", lat)
	}
	co := m["Checkout errors"]
	if co.Key != "23456789" || co.Labels["service"] != "checkout" || co.Labels["critical"] != "true" {
		t.Fatalf("checkout %+v", co)
	}
}

func TestGrafanaFixture(t *testing.T) {
	f := serveFixture(t, "/grafana/api/prometheus/grafana/api/v1/alerts", "grafana.json", func(r *http.Request) bool {
		return r.Header.Get("Authorization") == "Bearer glsa_token"
	})
	if _, err := alert.NewSource(alert.KindGrafana, f.srv.URL, alert.Credentials{}, http.DefaultClient); !errors.Is(err, alert.ErrInvalid) {
		t.Fatalf("grafana without a token: %v", err)
	}
	src, err := alert.NewSource(alert.KindGrafana, f.srv.URL+"/grafana", alert.Credentials{Token: "glsa_token"}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	got, err := src.Firing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("alerts %+v", got)
	}
	a := got[0]
	if a.Name != "QueueBacklog" || a.Labels["service"] != "worker" || a.Key == "" || a.URL != f.srv.URL+"/grafana/alerting/grafana/bdk9x2/view" ||
		a.Summary != "the order queue holds more than 10k messages" {
		t.Fatalf("grafana %+v", a)
	}
}

// --- the service ------------------------------------------------------------------------------

type report struct {
	env, service, state, sig string
}

// fakeIncidents records what the domain reports.
type fakeIncidents struct {
	mu      sync.Mutex
	reports []report
	fail    error
}

func (f *fakeIncidents) ReportAlert(_ context.Context, a incident.AlertReport) (incident.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return incident.Incident{}, f.fail
	}
	f.reports = append(f.reports, report{a.EnvironmentID, a.Service, string(a.State), incident.AlertSignature(a.Labels)})
	return incident.Incident{ID: "inc-" + a.Service}, nil
}

func (f *fakeIncidents) take() []report {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.reports
	f.reports = nil
	slices.SortFunc(out, func(a, b report) int { return strings.Compare(a.service+a.sig, b.service+b.sig) })
	return out
}

type fakeProjects struct{}

func (fakeProjects) FindProject(_ context.Context, ref string) (string, string, error) {
	if ref == "proj-1" || ref == "shop" {
		return "proj-1", "shop", nil
	}
	return "", "", fmt.Errorf("%w: project %s", alert.ErrNotFound, ref)
}

func (fakeProjects) Environment(_ context.Context, projectID, ref string) (string, string, error) {
	if projectID == "proj-1" {
		switch ref {
		case "production", "env-prd":
			return "env-prd", "production", nil
		case "staging", "env-stg":
			return "env-stg", "staging", nil
		}
	}
	return "", "", fmt.Errorf("%w: environment %s", alert.ErrNotFound, ref)
}

type fakeSealer struct{}

func (fakeSealer) Seal(id, plain string) (string, error) {
	return "sealed:" + id + ":" + strings.ToUpper(plain), nil
}
func (fakeSealer) Open(id, sealed string) (string, error) {
	rest, ok := strings.CutPrefix(sealed, "sealed:"+id+":")
	if !ok {
		return "", errors.New("sealed for another source")
	}
	return strings.ToLower(rest), nil
}

type world struct {
	svc   *alert.Service
	inc   *fakeIncidents
	now   time.Time
	mu    sync.Mutex
	store *alertsql.Store
}

func newWorld(t *testing.T) *world {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	w := &world{inc: &fakeIncidents{}, now: time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC), store: alertsql.New(db.DB())}
	w.svc = alert.New(alert.Deps{Store: w.store, Incidents: w.inc, Projects: fakeProjects{}, Sealer: fakeSealer{},
		Now: func() time.Time {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.now
		}})
	return w
}

func (w *world) advance(d time.Duration) {
	w.mu.Lock()
	w.now = w.now.Add(d)
	w.mu.Unlock()
}

func ptr[T any](v T) *T { return &v }

// Routes map alerts to an environment and a service; only changes are reported: an alert
// that starts firing once, one that stops once. A source that fails or is rate limited
// changes nothing and backs off. Deleting a source reports what it had firing stopped.
func TestPollReportsChangesOnly(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	f := serveFixture(t, "/api/v2/alerts", "alertmanager.json", func(r *http.Request) bool {
		u, p, ok := r.BasicAuth()
		return ok && u == "syre" && p == "am-pass"
	})
	if _, err := w.svc.CreateSource(ctx, alert.SourceInput{Project: "shop", Name: ptr("prod am"), Kind: ptr(alert.KindAlertmanager), URL: ptr(f.srv.URL),
		Routes: &[]alert.Route{{Match: []alert.Matcher{{Label: "severity", Op: "=~", Value: "["}}}}, Environment: ptr("production")}, "maria"); !errors.Is(err, alert.ErrInvalid) {
		t.Fatalf("a bad regexp: %v", err)
	}
	if _, err := w.svc.CreateSource(ctx, alert.SourceInput{Project: "shop", Name: ptr("x"), Kind: ptr(alert.KindAlertmanager), URL: ptr(f.srv.URL)}, "maria"); !errors.Is(err, alert.ErrInvalid) {
		t.Fatalf("no environment anywhere: %v", err)
	}
	src, err := w.svc.CreateSource(ctx, alert.SourceInput{Project: "shop", Name: ptr("prod am"), Kind: ptr(alert.KindAlertmanager),
		URL: ptr(f.srv.URL), Environment: ptr("production"), Interval: ptr("30s"), Username: ptr("syre"), Password: "am-pass",
		Routes: &[]alert.Route{
			{Match: []alert.Matcher{{Label: "alertname", Value: "DiskFilling"}}, Service: "db"},
			{Match: []alert.Matcher{{Label: "severity", Op: alert.MatchRegexp, Value: "page|critical"}}},
		}}, "maria")
	if err != nil {
		t.Fatal(err)
	}
	if !src.HasSecret || strings.Contains(src.Sealed, "am-pass") || src.IntervalMS != 30_000 || src.EnvironmentID != "env-prd" || !strings.HasPrefix(src.SID, "al") {
		t.Fatalf("source %+v", src)
	}

	got, err := w.svc.Poll(ctx, src.SID)
	if err != nil {
		t.Fatal(err)
	}
	reps := w.inc.take()
	want := []report{
		{"env-prd", "api", "failing", `alertname="HighErrorRate" env="production" instance="10.0.0.5:8080" service="api" severity="page"`},
		{"env-prd", "db", "failing", `alertname="DiskFilling" env="production" instance="db-1" severity="warning"`},
	}
	if !slices.Equal(reps, want) || got.Firing != 2 || got.Unmapped != 0 || got.LastError != "" {
		t.Fatalf("first poll %+v (source %+v)", reps, got)
	}
	// The same answer again: nothing reported.
	w.advance(30 * time.Second)
	if _, err := w.svc.Poll(ctx, src.SID); err != nil || len(w.inc.take()) != 0 {
		t.Fatal("a repeat was reported")
	}
	// DiskFilling stops firing: reported ok once.
	f.body.Store(strings.Replace(f.body.Load().(string), `"alertname": "DiskFilling"`, `"alertname": "Gone"`, 1))
	got, _ = w.svc.Poll(ctx, src.SID)
	reps = w.inc.take()
	if len(reps) != 1 || reps[0].service != "db" || reps[0].state != "ok" || got.Firing != 1 || got.Unmapped != 1 {
		t.Fatalf("stopped %+v (source %+v)", reps, got)
	}
	// Unreachable, then rate limited: nothing reported, the source backs off.
	f.status.Store(http.StatusBadGateway)
	got, err = w.svc.Poll(ctx, src.SID)
	if err == nil || got.Failures != 1 || got.BackoffUntil == nil || !got.BackoffUntil.Equal(w.now.Add(30*time.Second)) || len(w.inc.take()) != 0 {
		t.Fatalf("unreachable %+v %v", got, err)
	}
	f.status.Store(http.StatusTooManyRequests)
	w.advance(time.Minute)
	got, err = w.svc.Poll(ctx, src.SID)
	if err == nil || got.Failures != 2 || got.BackoffUntil == nil || got.BackoffUntil.Before(w.now.Add(9*time.Minute)) {
		t.Fatalf("rate limited %+v %v", got, err)
	}
	// PollDue leaves it alone while it backs off.
	hits := f.hits.Load()
	w.svc.PollDue(ctx)
	if f.hits.Load() != hits {
		t.Fatal("polled while backing off")
	}
	// Disabled: what fires is reported stopped.
	f.status.Store(0)
	if _, err := w.svc.UpdateSource(ctx, src.SID, alert.SourceInput{Enabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if reps := w.inc.take(); len(reps) != 1 || reps[0].service != "api" || reps[0].state != "ok" {
		t.Fatalf("disabled %+v", reps)
	}
	if err := w.svc.DeleteSource(ctx, src.SID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Source(ctx, src.SID); !errors.Is(err, alert.ErrNotFound) {
		t.Fatalf("deleted: %v", err)
	}
}

// An incident the domain cannot reach is tried again on the next poll: nothing is kept
// as reported until it was.
func TestReportFailureIsRetried(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	f := serveFixture(t, "/api/prometheus/grafana/api/v1/alerts", "grafana.json", func(r *http.Request) bool { return true })
	src, err := w.svc.CreateSource(ctx, alert.SourceInput{Project: "proj-1", Name: ptr("grafana"), Kind: ptr(alert.KindGrafana), URL: ptr(f.srv.URL),
		Token: "glsa", Routes: &[]alert.Route{{Environment: "staging"}}}, "maria")
	if err != nil {
		t.Fatal(err)
	}
	w.inc.fail = errors.New("database is locked")
	if _, err := w.svc.Poll(ctx, src.ID); err == nil {
		t.Fatal("a failed report is not an error")
	}
	w.inc.fail = nil
	if _, err := w.svc.Poll(ctx, src.ID); err != nil {
		t.Fatal(err)
	}
	if reps := w.inc.take(); len(reps) != 1 || reps[0].env != "env-stg" || reps[0].service != "worker" {
		t.Fatalf("retried %+v", reps)
	}
}

func TestMatchers(t *testing.T) {
	labels := map[string]string{"severity": "page", "env": "prod"}
	for _, tc := range []struct {
		m    alert.Matcher
		want bool
	}{
		{alert.Matcher{Label: "severity", Op: alert.MatchEqual, Value: "page"}, true},
		{alert.Matcher{Label: "severity", Op: alert.MatchNotEqual, Value: "page"}, false},
		{alert.Matcher{Label: "env", Op: alert.MatchRegexp, Value: "pro"}, false}, // anchored
		{alert.Matcher{Label: "env", Op: alert.MatchRegexp, Value: "prod|production"}, true},
		{alert.Matcher{Label: "team", Op: alert.MatchNotRegex, Value: ".+"}, true}, // missing is ""
	} {
		if got := tc.m.Matches(labels); got != tc.want {
			t.Fatalf("%+v: %v", tc.m, got)
		}
	}
}
