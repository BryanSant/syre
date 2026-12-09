// Package linear syncs a Linear team's issues with a Syre project over Linear's GraphQL
// API (docs/design/trackers.md). Linear has the fields Syre needs, so most map directly:
//
//   - status: the workflow state's type (triage and backlog are backlog, unstarted is
//     ready, started is running, or review when the state's name says so, completed is
//     done, canceled is canceled). On push Syre picks the team's first state of the type
//     its status needs; awaiting_decision and failed leave the state as it is.
//   - priority: Linear's priority (urgent P0, high P1, medium P2, low P3; none "").
//   - kind: a label named like a Syre kind (bug, chore, spike, epic, initiative).
//   - hierarchy: sub-issues (parent); DAG: "blocks" relations.
//   - acceptance: the task list under the description's "Acceptance" heading.
//   - claim: while Syre leases an issue, the user claim_as names (by email) is its
//     assignee. Another assignee is a person: the issue's assignee in Syre.
//
// Issues are named by their identifier (ENG-123), which Syre shows as the issue's ID.
// Pull reads the issues updated since the cursor (archived and trashed ones as deleted);
// push creates and edits issues. Polling only: Linear never calls the hub.
package linear

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/apiclient"
	"github.com/BryanSant/syre/internal/ratelimit"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tracker"
)

// Kind is the tracker kind.
const Kind = "linear"

// DefaultAPIURL is Linear's GraphQL endpoint.
const DefaultAPIURL = "https://api.linear.app/graphql"

// Config is a linear tracker's config_json.
type Config struct {
	// Team is the team's key ("ENG") whose issues sync with the Syre project.
	Team string `json:"team"`
	// APIURL overrides the GraphQL endpoint (default DefaultAPIURL). Its host names the
	// token the hub keeps (api.linear.app).
	APIURL string `json:"api_url,omitempty"`
	// ClaimAs is the email of the Linear user Syre assigns while it works an issue ("":
	// no claims).
	ClaimAs string `json:"claim_as,omitempty"`
}

// stateType is a workflow state's type as Linear names it.
type stateType string

const (
	stateTriage    stateType = "triage"
	stateBacklog   stateType = "backlog"
	stateUnstarted stateType = "unstarted"
	stateStarted   stateType = "started"
	stateCompleted stateType = "completed"
	stateCanceled  stateType = "canceled"
)

// priority is Linear's priority: 0 none, 1 urgent .. 4 low.
type priority int

const (
	priorityNone   priority = 0
	priorityUrgent priority = 1
	priorityHigh   priority = 2
	priorityMedium priority = 3
	priorityLow    priority = 4
)

// relationType is an issue relation's type.
type relationType string

const (
	relationBlocks    relationType = "blocks"
	relationDuplicate relationType = "duplicate"
	relationRelated   relationType = "related"
	relationSimilar   relationType = "similar"
)

// Tracker is one Linear team's issues.
type Tracker struct {
	cfg   Config
	api   string
	host  string
	creds tracker.Credentials
	http  *http.Client

	mu    sync.Mutex
	token string
	// ids maps identifiers (ENG-123) to Linear's issue ids, as pulls and pushes saw them.
	ids map[string]string
	// The team, its workflow states and the labels Syre named, read once per cycle.
	team   *team
	labels map[string]string
	// claimID is claim_as's user id.
	claimID string
}

// NewFactory returns the tracker.Factory of linear trackers: tokens from creds, requests
// through hc (nil: a rate-limited client).
func NewFactory(creds tracker.Credentials, hc *http.Client) tracker.Factory {
	return func(_ context.Context, t store.Tracker) (tracker.Tracker, error) {
		var cfg Config
		if err := json.Unmarshal([]byte(t.ConfigJSON), &cfg); err != nil {
			return nil, fmt.Errorf("linear tracker config: %w", err)
		}
		return New(cfg, creds, hc)
	}
}

