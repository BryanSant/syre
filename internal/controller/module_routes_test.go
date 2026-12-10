package controller

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
)

// The routes the split-out core packages serve keep their paths and authentication
// whoever registers them: each answers an unauthenticated request with the
// authentication it requires (a person's routes 401 "authentication required"; the
// join, authenticated by its code, reaches its handler), never the SPA fallback.
func TestCorePackageRoutesAndAuth(t *testing.T) {
	t.Parallel()
	_, base := newAuthTestServer(t)
	person := []string{
		// machineauth
		"POST /api/machines/join-codes",
		"GET /api/machines/join-codes/x",
		"POST /api/machines/credentials/rotate",
		"GET /api/workers/x/credential",
		"POST /api/workers/x/credential/revoke",
		// transfer
		"POST /api/transfers",
		"POST /api/transfers/probe",
		// agentupdate
		"GET /api/agent-updates",
		"PUT /api/agent-updates/settings",
		"POST /api/workers/x/agents/claude/install",
		// sessionmove
		"POST /api/tasks/x/migrate",
		"POST /api/chats/x/switch-machine",
		// subscription
		"GET /api/subscriptions",
		"POST /api/subscriptions",
		"POST /api/subscriptions/import-from-machine",
		"PUT /api/subscriptions/order",
		"PUT /api/subscriptions/orchestrator",
		"GET /api/agents/inactive",
		"PUT /api/agents/x/active",
		"GET /api/subscriptions/x",
		"PATCH /api/subscriptions/x",
		"DELETE /api/subscriptions/x",
		"GET /api/agents/accounts",
		"POST /api/agents/accounts/refresh",
		"PUT /api/agents/accounts/xai-management-key",
		"DELETE /api/agents/accounts/xai-management-key",
		"GET /api/agent-profiles",
		"POST /api/agent-profiles",
		"GET /api/agent-profiles/x",
		"PATCH /api/agent-profiles/x",
		"DELETE /api/agent-profiles/x",
		"GET /api/agent-setup",
		"PUT /api/agent-setup",
		"DELETE /api/agent-setup/project/x",
		// fleetupdate
		"GET /api/update",
		"POST /api/update/check",
		"POST /api/update/apply",
		"PUT /api/update/settings",
		// clienterror
		"POST /api/client-errors",
		// question
		"GET /api/questions",
		"GET /api/questions/decisions",
		"GET /api/questions/metrics",
		"GET /api/questions/settings",
		"PUT /api/questions/settings",
		"GET /api/questions/x",
		"POST /api/questions/x/answer",
		"POST /api/questions/x/revert",
		"POST /api/questions/x/ask",
		"POST /api/questions/x/delegate",
		"POST /api/questions/x/accept",
		"POST /api/questions/x/hold",
		"POST /api/questions/x/resume",
		"POST /api/questions/x/snooze",
		"POST /api/questions/x/dismiss",
	}
	for _, route := range person {
		method, path, _ := strings.Cut(route, " ")
		resp, body := call(t, method, base+path, "", nil, "", nil)
		var e struct {
			Error string `json:"error"`
		}
		if resp.StatusCode != http.StatusUnauthorized || json.Unmarshal([]byte(body), &e) != nil || e.Error != "authentication required" {
			t.Errorf("%s: %d %s, want a person's 401", route, resp.StatusCode, body)
		}
	}
	// The join is authenticated by its code: an empty body reaches the handler (400).
	resp, body := call(t, http.MethodPost, base+"/api/machines/join", "", nil, "", nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Errorf("POST /api/machines/join: %d %s, want the handler's 400", resp.StatusCode, body)
	}
}
