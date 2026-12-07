package gitops

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An application's status is read with the bearer token, refresh asks for a comparison,
// and Judge reads it against the deploy's commit.
func TestArgoCDApplication(t *testing.T) {
	var gotRefresh string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer argo-token" {
			http.Error(w, `{"error":"no session"}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/v1/applications/shop-prod" {
			http.NotFound(w, r)
			return
		}
		gotRefresh = r.URL.Query().Get("refresh")
		_, _ = w.Write([]byte(`{"metadata":{"name":"shop-prod"},"status":{"sync":{"status":"Synced","revision":"abc123"},` +
			`"health":{"status":"Healthy"},"operationState":{"phase":"Succeeded"}}}`))
	}))
	defer srv.Close()
	a := ArgoCD{URL: srv.URL + "/", Token: "argo-token", HTTP: srv.Client()}
	st, err := a.Application(context.Background(), "shop-prod", true)
	if err != nil || st.Sync != SyncSynced || st.Revision != "abc123" || st.Health != HealthHealthy || gotRefresh != "normal" {
		t.Fatalf("status %+v %v (refresh %q)", st, err, gotRefresh)
	}
	if st.Judge("abc123") != VerdictHealthy || st.Judge("other") != VerdictWaiting {
		t.Fatal("judge")
	}
	if (AppStatus{Sync: SyncSynced, Revision: "abc123", Health: HealthDegraded}).Judge("abc123") != VerdictDegraded {
		t.Fatal("degraded")
	}
	if (AppStatus{Sync: SyncOutOfSync, Revision: "abc123", Health: HealthHealthy}).Judge("abc123") != VerdictWaiting {
		t.Fatal("out of sync")
	}
	a.Token = "wrong"
	if _, err := a.Application(context.Background(), "shop-prod", false); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong token: %v", err)
	}
}
