package check

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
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

	"github.com/BryanSant/syre/internal/protocol"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// fakeSystemd answers systemctl is-active and journalctl like the user manager.
type fakeSystemd struct {
	mu     sync.Mutex
	active map[string]string // unit → is-active's answer ("" none)
	// journal are the lines each journalctl read returns next (one batch per read);
	// tail is what journalctl -n 30 prints.
	journal map[string][][]string
	tail    string
	entries int
	calls   []string
}

func newFakeSystemd() *fakeSystemd {
	return &fakeSystemd{active: map[string]string{}, journal: map[string][][]string{}}
}

func (f *fakeSystemd) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	unit := ""
	for i, a := range args {
		if (a == "-u" || a == "is-active") && i+1 < len(args) {
			unit = args[i+1]
		}
		if u, ok := strings.CutPrefix(a, "_SYSTEMD_USER_UNIT="); ok {
			unit = u
		}
	}
	switch name {
	case "systemctl":
		s := f.active[unit]
		if s == "active" {
			return []byte("active\n"), nil
		}
		return []byte(s + "\n"), errors.New("exit status 3")
	case "journalctl":
		if slices.Contains(args, "json") {
			batches := f.journal[unit]
			if len(batches) == 0 {
				return nil, nil
			}
			f.journal[unit] = batches[1:]
			var out strings.Builder
			for _, line := range batches[0] {
				f.entries++
				// Written after the rig's release started (1_800_000_000), in order.
				e := map[string]any{"__CURSOR": fmt.Sprintf("c%d", f.entries), "__REALTIME_TIMESTAMP": fmt.Sprint(1_800_000_001_000_000 + f.entries),
					"MESSAGE": line}
				raw, _ := json.Marshal(e)
				out.Write(raw)
				out.WriteByte('\n')
			}
			return []byte(out.String()), nil
		}
		return []byte(f.tail), nil
	}
	return nil, errors.New("unexpected " + name)
}

func (f *fakeSystemd) callsOf(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

type rig struct {
	t      *testing.T
	sd     *fakeSystemd
	c      *Checker
	dir    string
	deps   []wdeploy.Deployed
	mu     sync.Mutex
	sent   []protocol.CheckReport
	status atomic.Int32
	srv    *httptest.Server
}

const (
	unit     = "syre-deploy-shop.staging.api.service"
	secret   = "s3cr3t-db-pw-77"
	interval = 10 * time.Second
)

func newRig(t *testing.T, logs ...string) *rig {
	r := &rig{t: t, sd: newFakeSystemd(), dir: t.TempDir()}
	r.status.Store(http.StatusOK)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(r.status.Load())) }))
	t.Cleanup(r.srv.Close)
	r.sd.active[unit] = "active"
	r.deps = []wdeploy.Deployed{{Dir: r.dir, Project: "shop", Environment: "staging", ReleaseID: "rel-2", ReleaseSID: "rl2",
		Since: time.Unix(1_800_000_000, 0), Services: []wdeploy.DeployedService{{
			DeployService: protocol.DeployService{Name: "api", Logs: logs,
				Health: &protocol.DeployHealth{HTTP: r.srv.URL + "/healthz", IntervalMS: interval.Milliseconds(), TimeoutMS: 1000}},
			Unit: unit, SecretValues: []string{secret}}}}}
	r.c = r.checker()
	return r
}

func (r *rig) checker() *Checker {
	return NewChecker(func() ([]wdeploy.Deployed, error) { return r.deps, nil }, r.sd, func(rep protocol.CheckReport) {
		r.mu.Lock()
		r.sent = append(r.sent, rep)
		r.mu.Unlock()
	}, slog.New(slog.DiscardHandler))
}

// take returns and forgets the reports sent so far.
func (r *rig) take() []protocol.CheckReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.sent
	r.sent = nil
	return out
}

var t0 = time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

// at runs a pass at t0 plus n intervals.
func (r *rig) at(n float64) []protocol.CheckReport {
	r.c.Tick(context.Background(), t0.Add(time.Duration(n*float64(interval))))
	return r.take()
}

func kinds(reps []protocol.CheckReport) []string {
	var out []string
	for _, rep := range reps {
		out = append(out, string(rep.Kind)+":"+string(rep.State))
	}
	slices.Sort(out)
	return out
}

