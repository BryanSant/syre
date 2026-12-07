package ratelimit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestUntilReadsEachAPIsHeaders(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		h    http.Header
		want time.Time
	}{
		{"retry-after seconds", http.Header{"Retry-After": {"30"}}, now.Add(30 * time.Second)},
		{"retry-after date", http.Header{"Retry-After": {now.Add(time.Hour).Format(http.TimeFormat)}}, now.Add(time.Hour)},
		{"github unix seconds", http.Header{"X-Ratelimit-Reset": {strconv.FormatInt(now.Add(5*time.Minute).Unix(), 10)}}, now.Add(5 * time.Minute)},
		{"gitlab", http.Header{"Ratelimit-Reset": {strconv.FormatInt(now.Add(2*time.Minute).Unix(), 10)}}, now.Add(2 * time.Minute)},
		{"linear unix ms", http.Header{"X-Ratelimit-Requests-Reset": {strconv.FormatInt(now.Add(90*time.Second).UnixMilli(), 10)}}, now.Add(90 * time.Second)},
		{"jira iso", http.Header{"X-Ratelimit-Reset": {now.Add(3 * time.Minute).Format("2006-01-02T15:04Z07:00")}}, now.Add(3 * time.Minute)},
	}
	for _, c := range cases {
		got, ok := Until(c.h, now)
		if !ok || !got.Equal(c.want) {
			t.Errorf("%s: Until = %v %v, want %v", c.name, got, ok, c.want)
		}
	}
	if got, ok := Until(http.Header{}, now); ok || !got.Equal(now.Add(DefaultWait)) {
		t.Errorf("no headers: %v %v", got, ok)
	}
}

func TestLimited(t *testing.T) {
	for _, c := range []struct {
		status int
		h      http.Header
		want   bool
	}{
		{429, nil, true},
		{403, http.Header{"X-Ratelimit-Remaining": {"0"}}, true},          // GitHub's primary limit
		{403, http.Header{"Retry-After": {"60"}}, true},                   // GitHub's secondary limit
		{400, http.Header{"X-Ratelimit-Requests-Remaining": {"0"}}, true}, // Linear
		{403, http.Header{"X-Ratelimit-Remaining": {"12"}}, false},        // a real permission error
		{200, http.Header{"X-Ratelimit-Remaining": {"0"}}, false},
		{503, http.Header{"Retry-After": {"5"}}, false},
	} {
		if got := Limited(c.status, c.h); got != c.want {
			t.Errorf("Limited(%d, %v) = %v", c.status, c.h, got)
		}
	}
}

// A short limit is waited out and the request retried once; a long one fails at once
// with an *Error, and so does every request to that host until it ends.
func TestTransportWaitsOrFailsFast(t *testing.T) {
	var calls atomic.Int32
	var retryAfter atomic.Value
	retryAfter.Store("2")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", retryAfter.Load().(string))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	now := time.Unix(1_800_000_000, 0)
	var slept time.Duration
	tr := &Transport{MaxWait: 10 * time.Second, Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error { slept += d; now = now.Add(d); return nil }}
	c := &http.Client{Transport: tr}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || calls.Load() != 2 || slept != 2*time.Second {
		t.Fatalf("status %d after %d calls, slept %v", resp.StatusCode, calls.Load(), slept)
	}

	calls.Store(0)
	retryAfter.Store("3600")
	_, err = c.Get(srv.URL)
	var rl *Error
	if !errors.As(err, &rl) || !rl.Until.Equal(now.Add(time.Hour)) || rl.Status != http.StatusTooManyRequests {
		t.Fatalf("long limit: %v", err)
	}
	before := calls.Load()
	if _, err := c.Get(srv.URL); !errors.As(err, &rl) {
		t.Fatalf("held host: %v", err)
	}
	if calls.Load() != before {
		t.Fatal("a held host was asked again")
	}
}

// A successful answer that used the window's last request holds the next request until
// the reset.
func TestTransportHoldsAfterTheLastRequest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(20*time.Minute).Unix(), 10))
	}))
	defer srv.Close()
	tr := &Transport{MaxWait: time.Second, Now: func() time.Time { return now }}
	c := &http.Client{Transport: tr}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var rl *Error
	if _, err := c.Get(srv.URL); !errors.As(err, &rl) || !rl.Until.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("second request: %v", err)
	}
}
