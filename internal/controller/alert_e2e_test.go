package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/alert"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/protocol"
)

// amFiring is an Alertmanager API v2 answer with one active alert for service api in
// staging.
const amFiring = `[{"annotations":{"summary":"api answers 5xx to 7% of requests"},"endsAt":"2026-12-06T15:04:00.000Z",
"fingerprint":"0a1b2c3d4e5f6071","receivers":[{"name":"team"}],"startsAt":"2026-12-06T14:58:00.000Z",
"status":{"inhibitedBy":[],"silencedBy":[],"state":"active"},"updatedAt":"2026-12-06T14:59:00.000Z",
"generatorURL":"http://prometheus:9090/graph","labels":{"alertname":"HighErrorRate","env":"staging","service":"api","severity":"page"}}]`

// TestAlertSourceEndToEnd (docs/design/alerts.md): a person points the hub at a fake
// Alertmanager; a poll finds an alert firing for api in staging, which opens an incident
// of kind alert and files one bug issue; polls that see it again file nothing; once it
// stops firing the incident goes green and resolves by the usual rule, and the issue gets
// a note. The source's password is sealed and never shown.
func TestAlertSourceEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServerLogging(t, &lockedBuffer{})
	ctx := context.Background()
	cs.connectWorker(t, testWorkerInfo("w-dev", "dev"), nil, "w-dev")
	f := newPipelineFixture(t, cs.st, "w-dev")
	api := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging deploy.EnvironmentView
	_ = json.Unmarshal(api(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging)

	var firing atomic.Bool
	var polls atomic.Int32
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "syre" || p != "am-password" || r.URL.Path != "/api/v2/alerts" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		polls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if firing.Load() {
			_, _ = w.Write([]byte(amFiring))
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer am.Close()
	firing.Store(true)

	var src alert.AlertSource
	raw := api(http.MethodPost, "/api/alert-sources", map[string]any{"project": "Factory", "name": "staging alertmanager", "kind": "alertmanager",
		"url": am.URL, "environment": "staging", "interval": "15s", "username": "syre", "password": "am-password",
		"routes": []map[string]any{{"match": []map[string]any{{"label": "severity", "op": "=~", "value": "page|critical"}}}}}, http.StatusCreated)
	_ = json.Unmarshal(raw, &src)
	if src.EnvironmentID != staging.ID || !src.HasSecret || strings.Contains(string(raw), "am-password") {
		t.Fatalf("source %s", raw)
	}
	api(http.MethodPost, "/api/alert-sources", map[string]any{"project": "Factory", "name": "x", "kind": "pagerduty", "url": am.URL, "environment": "staging"}, http.StatusBadRequest)

	// A poll (the loop's, or a person's) opens the incident and files its issue.
	api(http.MethodPost, "/api/alert-sources/"+src.SID+"/poll", nil, http.StatusOK)
	inc := waitIncident(t, cs, "the alert filed its issue", func(i incident.Incident) bool { return i.IssueID != "" })
	if inc.Kind != protocol.CheckAlert || inc.Service != "api" || inc.EnvironmentID != staging.ID || inc.MachineID != incident.AlertReporter+src.SID ||
		inc.Signature != `alertname="HighErrorRate" env="staging" service="api" severity="page"` {
		t.Fatalf("incident %+v", inc)
	}
	issues := incidentIssues(t, cs, f.proj.ID)
	if len(issues) != 1 || !strings.Contains(issues[0].Title, "api alert HighErrorRate in staging") ||
		!strings.Contains(issues[0].Body, "api answers 5xx to 7% of requests") || strings.Contains(issues[0].Body, "am-password") {
		t.Fatalf("issues %+v", issues)
	}
	// Seen again: nothing more.
	api(http.MethodPost, "/api/alert-sources/"+src.SID+"/poll", nil, http.StatusOK)
	flushEvents(t, cs.testHub)
	if again, _ := cs.h.mods.incidents.Get(ctx, inc.ID); again.Count != 1 || len(incidentIssues(t, cs, f.proj.ID)) != 1 {
		t.Fatalf("a repeat poll: %+v", again)
	}
	var view struct {
		Source alert.AlertSource `json:"source"`
		Firing []alert.Firing    `json:"firing"`
	}
	_ = json.Unmarshal(api(http.MethodGet, "/api/alert-sources/"+src.SID, nil, http.StatusOK), &view)
	if view.Source.Firing != 1 || len(view.Firing) != 1 || view.Firing[0].IncidentID != inc.ID || view.Source.LastOKAt == nil {
		t.Fatalf("view %+v", view)
	}

	// It stops firing: green now, resolved once green for 3 of the source's intervals.
	firing.Store(false)
	api(http.MethodPost, "/api/alert-sources/"+src.SID+"/poll", nil, http.StatusOK)
	green, _ := cs.h.mods.incidents.Get(ctx, inc.ID)
	if green.GreenSince == nil || green.State != incident.StateOpen {
		t.Fatalf("green %+v", green)
	}
	cs.h.mods.incidents.Sweep(ctx, green.GreenSince.Add(46*time.Second))
	resolved := waitIncident(t, cs, "the incident resolved", func(i incident.Incident) bool { return i.State == incident.StateResolved })
	if resolved.IssueID != inc.IssueID {
		t.Fatalf("resolved %+v", resolved)
	}
	if polls.Load() < 3 {
		t.Fatalf("%d polls", polls.Load())
	}

	// Deleting the source; the list shows no secret.
	if raw := api(http.MethodGet, "/api/alert-sources?project=Factory", nil, http.StatusOK); strings.Contains(string(raw), "am-password") || !strings.Contains(string(raw), src.SID) {
		t.Fatalf("list %s", raw)
	}
	api(http.MethodDelete, "/api/alert-sources/"+src.SID, nil, http.StatusOK)
	api(http.MethodGet, "/api/alert-sources/"+src.SID, nil, http.StatusNotFound)
}

// TestAlertsAndRegistriesRefuseMCPCredentials: where alerts come from and where images go,
// with what credential, are a person's to decide; MCP credentials never reach them.
func TestAlertsAndRegistriesRefuseMCPCredentials(t *testing.T) {
	t.Parallel()
	_, base := newAuthTestServer(t)
	tok := mintMCPCredential(t, base, testRecoveryKey)
	for _, rq := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/alert-sources", ""},
		{http.MethodPost, "/api/alert-sources", `{"project":"Factory"}`},
		{http.MethodGet, "/api/registries", ""},
		{http.MethodPut, "/api/registries/docker.io/credential", `{"username":"x","token":"y"}`},
		{http.MethodPost, "/api/projects/Factory/push-targets", `{"image":"api","repository":"ghcr.io/x/api"}`},
	} {
		if resp, raw := call(t, rq.method, base+rq.path, tok, nil, rq.body, nil); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("MCP credential on %s %s: %d %s, want 403", rq.method, rq.path, resp.StatusCode, raw)
		}
	}
	if resp, raw := call(t, http.MethodGet, base+"/api/alert-sources/alabcde", testRecoveryKey, nil, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a person reading an unknown source: %d %s", resp.StatusCode, raw)
	}
}
