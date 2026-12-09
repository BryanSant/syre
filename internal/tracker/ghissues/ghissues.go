// Package ghissues syncs a GitHub repository's issues (github.com or GitHub Enterprise
// Server) with a Syre project over GitHub's REST API (docs/design/trackers.md). GitHub
// Issues has two states and labels, so Syre's fields are carried as GitHub carries them:
//
//   - status: closed as completed is done, closed as not planned is canceled; an open
//     issue is ready when it has the ready label (config ready_label, "ready"), else
//     backlog. Syre's other statuses (running, review, ...) show as open without it.
//   - kind and priority: labels (bug, chore, spike, epic, initiative; P0..P3).
//   - acceptance: the task list under the body's "Acceptance" heading.
//   - claim: while Syre leases an issue, the account claim_as names (a bot account) is
//     one of its assignees. Other assignees are people: the first is the issue's assignee.
//
// Pull reads the issues updated since the cursor (pull requests skipped); push creates
// and edits issues. Polling only: GitHub never calls the hub.
package ghissues

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tracker"
	"github.com/BryanSant/syre/internal/tracker/apiclient"
)

// Kind is the tracker kind.
const Kind = "github_issues"

// DefaultReadyLabel marks an open issue as ready.
const DefaultReadyLabel = "ready"

// Config is a github_issues tracker's config_json.
type Config struct {
	// Repo is the repository, "owner/name".
	Repo string `json:"repo"`
	// Host is GitHub's host: github.com (default) or a GitHub Enterprise Server's. Its
	// token is the one the hub keeps for that host.
	Host string `json:"host,omitempty"`
	// APIURL overrides the API root (default: https://api.github.com, or
	// https://<host>/api/v3).
	APIURL string `json:"api_url,omitempty"`
	// ReadyLabel is the label that makes an open issue ready (default "ready").
	ReadyLabel string `json:"ready_label,omitempty"`
	// ClaimAs is the login Syre assigns while it works an issue ("": no claims).
	ClaimAs string `json:"claim_as,omitempty"`
}

// issueState is an issue's state as GitHub names it.
type issueState string

const (
	stateOpen   issueState = "open"
	stateClosed issueState = "closed"
)

// stateReason says why an issue is in its state.
type stateReason string

const (
	reasonNone       stateReason = ""
	reasonCompleted  stateReason = "completed"
	reasonNotPlanned stateReason = "not_planned"
	reasonReopened   stateReason = "reopened"
	reasonDuplicate  stateReason = "duplicate"
)

// Tracker is one repository's issues.
type Tracker struct {
	cfg   Config
	owner string
	name  string
	api   string
	creds tracker.Credentials
	http  *http.Client

	mu    sync.Mutex
	token string
}

// NewFactory returns the tracker.Factory of github_issues trackers: tokens from creds,
// requests through hc (nil: a rate-limited client).
func NewFactory(creds tracker.Credentials, hc *http.Client) tracker.Factory {
	return func(_ context.Context, t store.Tracker) (tracker.Tracker, error) {
		var cfg Config
		if err := json.Unmarshal([]byte(t.ConfigJSON), &cfg); err != nil {
			return nil, fmt.Errorf("github_issues tracker config: %w", err)
		}
		return New(cfg, creds, hc)
	}
}

// New builds the adapter for cfg.
func New(cfg Config, creds tracker.Credentials, hc *http.Client) (*Tracker, error) {
	owner, name, ok := strings.Cut(strings.Trim(strings.TrimSpace(cfg.Repo), "/"), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("github_issues tracker config needs repo as owner/name, not %q", cfg.Repo)
	}
	cfg.Host = forge.NormalizeHost(cmpOr(cfg.Host, "github.com"))
	cfg.ReadyLabel = cmpOr(strings.TrimSpace(cfg.ReadyLabel), DefaultReadyLabel)
	api := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if api == "" {
		api = forge.APIBaseFor("https", forge.GitHub, cfg.Host)
	}
	return &Tracker{cfg: cfg, owner: owner, name: name, api: api, creds: creds, http: hc}, nil
}

func (g *Tracker) Kind() string { return Kind }

func (g *Tracker) Capabilities() tracker.Caps {
	return tracker.Caps{Acceptance: true, Claims: g.cfg.ClaimAs != ""}
}

// client is the API client with the host's token, looked up once per cycle (at Pull).
func (g *Tracker) client() *apiclient.Client {
	g.mu.Lock()
	token := g.token
	g.mu.Unlock()
	return &apiclient.Client{HTTP: g.http, Name: "github", Accept: "application/vnd.github+json",
		Header: http.Header{"X-Github-Api-Version": {"2022-11-28"}},
		Authorize: func(r *http.Request) {
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
		}}
}

