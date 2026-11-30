package chat

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func cursorFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/cursor/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func windowsOf(u acpUsage) map[string]string {
	out := map[string]string{}
	for _, w := range u.Windows {
		r := "-"
		if w.ResetsAt != nil {
			r = w.ResetsAt.Format("2006-01-02")
		}
		out[w.Window] = fmt.Sprintf("%s %.1f %s", w.Label, w.UsedPercent, r)
	}
	return out
}

func TestParseCursorConnectUsage(t *testing.T) {
	// Shape recorded from api2.cursor.sh (enterprise team plan, 2026-11-28; amounts made up): the plan total is
	// the team's overall used/limit; the model pools are reported even at 0%.
	u, err := parseCursorConnectUsage(cursorFixture(t, "connect-period-usage-team.json"))
	got := windowsOf(u)
	if err != nil || len(got) != 3 || got["monthly"] != "Plan total 50.0 2026-12-01" ||
		got["monthly_cursor_models"] != "Cursor Models 0.0 2026-12-01" || got["monthly_other_models"] != "Other Models 0.0 2026-12-01" {
		t.Fatalf("team: %v %v", got, err)
	}
	// An individual plan: planUsage's own total, and the on-demand limit (int64 fields
	// quoted, as proto3 JSON writes them).
	u, err = parseCursorConnectUsage(cursorFixture(t, "connect-period-usage-individual.json"))
	got = windowsOf(u)
	if err != nil || len(got) != 4 || got["monthly"] != "Plan total 62.5 2026-12-01" ||
		got["monthly_cursor_models"] != "Cursor Models 22.5 2026-12-01" || got["monthly_other_models"] != "Other Models 81.3 2026-12-01" ||
		got["monthly_on_demand"] != "On-demand 25.0 2026-12-01" {
		t.Fatalf("individual: %v %v", got, err)
	}
	// Asked without includePooledUsage a team account answers only displayThreshold.
	if _, err := parseCursorConnectUsage(cursorFixture(t, "connect-period-usage-bare.json")); err == nil {
		t.Fatal("bare answer parsed")
	}
	if _, err := parseCursorConnectUsage([]byte(`not json`)); err == nil {
		t.Fatal("garbage parsed")
	}
}

// fakeCursorAPI2 serves DashboardService over the Connect protocol, recording what it
// was asked.
type fakeCursorAPI2 struct {
	usage, plan []byte
	method      string
	auth, ctype string
	proto, body string
}

func (f *fakeCursorAPI2) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aiserver.v1.DashboardService/GetCurrentPeriodUsage":
			raw, _ := io.ReadAll(r.Body)
			f.method, f.body = r.Method, string(raw)
			f.auth, f.ctype, f.proto = r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.Header.Get("Connect-Protocol-Version")
			w.Write(f.usage)
		case "/aiserver.v1.DashboardService/GetPlanInfo":
			w.Write(f.plan)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func withFakeCursor(t *testing.T, srv *httptest.Server) {
	prevAPI2, prevHTTP := cursorAPI2Base, cursorHTTP
	t.Cleanup(func() { cursorAPI2Base, cursorHTTP = prevAPI2, prevHTTP })
	cursorAPI2Base, cursorHTTP = srv.URL, newUsageClient()
}

// The RPC is a Connect unary JSON POST with the session as a bearer token, asking for the
// pooled usage, and the plan's name comes from GetPlanInfo.
func TestCursorConnectUsageRequest(t *testing.T) {
	f := &fakeCursorAPI2{usage: cursorFixture(t, "connect-period-usage-team.json"), plan: []byte(`{"planInfo":{"planName":"Enterprise"}}`)}
	withFakeCursor(t, f.serve(t))
	u, err := cursorConnectUsage(t.Context(), Account{ID: "grok"}, "tok")
	if err != nil || u.Plan != "Enterprise" || len(u.Windows) != 3 {
		t.Fatalf("usage: %+v %v", u, err)
	}
	if f.method != http.MethodPost || f.auth != "Bearer tok" || f.ctype != "application/json" || f.proto != "1" || f.body != `{"includePooledUsage":true}` {
		t.Fatalf("request: %s auth ok=%v ctype=%q proto=%q body=%q", f.method, f.auth == "Bearer tok", f.ctype, f.proto, f.body)
	}
}
