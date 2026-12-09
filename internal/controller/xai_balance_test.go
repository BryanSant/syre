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

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

func putGrokAccount(t *testing.T, cs *chatServer, id string) {
	t.Helper()
	addSubscription(t, cs.h, id, "grok", id, time.Now().UTC())
	raw, _ := json.Marshal(protocol.AgentAccount{ID: id, Agent: "grok", Label: id, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK, Method: "oauth"}}, protocol.JSONOptions)
	if err := cs.st.UpsertAgentAccount(context.Background(), store.AgentAccountRecord{WorkerID: "w-1", AccountID: id, JSON: string(raw), UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func xaiView(t *testing.T, cs *chatServer, id string) AgentAccountView {
	t.Helper()
	views, err := cs.h.agentAccountViews(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.ID == id {
			return v
		}
	}
	t.Fatalf("no account %s", id)
	return AgentAccountView{}
}

// A Grok account with a management key shows its prepaid balance; the key is sealed in
// the database and no API returns it. With no key there is no balance and no error
// (SYR-WKC7A).
func TestGrokAccountShowsPrepaidBalance(t *testing.T) {
	t.Parallel()
	const secret = "xai-mgmt-SECRET-123"
	var calls atomic.Int32
	var gotPath, gotAuth string
	xai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		// xAI's sign: $12.34 of credit left is -1234 (docs.x.ai management billing).
		_, _ = w.Write([]byte(`{"changes":[{"changeOrigin":"PURCHASE","amount":{"val":"-1234"}}],"total":{"val":"-1234"}}`))
	}))
	defer xai.Close()

	cs := newChatServer(t)
	cs.h.xaiBase = xai.URL
	cs.connectWorker(t, testWorkerInfo("w-1", "box-1"), nil, "w-1")
	putGrokAccount(t, cs, "grok")

	v := xaiView(t, cs, "grok")
	if v.Credits != nil || v.XAIManagementKey || v.BalanceNote != "" || v.UsageNote != "" {
		t.Fatalf("no key set but the view shows something: %+v", v)
	}
	if calls.Load() != 0 {
		t.Fatal("called xAI without a key")
	}

	code, body := cs.api(t, "PUT", "/api/agents/accounts/xai-management-key", map[string]string{
		"account_id": "grok", "team_id": "team-1", "management_key": "  " + secret + " ",
	})
	if code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	if strings.Contains(string(body), secret) {
		t.Fatal("the PUT response returned the key")
	}
	if gotPath != "/v1/billing/teams/team-1/prepaid/balance" || gotAuth != "Bearer "+secret {
		t.Fatalf("xAI saw path %q auth %q", gotPath, gotAuth)
	}

	v = xaiView(t, cs, "grok")
	if v.Credits == nil || v.Credits.Balance != "12.34" || v.Credits.Currency != "USD" || !v.XAIManagementKey {
		t.Fatalf("view = %+v credits %+v", v, v.Credits)
	}

	// The key is encrypted at rest and never in any account response.
	all, _ := cs.st.GetAllSettings(context.Background())
	sealed := all["xai_mgmt:grok"]
	if sealed == "" || strings.Contains(sealed, secret) || !secrets.IsSealed(sealed) {
		t.Fatalf("stored value = %q", sealed)
	}
	code, list := cs.api(t, "GET", "/api/agents/accounts", nil)
	if code != http.StatusOK || strings.Contains(string(list), secret) {
		t.Fatalf("account list = %d, leaks the key: %v", code, strings.Contains(string(list), secret))
	}

	// The balance is cached: a report inside the TTL does not call xAI again.
	before := calls.Load()
	cs.h.refreshXAIBalances(context.Background(), []protocol.AgentAccount{{ID: "grok", Agent: "grok"}})
	if calls.Load() != before {
		t.Fatal("refreshed inside the cache window")
	}

	// Removing the key drops the balance and the stored secret.
	code, _ = cs.api(t, "DELETE", "/api/agents/accounts/xai-management-key?account_id=grok", nil)
	if code != http.StatusOK {
		t.Fatalf("delete = %d", code)
	}
	if v = xaiView(t, cs, "grok"); v.Credits != nil || v.XAIManagementKey {
		t.Fatalf("after delete: %+v", v)
	}
	if all, _ = cs.st.GetAllSettings(context.Background()); all["xai_mgmt:grok"] != "" {
		t.Fatal("sealed key still stored")
	}
}