// New builds the adapter for cfg.
func New(cfg Config, creds tracker.Credentials, hc *http.Client) (*Tracker, error) {
	cfg.Team = strings.TrimSpace(cfg.Team)
	if cfg.Team == "" {
		return nil, errors.New("linear tracker config needs team (the team's key, such as ENG)")
	}
	cfg.ClaimAs = strings.TrimSpace(cfg.ClaimAs)
	api := strings.TrimSpace(cmp.Or(cfg.APIURL, DefaultAPIURL))
	u, err := url.Parse(api)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("linear tracker config: api_url %q is not a URL", cfg.APIURL)
	}
	return &Tracker{cfg: cfg, api: api, host: strings.ToLower(u.Host), creds: creds, http: hc, ids: map[string]string{}}, nil
}

func (l *Tracker) Kind() string { return Kind }

func (l *Tracker) Capabilities() tracker.Caps {
	return tracker.Caps{Hierarchy: true, DAG: true, Acceptance: true, Claims: l.cfg.ClaimAs != ""}
}

// client is the API client with the host's token, looked up once per cycle (at Pull). A
// personal API key goes as it is; an OAuth token as a bearer token.
func (l *Tracker) client() *apiclient.Client {
	l.mu.Lock()
	token := l.token
	l.mu.Unlock()
	return &apiclient.Client{HTTP: l.http, Name: "linear", Authorize: func(r *http.Request) {
		switch {
		case token == "":
		case strings.HasPrefix(token, "lin_oauth_"):
			r.Header.Set("Authorization", "Bearer "+token)
		default:
			r.Header.Set("Authorization", token)
		}
	}}
}

func (l *Tracker) refreshToken(ctx context.Context) error {
	if l.creds == nil {
		return nil
	}
	tok, err := l.creds.Token(ctx, l.host)
	if err != nil {
		return fmt.Errorf("linear: a token for %s: %w", l.host, err)
	}
	l.mu.Lock()
	l.token = tok
	l.mu.Unlock()
	return nil
}

// gqlError is one GraphQL error.
type gqlError struct {
	Message    string `json:"message"`
	Extensions struct {
		Code string `json:"code"`
	} `json:"extensions"`
}

// gql runs a query or mutation and decodes its data into out (nil: none). A RATELIMITED
// error is a *ratelimit.Error until the reset the headers name.
func (l *Tracker) gql(ctx context.Context, c *apiclient.Client, op, query string, vars map[string]any, out any) error {
	resp, err := c.Do(ctx, http.MethodPost, l.api, map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	var env struct {
		Data   jsontext.Value `json:"data"`
		Errors []gqlError     `json:"errors"`
	}
	decErr := resp.Decode(&env)
	for _, e := range env.Errors {
		if e.Extensions.Code == "RATELIMITED" {
			until, _ := ratelimit.Until(resp.Header, time.Now())
			return &ratelimit.Error{Host: l.host, Until: until, Status: resp.Status}
		}
	}
	if !resp.OK() {
		return c.Err(resp, op)
	}
	if decErr != nil {
		return fmt.Errorf("linear: decode %s: %w", op, decErr)
	}
	if len(env.Errors) > 0 {
		msgs := make([]string, 0, len(env.Errors))
		for _, e := range env.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("linear %s: %s", op, strings.Join(msgs, "; "))
	}
	if out == nil || len(env.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("linear: decode %s: %w", op, err)
	}
	return nil
}

// issueFields are the fields of an issue Syre reads, in pulls and mutation results alike.
const issueFields = `id identifier url title description priority updatedAt archivedAt trashed
state { id name type } labels { nodes { name } } assignee { email name } parent { id identifier }
inverseRelations { nodes { type issue { id identifier } } }`

const (
	pullQuery = `query SyreIssues($filter: IssueFilter, $after: String) {
issues(filter: $filter, first: 100, after: $after, orderBy: updatedAt, includeArchived: true) {
nodes { ` + issueFields + ` } pageInfo { hasNextPage endCursor } } }`
	issueQuery     = `query SyreIssue($id: String!) { issue(id: $id) { ` + issueFields + ` } }`
	teamQuery      = `query SyreTeam($key: String!) { teams(filter: {key: {eq: $key}}) { nodes { id states { nodes { id name type position } } } } }`
	labelsQuery    = `query SyreLabels($names: [String!]) { issueLabels(filter: {name: {in: $names}}, first: 250) { nodes { id name } } }`
	usersQuery     = `query SyreUser($email: String!) { users(filter: {email: {eq: $email}}) { nodes { id email } } }`
	createMutation = `mutation SyreCreate($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { ` + issueFields + ` } } }`
	updateMutation = `mutation SyreUpdate($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { ` + issueFields + ` } } }`
	blockMutation  = `mutation SyreBlock($input: IssueRelationCreateInput!) { issueRelationCreate(input: $input) { success } }`
	labelMutation  = `mutation SyreLabel($input: IssueLabelCreateInput!) { issueLabelCreate(input: $input) { success issueLabel { id name } } }`
)

// lnRef names another issue.
type lnRef struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier"`
}

