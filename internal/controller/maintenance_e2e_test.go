package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
)

// maintenanceIssues are the project's issues labelled maintenance.
func maintenanceIssues(t *testing.T, cs *chatServer, projectID string) []store.Issue {
	t.Helper()
	all, err := cs.st.ListIssues(context.Background(), store.IssueFilter{ProjectID: projectID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Issue
	for _, tk := range all {
		if slices.Contains(tk.Labels, maintenance.Label) {
			out = append(out, tk)
		}
	}
	return out
}

// answerDisk answers w's next maintenance.check with a disk of 100 GiB and free GiB free.
func answerDisk(t *testing.T, w *fakeWorker, free uint64) protocol.MaintenanceCheck {
	t.Helper()
	c, err := protocol.DecodePayload[protocol.MaintenanceCheck](w.expect(protocol.MsgMaintenanceCheck, 5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	w.send(protocol.MsgMaintenanceResult, protocol.MaintenanceResult{RunID: c.RunID, Kind: c.Kind,
		Measure:    protocol.MaintenanceMeasure{Disk: &protocol.DiskMeasure{Path: c.Disk.Path, TotalBytes: 100 << 30, FreeBytes: free << 30}},
		ObservedAt: time.Now().UTC()})
	return c
}

// TestMaintenanceEndToEnd: a person schedules a disk check of a machine; the hub's timer
// sends it over the link; the machine's answer crosses the fail threshold and files one
// issue (a chore in the backlog, labelled maintenance) with a pulse trigger; a repeat
// bumps the count and files nothing; recovery notes the issue and leaves it open.
func TestMaintenanceEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServerLogging(t, &lockedBuffer{})
	ctx := context.Background()
	browser := cs.dialBrowser(t)
	vps := cs.connectWorker(t, testWorkerInfo("w-vps", "vps"), nil, "w-vps")
	f := newPipelineFixture(t, cs.st, "w-vps")
	api := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	// Refused: a misspelt threshold, a kind that needs a machine on the hub.
	api(http.MethodPost, "/api/maintenance", map[string]any{"project": "Factory", "kind": "disk", "machine": "vps",
		"disk": map[string]any{"fail_pct": 90}}, http.StatusBadRequest)
	api(http.MethodPost, "/api/maintenance", map[string]any{"project": "Factory", "kind": "updates"}, http.StatusBadRequest)

	var sch maintenance.ScheduleView
	_ = json.Unmarshal(api(http.MethodPost, "/api/maintenance", map[string]any{"project": "Factory", "kind": "disk", "machine": "vps",
		"interval": "6h", "disk": map[string]any{"path": "/srv"}}, http.StatusCreated), &sch)
	if !strings.HasPrefix(sch.SID, "sc") || sch.Disk == nil || sch.Disk.FailPercent != 95 || sch.Interval != "6h" || sch.Machine != "vps" ||
		sch.CreatedBy != "local" || sch.What != "disk /srv on vps" {
		t.Fatalf("schedule = %+v", sch)
	}
	api(http.MethodPost, "/api/maintenance", map[string]any{"project": "Factory", "kind": "disk", "machine": "w-vps",
		"disk": map[string]any{"path": "/srv"}}, http.StatusConflict)

	// The timer sends it to the machine at once; 3 GiB free of 100 fails.
	c := answerDisk(t, vps, 3)
	if c.Kind != protocol.MaintenanceDisk || c.Disk.Path != "/srv" {
		t.Fatalf("check = %+v", c)
	}
	var issues []store.Issue
	waitFor(t, 5*time.Second, "the maintenance issue", func() bool {
		flushEvents(t, cs.testHub)
		issues = maintenanceIssues(t, cs, f.proj.ID)
		return len(issues) == 1 && len(pulseTriggers(t, cs, protocol.PulseTriggerMaintenanceTripped)) == 1
	})
	iss := issues[0]
	if iss.Kind != store.IssueKindChore || iss.Status != store.IssueStatusBacklog || iss.Priority != "P1" ||
		!strings.Contains(iss.Title, "Maintenance: disk /srv on vps fails") || !strings.Contains(iss.Body, "/srv 97.0% used, 3.0 GiB free") ||
		!strings.Contains(iss.Body, "## Recent results") {
		t.Fatalf("issue = %+v", iss)
	}
	pulse := cs.h.buildBoardPulse(ctx, pulseTriggers(t, cs, protocol.PulseTriggerMaintenanceTripped)).Text()
	if !strings.Contains(pulse, "maintenance check failed: disk /srv on vps ("+sch.SID+")") || !strings.Contains(pulse, "filed "+store.IssueDisplayID(iss)) {
		t.Fatalf("pulse:\n%s", pulse)
	}
	tokenbudgettest.Assert(t, "pulse_with_maintenance_tripped", pulse, tokenbudget.Pulse)
	expectWhere(t, browser, protocol.MsgFleetUpdate, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.FleetUpdatePayload](env)
		return p.Kind == protocol.FleetKindMaintenance && strings.Contains(string(env.Payload), `"verdict":"fail"`) && strings.Contains(string(env.Payload), sch.SID)
	})

	// Run again: still failing. The count goes up; nothing else.
	api(http.MethodPost, "/api/maintenance/"+sch.SID+"/run", nil, http.StatusAccepted)
	answerDisk(t, vps, 2)
	waitFor(t, 5*time.Second, "the repeat", func() bool {
		s, _ := cs.h.mods.maintenance.Get(ctx, sch.SID)
		return s.Count == 2
	})
	flushEvents(t, cs.testHub)
	if n := len(maintenanceIssues(t, cs, f.proj.ID)); n != 1 || len(pulseTriggers(t, cs, protocol.PulseTriggerMaintenanceTripped)) != 1 {
		t.Fatalf("a repeat filed again: %d issues", n)
	}
	if cm, _ := cs.st.ListIssueComments(ctx, iss.ID); len(cm) != 0 {
		t.Fatalf("a repeat commented: %+v", cm)
	}

	// Recovered: a note on the issue, which stays open.
	api(http.MethodPost, "/api/maintenance/"+sch.SID+"/run", nil, http.StatusAccepted)
	answerDisk(t, vps, 60)
	var notes []store.IssueComment
	waitFor(t, 5*time.Second, "the recovery note", func() bool {
		flushEvents(t, cs.testHub)
		notes, _ = cs.st.ListIssueComments(ctx, iss.ID)
		return len(notes) == 1
	})
	if !strings.Contains(notes[0].Body, "recovered") || !strings.Contains(notes[0].Body, "does not close this issue") {
		t.Fatalf("note = %q", notes[0].Body)
	}
	if got, _ := cs.st.GetIssue(ctx, iss.ID); got.Status != store.IssueStatusBacklog {
		t.Fatalf("the issue moved: %s", got.Status)
	}
	var detail maintenance.ScheduleView
	_ = json.Unmarshal(api(http.MethodGet, "/api/maintenance/"+sch.SID, nil, http.StatusOK), &detail)
	if detail.Verdict != maintenance.VerdictOK || detail.TrippedAt != nil || detail.IssueRef != store.IssueDisplayID(iss) || len(detail.Recent) != 3 ||
		detail.Recent[0].Verdict != maintenance.VerdictOK || detail.Recent[2].Verdict != maintenance.VerdictFail {
		t.Fatalf("detail = %+v", detail)
	}
	var list []maintenance.ScheduleView
	_ = json.Unmarshal(api(http.MethodGet, "/api/maintenance?project=Factory&verdict=ok", nil, http.StatusOK), &list)
	if len(list) != 1 || list[0].Project != "Factory" {
		t.Fatalf("list = %+v", list)
	}
	var results []maintenance.Result
	_ = json.Unmarshal(api(http.MethodGet, "/api/maintenance/"+sch.SID+"/results?limit=2", nil, http.StatusOK), &results)
	if len(results) != 2 || results[0].Measure.Disk == nil {
		t.Fatalf("results = %+v", results)
	}

	// A change and a delete; the issue stays.
	var changed maintenance.ScheduleView
	_ = json.Unmarshal(api(http.MethodPatch, "/api/maintenance/"+sch.SID, map[string]any{"interval": "1d", "enabled": false,
		"disk": map[string]any{"path": "/srv", "warn_percent": 70, "fail_percent": 80}}, http.StatusOK), &changed)
	if changed.Interval != "1d" || changed.Enabled || changed.Disk.FailPercent != 80 {
		t.Fatalf("changed = %+v", changed)
	}
	api(http.MethodPatch, "/api/maintenance/"+sch.SID, map[string]any{"tls": map[string]any{"address": "example.com"}}, http.StatusBadRequest)
	api(http.MethodDelete, "/api/maintenance/"+sch.SID, nil, http.StatusNoContent)
	api(http.MethodGet, "/api/maintenance/"+sch.SID, nil, http.StatusNotFound)
	if n := len(maintenanceIssues(t, cs, f.proj.ID)); n != 1 {
		t.Fatalf("issues after the delete: %d", n)
	}
}

// TestMaintenanceRefusesMCPCredentials: what runs on machines is a person's to decide;
// MCP credentials never reach the maintenance routes.
func TestMaintenanceRefusesMCPCredentials(t *testing.T) {
	t.Parallel()
	_, base := newAuthTestServer(t)
	tok := mintMCPCredential(t, base, testRecoveryKey)
	if resp, raw := call(t, http.MethodPost, base+"/api/maintenance", tok, nil, `{"project":"Factory","kind":"updates","machine":"x"}`, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("MCP credential: %d %s, want 403", resp.StatusCode, raw)
	}
	if resp, raw := call(t, http.MethodGet, base+"/api/maintenance/scabcde", testRecoveryKey, nil, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a person reading an unknown schedule: %d %s", resp.StatusCode, raw)
	}
}