func (g *Tracker) refreshToken(ctx context.Context) error {
	if g.creds == nil {
		return nil
	}
	tok, err := g.creds.Token(ctx, g.cfg.Host)
	if err != nil {
		return fmt.Errorf("github_issues: a token for %s: %w", g.cfg.Host, err)
	}
	g.mu.Lock()
	g.token = tok
	g.mu.Unlock()
	return nil
}

func (g *Tracker) issuesURL() string {
	return g.api + "/repos/" + url.PathEscape(g.owner) + "/" + url.PathEscape(g.name) + "/issues"
}

// ghUser is a GitHub account.
type ghUser struct {
	Login string `json:"login"`
}

// ghIssue is an issue as the REST API returns it.
type ghIssue struct {
	Number      int         `json:"number"`
	HTMLURL     string      `json:"html_url"`
	Title       string      `json:"title"`
	Body        string      `json:"body"`
	State       issueState  `json:"state"`
	StateReason stateReason `json:"state_reason"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignees   []ghUser  `json:"assignees"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
}

// Pull returns the issues updated at or after cursor (RFC 3339; "" everything).
func (g *Tracker) Pull(ctx context.Context, cursor string) ([]tracker.Item, string, error) {
	if err := g.refreshToken(ctx); err != nil {
		return nil, cursor, err
	}
	q := url.Values{"state": {"all"}, "sort": {"updated"}, "direction": {"asc"}, "per_page": {"100"}}
	if cursor != "" {
		q.Set("since", cursor)
	}
	c := g.client()
	next, newest := g.issuesURL()+"?"+q.Encode(), cursor
	var out []tracker.Item
	for next != "" {
		resp, err := c.Do(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, cursor, err
		}
		if !resp.OK() {
			return nil, cursor, c.Err(resp, "list issues")
		}
		var page []ghIssue
		if err := resp.Decode(&page); err != nil {
			return nil, cursor, fmt.Errorf("github: decode issues: %w", err)
		}
		for _, is := range page {
			if is.PullRequest != nil {
				continue
			}
			out = append(out, g.item(is))
			if s := is.UpdatedAt.UTC().Format(time.RFC3339); s > newest {
				newest = s
			}
		}
		next = nextLink(resp.Header.Get("Link"))
	}
	return out, newest, nil
}

// item maps an issue to Syre's words.
func (g *Tracker) item(is ghIssue) tracker.Item {
	names := make([]string, 0, len(is.Labels))
	for _, l := range is.Labels {
		names = append(names, l.Name)
	}
	lf := tracker.ReadLabels(names, g.cfg.ReadyLabel)
	body, acc, hasAcc := tracker.SplitAcceptance(is.Body)
	it := tracker.Item{ExternalID: g.externalID(is.Number), URL: is.HTMLURL, Kind: lf.Kind, Title: is.Title,
		Body: body, Labels: lf.Rest, Priority: lf.Priority, Status: status(is, lf.Ready)}
	if hasAcc {
		it.Acceptance = acc
	}
	for _, a := range is.Assignees {
		switch {
		case g.cfg.ClaimAs != "" && strings.EqualFold(a.Login, g.cfg.ClaimAs):
			it.Claim = &tracker.Claim{By: tracker.SyreActor, Authority: tracker.SyreAuthority}
		case it.Assignee == "":
			it.Assignee = a.Login
		}
	}
	it.Version = version(is.UpdatedAt, it)
	return it
}

// status is an issue's status in Syre's words.
func status(is ghIssue, ready bool) string {
	switch is.State {
	case stateClosed:
		switch is.StateReason {
		case reasonNotPlanned, reasonDuplicate:
			return store.IssueStatusCanceled
		case reasonNone, reasonCompleted, reasonReopened:
			return store.IssueStatusDone
		}
		return store.IssueStatusDone
	case stateOpen:
		if ready {
			return store.IssueStatusReady
		}
		return store.IssueStatusBacklog
	}
	return ""
}

// version is the issue's updated stamp plus a hash of what Syre syncs, so an edit in
// the same second as the last sync still changes it.
func version(updated time.Time, it tracker.Item) string {
	it.Version, it.URL = "", ""
	raw, err := json.Marshal(it, json.Deterministic(true))
	stamp := updated.UTC().Format(time.RFC3339)
	if err != nil {
		return stamp
	}
	sum := sha256.Sum256(raw)
	return stamp + "#" + hex.EncodeToString(sum[:6])
}

// externalID is how Syre names issue n: "<repo>#<n>".
func (g *Tracker) externalID(n int) string { return g.name + "#" + strconv.Itoa(n) }

