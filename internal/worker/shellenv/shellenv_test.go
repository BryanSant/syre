package shellenv

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseSentinelEnvNullDelimited(t *testing.T) {
	raw := []byte("Welcome to zsh!\nstarship init noise\n" +
		startMarker +
		"PATH=/opt/homebrew/bin:/usr/bin\x00" +
		"JAVA_HOME=/Library/Java/jdk-25\x00" +
		"MULTI=line1\nline2\x00" +
		"PWD=/tmp/should-be-dropped\x00" +
		"SHLVL=2\x00" +
		"TERM=xterm-256color\x00" +
		ProbeEnvVar + "=1\x00" +
		endMarker +
		"\ntrailing noise")

	got, err := ParseSentinelEnv(raw, startMarker, endMarker)
	if err != nil {
		t.Fatalf("ParseSentinelEnv: %v", err)
	}
	if got["PATH"] != "/opt/homebrew/bin:/usr/bin" {
		t.Errorf("PATH = %q", got["PATH"])
	}
	if got["JAVA_HOME"] != "/Library/Java/jdk-25" {
		t.Errorf("JAVA_HOME = %q", got["JAVA_HOME"])
	}
	if got["MULTI"] != "line1\nline2" {
		t.Errorf("MULTI = %q", got["MULTI"])
	}
	for _, banned := range []string{"PWD", "SHLVL", "TERM", ProbeEnvVar} {
		if _, exists := got[banned]; exists {
			t.Errorf("ephemeral var %q should have been filtered out", banned)
		}
	}
}

func TestParseSentinelEnvLineFallback(t *testing.T) {
	raw := []byte("MOTD banner\n" +
		startMarker +
		"GOPATH=/Users/u/go\n" +
		"MULTILINE=first\nsecond line\n" +
		"PS1=$ \n" +
		"EDITOR=nvim\n" +
		endMarker)

	got, err := ParseSentinelEnv(raw, startMarker, endMarker)
	if err != nil {
		t.Fatalf("ParseSentinelEnv: %v", err)
	}
	if got["GOPATH"] != "/Users/u/go" {
		t.Errorf("GOPATH = %q", got["GOPATH"])
	}
	if got["MULTILINE"] != "first\nsecond line" {
		t.Errorf("MULTILINE = %q", got["MULTILINE"])
	}
	if got["EDITOR"] != "nvim" {
		t.Errorf("EDITOR = %q", got["EDITOR"])
	}
	if _, exists := got["PS1"]; exists {
		t.Errorf("PS1 should be filtered out")
	}
}

func TestParseSentinelEnvMissingMarkers(t *testing.T) {
	if _, err := ParseSentinelEnv([]byte("no markers here"), startMarker, endMarker); err == nil {
		t.Fatal("expected error when start marker is missing")
	}
	if _, err := ParseSentinelEnv([]byte(startMarker+"PATH=/bin"), startMarker, endMarker); err == nil {
		t.Fatal("expected error when end marker is missing")
	}
}

func TestMergePrecedenceAndProtection(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HOME=/Users/u",
		"SYRE_STATE_DIR=/daemon/state",
		"SYRED_SANDBOX_ALLOW_SHELL=1",
		"KEEP_BASE=yes",
	}
	overlay := map[string]string{
		"PATH":                      "/opt/homebrew/bin:/usr/bin",
		"JAVA_HOME":                 "/jdks/25",
		"SYRE_STATE_DIR":            "/user/rc/should-not-win",
		"SYRED_SANDBOX_ALLOW_SHELL": "0",
		"PWD":                       "/wrong/dir",
		"SHLVL":                     "3",
	}

	merged := Merge(base, overlay)
	want := map[string]string{
		"PATH":                      "/opt/homebrew/bin:/usr/bin",
		"HOME":                      "/Users/u",
		"JAVA_HOME":                 "/jdks/25",
		"SYRE_STATE_DIR":            "/daemon/state",
		"SYRED_SANDBOX_ALLOW_SHELL": "1",
		"KEEP_BASE":                 "yes",
	}
	for k, w := range want {
		if got := LookupEnv(merged, k); got != w {
			t.Errorf("%s = %q, want %q", k, got, w)
		}
	}
	for _, banned := range []string{"PWD", "SHLVL"} {
		if got := LookupEnv(merged, banned); got != "" {
			t.Errorf("ephemeral %s leaked into merged env: %q", banned, got)
		}
	}
}

func TestMergeWindowsCaseInsensitive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only case-insensitive key test")
	}
	base := []string{"Path=C:\\Windows\\System32"}
	overlay := map[string]string{"PATH": "C:\\Tools;C:\\Windows\\System32"}
	merged := Merge(base, overlay)
	if len(merged) != 1 {
		t.Fatalf("expected 1 merged PATH entry, got %v", merged)
	}
	if got := LookupEnv(merged, "PATH"); got != "C:\\Tools;C:\\Windows\\System32" {
		t.Errorf("PATH = %q", got)
	}
}

