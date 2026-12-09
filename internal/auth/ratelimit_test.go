package auth

import (
	"net/http/httptest"
	"testing"
	"time"
)

// fail begins an attempt for key and fails it, returning the lockout.
func fail(t *testing.T, l *LoginLimiter, key string) time.Duration {
	t.Helper()
	a, wait := l.Begin(key)
	if a == nil {
		t.Fatalf("attempt for %s refused (wait %v)", key, wait)
	}
	return a.Fail()
}

func TestLoginLimiterBackoff(t *testing.T) {
	l := NewLoginLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.Now = func() time.Time { return now }

	for i := 0; i < l.FreeAttempts; i++ {
		if d := fail(t, l, "1.2.3.4"); d != 0 {
			t.Fatalf("free attempt %d should not lock, got %v", i+1, d)
		}
	}
	if d := fail(t, l, "1.2.3.4"); d != time.Second {
		t.Fatalf("first lockout = %v, want 1s", d)
	}
	if a, wait := l.Begin("1.2.3.4"); a != nil || wait <= 0 {
		t.Fatal("expected lockout")
	}
	// Other clients are unaffected.
	if a, _ := l.Begin("5.6.7.8"); a == nil {
		t.Fatal("other IP must not be throttled")
	}

	now = now.Add(time.Second)
	if d := fail(t, l, "1.2.3.4"); d != 2*time.Second {
		t.Fatalf("second lockout = %v, want 2s", d)
	}
	for range 20 {
		now = now.Add(l.MaxDelay)
		fail(t, l, "1.2.3.4")
	}
	now = now.Add(time.Hour)
	a, _ := l.Begin("1.2.3.4")
	if d := a.Fail(); d != l.MaxDelay {
		t.Fatalf("lockout must cap at %v, got %v", l.MaxDelay, d)
	}

	now = now.Add(time.Hour)
	a, _ = l.Begin("1.2.3.4")
	a.Succeed()
	a.End() // a no-op after the verdict
	for i := 0; i < l.FreeAttempts; i++ {
		if d := fail(t, l, "1.2.3.4"); d != 0 {
			t.Fatalf("success must clear the failures; attempt %d locked %v", i+1, d)
		}
	}
}

// Attempts still being checked use up the free budget: parallel guesses cannot all
// start before the first failure is recorded, and past the budget one runs at a time.
func TestLoginLimiterCountsAttemptsInFlight(t *testing.T) {
	l := NewLoginLimiter()
	now := time.Unix(1_700_000_000, 0)
	l.Now = func() time.Time { return now }

	var inflight []*LoginAttempt
	for {
		a, _ := l.Begin("1.2.3.4")
		if a == nil {
			break
		}
		inflight = append(inflight, a)
		if len(inflight) > l.FreeAttempts {
			t.Fatalf("%d attempts in flight at once, budget %d", len(inflight), l.FreeAttempts)
		}
	}
	if len(inflight) != l.FreeAttempts {
		t.Fatalf("%d attempts allowed in parallel, want %d", len(inflight), l.FreeAttempts)
	}
	// An attempt without a verdict gives its slot back.
	inflight[0].End()
	if a, _ := l.Begin("1.2.3.4"); a == nil {
		t.Fatal("an ended attempt's slot was not given back")
	} else {
		inflight[0] = a
	}
	for _, a := range inflight {
		a.Fail()
	}
	now = now.Add(time.Hour)
	first, _ := l.Begin("1.2.3.4")
	if first == nil {
		t.Fatal("past the lockout, one attempt must be allowed")
	}
	if second, _ := l.Begin("1.2.3.4"); second != nil {
		t.Fatal("past the free budget, a second parallel attempt was allowed")
	}
}

func TestClientIPBehindLocalProxy(t *testing.T) {
	for _, tc := range []struct {
		remote string
		xff    []string
		want   string
	}{
		{"203.0.113.7:5555", nil, "203.0.113.7"},
		// A remote peer's forwarding header is the client's own claim: ignored.
		{"203.0.113.7:5555", []string{"198.51.100.1"}, "203.0.113.7"},
		{"127.0.0.1:5555", nil, "127.0.0.1"},
		// A loopback proxy (tailscale serve) appends the real peer last.
		{"127.0.0.1:5555", []string{"100.64.0.9"}, "100.64.0.9"},
		{"[::1]:5555", []string{"1.1.1.1, 100.64.0.9"}, "100.64.0.9"},
		{"127.0.0.1:5555", []string{"1.1.1.1", "100.64.0.10"}, "100.64.0.10"},
		{"127.0.0.1:5555", []string{"junk"}, "127.0.0.1"},
	} {
		r := httptest.NewRequest("POST", "/api/auth/login", nil)
		r.RemoteAddr = tc.remote
		for _, v := range tc.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := ClientIP(r); got != tc.want {
			t.Errorf("ClientIP(%s, xff %q) = %q, want %q", tc.remote, tc.xff, got, tc.want)
		}
	}
}
