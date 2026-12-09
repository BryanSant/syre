package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
)

// checkState sends a check.state from the staging machine: api's health check, on rel.
func checkState(w *fakeWorker, rel deploy.Release, state protocol.CheckState, at time.Time) {
	rep := protocol.CheckReport{Project: "Factory", Environment: "staging", Service: "api", ReleaseID: rel.ID, ReleaseSID: rel.SID,
		Kind: protocol.CheckHealth, State: state, IntervalMS: 50, ObservedAt: at}
	if state == protocol.CheckFailing {
		rep.Detail = "GET http://127.0.0.1:8080/healthz answered 500"
		rep.LogTail = "starting release " + rel.SID + "\npanic: dial db: password " + stagingSecret + " rejected\n"
	}
	w.send(protocol.MsgCheckState, rep)
}

// incidentIssues are the project's issues labelled incident.
func incidentIssues(t *testing.T, cs *chatServer, projectID string) []store.Issue {
	t.Helper()
	all, err := cs.st.ListIssues(context.Background(), store.IssueFilter{ProjectID: projectID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Issue
	for _, tk := range all {
		if slices.Contains(tk.Labels, incident.Label) {
			out = append(out, tk)
		}
	}
	return out
}

// waitIncident waits until the project's one incident satisfies ok and returns it.
func waitIncident(t *testing.T, cs *chatServer, what string, ok func(incident.Incident) bool) incident.Incident {
	t.Helper()
	var inc incident.Incident
	waitFor(t, 5*time.Second, what, func() bool {
		flushEvents(t, cs.testHub)
		list, _ := cs.h.mods.incidents.List(context.Background(), incident.Filter{})
		if len(list) != 1 {
			return false
		}
		inc = list[0]
		return ok(inc)
	})
	return inc
}

// The closed loop on the hub (docs/design/factory.md, "Checks and incidents"): a release
// that reached staging fails its health check there inside its deploy's watch window. The
// deploy is rolled back first (no approval), then an incident files one bug issue (label
// incident, the repo bound, the check, the redacted log tail, the recent deploys with
// their commits). A repeat counts and files nothing. The check green for 3 intervals
// resolves it, and the issue gets a note but stays open. Its fix lands, is released and
// deployed, and the same failure comes back on that release: the loop guard holds the
// issue for a person instead of sending it back to Autopilot. No secret value reaches
// anything an agent or the issue reads.
func TestIncidentEndToEnd(t *testing.T) {
	t.Parallel()
	logs := &lockedBuffer{}
	cs := newChatServerLogging(t, logs)
	ctx := context.Background()
	devInfo := testWorkerInfo("w-dev", "dev")
	devInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		Checkouts: []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: "example.com/acme/api"}}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	stage := cs.connectWorker(t, testWorkerInfo("w-stage", "stage"), nil, "w-stage")
	for id, pol := range map[string]string{
		"w-dev":   `{"role":"interactive","allowed_work":["chat","task","issue"]}`,
		"w-stage": `{"role":"dedicated","allowed_work":["deploy"]}`,
	} {
		if err := cs.st.SetWorkerPolicy(ctx, id, pol); err != nil {
			t.Fatal(err)
		}
	}
	stageD := newFakeDeployer(t, stage)
	f := newPipelineFixture(t, cs.st, "w-dev")
	const (
		sha1 = "1111aaaa2222bbbb3333cccc4444dddd5555eeee"
		sha2 = "2222aaaa2222bbbb3333cccc4444dddd5555eeee"
		sha3 = "3333aaaa2222bbbb3333cccc4444dddd5555eeee"
	)
	var devRuns atomic.Int32
	stop := answerMerges(dev, sha1, &devRuns)
	defer stop()
	rest := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging deploy.EnvironmentView
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging)
	rest(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "stage"}, http.StatusOK)
	rest(http.MethodPut, "/api/environments/"+staging.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": stagingSecret}}, http.StatusOK)

	// Two releases reach staging; the second is the one that breaks.
	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.task.ID+"/review", map[string]any{"decision": "approved"}); code != http.StatusOK {
		t.Fatalf("approve review: %d %s", code, raw)
	}
	passRun(t, cs, build, sha1, bytes.Repeat([]byte("\x7fELF api v1 "), 1000))
	d1 := waitDeploy(t, cs, staging.ID, protocol.DeploySucceeded)
	release := func(sha string, body []byte) (deploy.Release, deploy.Deploy) {
		t.Helper()
		if _, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, Ref: "main", SHA: sha, Trigger: pipeline.TriggerMerge}); err != nil {
			t.Fatal(err)
		}
		passRun(t, cs, build, sha, body)
		// The deploy that brought this commit's release: the environment's latest deploy
		// may still be an earlier one (a rollback succeeds too) until this one is asked for.
		var d deploy.Deploy
		var rel deploy.Release
		waitFor(t, 5*time.Second, "release "+sha[:4]+" in staging", func() bool {
			d = waitDeploy(t, cs, staging.ID, protocol.DeploySucceeded)
			r, err := cs.h.mods.deploys.Release(ctx, d.ReleaseID)
			if err != nil {
				t.Fatal(err)
			}
			rel = r
			return d.Trigger != deploy.TriggerRollback && len(rel.Repos) == 1 && rel.Repos[0].SHA == sha
		})
		return rel, d
	}
	rel1, err := cs.h.mods.deploys.Release(ctx, d1.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	rel2, d2 := release(sha2, bytes.Repeat([]byte("\x7fELF api v2 "), 1000))

	// Its health check fails inside the deploy's watch window.
	checkState(stage, rel2, protocol.CheckFailing, time.Now())
	inc := waitIncident(t, cs, "an incident filed its issue", func(i incident.Incident) bool { return i.IssueID != "" })
	if inc.State != incident.StateOpen || inc.Count != 1 || inc.RolledBackID != d2.ID || inc.RollbackSID == "" || inc.RepoID != f.repo.ID {
		t.Fatalf("incident %+v", inc)
	}
	// Rolled back first: the rollback deploy was asked for before the issue was filed,
	// needed no approval, and staging runs the first release again.
	rb := waitDeploy(t, cs, staging.ID, protocol.DeploySucceeded)
	if rb.ID != inc.RollbackID || rb.Trigger != deploy.TriggerRollback || rb.ReleaseID != rel1.ID || rb.Approver != "" ||
		rb.Requester != "incident "+inc.SID {
		t.Fatalf("rollback deploy %+v", rb)
	}
	if a := stageD.applied(); len(a) != 3 || a[2].ReleaseSID != rel1.SID {
		t.Fatalf("staging applies %+v", a)
	}
	issues := incidentIssues(t, cs, f.proj.ID)
	if len(issues) != 1 {
		t.Fatalf("incident issues %+v", issues)
	}
	bug := issues[0]
	if bug.ID != inc.IssueID || bug.Kind != store.IssueKindBug || bug.Status != store.IssueStatusReady || !rb.CreatedAt.Before(bug.CreatedAt.Add(time.Millisecond)) {
		t.Fatalf("issue %+v (rollback asked at %v)", bug, rb.CreatedAt)
	}
	if bs, _ := cs.st.ListIssueRepoBindings(ctx, bug.ID); len(bs) != 1 || bs[0].RepoID != f.repo.ID {
		t.Fatalf("bindings %+v", bs)
	}
	for _, want := range []string{"Syre filed this issue for incident " + inc.SID, "Check: health of service `api` in staging: GET http://127.0.0.1:8080/healthz answered 500",
		"Release: " + rel2.SID, "Rolled back: deploy " + d2.SID, "```text\nstarting release " + rel2.SID, "password " + deploy.Redacted + " rejected",
		"## Recent deploys of staging", rel2.SID + " (api@" + sha2[:12] + ")", rel1.SID + " (api@" + sha1[:12] + ")"} {
		if !strings.Contains(bug.Body, want) {
			t.Fatalf("issue body lacks %q:\n%s", want, bug.Body)
		}
	}
	tl, _ := cs.h.mods.incidents.Timeline(ctx, inc.ID, 10)
	if len(tl) != 3 || tl[0].Kind != incident.TimelineOpened || tl[1].Kind != incident.TimelineRolledBack || tl[2].Kind != incident.TimelineFiled {
		t.Fatalf("timeline %+v", tl)
	}

	// The Orchestrator is told, and can look.
	opened := pulseTriggers(t, cs, protocol.PulseTriggerIncidentOpened)
	pulseText := cs.h.buildBoardPulse(ctx, opened).Text()
	if len(opened) != 1 || !strings.Contains(pulseText, "Trigger: incident: api health in staging ("+inc.SID+"); rolled back "+d2.SID+"; filed "+inc.IssueRef) {
		t.Fatalf("pulse (%d triggers):\n%s", len(opened), pulseText)
	}
	tokenbudgettest.Assert(t, "pulse_with_incident_opened", pulseText, tokenbudget.Pulse)
	direct, remote := schedSessions(t, cs)
	list, listRemote, _, _ := callBoth(t, direct, remote, "inspect", map[string]any{"kind": "incident", "target": "Factory"})
	for _, text := range []string{list, listRemote} {
		if !strings.Contains(text, inc.SID+" api health in staging ×1") || !strings.Contains(text, inc.IssueRef) || !strings.Contains(text, "rolled back "+d2.SID) {
			t.Fatalf("inspect incident project:\n%s", text)
		}
	}
	tokenbudgettest.Assert(t, "inspect_incident_project", list, tokenbudget.Digest)
	one, _, _, _ := callBoth(t, direct, remote, "inspect", map[string]any{"kind": "incident", "target": inc.SID})
	for _, want := range []string{"incident: " + inc.SID + " Factory: api health in staging", "state: open, ×1", "issue: " + inc.IssueRef,
		"timeline:", "rolled_back: deploy " + d2.SID, "log tail:", deploy.Redacted} {
		if !strings.Contains(one, want) {
			t.Fatalf("inspect incident lacks %q:\n%s", want, one)
		}
	}
	tokenbudgettest.Assert(t, "inspect_incident", one, tokenbudget.Digest)
	if _, _, dErr, rErr := callBoth(t, direct, remote, "inspect", map[string]any{"kind": "incident"}); !dErr || !rErr {
		t.Fatal("inspect kind=incident without a target answered")
	}

	// A repeat counts and files nothing.
	checkState(stage, rel2, protocol.CheckFailing, time.Now())
	inc = waitIncident(t, cs, "the repeat counted", func(i incident.Incident) bool { return i.Count == 2 })
	if n := len(incidentIssues(t, cs, f.proj.ID)); n != 1 || len(pulseTriggers(t, cs, protocol.PulseTriggerIncidentOpened)) != 1 {
		t.Fatalf("a repeat filed again: %d issues", n)
	}

	// Green for 3 intervals: resolved, and the issue gets a note but stays open.
	green := time.Now()
	checkState(stage, rel1, protocol.CheckOK, green)
	waitIncident(t, cs, "green", func(i incident.Incident) bool { return i.GreenSince != nil })
	cs.h.mods.incidents.Sweep(ctx, green.Add(149*time.Millisecond))
	if cur, _ := cs.h.mods.incidents.Get(ctx, inc.ID); cur.State != incident.StateOpen {
		t.Fatal("resolved before 3 intervals")
	}
	cs.h.mods.incidents.Sweep(ctx, green.Add(150*time.Millisecond))
	inc = waitIncident(t, cs, "resolved", func(i incident.Incident) bool { return i.State == incident.StateResolved })
	waitFor(t, 5*time.Second, "the resolution's note", func() bool {
		flushEvents(t, cs.testHub)
		cms, _ := cs.st.ListIssueComments(ctx, inc.IssueID)
		return slices.ContainsFunc(cms, func(c store.IssueComment) bool { return strings.Contains(c.Body, "Incident "+inc.SID+" resolved") })
	})
	if tk, _ := cs.st.GetIssue(ctx, inc.IssueID); tk.Status != store.IssueStatusReady {
		t.Fatalf("the issue was closed: %s", tk.Status)
	}
	waitFor(t, 5*time.Second, "incident_resolved pulse trigger", func() bool {
		flushEvents(t, cs.testHub)
		return len(pulseTriggers(t, cs, protocol.PulseTriggerIncidentResolved)) == 1
	})
	resolvedPulse := cs.h.buildBoardPulse(ctx, pulseTriggers(t, cs, protocol.PulseTriggerIncidentResolved)).Text()
	tokenbudgettest.Assert(t, "pulse_with_incident_resolved", resolvedPulse, tokenbudget.Pulse)

	// REST for the Ship view.
	var views []incident.IncidentView
	if err := json.Unmarshal(rest(http.MethodGet, "/api/incidents?project=Factory&state=resolved", nil, http.StatusOK), &views); err != nil ||
		len(views) != 1 || views[0].SID != inc.SID || views[0].Project != "Factory" {
		t.Fatalf("incident list %+v %v", views, err)
	}
	var detail incident.IncidentView
	if err := json.Unmarshal(rest(http.MethodGet, "/api/incidents/"+inc.SID, nil, http.StatusOK), &detail); err != nil ||
		len(detail.Timeline) != 4 || len(detail.Machines) != 1 || detail.Machines[0].Machine != "stage" || detail.Machines[0].State != protocol.CheckOK {
		t.Fatalf("incident detail %+v %v", detail, err)
	}
	rest(http.MethodGet, "/api/incidents?state=sad", nil, http.StatusBadRequest)
	rest(http.MethodGet, "/api/incidents/nc00000", nil, http.StatusNotFound)

	// The fix: Autopilot delivers the issue (the merge names it), it is released and
	// deployed; the same failure comes back on that release. The deploy is rolled back
	// again, and the issue is held for a person, not sent back to Autopilot.
	tk, _ := cs.st.GetIssue(ctx, inc.IssueID)
	tk.Status = store.IssueStatusDone
	if _, err := cs.st.UpdateIssue(ctx, tk); err != nil {
		t.Fatal(err)
	}
	cs.h.publish(ctx, events.MergeLanded{ProjectID: f.proj.ID, RepoID: f.repo.ID, IssueID: inc.IssueID, Branch: "main", SHA: sha3})
	waitFor(t, 5*time.Second, "the fix recorded", func() bool {
		flushEvents(t, cs.testHub)
		fx, _ := cs.h.mods.incidents.Fixes(ctx, inc.ID)
		return len(fx) == 1 && fx[0].SHA == sha3
	})
	rel3, d3 := release(sha3, bytes.Repeat([]byte("\x7fELF api v3 "), 1000))
	checkState(stage, rel3, protocol.CheckFailing, time.Now())
	inc = waitIncident(t, cs, "the loop guard", func(i incident.Incident) bool { return i.Responded == 2 })
	if inc.State != incident.StateOpen || inc.Opens != 2 || inc.Decision != incident.DecisionLoopGuard || inc.RolledBackID != d3.ID {
		t.Fatalf("reopened %+v", inc)
	}
	if n := len(incidentIssues(t, cs, f.proj.ID)); n != 1 {
		t.Fatalf("a reopening filed another issue: %d", n)
	}
	holds, _ := cs.st.ListHolds(ctx, store.HoldFilter{ActiveOnly: true, IssueID: inc.IssueID})
	if len(holds) != 1 || !strings.Contains(holds[0].Summary, "carries its fix (commit "+sha3[:12]+")") {
		t.Fatalf("holds %+v", holds)
	}
	tk, _ = cs.st.GetIssue(ctx, inc.IssueID)
	dispatchable := func() bool {
		ds, err := cs.st.ListDispatchableIssues(ctx, f.proj.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(ds, func(x store.Issue) bool { return x.ID == inc.IssueID })
	}
	if tk.Status != store.IssueStatusReady || dispatchable() {
		t.Fatalf("the held issue is %s, dispatchable %v", tk.Status, dispatchable())
	}
	// The reopening's pulse trigger is the subscriber's to the response, which the loop
	// guard's wait saw recorded before its event was delivered.
	flushEvents(t, cs.testHub)
	heldPulse := cs.h.buildBoardPulse(ctx, pulseTriggers(t, cs, protocol.PulseTriggerIncidentOpened)[:1]).Text()
	if !strings.Contains(heldPulse, "reopened; rolled back "+d3.SID+"; its release has the fix: "+inc.IssueRef+" held, a person decides") {
		t.Fatalf("pulse:\n%s", heldPulse)
	}
	// A person releases the hold: Autopilot may take it again.
	if _, err := cs.h.releaseHold(cause.With(ctx, store.Cause{Actor: store.ActorUser, ActorID: "local", Source: "ui", Confidence: store.ConfidenceCertain}),
		holds[0].ID, "try once more"); err != nil {
		t.Fatal(err)
	}
	if !dispatchable() {
		t.Fatal("the issue is not dispatchable once the hold is released")
	}

	// No secret value reached anything an agent or the issue reads.
	var seen []string
	add := func(what, text string) { seen = append(seen, what+":\n"+text) }
	all, _ := cs.st.ListIssues(ctx, store.IssueFilter{ProjectID: f.proj.ID, Limit: 100})
	for _, tk := range all {
		add("issue "+tk.SID, tk.Title+"\n"+tk.Body)
		cms, _ := cs.st.ListIssueComments(ctx, tk.ID)
		for _, c := range cms {
			add("comment on "+tk.SID, c.Body)
		}
	}
	for _, target := range []string{"Factory", inc.SID} {
		d, r, _, _ := callBoth(t, direct, remote, "inspect", map[string]any{"kind": "incident", "target": target})
		add("inspect incident "+target, d+"\n"+r)
	}
	allPulse, _ := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Limit: 500})
	add("pulse", cs.h.buildBoardPulse(ctx, allPulse).Text())
	for _, e := range allPulse {
		add("fleet event", e.Summary+" "+e.MetaJSON)
	}
	add("GET incidents", string(rest(http.MethodGet, "/api/incidents", nil, http.StatusOK)))
	add("GET incident", string(rest(http.MethodGet, "/api/incidents/"+inc.SID, nil, http.StatusOK)))
	add("hub log", logs.String())
	for _, text := range seen {
		if strings.Contains(text, stagingSecret) {
			t.Errorf("a secret value reached %s", text[:min(len(text), 2000)])
		}
	}
}
