// Package jira syncs a Jira project's issues (Jira Cloud, REST API v3; Jira Data Center
// with a personal access token) with a Syre project (docs/design/trackers.md). Jira has
// real workflows, so Syre's fields map onto Jira's:
//
//   - status: by the status's category (new, indeterminate, done) and name: a new status
//     named Backlog is backlog, any other new one ready; in progress is running, review
//     when its name says review, awaiting_decision when it says blocked; done is done,
//     canceled when the resolution or name says won't do, canceled, duplicate or declined.
//     Syre moves an issue with the workflow's transitions.
//   - priority: Highest P0, High P1, Medium P2, Low and Lowest P3.
//   - kind: the issue type (Bug, Epic, Spike, Chore, Initiative; Task, Story and Sub-task
//     are features). Syre files bugs as Bug, epics as Epic, the rest as Task.
//   - parent: Jira's parent field (epics, sub-tasks).
//   - claim: while Syre leases an issue, the account claim_as names is its assignee.
//     Otherwise the assignee is a person's, pulled by display name and never pushed.
//   - description: Atlassian Document Format, read and written as plain text (adf.go).
//
// Pull reads the project's issues updated since the cursor with JQL; push creates and
// edits issues. Polling only: Jira never calls the hub.
package jira

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/apiclient"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tracker"
)

// Kind is the tracker kind.
const Kind = "jira"

// Config is a jira tracker's config_json.
type Config struct {
	// Site is the Jira site, e.g. "https://acme.atlassian.net". Its token is the one the
	// hub keeps for the site's host.
	Site string `json:"site"`
	// Project is the project key, e.g. "PLAT".
	Project string `json:"project"`
	// Email is the Atlassian account's email: with it the token is an API token sent as
	// HTTP Basic email:token (Jira Cloud); without it a personal access token sent as a
	// bearer token (Jira Data Center).
	Email string `json:"email,omitempty"`
	// ClaimAs is the accountId Syre assigns while it works an issue ("": no claims).
	ClaimAs string `json:"claim_as,omitempty"`
}

// issueFields are the fields Syre reads.
const issueFields = "summary,description,status,labels,priority,assignee,parent,issuetype,updated,resolution"

// pageSize is how many issues a search page asks for.
const pageSize = 100

// statusCategory is the category of a Jira status.
type statusCategory string

const (
	categoryNew           statusCategory = "new"
	categoryIndeterminate statusCategory = "indeterminate"
	categoryDone          statusCategory = "done"
	categoryUndefined     statusCategory = "undefined"
)

// priorityName is a priority of Jira's default scheme.
type priorityName string

const (
	priorityHighest priorityName = "Highest"
	priorityHigh    priorityName = "High"
	priorityMedium  priorityName = "Medium"
	priorityLow     priorityName = "Low"
	priorityLowest  priorityName = "Lowest"
)

// Tracker is one Jira project's issues.
type Tracker struct {
	cfg   Config
	site  string
	host  string
	creds tracker.Credentials
	http  *http.Client

	mu    sync.Mutex
	token string
	zone  *time.Location // the account's time zone, JQL's (nil until read)
}

// NewFactory returns the tracker.Factory of jira trackers: tokens from creds, requests
// through hc (nil: a rate-limited client).
func NewFactory(creds tracker.Credentials, hc *http.Client) tracker.Factory {
	return func(_ context.Context, t store.Tracker) (tracker.Tracker, error) {
		var cfg Config
		if err := json.Unmarshal([]byte(t.ConfigJSON), &cfg); err != nil {
			return nil, fmt.Errorf("jira tracker config: %w", err)
		}
		return New(cfg, creds, hc)
	}
}

// New builds the adapter for cfg.
func New(cfg Config, creds tracker.Credentials, hc *http.Client) (*Tracker, error) {
	site := strings.TrimRight(strings.TrimSpace(cfg.Site), "/")
	u, err := url.Parse(site)
	if site == "" || err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("jira tracker config needs site as https://<site>, not %q", cfg.Site)
	}
	cfg.Project = strings.TrimSpace(cfg.Project)
	if cfg.Project == "" || strings.ContainsAny(cfg.Project, "\" \t\n") {
		return nil, fmt.Errorf("jira tracker config needs project as a project key, not %q", cfg.Project)
	}
	cfg.Email, cfg.ClaimAs = strings.TrimSpace(cfg.Email), strings.TrimSpace(cfg.ClaimAs)
	return &Tracker{cfg: cfg, site: site, host: strings.ToLower(u.Host), creds: creds, http: hc}, nil
}