// A health check reports a state once it saw it twice in a row: one bad probe is not a
// failure, and one good probe after failures is not a recovery.
func TestHealthCheckIsDebounced(t *testing.T) {
	r := newRig(t)
	r.sd.tail = "listening\nquery failed: password " + secret + "\n"
	if got := r.at(0); len(got) != 0 {
		t.Fatalf("first observation reported %+v", got)
	}
	if got := kinds(r.at(1)); !slices.Equal(got, []string{"health:ok", "unit:ok"}) {
		t.Fatalf("two good observations: %v", got)
	}
	r.status.Store(http.StatusInternalServerError)
	if got := r.at(2); len(got) != 0 {
		t.Fatalf("one bad probe reported %+v", got)
	}
	r.status.Store(http.StatusOK)
	if got := r.at(3); len(got) != 0 {
		t.Fatalf("a good probe after one bad one reported %+v", got)
	}
	r.status.Store(http.StatusInternalServerError)
	r.at(4)
	got := r.at(5)
	if len(got) != 1 || got[0].Kind != protocol.CheckHealth || got[0].State != protocol.CheckFailing ||
		!strings.HasSuffix(got[0].Detail, "/healthz answered 500") || got[0].IntervalMS != interval.Milliseconds() ||
		got[0].Project != "shop" || got[0].Environment != "staging" || got[0].Service != "api" || got[0].ReleaseSID != "rl2" ||
		!got[0].ObservedAt.Equal(t0.Add(5*interval)) || got[0].Flapping {
		t.Fatalf("health failing: %+v", got)
	}
	if !strings.Contains(got[0].LogTail, "query failed: password "+redact.Mark) || strings.Contains(got[0].LogTail, secret) {
		t.Fatalf("the failure's log tail is not redacted: %q", got[0].LogTail)
	}
	if got := r.at(6); len(got) != 0 {
		t.Fatalf("still failing reported again: %+v", got)
	}
	r.status.Store(http.StatusOK)
	r.at(7)
	if got := kinds(r.at(8)); !slices.Equal(got, []string{"health:ok"}) {
		t.Fatalf("recovered: %v", got)
	}
}

// A unit that is down is the unit check's failure; the health probe is not judged then,
// so one crash is one failing check.
func TestUnitDownIsOneFailure(t *testing.T) {
	r := newRig(t)
	r.at(0)
	r.at(1)
	r.sd.mu.Lock()
	r.sd.active[unit] = "activating"
	r.sd.mu.Unlock()
	r.status.Store(http.StatusBadGateway)
	r.at(2)
	got := r.at(3)
	if len(got) != 1 || got[0].Kind != protocol.CheckUnit || got[0].State != protocol.CheckFailing || !strings.Contains(got[0].Detail, "is activating") {
		t.Fatalf("unit down: %+v", got)
	}
	if got := r.at(4); len(got) != 0 {
		t.Fatalf("reported %+v", got)
	}
}

// A check that changes state 4 times within 10 intervals is flapping: its next failure
// says so, and it is ok again only after 10 good observations in a row.
func TestFlappingCheckIsHeld(t *testing.T) {
	r := newRig(t)
	n := 1.0
	step := func(status int) []protocol.CheckReport {
		r.status.Store(int32(status))
		n++
		r.at(n)
		n++
		return r.at(n)
	}
	r.at(0)
	r.at(1) // the initial ok
	r.take()
	var health []protocol.CheckReport
	for _, st := range []int{500, 200, 500, 200, 500} {
		for _, rep := range step(st) {
			if rep.Kind == protocol.CheckHealth {
				health = append(health, rep)
			}
		}
	}
	if len(health) != 5 || health[4].State != protocol.CheckFailing || !health[4].Flapping || health[2].Flapping {
		t.Fatalf("flapping: %+v", health)
	}
	r.status.Store(http.StatusOK)
	for range 9 {
		n++
		if got := r.at(n); len(got) != 0 {
			t.Fatalf("a flapping check recovered early (after %v): %+v", n, got)
		}
	}
	n++
	if got := kinds(r.at(n)); !slices.Equal(got, []string{"health:ok"}) {
		t.Fatalf("after 10 good observations: %v", got)
	}
}

// A matching journal line fails its signature's check at once, with the line (redacted)
// and the lines before it; the same failure printed again is the same check and reports
// nothing; another failure is another check; a signature quiet for an interval is ok.
func TestLogMatchers(t *testing.T) {
	r := newRig(t, "panic:", "FATAL")
	r.sd.journal[unit] = [][]string{
		{"listening on :8080", "panic: dial db 10.0.0.5:5432: password " + secret + " rejected (attempt 1)"},
		{"retrying", "panic: dial db 10.0.0.5:5432: password " + secret + " rejected (attempt 2)"},
		{"FATAL out of memory"},
	}
	got := r.at(0)
	if len(got) != 1 || got[0].Kind != protocol.CheckLog || got[0].State != protocol.CheckFailing {
		t.Fatalf("first match: %+v", got)
	}
	l := got[0]
	if l.Signature != "panic: dial db <ip>: password "+redact.Mark+" rejected (attempt <n>)" ||
		l.Detail != "panic: dial db 10.0.0.5:5432: password "+redact.Mark+" rejected (attempt 1)" ||
		!strings.HasPrefix(l.LogTail, "listening on :8080\npanic: dial db") || strings.Contains(l.LogTail+l.Detail+l.Signature, secret) {
		t.Fatalf("log failure %+v", l)
	}
	if calls := r.sd.callsOf("journalctl"); len(calls) != 1 || !strings.Contains(calls[0], "--since=@1800000000") {
		t.Fatalf("the first read starts when the release did: %v", calls)
	}
	if got := r.at(0.5); len(got) != 0 {
		t.Fatalf("the same failure again reported %+v", got)
	}
	if calls := r.sd.callsOf("journalctl"); len(calls) != 2 || !strings.Contains(calls[1], "--after-cursor=c") {
		t.Fatalf("the next read goes on from the cursor: %v", calls)
	}
	got = r.at(1)
	var states []string
	for _, rep := range got {
		if rep.Kind == protocol.CheckLog {
			states = append(states, string(rep.State)+" "+rep.Signature)
		}
	}
	slices.Sort(states)
	if !slices.Equal(states, []string{"failing FATAL out of memory"}) {
		t.Fatalf("another failure: %v", states)
	}
	// An interval after the last panic line: that signature is ok; the FATAL one an
	// interval after its line.
	got = r.at(1.6)
	if len(got) != 1 || got[0].State != protocol.CheckOK || !strings.HasPrefix(got[0].Signature, "panic:") {
		t.Fatalf("quiet for an interval: %+v", got)
	}
	got = r.at(2.1)
	if len(got) != 1 || got[0].State != protocol.CheckOK || got[0].Signature != "FATAL out of memory" {
		t.Fatalf("quiet for an interval: %+v", got)
	}
}

