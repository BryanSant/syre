package linear

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ratelimit"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tracker"
	"github.com/BryanSant/syre/internal/tracker/trackertest"
)

type tokens map[string]string

func (t tokens) Token(_ context.Context, host string) (string, error) {
	if tok, ok := t[host]; ok {
		return tok, nil
	}
	return "", errors.New("no credential")
}

type gqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// A recorded page of the issues query: the state's type and name give the status,
// Linear's priority the priority, a kind label the kind, the description's task list
// the acceptance, sub-issue and "blocks" relations the hierarchy and DAG, and an
// archived issue is deleted.
func TestPullMapsARecordedPage(t *testing.T) {
	page, err := os.ReadFile("testdata/issues_page.json")
	if err != nil {
		t.Fatal(err)
	}
	var got gqlRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "lin_api_key" {
			http.Error(w, `{"errors":[{"message":"Authentication required"}]}`, http.StatusUnauthorized)
			return
		}
		if json.UnmarshalRead(r.Body, &got) != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		w.Write(page)
	}))
	defer srv.Close()
	l, err := New(Config{Team: "ENG", APIURL: srv.URL + "/graphql", ClaimAs: "syre@acme.dev"}, tokens{strings.TrimPrefix(srv.URL, "http://"): "lin_api_key"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items, next, err := l.Pull(context.Background(), "2026-12-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	filter, _ := got.Variables["filter"].(map[string]any)
	updated, _ := filter["updatedAt"].(map[string]any)
	if !strings.Contains(got.Query, "issues(") || updated["gte"] != "2026-12-01T00:00:00Z" {
		t.Fatalf("request %+v", got)
	}
	if len(items) != 2 || next != "2026-12-05T18:22:31.007Z" {
		t.Fatalf("%d items, cursor %q", len(items), next)
	}
	a := items[0]
	if a.ExternalID != "ENG-41" || a.Kind != store.IssueKindBug || a.Priority != "P1" || a.Status != store.IssueStatusReview ||
		!slices.Equal(a.Labels, []string{"backend", "P1"}) || a.Body != "Users are logged out after the access token refreshes." ||
		len(a.Acceptance) != 2 || !a.Acceptance[0].Done || a.Assignee != "maria@acme.dev" || a.Claim != nil ||
		a.ParentExternalID != "ENG-40" || !slices.Equal(a.BlockedBy, []string{"ENG-39"}) || a.Deleted {
		t.Fatalf("ENG-41 = %+v", a)
	}
	b := items[1]
	if b.ExternalID != "ENG-38" || !b.Deleted || b.Status != store.IssueStatusCanceled || b.Priority != "" || b.Claim == nil || b.Assignee != "" {
		t.Fatalf("ENG-38 = %+v", b)
	}
	if l.ids["ENG-39"] != "0f0e0d0c-aaaa-4bbb-8ccc-dddd00001111" || l.ids["ENG-40"] == "" {
		t.Fatalf("identifiers seen: %v", l.ids)
	}
}

// Linear's RATELIMITED error, and an HTTP 429, say until when.
func TestRateLimitedPullSaysUntilWhen(t *testing.T) {
	reset := time.Now().Add(30 * time.Minute).Truncate(time.Millisecond)
	for _, c := range []struct {
		name string
		h    func(w http.ResponseWriter)
	}{
		{"graphql RATELIMITED", func(w http.ResponseWriter) {
			w.Header().Set("X-RateLimit-Requests-Reset", strconv.FormatInt(reset.UnixMilli(), 10))
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"errors":[{"message":"Rate limit exceeded","extensions":{"code":"RATELIMITED"}}]}`))
		}},
		{"http 429", func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", strconv.Itoa(int(time.Until(reset).Seconds())+1))
			w.WriteHeader(http.StatusTooManyRequests)
		}},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.h(w) }))
		l, err := New(Config{Team: "ENG", APIURL: srv.URL}, nil, ratelimit.Client(5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = l.Pull(context.Background(), "")
		srv.Close()
		var rl *ratelimit.Error
		if !errors.As(err, &rl) || rl.Until.Before(reset.Add(-time.Second)) {
			t.Fatalf("%s: pull: %v", c.name, err)
		}
	}
}

func TestContract(t *testing.T) {
	fake := newFakeLinear(t, "lin_api_test")
	l, err := New(Config{Team: "ENG", APIURL: fake.srv.URL + "/graphql", ClaimAs: "syre@acme.dev"}, tokens{fake.host(): "lin_api_test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	trackertest.Run(t, l, fake)
}

// An OAuth token goes as a bearer token, a personal API key as it is.
func TestAuthorization(t *testing.T) {
	for tok, want := range map[string]string{"lin_api_abc": "lin_api_abc", "lin_oauth_abc": "Bearer lin_oauth_abc"} {
		var got string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Get("Authorization")
			w.Write([]byte(`{"data":{"issues":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`))
		}))
		host := strings.TrimPrefix(srv.URL, "http://")
		l, err := New(Config{Team: "ENG", APIURL: srv.URL}, tokens{host: tok}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := l.Pull(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if got != want {
			t.Fatalf("token %s sent as %q", tok, got)
		}
	}
}

// fakeLinear is the part of Linear's GraphQL API the adapter uses, over issues in memory.
// It tells operations apart by the field they ask for. Every write moves the clock.
type fakeLinear struct {
	srv   *httptest.Server
	token string

	mu       sync.Mutex
	clock    time.Time
	issues   map[string]*fakeIssue
	labels   map[string]string // id → name
	nextNum  int
	nextLab  int
	writes   int
	states   []wfState
	users    map[string]string // id → email
	teamID   string
	teamKey  string
	nextUUID int
}

type fakeIssue struct {
	id, identifier     string
	title, description string
	priority           int
	stateID            string
	labelIDs           []string
	assigneeID         string
	parentID           string
	blockers           []string // ids of the issues that block it
	updatedAt          time.Time
}

func newFakeLinear(t *testing.T, token string) *fakeLinear {
	f := &fakeLinear{token: token, clock: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC), issues: map[string]*fakeIssue{},
		labels: map[string]string{}, nextNum: 1, teamID: "team-1", teamKey: "ENG",
		users: map[string]string{"u-bot": "syre@acme.dev", "u-maria": "maria@acme.dev"},
		states: []wfState{
			{ID: "st-triage", Name: "Triage", Type: stateTriage, Position: 0},
			{ID: "st-backlog", Name: "Backlog", Type: stateBacklog, Position: 1},
			{ID: "st-todo", Name: "Todo", Type: stateUnstarted, Position: 2},
			{ID: "st-review", Name: "In Review", Type: stateStarted, Position: 4},
			{ID: "st-progress", Name: "In Progress", Type: stateStarted, Position: 3},
			{ID: "st-done", Name: "Done", Type: stateCompleted, Position: 5},
			{ID: "st-canceled", Name: "Canceled", Type: stateCanceled, Position: 6},
		}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLinear) host() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func (f *fakeLinear) tick() time.Time {
	f.clock = f.clock.Add(1500 * time.Millisecond)
	return f.clock
}

func (f *fakeLinear) state(id string) wfState {
	for _, s := range f.states {
		if s.ID == id {
			return s
		}
	}
	return wfState{}
}

func (f *fakeLinear) find(ref string) *fakeIssue {
	if is := f.issues[ref]; is != nil {
		return is
	}
	for _, is := range f.issues {
		if is.identifier == ref {
			return is
		}
	}
	return nil
}

func (f *fakeLinear) node(is *fakeIssue) map[string]any {
	st := f.state(is.stateID)
	labels := []any{}
	for _, id := range is.labelIDs {
		labels = append(labels, map[string]any{"name": f.labels[id]})
	}
	var assignee, parent any
	if is.assigneeID != "" {
		assignee = map[string]any{"email": f.users[is.assigneeID], "name": is.assigneeID}
	}
	if p := f.issues[is.parentID]; p != nil {
		parent = map[string]any{"id": p.id, "identifier": p.identifier}
	}
	rels := []any{}
	for _, b := range is.blockers {
		if bi := f.issues[b]; bi != nil {
			rels = append(rels, map[string]any{"type": "blocks", "issue": map[string]any{"id": bi.id, "identifier": bi.identifier}})
		}
	}
	return map[string]any{
		"id": is.id, "identifier": is.identifier, "url": "https://linear.app/acme/issue/" + is.identifier,
		"title": is.title, "description": is.description, "priority": float64(is.priority),
		"updatedAt": is.updatedAt.Format("2006-01-02T15:04:05.000Z07:00"), "archivedAt": nil, "trashed": nil,
		"state":  map[string]any{"id": st.ID, "name": st.Name, "type": string(st.Type)},
		"labels": map[string]any{"nodes": labels}, "assignee": assignee, "parent": parent,
		"inverseRelations": map[string]any{"nodes": rels},
	}
}

func (f *fakeLinear) reply(w http.ResponseWriter, data any) {
	// A write to a test's response cannot fail in a way the test could act on.
	_ = json.MarshalWrite(w, map[string]any{"data": data})
}

func (f *fakeLinear) fail(w http.ResponseWriter, msg string) {
	// As in reply.
	_ = json.MarshalWrite(w, map[string]any{"errors": []any{map[string]any{"message": msg}}})
}

// apply sets the fields an IssueCreateInput or IssueUpdateInput names.
func (f *fakeLinear) apply(is *fakeIssue, in map[string]any) {
	if v, ok := in["title"].(string); ok {
		is.title = v
	}
	if v, ok := in["description"].(string); ok {
		is.description = v
	}
	if v, ok := in["priority"].(float64); ok {
		is.priority = int(v)
	}
	if v, ok := in["stateId"].(string); ok {
		is.stateID = v
	}
	if v, ok := in["labelIds"].([]any); ok {
		is.labelIDs = is.labelIDs[:0]
		for _, id := range v {
			is.labelIDs = append(is.labelIDs, id.(string))
		}
	}
	if v, ok := in["parentId"].(string); ok {
		is.parentID = v
	}
	if v, ok := in["assigneeId"]; ok {
		is.assigneeID, _ = v.(string)
	}
}

func (f *fakeLinear) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != f.token {
		w.WriteHeader(http.StatusUnauthorized)
		f.fail(w, "Authentication required")
		return
	}
	var req gqlRequest
	if json.UnmarshalRead(r.Body, &req) != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q, v := req.Query, req.Variables
	in, _ := v["input"].(map[string]any)
	switch {
	case strings.Contains(q, "issueCreate("):
		if in["teamId"] != f.teamID {
			f.fail(w, "unknown team")
			return
		}
		f.nextUUID++
		is := &fakeIssue{id: "uuid-" + strconv.Itoa(f.nextUUID), identifier: f.teamKey + "-" + strconv.Itoa(f.nextNum), stateID: "st-backlog"}
		f.nextNum++
		f.apply(is, in)
		is.updatedAt = f.tick()
		f.issues[is.id] = is
		f.writes++
		f.reply(w, map[string]any{"issueCreate": map[string]any{"success": true, "issue": f.node(is)}})
	case strings.Contains(q, "issueUpdate("):
		is := f.find(v["id"].(string))
		if is == nil {
			f.fail(w, "Entity not found")
			return
		}
		f.apply(is, in)
		is.updatedAt = f.tick()
		f.writes++
		f.reply(w, map[string]any{"issueUpdate": map[string]any{"success": true, "issue": f.node(is)}})
	case strings.Contains(q, "issueRelationCreate("):
		blocked := f.find(in["relatedIssueId"].(string))
		if blocked == nil || in["type"] != "blocks" {
			f.fail(w, "bad relation")
			return
		}
		blocked.blockers = append(blocked.blockers, in["issueId"].(string))
		blocked.updatedAt = f.tick()
		f.writes++
		f.reply(w, map[string]any{"issueRelationCreate": map[string]any{"success": true}})
	case strings.Contains(q, "issueLabelCreate("):
		f.nextLab++
		id := "lab-" + strconv.Itoa(f.nextLab)
		f.labels[id] = in["name"].(string)
		f.reply(w, map[string]any{"issueLabelCreate": map[string]any{"success": true, "issueLabel": map[string]any{"id": id, "name": f.labels[id]}}})
	case strings.Contains(q, "issueLabels("):
		names, _ := v["names"].([]any)
		nodes := []any{}
		for id, name := range f.labels {
			if slices.Contains(names, any(name)) {
				nodes = append(nodes, map[string]any{"id": id, "name": name})
			}
		}
		f.reply(w, map[string]any{"issueLabels": map[string]any{"nodes": nodes}})
	case strings.Contains(q, "users("):
		nodes := []any{}
		for id, email := range f.users {
			if email == v["email"] {
				nodes = append(nodes, map[string]any{"id": id, "email": email})
			}
		}
		f.reply(w, map[string]any{"users": map[string]any{"nodes": nodes}})
	case strings.Contains(q, "teams("):
		nodes := []any{}
		if v["key"] == f.teamKey {
			states := []any{}
			for _, s := range f.states {
				states = append(states, map[string]any{"id": s.ID, "name": s.Name, "type": string(s.Type), "position": s.Position})
			}
			nodes = append(nodes, map[string]any{"id": f.teamID, "states": map[string]any{"nodes": states}})
		}
		f.reply(w, map[string]any{"teams": map[string]any{"nodes": nodes}})
	case strings.Contains(q, "issues("):
		f.list(w, v)
	case strings.Contains(q, "issue("):
		is := f.find(v["id"].(string))
		if is == nil {
			f.fail(w, "Entity not found")
			return
		}
		f.reply(w, map[string]any{"issue": f.node(is)})
	default:
		f.fail(w, "unexpected operation")
	}
}

// list serves two issues a page, oldest update first.
func (f *fakeLinear) list(w http.ResponseWriter, v map[string]any) {
	filter, _ := v["filter"].(map[string]any)
	team, _ := filter["team"].(map[string]any)
	key, _ := team["key"].(map[string]any)
	if key["eq"] != f.teamKey {
		f.fail(w, "team filter missing")
		return
	}
	var since time.Time
	if u, ok := filter["updatedAt"].(map[string]any); ok {
		since, _ = time.Parse(time.RFC3339Nano, u["gte"].(string))
	}
	var all []*fakeIssue
	for _, is := range f.issues {
		if !is.updatedAt.Before(since) {
			all = append(all, is)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].updatedAt.Before(all[j].updatedAt) })
	start := 0
	if a, ok := v["after"].(string); ok {
		start, _ = strconv.Atoi(a)
	}
	end := min(start+2, len(all))
	nodes := []any{}
	for _, is := range all[min(start, len(all)):end] {
		nodes = append(nodes, f.node(is))
	}
	f.reply(w, map[string]any{"issues": map[string]any{"nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": end < len(all), "endCursor": strconv.Itoa(end)}}})
}

// The person's side of the contract.

func (f *fakeLinear) labelID(name string) string {
	for id, n := range f.labels {
		if n == name {
			return id
		}
	}
	f.nextLab++
	id := "lab-" + strconv.Itoa(f.nextLab)
	f.labels[id] = name
	return id
}

func (f *fakeLinear) Create(t *testing.T, in trackertest.Issue) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextUUID++
	is := &fakeIssue{id: "uuid-" + strconv.Itoa(f.nextUUID), identifier: f.teamKey + "-" + strconv.Itoa(f.nextNum), title: in.Title,
		description: tracker.JoinAcceptance(in.Body, in.Acceptance), priority: int(linearPriority(in.Priority)), stateID: "st-backlog"}
	if in.Status == store.IssueStatusReady {
		is.stateID = "st-todo"
	}
	for _, n := range in.Labels {
		is.labelIDs = append(is.labelIDs, f.labelID(n))
	}
	f.nextNum++
	is.updatedAt = f.tick()
	f.issues[is.id] = is
	f.writes++
	return is.identifier
}

func (f *fakeLinear) Retitle(t *testing.T, id, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.find(id)
	if is == nil {
		t.Fatalf("no issue %s", id)
	}
	is.title = title
	is.updatedAt = f.tick()
	f.writes++
}

func (f *fakeLinear) Get(t *testing.T, id string) trackertest.Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.find(id)
	if is == nil {
		t.Fatalf("no issue %s", id)
	}
	st := f.state(is.stateID)
	body, acc, _ := tracker.SplitAcceptance(is.description)
	var labels []string
	for _, l := range is.labelIDs {
		labels = append(labels, f.labels[l])
	}
	return trackertest.Issue{Title: is.title, Body: body, Labels: labels, Priority: priorityName(priority(is.priority)),
		Status: status(st.Type, st.Name), Acceptance: acc, Claimed: is.assigneeID == "u-bot"}
}

func (f *fakeLinear) Writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}