func (j *Tracker) Kind() string { return Kind }

func (j *Tracker) Capabilities() tracker.Caps {
	return tracker.Caps{Hierarchy: true, Claims: j.cfg.ClaimAs != ""}
}

// client is the API client with the site's token, looked up once per cycle (at Pull).
func (j *Tracker) client() *apiclient.Client {
	j.mu.Lock()
	token := j.token
	j.mu.Unlock()
	email := j.cfg.Email
	return &apiclient.Client{HTTP: j.http, Name: "jira", Authorize: func(r *http.Request) {
		switch {
		case token == "":
		case email != "":
			r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(email+":"+token)))
		default:
			r.Header.Set("Authorization", "Bearer "+token)
		}
	}}
}

func (j *Tracker) refreshToken(ctx context.Context) error {
	if j.creds == nil {
		return nil
	}
	tok, err := j.creds.Token(ctx, j.host)
	if err != nil {
		return fmt.Errorf("jira: a token for %s: %w", j.host, err)
	}
	j.mu.Lock()
	j.token = tok
	j.mu.Unlock()
	return nil
}

// timeZone is the account's time zone, in which JQL reads dates: read once from
// /myself, UTC when it does not load.
func (j *Tracker) timeZone(ctx context.Context, c *apiclient.Client) *time.Location {
	j.mu.Lock()
	zone := j.zone
	j.mu.Unlock()
	if zone != nil {
		return zone
	}
	zone = time.UTC
	resp, err := c.Do(ctx, http.MethodGet, j.site+"/rest/api/3/myself", nil)
	if err == nil && resp.OK() {
		var me struct {
			TimeZone string `json:"timeZone"`
		}
		if resp.Decode(&me) == nil && me.TimeZone != "" {
			if loc, err := time.LoadLocation(me.TimeZone); err == nil {
				zone = loc
			}
		}
	}
	j.mu.Lock()
	j.zone = zone
	j.mu.Unlock()
	return zone
}

// jiraTime is a Jira timestamp ("2026-12-05T16:40:02.123+0000").
type jiraTime struct{ time.Time }

const jiraTimeLayout = "2006-01-02T15:04:05.000-0700"

func (t *jiraTime) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil || s == "" {
		return err
	}
	for _, layout := range []string{jiraTimeLayout, time.RFC3339Nano} {
		if v, err := time.Parse(layout, s); err == nil {
			t.Time = v
			return nil
		}
	}
	return fmt.Errorf("jira: %q is not a time", s)
}

func (t jiraTime) MarshalJSON() ([]byte, error) { return json.Marshal(t.Format(jiraTimeLayout)) }

type named struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

type keyed struct {
	Key string `json:"key"`
}

type jiraUser struct {
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName"`
}

type jiraStatus struct {
	Name           string `json:"name"`
	StatusCategory struct {
		Key statusCategory `json:"key"`
	} `json:"statusCategory"`
}

type jiraFields struct {
	Summary     string     `json:"summary"`
	Description *adfNode   `json:"description"`
	Status      jiraStatus `json:"status"`
	Labels      []string   `json:"labels"`
	Priority    *named     `json:"priority"`
	Assignee    *jiraUser  `json:"assignee"`
	Parent      *keyed     `json:"parent"`
	IssueType   named      `json:"issuetype"`
	Updated     jiraTime   `json:"updated"`
	Resolution  *named     `json:"resolution"`
}

// jiraIssue is an issue as the REST API returns it.
type jiraIssue struct {
	ID     string     `json:"id,omitempty"`
	Key    string     `json:"key"`
	Fields jiraFields `json:"fields"`
}

