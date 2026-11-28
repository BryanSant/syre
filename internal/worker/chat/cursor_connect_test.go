package chat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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

// fakeCursorAPI2 serves DashboardService over the Connect protocol (and cursor.com's
// usage-summary for the fallback), recording what it was asked.
type fakeCursorAPI2 struct {
	usage, plan    []byte
	status         int // for GetCurrentPeriodUsage; 0 = 200
	method         string
	auth, ctype    string
	proto, body    string
	paths          []string
	dashboardCalls int
}

func (f *fakeCursorAPI2) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.paths = append(f.paths, r.URL.Path)
		switch r.URL.Path {
		case "/aiserver.v1.DashboardService/GetCurrentPeriodUsage":
			raw, _ := io.ReadAll(r.Body)
			f.method, f.body = r.Method, string(raw)
			f.auth, f.ctype, f.proto = r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.Header.Get("Connect-Protocol-Version")
			if f.status != 0 {
				w.WriteHeader(f.status)
				w.Write([]byte(`{"code":"unauthenticated","message":"Error"}`))
				return
			}
			w.Write(f.usage)
		case "/aiserver.v1.DashboardService/GetPlanInfo":
			w.Write(f.plan)
		case "/api/usage-summary":
			f.dashboardCalls++
			w.Write(cursorFixture(t, "usage-summary-team.json"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func withFakeCursor(t *testing.T, srv *httptest.Server, tok string) {
	prevBase, prevAPI2, prevTok, prevHTTP := cursorBase, cursorAPI2Base, cursorToken, cursorHTTP
	t.Cleanup(func() { cursorBase, cursorAPI2Base, cursorToken, cursorHTTP = prevBase, prevAPI2, prevTok, prevHTTP })
	cursorBase, cursorAPI2Base, cursorHTTP = srv.URL, srv.URL, newUsageClient()
	cursorToken = func(context.Context, Account) (string, string) { return tok, "" }
}

func TestCursorUsageAsksAPI2WithTheBearerToken(t *testing.T) {
	f := &fakeCursorAPI2{usage: cursorFixture(t, "connect-period-usage-team.json"), plan: []byte(`{"planInfo":{"planName":"Enterprise","price":"Custom"}}`)}
	srv := f.serve(t)
	tok := fakeJWT("auth0|user_123", time.Now().Add(time.Hour))
	withFakeCursor(t, srv, tok)

	u := cursorUsage(t.Context(), Account{ID: "cursor"})
	if u.Err != nil || u.Plan != "Enterprise" || len(u.Windows) != 3 || windowsOf(u)["monthly_cursor_models"] != "Cursor Models 0.0 2026-12-01" {
		t.Fatalf("usage: %+v", u)
	}
	if f.method != http.MethodPost || f.auth != "Bearer "+tok || f.ctype != "application/json" || f.proto != "1" || f.body != `{"includePooledUsage":true}` {
		t.Fatalf("request: %s auth ok=%v ctype=%q proto=%q body=%q", f.method, f.auth == "Bearer "+tok, f.ctype, f.proto, f.body)
	}
	if f.dashboardCalls != 0 {
		t.Fatal("cursor.com was asked although api2 answered")
	}
}

// api2 refusing the login (401), failing, or answering no plan usage falls back to
// cursor.com quietly; a 401 backs off api2 only.
func TestCursorUsageFallsBackFromAPI2(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		usage  string
	}{
		{"unauthenticated", http.StatusUnauthorized, ""},
		{"server error", http.StatusInternalServerError, ""},
		{"no plan usage", 0, `{"displayThreshold":100}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeCursorAPI2{status: c.status, usage: []byte(c.usage)}
			srv := f.serve(t)
			withFakeCursor(t, srv, fakeJWT("auth0|user_123", time.Now().Add(time.Hour)))
			u := cursorUsage(t.Context(), Account{ID: "cursor"})
			if u.Err != nil || u.Plan != "enterprise" || windowsOf(u)["monthly"] != "Plan total 70.4 2026-12-01" || f.dashboardCalls != 1 {
				t.Fatalf("usage: %+v (dashboard calls %d)", u, f.dashboardCalls)
			}
			if c.status != http.StatusUnauthorized {
				return
			}
			// Backing off: api2 is not asked again, cursor.com still is.
			n := len(f.paths)
			cursorUsage(t.Context(), Account{ID: "cursor"})
			for _, p := range f.paths[n:] {
				if strings.HasPrefix(p, "/aiserver.") {
					t.Fatalf("api2 asked during its backoff: %v", f.paths[n:])
				}
			}
			if f.dashboardCalls != 2 {
				t.Fatal("cursor.com not asked during api2's backoff")
			}
		})
	}
}

// An account with only a Cursor API key is asked at api2 alone; a refusal is an error
// (no usage), never a crash or a cursor.com call. No login at all is just the note.
func TestCursorUsageWithAnAPIKey(t *testing.T) {
	f := &fakeCursorAPI2{usage: cursorFixture(t, "connect-period-usage-individual.json"), plan: []byte(`{}`)}
	srv := f.serve(t)
	withFakeCursor(t, srv, "")
	acct := Account{ID: "cursor", Env: map[string]string{"CURSOR_API_KEY": "key_abc"}}
	if u := cursorUsage(t.Context(), acct); u.Err != nil || len(u.Windows) != 4 || f.auth != "Bearer key_abc" {
		t.Fatalf("api key: %+v auth ok=%v", u, f.auth == "Bearer key_abc")
	}
	f.status = http.StatusUnauthorized
	cursorHTTP = newUsageClient()
	if u := cursorUsage(t.Context(), acct); u.Err == nil || len(u.Windows) != 0 || f.dashboardCalls != 0 {
		t.Fatalf("refused api key: %+v dashboard calls %d", u, f.dashboardCalls)
	}
	n := len(f.paths)
	if u := cursorUsage(t.Context(), Account{ID: "cursor"}); u.Err != nil || len(u.Windows) != 0 || len(f.paths) != n {
		t.Fatalf("not signed in: %+v (calls %v)", u, f.paths[n:])
	}
}