func TestResolverCachingInvalidationAndDisable(t *testing.T) {
	var calls atomic.Int32
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	stamp := "v1"

	r := New(Options{
		TTL: 5 * time.Minute,
		Base: func() []string {
			return []string{"PATH=/usr/bin", "BASE=1"}
		},
		RCStamp: func() string { return stamp },
		Now:     func() time.Time { return now },
		Probe: func(_ context.Context) (map[string]string, string, error) {
			n := calls.Add(1)
			return map[string]string{
				"PATH":     "/custom/bin:/usr/bin",
				"CALL_NUM": string(rune('0' + n)),
			}, "test-probe", nil
		},
	})

	env1 := r.Environ()
	if LookupEnv(env1, "PATH") != "/custom/bin:/usr/bin" {
		t.Fatalf("PATH = %q", LookupEnv(env1, "PATH"))
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// Second call within TTL and same stamp hits cache.
	_ = r.Environ()
	if calls.Load() != 1 {
		t.Fatalf("expected cached call, got %d probes", calls.Load())
	}

	// An rc file change is seen within rcCheckEvery and invalidates the cache.
	stamp = "v2"
	if env := r.Environ(); calls.Load() != 1 || LookupEnv(env, "CALL_NUM") != "1" {
		t.Fatalf("rc files were stat'ed again within %s: calls=%d", rcCheckEvery, calls.Load())
	}
	now = now.Add(rcCheckEvery)
	env2 := r.Environ()
	if calls.Load() != 2 || LookupEnv(env2, "CALL_NUM") != "2" {
		t.Fatalf("stamp invalidation failed: calls=%d CALL_NUM=%q", calls.Load(), LookupEnv(env2, "CALL_NUM"))
	}

	// Advancing time past TTL invalidates cache.
	now = now.Add(6 * time.Minute)
	_ = r.Environ()
	if calls.Load() != 3 {
		t.Fatalf("TTL expiry failed: calls=%d", calls.Load())
	}

	// Disabling returns base directly without probing.
	r.SetDisabled(true)
	env3 := r.Environ()
	if LookupEnv(env3, "PATH") != "/usr/bin" || LookupEnv(env3, "CALL_NUM") != "" {
		t.Fatalf("disabled env should equal base, got %v", env3)
	}
	if calls.Load() != 3 {
		t.Fatalf("disabled resolver should not probe, calls=%d", calls.Load())
	}
	if st := r.Status(); st.Enabled || st.Source != "disabled" {
		t.Fatalf("disabled status = %+v", st)
	}
}

// Environ reuses its merged environment until the overlay or the base changes, and
// hands each caller its own copy.
func TestResolverEnvironFollowsTheBase(t *testing.T) {
	base := []string{"PATH=/usr/bin", "A=1"}
	r := New(Options{
		Base:    func() []string { return slices.Clone(base) },
		RCStamp: func() string { return "" },
		Probe: func(context.Context) (map[string]string, string, error) {
			return map[string]string{"PATH": "/custom/bin"}, "test-probe", nil
		},
	})
	env := r.Environ()
	env[0] = "MUTATED=1"
	if got := r.Environ(); LookupEnv(got, "A") != "1" || LookupEnv(got, "MUTATED") != "" || LookupEnv(got, "PATH") != "/custom/bin" {
		t.Fatalf("env = %v", got)
	}
	base = append(base, "B=2")
	if got := LookupEnv(r.Environ(), "B"); got != "2" {
		t.Fatalf("a changed base was not merged: B=%q", got)
	}
}

func TestResolverFailedProbeKeepsLastGoodEnv(t *testing.T) {
	fail := false
	stamp := "v1"
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	r := New(Options{
		Base:    func() []string { return []string{"PATH=/usr/bin"} },
		RCStamp: func() string { return stamp },
		Now:     func() time.Time { return now },
		Probe: func(_ context.Context) (map[string]string, string, error) {
			if fail {
				return nil, "fallback", errors.New("probe timed out")
			}
			return map[string]string{"PATH": "/custom/bin:/usr/bin"}, "test-probe", nil
		},
	})
	if got := r.PATH(); got != "/custom/bin:/usr/bin" {
		t.Fatalf("PATH = %q", got)
	}
	fail, stamp, now = true, "v2", now.Add(rcCheckEvery)
	if got := r.PATH(); got != "/custom/bin:/usr/bin" {
		t.Fatalf("after a failed probe PATH = %q, want the last good one", got)
	}
	if st := r.Status(); st.Err == "" || st.PATH != "/custom/bin:/usr/bin" {
		t.Fatalf("status = %+v", st)
	}
}

func TestResolverErrorFallbackAndSingleflight(t *testing.T) {
	var calls atomic.Int32
	gate := make(chan struct{})
	r := New(Options{
		Base: func() []string { return []string{"PATH=/usr/bin"} },
		Probe: func(_ context.Context) (map[string]string, string, error) {
			calls.Add(1)
			<-gate
			return nil, "fallback", errors.New("boom")
		},
	})

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			env := r.Environ()
			if LookupEnv(env, "PATH") != "/usr/bin" {
				t.Errorf("fallback PATH = %q", LookupEnv(env, "PATH"))
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected singleflight to deduplicate concurrent probes, got %d", calls.Load())
	}
	st := r.Status()
	if st.Err == "" {
		t.Fatalf("expected status error, got %+v", st)
	}
}