// lnIssue is an issue as the API returns it.
type lnIssue struct {
	ID          string     `json:"id"`
	Identifier  string     `json:"identifier"`
	URL         string     `json:"url"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Priority    float64    `json:"priority"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	ArchivedAt  *time.Time `json:"archivedAt"`
	Trashed     *bool      `json:"trashed"`
	State       struct {
		ID   string    `json:"id"`
		Name string    `json:"name"`
		Type stateType `json:"type"`
	} `json:"state"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Assignee *struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	} `json:"assignee"`
	Parent           *lnRef `json:"parent"`
	InverseRelations struct {
		Nodes []struct {
			Type  relationType `json:"type"`
			Issue lnRef        `json:"issue"`
		} `json:"nodes"`
	} `json:"inverseRelations"`
}

// remember records the ids of an issue and those it names.
func (l *Tracker) remember(is lnIssue) {
	l.mu.Lock()
	defer l.mu.Unlock()
	refs := []lnRef{{ID: is.ID, Identifier: is.Identifier}}
	if is.Parent != nil {
		refs = append(refs, *is.Parent)
	}
	for _, r := range is.InverseRelations.Nodes {
		refs = append(refs, r.Issue)
	}
	for _, r := range refs {
		if r.ID != "" && r.Identifier != "" {
			l.ids[r.Identifier] = r.ID
		}
	}
}

// Pull returns the team's issues updated at or after cursor (RFC 3339; "" everything).
// It also starts a cycle: the token, the team and the labels are read afresh.
func (l *Tracker) Pull(ctx context.Context, cursor string) ([]tracker.Item, string, error) {
	if err := l.refreshToken(ctx); err != nil {
		return nil, cursor, err
	}
	l.mu.Lock()
	l.team, l.labels = nil, nil
	l.mu.Unlock()
	filter := map[string]any{"team": map[string]any{"key": map[string]any{"eq": l.cfg.Team}}}
	if cursor != "" {
		filter["updatedAt"] = map[string]any{"gte": cursor}
	}
	c := l.client()
	var out []tracker.Item
	newest, after := cursor, ""
	newestAt, _ := time.Parse(time.RFC3339Nano, cursor)
	for {
		vars := map[string]any{"filter": filter}
		if after != "" {
			vars["after"] = after
		}
		var data struct {
			Issues struct {
				Nodes    []lnIssue `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"issues"`
		}
		if err := l.gql(ctx, c, "list issues", pullQuery, vars, &data); err != nil {
			return nil, cursor, err
		}
		for _, is := range data.Issues.Nodes {
			l.remember(is)
			out = append(out, l.item(is))
			if is.UpdatedAt.After(newestAt) {
				newestAt, newest = is.UpdatedAt, is.UpdatedAt.UTC().Format(time.RFC3339Nano)
			}
		}
		if !data.Issues.PageInfo.HasNextPage || data.Issues.PageInfo.EndCursor == "" {
			break
		}
		after = data.Issues.PageInfo.EndCursor
	}
	return out, newest, nil
}

// item maps an issue to Syre's words.
func (l *Tracker) item(is lnIssue) tracker.Item {
	names := make([]string, 0, len(is.Labels.Nodes))
	for _, n := range is.Labels.Nodes {
		names = append(names, n.Name)
	}
	// Only the kind comes from a label; the priority is Linear's own field, so a label
	// like "P1" stays a label.
	kind := tracker.ReadLabels(names, "").Kind
	labels := slices.Clone(names)
	if kind != "" && kind != store.IssueKindFeature {
		if i := slices.IndexFunc(labels, func(n string) bool { return strings.EqualFold(strings.TrimSpace(n), string(kind)) }); i >= 0 {
			labels = slices.Delete(labels, i, i+1)
		}
	}
	if labels == nil {
		labels = []string{}
	}
	body, acc, hasAcc := tracker.SplitAcceptance(is.Description)
	it := tracker.Item{ExternalID: is.Identifier, URL: is.URL, Kind: kind, Title: is.Title, Body: body, Labels: labels,
		Priority: priorityName(priority(math.Round(is.Priority))), Status: status(is.State.Type, is.State.Name)}
	if hasAcc {
		it.Acceptance = acc
	}
	if a := is.Assignee; a != nil {
		if l.cfg.ClaimAs != "" && strings.EqualFold(a.Email, l.cfg.ClaimAs) {
			it.Claim = &tracker.Claim{By: tracker.SyreActor, Authority: tracker.SyreAuthority}
		} else {
			it.Assignee = cmp.Or(a.Email, a.Name)
		}
	}
	if is.Parent != nil {
		it.ParentExternalID = is.Parent.Identifier
	}
	for _, r := range is.InverseRelations.Nodes {
		switch r.Type {
		case relationBlocks:
			if r.Issue.Identifier != "" {
				it.BlockedBy = append(it.BlockedBy, r.Issue.Identifier)
			}
		case relationDuplicate, relationRelated, relationSimilar:
		}
	}
	sort.Strings(it.BlockedBy)
	it.Deleted = is.ArchivedAt != nil || (is.Trashed != nil && *is.Trashed)
	it.Version = version(is.UpdatedAt, it)
	return it
}

// status is a workflow state in Syre's words.
func status(t stateType, name string) store.IssueStatus {
	switch t {
	case stateTriage, stateBacklog:
		return store.IssueStatusBacklog
	case stateUnstarted:
		return store.IssueStatusReady
	case stateStarted:
		if isReview(name) {
			return store.IssueStatusReview
		}
		return store.IssueStatusRunning
	case stateCompleted:
		return store.IssueStatusDone
	case stateCanceled:
		return store.IssueStatusCanceled
	}
	return ""
}

func isReview(name string) bool { return strings.Contains(strings.ToLower(name), "review") }

// priorityName is Linear's priority in Syre's words.
func priorityName(p priority) string {
	switch p {
	case priorityUrgent:
		return "P0"
	case priorityHigh:
		return "P1"
	case priorityMedium:
		return "P2"
	case priorityLow:
		return "P3"
	case priorityNone:
	}
	return ""
}

// linearPriority is Syre's priority in Linear's terms.
func linearPriority(p string) priority {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case "P0":
		return priorityUrgent
	case "P1":
		return priorityHigh
	case "P2":
		return priorityMedium
	case "P3":
		return priorityLow
	}
	return priorityNone
}

// version is the issue's updated stamp plus a hash of what Syre syncs, so an edit in the
// same instant as the last sync still changes it.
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

// team is the team Syre syncs with and its workflow states, in position order.
type team struct {
	ID     string
	States []wfState
}

type wfState struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Type     stateType `json:"type"`
	Position float64   `json:"position"`
}

func (l *Tracker) teamOf(ctx context.Context, c *apiclient.Client) (*team, error) {
	l.mu.Lock()
	t := l.team
	l.mu.Unlock()
	if t != nil {
		return t, nil
	}
	var data struct {
		Teams struct {
			Nodes []struct {
				ID     string `json:"id"`
				States struct {
					Nodes []wfState `json:"nodes"`
				} `json:"states"`
			} `json:"nodes"`
		} `json:"teams"`
	}
	if err := l.gql(ctx, c, "read team", teamQuery, map[string]any{"key": l.cfg.Team}, &data); err != nil {
		return nil, err
	}
	if len(data.Teams.Nodes) == 0 {
		return nil, fmt.Errorf("linear: no team with key %s", l.cfg.Team)
	}
	n := data.Teams.Nodes[0]
	t = &team{ID: n.ID, States: n.States.Nodes}
	sort.SliceStable(t.States, func(i, j int) bool { return t.States[i].Position < t.States[j].Position })
	l.mu.Lock()
	l.team = t
	l.mu.Unlock()
	return t, nil
}

// stateFor is the workflow state Syre's status moves an issue to ("": leave it).
func (t *team) stateFor(status store.IssueStatus) string {
	first := func(typ stateType, ok func(wfState) bool) string {
		for _, s := range t.States {
			if s.Type == typ && (ok == nil || ok(s)) {
				return s.ID
			}
		}
		return ""
	}
	switch status {
	case store.IssueStatusBacklog:
		return cmp.Or(first(stateBacklog, nil), first(stateTriage, nil))
	case store.IssueStatusReady:
		return first(stateUnstarted, nil)
	case store.IssueStatusRunning:
		return cmp.Or(first(stateStarted, func(s wfState) bool { return !isReview(s.Name) }), first(stateStarted, nil))
	case store.IssueStatusReview:
		return cmp.Or(first(stateStarted, func(s wfState) bool { return isReview(s.Name) }), first(stateStarted, nil))
	case store.IssueStatusDone:
		return first(stateCompleted, nil)
	case store.IssueStatusCanceled:
		return first(stateCanceled, nil)
	case store.IssueStatusAwaitingDecision, store.IssueStatusFailed:
	}
	return "" // awaiting_decision, failed: Linear's state stays
}

// labelIDs are the ids of the named labels, creating the team labels that do not exist.
func (l *Tracker) labelIDs(ctx context.Context, c *apiclient.Client, teamID string, names []string) ([]string, error) {
	l.mu.Lock()
	if l.labels == nil {
		l.labels = map[string]string{}
	}
	var missing []string
	for _, n := range names {
		if _, ok := l.labels[strings.ToLower(n)]; !ok {
			missing = append(missing, n)
		}
	}
	l.mu.Unlock()
	if len(missing) > 0 {
		var data struct {
			IssueLabels struct {
				Nodes []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"nodes"`
			} `json:"issueLabels"`
		}
		if err := l.gql(ctx, c, "find labels", labelsQuery, map[string]any{"names": missing}, &data); err != nil {
			return nil, err
		}
		l.mu.Lock()
		for _, n := range data.IssueLabels.Nodes {
			l.labels[strings.ToLower(n.Name)] = n.ID
		}
		l.mu.Unlock()
		for _, n := range missing {
			l.mu.Lock()
			_, ok := l.labels[strings.ToLower(n)]
			l.mu.Unlock()
			if ok {
				continue
			}
			var created struct {
				IssueLabelCreate struct {
					Success    bool `json:"success"`
					IssueLabel struct {
						ID string `json:"id"`
					} `json:"issueLabel"`
				} `json:"issueLabelCreate"`
			}
			if err := l.gql(ctx, c, "create label", labelMutation, map[string]any{"input": map[string]any{"name": n, "teamId": teamID}}, &created); err != nil {
				return nil, err
			}
			if !created.IssueLabelCreate.Success || created.IssueLabelCreate.IssueLabel.ID == "" {
				return nil, fmt.Errorf("linear: label %q was not created", n)
			}
			l.mu.Lock()
			l.labels[strings.ToLower(n)] = created.IssueLabelCreate.IssueLabel.ID
			l.mu.Unlock()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	ids := make([]string, 0, len(names))
	for _, n := range names {
		if id := l.labels[strings.ToLower(n)]; id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// claimUser is claim_as's user id.
func (l *Tracker) claimUser(ctx context.Context, c *apiclient.Client) (string, error) {
	l.mu.Lock()
	id := l.claimID
	l.mu.Unlock()
	if id != "" {
		return id, nil
	}
	var data struct {
		Users struct {
			Nodes []struct {
				ID string `json:"id"`
			} `json:"nodes"`
		} `json:"users"`
	}
	if err := l.gql(ctx, c, "find claim_as", usersQuery, map[string]any{"email": l.cfg.ClaimAs}, &data); err != nil {
		return "", err
	}
	if len(data.Users.Nodes) == 0 {
		return "", fmt.Errorf("linear: no user with email %s (claim_as)", l.cfg.ClaimAs)
	}
	id = data.Users.Nodes[0].ID
	l.mu.Lock()
	l.claimID = id
	l.mu.Unlock()
	return id, nil
}

// issueID resolves an identifier to Linear's id, asking Linear for one it has not seen.
func (l *Tracker) issueID(ctx context.Context, c *apiclient.Client, identifier string) (string, error) {
	l.mu.Lock()
	id, ok := l.ids[identifier]
	l.mu.Unlock()
	if ok {
		return id, nil
	}
	var data struct {
		Issue *lnIssue `json:"issue"`
	}
	if err := l.gql(ctx, c, "find issue", issueQuery, map[string]any{"id": identifier}, &data); err != nil {
		return "", err
	}
	if data.Issue == nil || data.Issue.ID == "" {
		return "", fmt.Errorf("%w: linear issue %s", apiclient.ErrNotFound, identifier)
	}
	l.remember(*data.Issue)
	return data.Issue.ID, nil
}

// Push creates or edits issues.
func (l *Tracker) Push(ctx context.Context, items []tracker.PushItem) ([]tracker.PushResult, error) {
	c := l.client()
	out := make([]tracker.PushResult, 0, len(items))
	for _, p := range items {
		res := tracker.PushResult{IssueID: p.IssueID, ExternalID: p.ExternalID}
		is, err := l.pushOne(ctx, c, p)
		if is.Identifier != "" {
			l.remember(is)
			it := l.item(is)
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

// mutationResult is issueCreate's or issueUpdate's answer.
type mutationResult struct {
	Success bool     `json:"success"`
	Issue   *lnIssue `json:"issue"`
}

// pushOne writes one item and returns the issue as Linear has it afterwards (also with
// an error, once the issue exists).
func (l *Tracker) pushOne(ctx context.Context, c *apiclient.Client, p tracker.PushItem) (lnIssue, error) {
	it := p.Item
	t, err := l.teamOf(ctx, c)
	if err != nil {
		return lnIssue{}, err
	}
	names := slices.Clone(it.Labels)
	if it.Kind != "" && it.Kind != store.IssueKindFeature && !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, string(it.Kind)) }) {
		names = append(names, string(it.Kind))
	}
	labelIDs, err := l.labelIDs(ctx, c, t.ID, names)
	if err != nil {
		return lnIssue{}, err
	}
	input := map[string]any{
		"title":       it.Title,
		"description": tracker.JoinAcceptance(it.Body, it.Acceptance),
		"priority":    int(linearPriority(it.Priority)),
		"labelIds":    labelIDs,
	}
	if s := t.stateFor(it.Status); s != "" {
		input["stateId"] = s
	}
	if it.ParentExternalID != "" {
		pid, err := l.issueID(ctx, c, it.ParentExternalID)
		if err != nil {
			return lnIssue{}, err
		}
		input["parentId"] = pid
	}
	held := l.cfg.ClaimAs != "" && it.Claim != nil
	if held {
		uid, err := l.claimUser(ctx, c)
		if err != nil {
			return lnIssue{}, err
		}
		input["assigneeId"] = uid
	}

	var is lnIssue
	if p.ExternalID == "" {
		input["teamId"] = t.ID
		var data struct {
			IssueCreate mutationResult `json:"issueCreate"`
		}
		if err := l.gql(ctx, c, "create issue", createMutation, map[string]any{"input": input}, &data); err != nil {
			return lnIssue{}, err
		}
		if !data.IssueCreate.Success || data.IssueCreate.Issue == nil {
			return lnIssue{}, errors.New("linear: the issue was not created")
		}
		is = *data.IssueCreate.Issue
	} else {
		id, err := l.issueID(ctx, c, p.ExternalID)
		if err != nil {
			return lnIssue{}, err
		}
		if is, err = l.update(ctx, c, id, input); err != nil {
			return lnIssue{}, err
		}
	}
	l.remember(is)

	// Release Syre's claim: claim_as is no longer the assignee once Syre lets go.
	if l.cfg.ClaimAs != "" && !held && is.Assignee != nil && strings.EqualFold(is.Assignee.Email, l.cfg.ClaimAs) {
		released, err := l.update(ctx, c, is.ID, map[string]any{"assigneeId": nil})
		if err != nil {
			return is, err
		}
		is = released
	}

	// Blockers Linear does not know of yet.
	have := map[string]bool{}
	for _, r := range is.InverseRelations.Nodes {
		if r.Type == relationBlocks {
			have[r.Issue.Identifier] = true
		}
	}
	related := false
	for _, b := range it.BlockedBy {
		if have[b] {
			continue
		}
		bid, err := l.issueID(ctx, c, b)
		if err != nil {
			return is, err
		}
		var data struct {
			IssueRelationCreate struct {
				Success bool `json:"success"`
			} `json:"issueRelationCreate"`
		}
		in := map[string]any{"issueId": bid, "relatedIssueId": is.ID, "type": relationBlocks}
		if err := l.gql(ctx, c, "relate issues", blockMutation, map[string]any{"input": in}, &data); err != nil {
			return is, err
		}
		if !data.IssueRelationCreate.Success {
			return is, fmt.Errorf("linear: %s blocks %s was not recorded", b, is.Identifier)
		}
		related = true
	}
	if related {
		// The issue as Linear has it now, for the version the next pull will see.
		var data struct {
			Issue *lnIssue `json:"issue"`
		}
		if err := l.gql(ctx, c, "read issue", issueQuery, map[string]any{"id": is.ID}, &data); err != nil {
			return is, err
		}
		if data.Issue == nil {
			return is, fmt.Errorf("%w: linear issue %s", apiclient.ErrNotFound, is.Identifier)
		}
		is = *data.Issue
	}
	return is, nil
}

func (l *Tracker) update(ctx context.Context, c *apiclient.Client, id string, input map[string]any) (lnIssue, error) {
	var data struct {
		IssueUpdate mutationResult `json:"issueUpdate"`
	}
	if err := l.gql(ctx, c, "edit issue", updateMutation, map[string]any{"id": id, "input": input}, &data); err != nil {
		return lnIssue{}, err
	}
	if !data.IssueUpdate.Success || data.IssueUpdate.Issue == nil {
		return lnIssue{}, errors.New("linear: the issue was not updated")
	}
	return *data.IssueUpdate.Issue, nil
}
