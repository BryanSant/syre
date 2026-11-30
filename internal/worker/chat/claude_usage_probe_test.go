package chat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// cannedProc is a process that has already printed its stdout.
type cannedProc struct{ out string }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func (p *cannedProc) Stdin() io.WriteCloser { return nopWriteCloser{io.Discard} }
func (p *cannedProc) Stdout() io.Reader     { return strings.NewReader(p.out) }
func (p *cannedProc) Wait() (int, string)   { return 0, "" }
func (p *cannedProc) Kill()                 {}

func newUsageProbeEngine(t *testing.T, out string) (*claudeEngine, *[]ccSpec, *time.Time) {
	t.Helper()
	t.Setenv(claudeUsageDisableEnv, "")
	var mu sync.Mutex
	var specs []ccSpec
	e := newClaudeEngine()
	e.launch = func(_ context.Context, spec ccSpec) (ccProcess, error) {
		mu.Lock()
		defer mu.Unlock()
		specs = append(specs, spec)
		return &cannedProc{out: out}, nil
	}
	now := time.Unix(1795867200, 0).UTC().Add(-3 * time.Hour) // inside the fixture's windows
	e.now = func() time.Time { return now }
	e.probeDir = t.TempDir()
	return e, &specs, &now
}

var tokenAcct = Account{ID: "claude2", Env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-fake"}}

// The probe goes through the claude binary with the trimmed flags and records the
// windows of the recorded rate_limit_event, with when they were seen.
func TestClaudeUsageProbeRecordsWindows(t *testing.T) {
	fixture := string(readModeFixture(t, "rate_limit_event_token.json"))
	out := `{"type":"system","subtype":"init"}` + "\n" + fixture + "\n" + `{"type":"result","subtype":"success"}` + "\n"
	e, specs, now := newUsageProbeEngine(t, out)

	ran, err := e.RefreshUsage(context.Background(), tokenAcct, false)
	if err != nil || !ran {
		t.Fatalf("ran %v err %v", ran, err)
	}
	if len(*specs) != 1 {
		t.Fatalf("launches = %d", len(*specs))
	}
	args := (*specs)[0].Args
	for _, want := range []string{"--model", "haiku", "--no-session-persistence", "--tools", "--system-prompt", "--setting-sources", "--strict-mcp-config", "--max-turns"} {
		if !slices.Contains(args, want) {
			t.Errorf("probe args %v lack %s", args, want)
		}
	}
	limits, note := e.usage(context.Background(), tokenAcct, nil, true)
	if len(limits) != 2 || limits[0].Window != "five_hour" || limits[1].Window != "seven_day" {
		t.Fatalf("windows = %+v", limits)
	}
	for _, l := range limits {
		if l.ObservedAt == nil || !l.ObservedAt.Equal(*now) {
			t.Errorf("window %+v: want observed_at %s", l, *now)
		}
	}
	if note != "" {
		t.Errorf("note %q", note)
	}
}

// The automatic probe (account pane opened) runs once when nothing reported in the last
// 30 minutes, and not when a chat or an earlier probe reported.
func TestClaudeUsageProbeAutoSkipsFreshReports(t *testing.T) {
	fixture := string(readModeFixture(t, "rate_limit_event_token.json"))
	e, specs, now := newUsageProbeEngine(t, fixture+"\n")

	if ran, err := e.RefreshUsage(context.Background(), tokenAcct, true); err != nil || !ran {
		t.Fatalf("first auto: ran %v err %v", ran, err)
	}
	*now = now.Add(29 * time.Minute)
	if ran, _ := e.RefreshUsage(context.Background(), tokenAcct, true); ran || len(*specs) != 1 {
		t.Fatalf("auto probe ran within 30 minutes: ran %v launches %d", ran, len(*specs))
	}
	// A chat's in-stream event counts too.
	*now = now.Add(2 * time.Minute) // 31 minutes after the probe
	var line claudeLine
	if err := unmarshal([]byte(fixture), &line); err != nil {
		t.Fatal(err)
	}
	e.recordStreamLimits(tokenAcct.ID, claudeRateLimits(line.RateLimitInfo))
	*now = now.Add(10 * time.Minute)
	if ran, _ := e.RefreshUsage(context.Background(), tokenAcct, true); ran || len(*specs) != 1 {
		t.Fatalf("auto probe ran after a chat reported: launches %d", len(*specs))
	}
	// Stale again: runs. An on-demand refresh always runs.
	*now = now.Add(31 * time.Minute)
	if ran, _ := e.RefreshUsage(context.Background(), tokenAcct, true); !ran || len(*specs) != 2 {
		t.Fatalf("auto probe did not run when stale: launches %d", len(*specs))
	}
	if ran, _ := e.RefreshUsage(context.Background(), tokenAcct, false); !ran || len(*specs) != 3 {
		t.Fatalf("on-demand refresh did not run: launches %d", len(*specs))
	}
}

// Only setup-token accounts are probed, and an empty probe is an error, not windows.
func TestClaudeUsageProbeScope(t *testing.T) {
	e, specs, _ := newUsageProbeEngine(t, `{"type":"result"}`+"\n")
	if ran, _ := e.RefreshUsage(context.Background(), Account{ID: "oauth"}, false); ran || len(*specs) != 0 {
		t.Fatal("a non-token account was probed")
	}
	if ran, err := e.RefreshUsage(context.Background(), tokenAcct, false); !ran || err == nil {
		t.Fatalf("empty probe: ran %v err %v", ran, err)
	}
	t.Setenv(claudeUsageDisableEnv, "1")
	n := len(*specs)
	if ran, _ := e.RefreshUsage(context.Background(), tokenAcct, true); ran || len(*specs) != n {
		t.Fatal("auto probe ran with usage polling disabled")
	}
}

// A setup-token account never calls /api/oauth/usage and shows no rate-limited note.
func TestClaudeTokenUsageNeverPollsEndpoint(t *testing.T) {
	t.Setenv(claudeUsageDisableEnv, "")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "2615")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	e := newClaudeEngine()
	e.usageURL = srv.URL
	e.tokenReader = func(context.Context, Account) (string, error) { return "sk-ant-oat01-fake", nil }
	limits, note := e.usage(context.Background(), tokenAcct, nil, true)
	if calls != 0 || len(limits) != 0 || strings.Contains(note, "rate-limited") || strings.Contains(note, "unavailable") {
		t.Fatalf("calls %d limits %v note %q", calls, limits, note)
	}
}