func number(externalID string) (int, error) {
	_, n, ok := strings.Cut(externalID, "#")
	if !ok {
		return 0, fmt.Errorf("github: %q is not an issue of this tracker", externalID)
	}
	return strconv.Atoi(n)
}

// Push creates or edits issues.
func (g *Tracker) Push(ctx context.Context, items []tracker.PushItem) ([]tracker.PushResult, error) {
	c := g.client()
	out := make([]tracker.PushResult, 0, len(items))
	for _, p := range items {
		res := tracker.PushResult{IssueID: p.IssueID, ExternalID: p.ExternalID}
		is, err := g.pushOne(ctx, c, p)
		if is.Number != 0 {
			it := g.item(is)
			res.ExternalID, res.URL = it.ExternalID, it.URL
			if err == nil {
				res.Version = it.Version
			}
		}
		res.Err = err
		out = append(out, res)
	}
	return out, nil
}

func (g *Tracker) pushOne(ctx context.Context, c *apiclient.Client, p tracker.PushItem) (ghIssue, error) {
	it := p.Item
	fields := map[string]any{
		"title":  it.Title,
		"body":   tracker.JoinAcceptance(it.Body, it.Acceptance),
		"labels": tracker.LabelFields{Kind: it.Kind, Priority: it.Priority, Ready: it.Status == store.IssueStatusReady, Rest: it.Labels}.Labels(g.cfg.ReadyLabel),
	}
	// known is the issue as GitHub had it last, returned with an error once it exists.
	var target string
	var known ghIssue
	if p.ExternalID == "" {
		resp, err := c.Do(ctx, http.MethodPost, g.issuesURL(), fields)
		if err != nil {
			return ghIssue{}, err
		}
		if !resp.OK() {
			return ghIssue{}, c.Err(resp, "create issue")
		}
		var created ghIssue
		if err := resp.Decode(&created); err != nil {
			return ghIssue{}, fmt.Errorf("github: decode issue: %w", err)
		}
		target = g.issuesURL() + "/" + strconv.Itoa(created.Number)
		if closed, _ := closing(it.Status); !closed {
			return g.claim(ctx, c, target, created, it.Claim != nil)
		}
		known = created
	} else {
		n, err := number(p.ExternalID)
		if err != nil {
			return ghIssue{}, err
		}
		target = g.issuesURL() + "/" + strconv.Itoa(n)
	}
	closed, reason := closing(it.Status)
	if closed {
		fields["state"], fields["state_reason"] = stateClosed, reason
	} else {
		fields["state"] = stateOpen
	}
	resp, err := c.Do(ctx, http.MethodPatch, target, fields)
	if err != nil {
		return known, err
	}
	if !resp.OK() {
		return known, c.Err(resp, "edit issue")
	}
	var is ghIssue
	if err := resp.Decode(&is); err != nil {
		return known, fmt.Errorf("github: decode issue: %w", err)
	}
	return g.claim(ctx, c, target, is, it.Claim != nil)
}

// closing is how Syre's status closes an issue (false: it stays open).
func closing(status string) (bool, stateReason) {
	switch status {
	case store.IssueStatusDone:
		return true, reasonCompleted
	case store.IssueStatusCanceled:
		return true, reasonNotPlanned
	}
	return false, reasonNone
}

// claim adds or removes the claim_as assignee as Syre holds the issue or not, without
// touching the people assigned; is is the issue as GitHub has it now, and what claim
// returns with an error.
func (g *Tracker) claim(ctx context.Context, c *apiclient.Client, target string, is ghIssue, held bool) (ghIssue, error) {
	if g.cfg.ClaimAs == "" {
		return is, nil
	}
	assigned := slices.ContainsFunc(is.Assignees, func(a ghUser) bool { return strings.EqualFold(a.Login, g.cfg.ClaimAs) })
	method := ""
	switch {
	case held && !assigned:
		method = http.MethodPost
	case !held && assigned:
		method = http.MethodDelete
	default:
		return is, nil
	}
	resp, err := c.Do(ctx, method, target+"/assignees", map[string][]string{"assignees": {g.cfg.ClaimAs}})
	if err != nil {
		return is, err
	}
	if !resp.OK() {
		return is, c.Err(resp, "assign issue")
	}
	var out ghIssue
	if err := resp.Decode(&out); err != nil {
		return is, fmt.Errorf("github: decode issue: %w", err)
	}
	return out, nil
}

// nextLink is the rel="next" URL of a Link header ("" none).
func nextLink(h string) string {
	for _, part := range strings.Split(h, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		if i, j := strings.IndexByte(part, '<'), strings.IndexByte(part, '>'); i >= 0 && j > i+1 {
			return part[i+1 : j]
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
