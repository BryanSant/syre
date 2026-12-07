package incident_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/protocol"
)

func alert(state protocol.CheckState, labels map[string]string, at time.Time) incident.AlertReport {
	return incident.AlertReport{ProjectID: "proj-1", EnvironmentID: "env-stg", Service: "api", Source: "al7qk3m", Labels: labels,
		State: state, Detail: "HighErrorRate firing (Alertmanager): 5% of requests fail", IntervalMS: 60_000, ObservedAt: at}
}

// An alert is an incident like a failing check: kind alert, its labels the signature, the
// environment's current release its release. It rolls back a deploy in its watch window,
// files one issue, counts a repeat, and resolves once ok for resolve_after intervals. A
// machine cannot report one.
func TestAlertIsAnIncident(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t, incident.Config{WatchWindow: 10 * time.Minute})
	fin := t0.Add(-2 * time.Minute)
	w.deploys.deploys = []deploy.Deploy{{ID: "d2", SID: "dp2", ReleaseID: "rel-2", State: protocol.DeploySucceeded,
		Trigger: deploy.TriggerPromote, FinishedAt: &fin, CreatedAt: fin}}
	labels := map[string]string{"severity": "page", "alertname": "HighErrorRate", "job": "api"}
	if got := incident.AlertSignature(labels); got != `alertname="HighErrorRate" job="api" severity="page"` {
		t.Fatalf("signature %s", got)
	}
	inc, err := w.svc.ReportAlert(ctx, alert(protocol.CheckFailing, labels, w.at(0)))
	if err != nil {
		t.Fatal(err)
	}
	w.flush(t)
	inc, _ = w.svc.Get(ctx, inc.ID)
	if inc.Kind != protocol.CheckAlert || inc.ReleaseSID != "rl2" || inc.RepoID != "repo-api" || inc.MachineID != "alert:al7qk3m" ||
		inc.RolledBackSID != "dp2" || inc.IssueID == "" || inc.IntervalMS != 60_000 {
		t.Fatalf("incident %+v", inc)
	}
	bug := w.issues.bugs[0]
	if !strings.Contains(bug.Title, "api alert HighErrorRate in staging") || !strings.Contains(bug.Body, `Signature: `+"`"+`alertname="HighErrorRate"`) ||
		!strings.Contains(bug.Body, "5% of requests fail") {
		t.Fatalf("issue %q\n%s", bug.Title, bug.Body)
	}
	if v := w.svc.View(ctx, inc, true); len(v.Machines) != 1 || v.Machines[0].Machine != "alert source al7qk3m" {
		t.Fatalf("view machines %+v", v.Machines)
	}
	// A repeat counts; another label set is another incident.
	if again, _ := w.svc.ReportAlert(ctx, alert(protocol.CheckFailing, labels, w.at(time.Minute))); again.ID != inc.ID || again.Count != 2 {
		t.Fatalf("repeat %+v", again)
	}
	// Stopped firing: green, resolved after 3 intervals.
	if _, err := w.svc.ReportAlert(ctx, alert(protocol.CheckOK, labels, w.at(2*time.Minute))); err != nil {
		t.Fatal(err)
	}
	w.svc.Sweep(ctx, t0.Add(4*time.Minute))
	if cur, _ := w.svc.Get(ctx, inc.ID); cur.State != incident.StateOpen {
		t.Fatal("resolved before 3 intervals")
	}
	w.svc.Sweep(ctx, t0.Add(5*time.Minute+time.Second))
	if cur, _ := w.svc.Get(ctx, inc.ID); cur.State != incident.StateResolved {
		t.Fatalf("not resolved: %+v", cur)
	}
	if len(w.issues.bugs) != 1 {
		t.Fatalf("%d issues", len(w.issues.bugs))
	}

	rep := report(protocol.CheckFailing, "2", w.at(0))
	rep.Kind, rep.Signature = protocol.CheckAlert, "alertname=x"
	if _, err := w.svc.Report(ctx, "m1", rep); !errors.Is(err, incident.ErrInvalid) {
		t.Fatalf("a machine's alert: %v", err)
	}
	if _, err := w.svc.ReportAlert(ctx, incident.AlertReport{ProjectID: "proj-1", State: protocol.CheckFailing}); !errors.Is(err, incident.ErrInvalid) {
		t.Fatalf("an alert without a service: %v", err)
	}
}
