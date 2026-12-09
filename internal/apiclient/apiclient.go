// Package apiclient is the small JSON-over-HTTP client the tracker adapters (GitHub
// Issues, Linear, Jira) and the forges (GitHub, GitLab, Forgejo, Bitbucket) share:
// authentication, bounded responses, error messages that never carry a token, Link
// header paging, and rate limits through internal/ratelimit.
package apiclient

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ratelimit"
	"github.com/BryanSant/syre/internal/textutil"
)

// MaxResponseBytes bounds a response body.
const MaxResponseBytes = 8 << 20

// Timeout bounds one request.
const Timeout = 30 * time.Second

// defaultHTTP is the client of a Client without one: shared, so the limits a host
// announced hold every adapter's next request to it.
var defaultHTTP = ratelimit.Client(Timeout)

// ErrUnauthorized: the API refused the credential (401, or 403 that is not a rate limit).
var ErrUnauthorized = errors.New("the API refused the credential")

// ErrNotFound: the API answered 404.
var ErrNotFound = errors.New("not found")

// Client sends JSON requests to one API.
type Client struct {
	// HTTP does the requests (ratelimit.Client when nil).
	HTTP *http.Client
	// Name names the API in errors ("github", "linear", "jira").
	Name string
	// Authorize sets the request's credential.
	Authorize func(*http.Request)
	// Accept is the Accept header (application/json when empty).
	Accept string
	// Header holds other headers every request carries.
	Header http.Header
}

// Response is an answer.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// OK reports a 2xx status.
func (r Response) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Decode reads the body into v.
func (r Response) Decode(v any) error { return json.Unmarshal(r.Body, v) }

// Do sends method to url with body (nil: none) as JSON.
func (c *Client) Do(ctx context.Context, method, url string, body any) (Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return Response{}, fmt.Errorf("%s: encode request: %w", c.Name, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return Response{}, fmt.Errorf("%s: build request: %w", c.Name, err)
	}
	for k, vs := range c.Header {
		req.Header[k] = vs
	}
	req.Header.Set("Accept", cmpOr(c.Accept, "application/json"))
	req.Header.Set("User-Agent", "syre")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Authorize != nil {
		c.Authorize(req)
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("%s %s: %w", c.Name, method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes))
	if err != nil {
		return Response{}, fmt.Errorf("%s: read response: %w", c.Name, err)
	}
	return Response{Status: resp.StatusCode, Header: resp.Header, Body: data}, nil
}

// Err is a non-2xx answer as an error naming op: ErrUnauthorized, ErrNotFound, or the
// status with the API's message.
func (c *Client) Err(r Response, op string) error {
	msg := fmt.Sprintf("%s %s: HTTP %d", c.Name, op, r.Status)
	if m := message(r.Body); m != "" {
		msg += ": " + m
	}
	switch {
	case r.Status == http.StatusUnauthorized, r.Status == http.StatusForbidden && !ratelimit.Limited(r.Status, r.Header):
		return fmt.Errorf("%w: %s", ErrUnauthorized, msg)
	case r.Status == http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, msg)
	default:
		return errors.New(msg)
	}
}

// message is the API's error message: GitHub's "message", Jira's "errorMessages" and
// "errors", GraphQL's "errors[].message". At most 300 bytes, one line.
func message(body []byte) string {
	var e struct {
		Message       string   `json:"message"`
		ErrorMessages []string `json:"errorMessages"`
		Errors        jsonAny  `json:"errors"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	parts := []string{}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	parts = append(parts, e.ErrorMessages...)
	parts = append(parts, e.Errors.messages()...)
	return textutil.TruncateBytes(textutil.OneLine(strings.Join(parts, "; ")), 300)

}

// jsonAny is a JSON value of a shape that varies by API (Jira: an object of field
// messages; GraphQL and GitHub: an array of objects with a message).
type jsonAny struct{ v any }

func (j *jsonAny) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &j.v) }

func (j jsonAny) messages() []string {
	var out []string
	switch v := j.v.(type) {
	case map[string]any:
		for k, m := range v {
			if s, ok := m.(string); ok {
				out = append(out, k+": "+s)
			}
		}
	case []any:
		for _, e := range v {
			if o, ok := e.(map[string]any); ok {
				if s, ok := o["message"].(string); ok {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// NextLink is the rel="next" target of a response's Link headers (RFC 8288, as GitHub
// and the OCI distribution API page their answers; "" when none). It may be relative.
func NextLink(h http.Header) string {
	for _, v := range h.Values("Link") {
		for part := range strings.SplitSeq(v, ",") {
			target, params, ok := strings.Cut(strings.TrimSpace(part), ";")
			if !ok || !strings.Contains(strings.ReplaceAll(params, " ", ""), `rel="next"`) {
				continue
			}
			if t := strings.TrimSpace(target); len(t) > 2 && t[0] == '<' && t[len(t)-1] == '>' {
				return t[1 : len(t)-1]
			}
		}
	}
	return ""
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