// What a check reported and where the journal was read up to survive a restart: a
// failing check is not reported again, and reading goes on from the cursor.
func TestChecksSurviveARestart(t *testing.T) {
	r := newRig(t, "panic:")
	r.sd.journal[unit] = [][]string{{"panic: boom"}}
	if got := r.at(0); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	raw, err := os.ReadFile(filepath.Join(r.dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	var saved envChecks
	if err := json.Unmarshal(raw, &saved); err != nil || saved.Cursors[unit] == "" || len(saved.Checks) != 3 {
		t.Fatalf("saved %s (%v)", raw, err)
	}
	r.c = r.checker() // syred restarted
	r.sd.journal[unit] = [][]string{{"panic: boom"}}
	if got := r.at(0.3); len(got) != 0 {
		t.Fatalf("after a restart: %+v", got)
	}
	if calls := r.sd.callsOf("journalctl"); !strings.Contains(calls[len(calls)-1], "--after-cursor="+saved.Cursors[unit]) {
		t.Fatalf("read after a restart: %v", calls)
	}
}

// An environment with an operation in progress is left alone (the health gate judges a
// release being applied); a service that goes takes its checks with it.
func TestChecksFollowWhatRuns(t *testing.T) {
	r := newRig(t)
	r.deps[0].Busy = true
	r.at(0)
	if calls := r.sd.callsOf(""); len(calls) != 0 {
		t.Fatalf("a busy environment was checked: %v", calls)
	}
	r.deps[0].Busy = false
	r.at(1)
	r.at(2)
	r.deps[0].Services = nil
	r.at(3)
	raw, err := os.ReadFile(filepath.Join(r.dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"service":"api"`) {
		t.Fatalf("a removed service's checks stayed: %s", raw)
	}
	r.deps = nil
	r.at(4)
	if len(r.c.envs) != 0 {
		t.Fatal("an environment that runs nothing is still checked")
	}
}

// When another release starts (or the same one again after an apply that was rolled
// back), the journal is read from its start: what the services printed before, while
// the environment was busy, is not the release's.
func TestReleaseSwitchRestartsTheJournal(t *testing.T) {
	r := newRig(t, "panic:")
	r.sd.journal[unit] = [][]string{{"fine"}, {"fine"}}
	r.at(0)
	r.at(0.6)
	if calls := r.sd.callsOf("journalctl"); len(calls) != 2 || !strings.Contains(calls[1], "--after-cursor=") {
		t.Fatalf("reads %v", calls)
	}
	r.deps[0].Since = r.deps[0].Since.Add(time.Hour)
	r.at(1.2)
	calls := r.sd.callsOf("journalctl")
	if last := calls[len(calls)-1]; strings.Contains(last, "--after-cursor") || !strings.Contains(last, "--since=@1800003600") {
		t.Fatalf("read after a switch: %s", last)
	}
}

// What a service printed before its release started is not the release's; a message
// that is not UTF-8 comes as bytes and is read all the same.
func TestJournalEntriesBeforeTheReleaseAreSkipped(t *testing.T) {
	r := newRig(t, "panic:")
	r.deps[0].Since = time.Unix(1_800_000_002, 0) // after the fake's entries
	r.sd.journal[unit] = [][]string{{"panic: printed by the release before"}}
	if got := r.at(0); len(got) != 0 {
		t.Fatalf("an older release's line was taken: %+v", got)
	}
	var e journalEntry
	if err := json.Unmarshal([]byte(`{"__CURSOR":"c1","__REALTIME_TIMESTAMP":"1","MESSAGE":[112,97,110,105,99,58,255]}`), &e); err != nil || e.text() != "panic:?" {
		t.Fatalf("bytes message %q %v", e.text(), err)
	}
}
