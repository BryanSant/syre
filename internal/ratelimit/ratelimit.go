// Package ratelimit reads the rate-limit signals of the third-party HTTP APIs Syre polls
// (GitHub, GitLab, Bitbucket, Linear, Jira) and backs off on them. A Transport waits out
// a short limit and retries; a longer one fails fast with an *Error that says until when,
// so a poller (the tracker syncer, the release gate, ref polling) skips the API until
// then instead of hammering it.
//
// The signals, by API:
//
//   - Retry-After (seconds or an HTTP date), on any error status: GitHub's secondary
//     limits, Jira, Bitbucket.
//   - X-RateLimit-Remaining / X-RateLimit-Reset (GitHub: Unix seconds; Jira: an ISO 8601
//     time), RateLimit-Remaining / RateLimit-Reset (GitLab: Unix seconds),
//     X-RateLimit-Requests-Remaining / X-RateLimit-Requests-Reset (Linear: Unix
//     milliseconds).
//
// A response is limited when its status is 429, or it is an error (4xx) that says no
// request remains or to retry after a while (GitHub answers 403, Linear 400). A
// successful response whose remaining count is 0 also holds the next request until the
// reset, so the limit is never hit in the first place.
package ratelimit

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultWait is how long a limited response without a reset time holds requests.
const DefaultWait = time.Minute

// Error says an API asked for no request to Host before Until.
type Error struct {
	Host   string
	Until  time.Time
	Status int
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s is rate limited until %s", e.Host, e.Until.UTC().Format(time.RFC3339))
}

// remainingHeaders and resetHeaders are read in order; the first present wins.
var (
	remainingHeaders = []string{"X-RateLimit-Remaining", "RateLimit-Remaining", "X-RateLimit-Requests-Remaining"}
	resetHeaders     = []string{"X-RateLimit-Reset", "RateLimit-Reset", "X-RateLimit-Requests-Reset"}
)

// Exhausted reports whether h says no request remains in the current window.
func Exhausted(h http.Header) bool {
	for _, k := range remainingHeaders {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			return err == nil && n <= 0
		}
	}
	return false
}

// Limited reports whether a response of status with headers h is a rate limit.
func Limited(status int, h http.Header) bool {
	switch {
	case status == http.StatusTooManyRequests:
		return true
	case status >= 400 && status < 500:
		return Exhausted(h) || strings.TrimSpace(h.Get("Retry-After")) != ""
	default:
		return false
	}
}

// Until reads when the API allows the next request: Retry-After, else the reset header,
// else now plus DefaultWait. ok is false when h names no time at all.
func Until(h http.Header, now time.Time) (time.Time, bool) {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil && secs >= 0 {
			return now.Add(time.Duration(secs) * time.Second), true
		}
		if t, err := http.ParseTime(v); err == nil {
			return t, true
		}
	}
	for _, k := range resetHeaders {
		v := strings.TrimSpace(h.Get(k))
		if v == "" {
			continue
		}
		if t, ok := parseReset(v, now); ok {
			return t, true
		}
	}
	return now.Add(DefaultWait), false
}

// parseReset reads a reset header: Unix milliseconds, Unix seconds, seconds from now (a
// small number), or an ISO 8601 time.
func parseReset(v string, now time.Time) (time.Time, bool) {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		switch {
		case n > 1e12:
			return time.UnixMilli(n), true
		case n > 1e9:
			return time.Unix(n, 0), true
		case n >= 0:
			return now.Add(time.Duration(n) * time.Second), true
		}
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00", "2006-01-02T15:04:05.000Z0700"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// Transport is an http.RoundTripper that keeps to the limits the APIs announce, per
// host: a request to a host that is held waits when the hold ends within MaxWait (and is
// retried once after a limited answer), else fails at once with an *Error.
type Transport struct {
	// Base does the requests (http.DefaultTransport when nil).
	Base http.RoundTripper
	// MaxWait is the longest a request waits for a limit to pass (0: never waits).
	MaxWait time.Duration
	// Now and Sleep are the clock (tests).
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error

	mu    sync.Mutex
	until map[string]time.Time
}

// NewTransport returns a Transport over base that waits at most maxWait.
func NewTransport(base http.RoundTripper, maxWait time.Duration) *Transport {
	return &Transport{Base: base, MaxWait: maxWait}
}

// Client is an http.Client with a Transport (DefaultMaxWait) and the timeout.
func Client(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: NewTransport(nil, DefaultMaxWait)}
}

// DefaultMaxWait is how long a Client's request waits out a limit before it fails.
const DefaultMaxWait = 10 * time.Second

func (t *Transport) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Transport) sleep(ctx context.Context, d time.Duration) error {
	if t.Sleep != nil {
		return t.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

// held is when host may be asked again (zero: now).
func (t *Transport) held(host string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.until[host]
}

func (t *Transport) hold(host string, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.until == nil {
		t.until = map[string]time.Time{}
	}
	if until.After(t.until[host]) {
		t.until[host] = until
	}
}

// wait waits for host's hold to end, or fails with an *Error when it ends after MaxWait.
func (t *Transport) wait(ctx context.Context, host string, status int) error {
	until := t.held(host)
	d := until.Sub(t.now())
	if d <= 0 {
		return nil
	}
	if d > t.MaxWait {
		return &Error{Host: host, Until: until, Status: status}
	}
	return t.sleep(ctx, d)
}

// RoundTrip sends req, keeping to host's announced limits.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	if err := t.wait(req.Context(), host, 0); err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		resp, err := t.base().RoundTrip(req)
		if err != nil {
			return nil, err
		}
		limited := Limited(resp.StatusCode, resp.Header)
		if limited || Exhausted(resp.Header) {
			until, _ := Until(resp.Header, t.now())
			t.hold(host, until)
		}
		if !limited {
			return resp, nil
		}
		// A limited answer carries nothing the caller needs: drain and close it.
		resp.Body.Close()
		replayable := req.Body == nil || req.GetBody != nil
		if attempt > 0 || !replayable {
			return nil, &Error{Host: host, Until: t.held(host), Status: resp.StatusCode}
		}
		if err := t.wait(req.Context(), host, resp.StatusCode); err != nil {
			return nil, err
		}
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = body
		}
	}
}
