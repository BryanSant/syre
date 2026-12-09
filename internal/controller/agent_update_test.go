package controller

import (
	"context"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/agentupdate"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The agent update service's own behaviour is tested in internal/agentupdate; these
// tests run it through the hub: its machine messages over a real link, its closing an
// agent to scheduling, its rollback pin reaching the machine with its directives, and
// its REST routes.

// TestAgentUpdateClosesTheAgentToScheduling: while a machine updates an agent, the
// scheduler leaves that agent off it (its other agents carry on), and the machine's
// report that it finished gives it back.
func TestAgentUpdateClosesTheAgentToScheduling(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	info := testWorkerInfo("w-1", "devbox")
	info.Agents = []string{"claude", "codex"}
	fw := th.dialWorker(t, info, nil)
	waitFor(t, 5*time.Second, "w-1 to link", func() bool { return th.h.IsWorkerConnected("w-1") })
	agentsOf := func() []string {
		for _, w := range th.h.schedulingWorkers(ctx) {
			if w.ID == "w-1" {
				return w.Agents
			}
		}
		return nil
	}

	fw.send(protocol.MsgWorkerAgentUpdateStatus, protocol.WorkerAgentUpdateStatus{Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateChecking})
	waitFor(t, 5*time.Second, "claude to close on w-1", func() bool { return th.h.agentUpdates.Closed("w-1", "claude") })
	if got := agentsOf(); !slices.Equal(got, []string{"codex"}) {
		t.Fatalf("schedulingWorkers agents of w-1 = %v, want only [codex]", got)
	}

	fw.send(protocol.MsgWorkerAgentUpdateStatus, protocol.WorkerAgentUpdateStatus{
		Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateUpdated, OldVersion: "1.0.0", NewVersion: "1.1.0", Method: protocol.AgentUpdateNative,
	})
	waitFor(t, 5*time.Second, "claude to reopen on w-1", func() bool { return !th.h.agentUpdates.Closed("w-1", "claude") })
	if got := agentsOf(); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Fatalf("schedulingWorkers agents of w-1 = %v, want both back", got)
	}
}

// TestAgentUpdateRollbackPinsTheMachine: a machine that rolled back gets the agent
// pinned to the restored version in its policy, audited as a policy change and pushed to
// it with its directives.
func TestAgentUpdateRollbackPinsTheMachine(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	info := testWorkerInfo("w-a", "alpha")
	info.Agents = []string{"claude"}
	fw := th.dialWorker(t, info, nil)
	waitFor(t, 5*time.Second, "w-a to link", func() bool { return th.h.IsWorkerConnected("w-a") })

	fw.send(protocol.MsgWorkerAgentUpdateStatus, protocol.WorkerAgentUpdateStatus{
		Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateRolledBack,
		OldVersion: "2.1.0", NewVersion: "2.2.0", Method: protocol.AgentUpdateNative,
		Error: "failed its health check: --help exited 1",
	})
	deadline := time.Now().Add(waitTimeout(5 * time.Second))
	for {
		p, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](fw.expect(protocol.MsgWorkerDirectives, time.Until(deadline)))
		if err != nil {
			t.Fatal(err)
		}
		if p.AgentPins[protocol.AgentCLIClaude] == "2.1.0" {
			break
		}
	}
	w, err := th.st.GetWorker(ctx, "w-a")
	if err != nil {
		t.Fatal(err)
	}
	if pol := workerPolicy(w); pol == nil || !maps.Equal(pol.AgentUpdatePin, protocol.AgentPins{protocol.AgentCLIClaude: "2.1.0"}) {
		t.Fatalf("w-a policy = %+v, want claude pinned to 2.1.0", pol)
	}
	waitFor(t, 5*time.Second, "the policy change's audit row", func() bool {
		rows, _ := th.st.ListAudit(ctx, store.AuditFilter{Action: AuditMachinePolicy})
		return len(rows) == 1 && rows[0].WorkerID == "w-a"
	})
}

// TestAgentUpdateSettingsAPIRoundTrips: PUT /api/agent-updates/settings stores the
// switch, interval and pins, GET reads them back, and an unknown agent or a version that
// isn't one is refused. The machine pins round-trip through PUT /api/workers/{id}/policy.
func TestAgentUpdateSettingsAPIRoundTrips(t *testing.T) {
	ctx := context.Background()
	srv, ts := newSecurityTestServer(t, nil)
	if err := srv.store.UpsertWorker(ctx, store.Worker{ID: "w-a", Name: "w-a", Status: store.WorkerOnline, Agents: []string{"claude", "codex"}}); err != nil {
		t.Fatal(err)
	}
	hdr := map[string]string{"Content-Type": "application/json", "X-Syre-Request": "1"}
	call := func(method, path, body string) (int, string) {
		resp := doReq(t, method, ts.URL+path, strings.NewReader(body), hdr)
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	code, body := call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":false,"interval_hours":12,"pin":{"codex":"0.50.0","claude":""}}`)
	if code != http.StatusOK {
		t.Fatalf("PUT settings = %d %s", code, body)
	}
	code, body = call(http.MethodGet, "/api/agent-updates", "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %s", code, body)
	}
	var st agentupdate.AgentUpdateFleetStatus
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	wantPins := protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: "0.50.0"}
	if st.Settings.Enabled || st.Settings.IntervalHours != 12 || !maps.Equal(st.Settings.Pin, wantPins) {
		t.Fatalf("settings = %+v", st.Settings)
	}
	for _, bad := range []string{`{"mock":""}`, `{"claude":"1.0; rm -rf ~"}`, `{"claude":"latest"}`} {
		if code, body = call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":true,"interval_hours":6,"pin":`+bad+`}`); code != http.StatusBadRequest {
			t.Fatalf("PUT pin %s = %d %s, want 400", bad, code, body)
		}
	}
	if code, body = call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":true,"interval_hours":6,"pin":{}}`); code != http.StatusOK || !strings.Contains(body, `"pin":{}`) {
		t.Fatalf("clearing the pins = %d %s", code, body)
	}
	if code, _ = call(http.MethodPost, "/api/agent-updates/apply", ""); code == http.StatusAccepted {
		t.Fatal("POST /api/agent-updates/apply still exists: updates are automatic")
	}

	if code, body = call(http.MethodPut, "/api/workers/w-a/policy", `{"agent_update_pin":{"pi":"0.80.1"}}`); code != http.StatusOK {
		t.Fatalf("PUT policy = %d %s", code, body)
	}
	code, body = call(http.MethodGet, "/api/workers/w-a/policy", "")
	if code != http.StatusOK || !strings.Contains(body, `"agent_update_pin":{"pi":"0.80.1"}`) {
		t.Fatalf("GET policy = %d %s", code, body)
	}
	if code, body = call(http.MethodPut, "/api/workers/w-a/policy", `{"agent_update_pin":{"shell":""}}`); code != http.StatusBadRequest {
		t.Fatalf("PUT policy with an unknown agent = %d %s, want 400", code, body)
	}
	if w, err := srv.store.GetWorker(ctx, "w-a"); err != nil || !strings.Contains(w.PolicyJSON, `"pi"`) {
		t.Fatalf("a refused policy must leave the stored one: %q %v", w.PolicyJSON, err)
	}
}