func TestXAIBalanceFailureNotesWithoutLeakingKey(t *testing.T) {
	t.Parallel()
	const secret = "xai-mgmt-SECRET-456"
	xai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad "+r.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer xai.Close()
	cs := newChatServer(t)
	cs.h.xaiBase = xai.URL
	cs.connectWorker(t, testWorkerInfo("w-1", "box-1"), nil, "w-1")
	putGrokAccount(t, cs, "grok")

	code, body := cs.api(t, "PUT", "/api/agents/accounts/xai-management-key", map[string]string{
		"account_id": "grok", "team_id": "t", "management_key": secret,
	})
	if code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	v := xaiView(t, cs, "grok")
	if v.Credits != nil || v.BalanceNote != "xAI rejected the management key" {
		t.Fatalf("view = %+v", v)
	}
	if b, _ := json.Marshal(v, protocol.JSONOptions); strings.Contains(string(b), secret) {
		t.Fatal("the view leaks the key")
	}
}

func TestXAIManagementKeyValidation(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.connectWorker(t, testWorkerInfo("w-1", "box-1"), nil, "w-1")
	putGrokAccount(t, cs, "grok")
	addSubscription(t, cs.h, "claude", "claude", "Claude", time.Now().UTC())
	raw, _ := json.Marshal(protocol.AgentAccount{ID: "claude", Agent: "claude", Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}, protocol.JSONOptions)
	_ = cs.st.UpsertAgentAccount(context.Background(), store.AgentAccountRecord{WorkerID: "w-1", AccountID: "claude", JSON: string(raw), UpdatedAt: time.Now().UTC()})

	for name, c := range map[string]struct {
		body map[string]string
		want int
	}{
		"not grok":    {map[string]string{"account_id": "claude", "team_id": "t", "management_key": "k"}, http.StatusNotFound},
		"unknown":     {map[string]string{"account_id": "nope", "team_id": "t", "management_key": "k"}, http.StatusNotFound},
		"no key":      {map[string]string{"account_id": "grok", "team_id": "t"}, http.StatusBadRequest},
		"bad team id": {map[string]string{"account_id": "grok", "team_id": "../x", "management_key": "k"}, http.StatusBadRequest},
		"no team id":  {map[string]string{"account_id": "grok", "management_key": "k"}, http.StatusBadRequest},
	} {
		if code, body := cs.api(t, "PUT", "/api/agents/accounts/xai-management-key", c.body); code != c.want {
			t.Errorf("%s: %d %s, want %d", name, code, body, c.want)
		}
	}
}

func TestXAICentsText(t *testing.T) {
	t.Parallel()
	for in, want := range map[int64]string{0: "0.00", 5: "0.05", 1234: "12.34", 100000: "1000.00", -250: "-2.50"} {
		if got := xaiCentsText(in); got != want {
			t.Errorf("xaiCentsText(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestXAIPrepaidCentsParsesNumberAndTimesOut(t *testing.T) {
	t.Parallel()
	xai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"total":{"val":75}}`)) // spent 75 cents past the credit
	}))
	defer xai.Close()
	got, err := xaiPrepaidCents(context.Background(), xai.Client(), xai.URL, xaiCreds{TeamID: "t", Key: "k"})
	if err != nil || got != -75 {
		t.Fatalf("got %d, %v", got, err)
	}
	if _, err := xaiPrepaidCents(context.Background(), xai.Client(), "http://127.0.0.1:1", xaiCreds{TeamID: "t", Key: "SECRETK"}); err == nil || strings.Contains(err.Error(), "SECRETK") {
		t.Fatalf("unreachable error = %v", err)
	}
}
