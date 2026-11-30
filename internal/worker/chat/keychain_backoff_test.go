package chat

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestKeychainBackoffSchedule(t *testing.T) {
	want := []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if got := keychainBackoff(i + 1); got != w {
			t.Errorf("failure %d: back-off %v, want %v", i+1, got, w)
		}
	}
}

func TestKeychainLogin(t *testing.T) {
	old := keychainOS
	t.Cleanup(func() { keychainOS = old })

	keychainOS = "darwin"
	cases := []struct {
		agent   string
		env     map[string]string
		tokFile bool
		want    bool
	}{
		{"cursor", nil, false, true},
		{"copilot", nil, false, true},
		{"agy", nil, false, true},
		{"cursor", map[string]string{"CURSOR_API_KEY": "k"}, false, false}, // its own token
		{"cursor", nil, true, false},                                       // a token file
		{"claude", nil, false, false},
		{"codex", nil, false, false},
	}
	for _, c := range cases {
		if got := keychainLogin(c.agent, c.env, c.tokFile); got != c.want {
			t.Errorf("%s env=%v tokenFile=%v: %v, want %v", c.agent, c.env, c.tokFile, got, c.want)
		}
	}
	keychainOS = "linux"
	if keychainLogin("cursor", nil, false) {
		t.Error("linux: cursor's login is not in a Keychain")
	}
}

// keychainEngine reports logged out until ok is set, counting its probes.
type keychainEngine struct {
	agent string
	calls atomic.Int32
	ok    atomic.Bool
}

func (e *keychainEngine) Agent() string { return e.agent }
func (e *keychainEngine) Probe(context.Context, Account) protocol.AgentAccount {
	e.calls.Add(1)
	if e.ok.Load() {
		return protocol.AgentAccount{Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
	}
	return protocol.AgentAccount{Auth: protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "status failed"}}
}
func (e *keychainEngine) Open(context.Context, Account, protocol.AgentChatOpen, Emit) (Session, error) {
	return nil, nil
}

func TestCapabilitiesKeychainBackoff(t *testing.T) {
	home := isolateHome(t)
	clock := newFakeClock()
	accounts := NewAccountRegistry(AccountOptions{HomeDir: home, DisableWrappers: true, LookPath: fakeBins("/bin", "cursor-agent")})
	eng := &keychainEngine{agent: "cursor"}
	caps := NewCapabilities(CapabilitiesOptions{
		Accounts:      accounts,
		Engine:        func(agent string) (Engine, bool) { return eng, agent == "cursor" },
		Now:           clock.Now,
		KeychainLogin: func(e AccountEntry) bool { return e.Agent == "cursor" },
	})
	ctx := context.Background()
	cursor := func(rep protocol.AgentCapabilitiesReport) protocol.AgentAccount {
		for _, a := range rep.Accounts {
			if a.Agent == "cursor" {
				return a
			}
		}
		t.Fatalf("no cursor account in %+v", rep.Accounts)
		return protocol.AgentAccount{}
	}

	a := cursor(caps.Report(ctx, false))
	if eng.calls.Load() != 1 {
		t.Fatalf("first report: %d probes, want 1", eng.calls.Load())
	}
	if !strings.Contains(a.Auth.Detail, "macOS Keychain") || !strings.Contains(a.Auth.Detail, "cursor-agent login") || !strings.Contains(a.Auth.Detail, "status failed") {
		t.Fatalf("detail = %q: want the Keychain note, the fix and the CLI's own message", a.Auth.Detail)
	}

	// Within the back-off nothing probes: not the timer (TTL passed), not a forced
	// report, not a refresh of every account, not an auth-failure invalidation.
	clock.Advance(10 * time.Minute)
	caps.Report(ctx, false)
	caps.Report(ctx, true)
	caps.Forget("")
	caps.Invalidate("cursor")
	caps.Report(ctx, false)
	if n := eng.calls.Load(); n != 1 {
		t.Fatalf("probes during the back-off = %d, want 1", n)
	}

	// After 15 minutes it probes once more, fails, and waits twice as long.
	clock.Advance(6 * time.Minute)
	caps.Report(ctx, false)
	if n := eng.calls.Load(); n != 2 {
		t.Fatalf("probes after the first back-off = %d, want 2", n)
	}
	clock.Advance(20 * time.Minute)
	caps.Report(ctx, false)
	if n := eng.calls.Load(); n != 2 {
		t.Fatalf("probes 20m into a 30m back-off = %d, want 2", n)
	}

	// Refreshing this account is an explicit recheck: it probes now; success ends it.
	eng.ok.Store(true)
	caps.Forget("cursor")
	if a := cursor(caps.Report(ctx, false)); a.Auth.State != protocol.AuthOK || strings.Contains(a.Auth.Detail, "Keychain") {
		t.Fatalf("after recheck: %+v", a.Auth)
	}
	if n := eng.calls.Load(); n != 3 {
		t.Fatalf("probes after the recheck = %d, want 3", n)
	}
	// Healthy again: back to the normal TTL.
	clock.Advance(DefaultProbeTTL + time.Second)
	caps.Report(ctx, false)
	if n := eng.calls.Load(); n != 4 {
		t.Fatalf("probes after the TTL = %d, want 4", n)
	}
}

func TestCapabilitiesNoBackoffForOtherLogins(t *testing.T) {
	home := isolateHome(t)
	clock := newFakeClock()
	accounts := NewAccountRegistry(AccountOptions{HomeDir: home, DisableWrappers: true, LookPath: fakeBins("/bin", "cursor-agent")})
	eng := &keychainEngine{agent: "cursor"}
	caps := NewCapabilities(CapabilitiesOptions{
		Accounts:      accounts,
		Engine:        func(agent string) (Engine, bool) { return eng, agent == "cursor" },
		Now:           clock.Now,
		KeychainLogin: func(AccountEntry) bool { return false },
	})
	caps.Report(context.Background(), false)
	clock.Advance(DefaultProbeTTL + time.Second)
	caps.Report(context.Background(), false)
	if n := eng.calls.Load(); n != 2 {
		t.Fatalf("a login outside the Keychain probes on the TTL: %d probes, want 2", n)
	}
}

// A healthy keychain login's ACP probe is reused for an hour, so the CLI (and its
// Keychain read) isn't started on every report; other logins keep the short TTL.
func TestACPProbeKeychainTTL(t *testing.T) {
	old := keychainOS
	t.Cleanup(func() { keychainOS = old })
	for _, tc := range []struct {
		os    string
		inits int
	}{{"darwin", 1}, {"linux", 2}} {
		keychainOS = tc.os
		acct, logPath := fakeAccount(t, fakeOpts{agent: "copilot", fixture: "copilot"})
		acct.Agent = "copilot"
		eng, _ := NewACPEngine("copilot")
		if got := eng.Probe(context.Background(), acct); got.Auth.State != protocol.AuthOK {
			t.Fatalf("%s: probe = %+v", tc.os, got.Auth)
		}
		// Ten minutes later (past acpProbeTTL, within an hour).
		ae := eng.(*acpEngine)
		ae.probeMu.Lock()
		for _, ent := range ae.probes {
			ent.at = ent.at.Add(-10 * time.Minute)
		}
		ae.probeMu.Unlock()
		_ = eng.Probe(context.Background(), acct)
		if n := strings.Count(readLog(t, logPath), "initialize "); n != tc.inits {
			t.Errorf("%s: initialize ran %d times, want %d", tc.os, n, tc.inits)
		}
	}
}