// Pull returns the project's issues updated at or after cursor (RFC 3339; "" all).
func (j *Tracker) Pull(ctx context.Context, cursor string) ([]tracker.Item, string, error) {
	if err := j.refreshToken(ctx); err != nil {
		return nil, cursor, err
	}
	c := j.client()
	jql := `project = "` + j.cfg.Project + `"`
	var newest time.Time
	if cursor != "" {
		since, err := time.Parse(time.RFC3339, cursor)
		if err != nil {
			return nil, cursor, fmt.Errorf("jira: cursor %q: %w", cursor, err)
		}
		newest = since
		// JQL reads dates in the account's zone, to the minute: a minute early re-reads a
		// few issues, which their versions then skip.
		jql += ` AND updated >= "` + since.In(j.timeZone(ctx, c)).Add(-time.Minute).Format("2006/01/02 15:04") + `"`
	}
	jql += " ORDER BY updated ASC"
	var out []tracker.Item
	token := ""
	for {
		q := url.Values{"jql": {jql}, "fields": {issueFields}, "maxResults": {strconv.Itoa(pageSize)}}
		if token != "" {
			q.Set("nextPageToken", token)
		}
		resp, err := c.Do(ctx, http.MethodGet, j.site+"/rest/api/3/search/jql?"+q.Encode(), nil)
		if err != nil {
			return nil, cursor, err
		}
		if !resp.OK() {
			return nil, cursor, c.Err(resp, "search issues")
		}
		var page struct {
			Issues        []jiraIssue `json:"issues"`
			NextPageToken string      `json:"nextPageToken"`
			IsLast        bool        `json:"isLast"`
		}
		if err := resp.Decode(&page); err != nil {
			return nil, cursor, fmt.Errorf("jira: decode search: %w", err)
		}
		for _, is := range page.Issues {
			out = append(out, j.item(is))
			if u := is.Fields.Updated.Time; u.After(newest) {
				newest = u
			}
		}
		if page.IsLast || page.NextPageToken == "" || page.NextPageToken == token {
			break
		}
		token = page.NextPageToken
	}
	next := cursor
	if !newest.IsZero() {
		next = newest.UTC().Format(time.RFC3339)
	}
	return out, next, nil
}

// item maps an issue to Syre's words.
func (j *Tracker) item(is jiraIssue) tracker.Item {
	f := is.Fields
	it := tracker.Item{ExternalID: is.Key, URL: j.site + "/browse/" + is.Key, Kind: kindOf(f.IssueType.Name),
		Title: f.Summary, Body: adfToText(f.Description), Labels: append([]string{}, f.Labels...),
		Status: statusOf(f.Status.StatusCategory.Key, f.Status.Name, f.Resolution)}
	if f.Priority != nil {
		it.Priority = priorityOf(f.Priority.Name)
	}
	if f.Parent != nil {
		it.ParentExternalID = f.Parent.Key
	}
	if a := f.Assignee; a != nil {
		if j.cfg.ClaimAs != "" && a.AccountID == j.cfg.ClaimAs {
			it.Claim = &tracker.Claim{By: tracker.SyreActor, Authority: tracker.SyreAuthority}
		} else {
			it.Assignee = a.DisplayName
		}
	}
	it.Version = version(f.Updated.Time, it)
	return it
}

// statusOf is a status in Syre's words.
func statusOf(cat statusCategory, name string, resolution *named) store.IssueStatus {
	lower := strings.ToLower(name)
	switch cat {
	case categoryNew:
		if lower == "backlog" {
			return store.IssueStatusBacklog
		}
		return store.IssueStatusReady
	case categoryIndeterminate:
		switch {
		case strings.Contains(lower, "review"):
			return store.IssueStatusReview
		case strings.Contains(lower, "block"):
			return store.IssueStatusAwaitingDecision
		}
		return store.IssueStatusRunning
	case categoryDone:
		if canceledWords(lower) || (resolution != nil && canceledWords(strings.ToLower(resolution.Name))) {
			return store.IssueStatusCanceled
		}
		return store.IssueStatusDone
	case categoryUndefined:
	}
	return ""
}

func canceledWords(s string) bool {
	for _, w := range []string{"won't do", "wont do", "won't fix", "cancel", "duplicate", "declined"} {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// priorityOf maps a priority name to P0..P3 ("" for one outside the default scheme).
func priorityOf(name string) string {
	switch p := priorityName(strings.TrimSpace(name)); p {
	case priorityHighest:
		return "P0"
	case priorityHigh:
		return "P1"
	case priorityMedium:
		return "P2"
	case priorityLow, priorityLowest:
		return "P3"
	}
	return ""
}

// priorityFor is the priority name a Syre priority is pushed as ("" none).
func priorityFor(p string) priorityName {
	switch strings.ToUpper(p) {
	case "P0":
		return priorityHighest
	case "P1":
		return priorityHigh
	case "P2":
		return priorityMedium
	case "P3":
		return priorityLow
	}
	return ""
}

// kindOf maps an issue type to a kind ("" when it names none).
func kindOf(issueType string) store.IssueKind {
	switch strings.ToLower(strings.TrimSpace(issueType)) {
	case "bug":
		return store.IssueKindBug
	case "epic":
		return store.IssueKindEpic
	case "spike":
		return store.IssueKindSpike
	case "chore":
		return store.IssueKindChore
	case "initiative":
		return store.IssueKindInitiative
	case "task", "story", "sub-task", "subtask":
		return store.IssueKindFeature
	}
	return ""
}

// issueTypeFor is the issue type Syre files a kind as.
func issueTypeFor(kind store.IssueKind) string {
	switch kind {
	case store.IssueKindBug:
		return "Bug"
	case store.IssueKindEpic:
		return "Epic"
	case store.IssueKindInitiative, store.IssueKindFeature, store.IssueKindChore, store.IssueKindSpike:
		return "Task"
	}
	return "Task"
}

// version is the issue's updated stamp plus a hash of what Syre syncs, so an edit within
// the stamp's resolution still changes it.
func version(updated time.Time, it tracker.Item) string {
	it.Version, it.URL = "", ""
	raw, err := json.Marshal(it, json.Deterministic(true))
	stamp := updated.UTC().Format(time.RFC3339Nano)
	if err != nil {
		return stamp
	}
	sum := sha256.Sum256(raw)
	return stamp + "#" + hex.EncodeToString(sum[:6])
}

// Push creates or edits issues.
func (j *Tracker) Push(ctx context.Context, items []tracker.PushItem) ([]tracker.PushResult, error) {
	c := j.client()
	out := make([]tracker.PushResult, 0, len(items))
	for _, p := range items {
		res := tracker.PushResult{IssueID: p.IssueID, ExternalID: p.ExternalID}
		is, err := j.pushOne(ctx, c, p)
		if is.Key != "" {
			res.ExternalID = is.Key
		}
		if err != nil {
			res.Err = err
		} else {
			it := j.item(is)
			res.URL, res.Version = it.URL, it.Version
		}
		out = append(out, res)
	}
	return out, nil
}

func (j *Tracker) issueURL(key string) string {
	return j.site + "/rest/api/3/issue/" + url.PathEscape(key)
}

// pushOne writes one item and returns the issue as Jira has it afterwards (its key set
// as soon as it exists, also with an error).
func (j *Tracker) pushOne(ctx context.Context, c *apiclient.Client, p tracker.PushItem) (jiraIssue, error) {
	it := p.Item
	fields := map[string]any{"summary": it.Title, "labels": append([]string{}, it.Labels...)}
	if d := textToADF(it.Body); d != nil {
		fields["description"] = d
	}
	if pr := priorityFor(it.Priority); pr != "" {
		fields["priority"] = named{Name: string(pr)}
	}
	key := p.ExternalID
	if key == "" {
		fields["project"] = keyed{Key: j.cfg.Project}
		fields["issuetype"] = named{Name: issueTypeFor(it.Kind)}
		if it.ParentExternalID != "" {
			fields["parent"] = keyed{Key: it.ParentExternalID}
		}
		resp, err := c.Do(ctx, http.MethodPost, j.site+"/rest/api/3/issue", map[string]any{"fields": fields})
		if err != nil {
			return jiraIssue{}, err
		}
		if !resp.OK() {
			return jiraIssue{}, c.Err(resp, "create issue")
		}
		var created jiraIssue
		if err := resp.Decode(&created); err != nil {
			return jiraIssue{}, fmt.Errorf("jira: decode created issue: %w", err)
		}
		if created.Key == "" {
			return jiraIssue{}, fmt.Errorf("jira: the created issue has no key")
		}
		key = created.Key
	} else {
		resp, err := c.Do(ctx, http.MethodPut, j.issueURL(key), map[string]any{"fields": fields})
		if err != nil {
			return jiraIssue{Key: key}, err
		}
		if !resp.OK() {
			return jiraIssue{Key: key}, c.Err(resp, "edit issue")
		}
	}
	is, err := j.get(ctx, c, key)
	if err != nil {
		return jiraIssue{Key: key}, err
	}
	moved, err := j.transition(ctx, c, is, it.Status)
	if err != nil {
		return is, err
	}
	assigned, err := j.claim(ctx, c, is, it.Claim != nil)
	if err != nil {
		return is, err
	}
	if moved || assigned {
		return j.get(ctx, c, key)
	}
	return is, nil
}

func (j *Tracker) get(ctx context.Context, c *apiclient.Client, key string) (jiraIssue, error) {
	resp, err := c.Do(ctx, http.MethodGet, j.issueURL(key)+"?fields="+issueFields, nil)
	if err != nil {
		return jiraIssue{Key: key}, err
	}
	if !resp.OK() {
		return jiraIssue{Key: key}, c.Err(resp, "read issue")
	}
	var is jiraIssue
	if err := resp.Decode(&is); err != nil {
		return jiraIssue{Key: key}, fmt.Errorf("jira: decode issue: %w", err)
	}
	return is, nil
}

// transition moves is to a status that reads as want, when it does not already. Syre's
// awaiting_decision and failed leave the workflow alone; a workflow with no status that
// reads as want takes one of want's category (To Do for backlog, Done for canceled).
func (j *Tracker) transition(ctx context.Context, c *apiclient.Client, is jiraIssue, want store.IssueStatus) (bool, error) {
	var cat statusCategory
	switch want {
	case store.IssueStatusBacklog, store.IssueStatusReady:
		cat = categoryNew
	case store.IssueStatusRunning, store.IssueStatusReview:
		cat = categoryIndeterminate
	case store.IssueStatusDone, store.IssueStatusCanceled:
		cat = categoryDone
	case store.IssueStatusAwaitingDecision, store.IssueStatusFailed:
		fallthrough
	default:
		return false, nil
	}
	st := is.Fields.Status
	if statusOf(st.StatusCategory.Key, st.Name, is.Fields.Resolution) == want {
		return false, nil
	}
	resp, err := c.Do(ctx, http.MethodGet, j.issueURL(is.Key)+"/transitions", nil)
	if err != nil {
		return false, err
	}
	if !resp.OK() {
		return false, c.Err(resp, "list transitions")
	}
	var list struct {
		Transitions []struct {
			ID string     `json:"id"`
			To jiraStatus `json:"to"`
		} `json:"transitions"`
	}
	if err := resp.Decode(&list); err != nil {
		return false, fmt.Errorf("jira: decode transitions: %w", err)
	}
	id := ""
	for _, t := range list.Transitions {
		if statusOf(t.To.StatusCategory.Key, t.To.Name, nil) == want {
			id = t.ID
			break
		}
	}
	if id == "" {
		if st.StatusCategory.Key == cat {
			return false, nil // as close as the workflow gets
		}
		for _, t := range list.Transitions {
			if t.To.StatusCategory.Key == cat {
				id = t.ID
				break
			}
		}
	}
	if id == "" {
		return false, fmt.Errorf("jira: no transition of %s leads to a %s status", is.Key, want)
	}
	resp, err = c.Do(ctx, http.MethodPost, j.issueURL(is.Key)+"/transitions", map[string]any{"transition": map[string]string{"id": id}})
	if err != nil {
		return false, err
	}
	if !resp.OK() {
		return false, c.Err(resp, "transition issue")
	}
	return true, nil
}

// claim assigns the claim_as account while Syre holds the issue and unassigns it after;
// a person's assignment is left alone.
func (j *Tracker) claim(ctx context.Context, c *apiclient.Client, is jiraIssue, held bool) (bool, error) {
	if j.cfg.ClaimAs == "" {
		return false, nil
	}
	assigned := is.Fields.Assignee != nil && is.Fields.Assignee.AccountID == j.cfg.ClaimAs
	var body map[string]any
	switch {
	case held && !assigned:
		body = map[string]any{"accountId": j.cfg.ClaimAs}
	case !held && assigned:
		body = map[string]any{"accountId": nil}
	default:
		return false, nil
	}
	resp, err := c.Do(ctx, http.MethodPut, j.issueURL(is.Key)+"/assignee", body)
	if err != nil {
		return false, err
	}
	if !resp.OK() {
		return false, c.Err(resp, "assign issue")
	}
	return true, nil
}
