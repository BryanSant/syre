package jira

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	_ "time/tzdata" // the account's time zone, on any host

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

func hostOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

const basicAuth = "bot@acme.test:tok"

// A recorded /rest/api/3/search/jql page: the JQL is in the account's time zone (from a
// recorded /myself), ADF reads as text, the parent, priority and issue type map, and a
// Won't Do resolution is canceled; the claim_as assignee is Syre's claim.
func TestPullMapsARecordedPage(t *testing.T) {
	page, err := os.ReadFile("testdata/search_page.json")
	if err != nil {
		t.Fatal(err)
	}
	me, err := os.ReadFile("testdata/myself.json")
	if err != nil {
		t.Fatal(err)
	}
	var gotJQL, gotFields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte(basicAuth)) {
			http.Error(w, `{"errorMessages":["Client must be authenticated"]}`, http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/rest/api/3/myself":
			w.Write(me)
		case "/rest/api/3/search/jql":
			gotJQL, gotFields = r.URL.Query().Get("jql"), r.URL.Query().Get("fields")
			w.Write(page)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	j, err := New(Config{Site: srv.URL, Project: "PLAT", Email: "bot@acme.test", ClaimAs: "557058:syre-bot"}, tokens{hostOf(t, srv.URL): "tok"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items, next, err := j.Pull(context.Background(), "2026-12-01T09:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if gotJQL != `project = "PLAT" AND updated >= "2026/12/01 09:59" ORDER BY updated ASC` || !strings.Contains(gotFields, "description") {
		t.Fatalf("jql %q fields %q", gotJQL, gotFields)
	}
	if len(items) != 2 || next != "2026-12-05T17:22:31Z" {
		t.Fatalf("%d items, cursor %q", len(items), next)
	}
	a := items[0]
	wantBody := "Users are logged out after the access token refreshes.\nSeen by @Maria Chen\n\nSteps\n\n- sign in\n- wait an hour\n\nMobile only."
	if a.ExternalID != "PLAT-41" || a.URL != srv.URL+"/browse/PLAT-41" || a.Kind != store.IssueKindBug || a.Priority != "P1" ||
		a.Status != store.IssueStatusReview || a.ParentExternalID != "PLAT-30" || !slices.Equal(a.Labels, []string{"backend", "auth"}) ||
		a.Assignee != "Maria Chen" || a.Claim != nil || a.Body != wantBody || a.Acceptance != nil {
		t.Fatalf("PLAT-41 = %+v\nbody %q", a, a.Body)
	}
	b := items[1]
	if b.ExternalID != "PLAT-38" || b.Status != store.IssueStatusCanceled || b.Kind != store.IssueKindFeature || b.Priority != "P3" ||
		b.Claim == nil || b.Assignee != "" || b.Body != "" || len(b.Labels) != 0 || b.Labels == nil {
		t.Fatalf("PLAT-38 = %+v", b)
	}

	// Without a cursor the search asks for everything; the zone is read once.
	if _, _, err := j.Pull(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if gotJQL != `project = "PLAT" ORDER BY updated ASC` {
		t.Fatalf("full pull jql %q", gotJQL)
	}
}

func TestADFRoundTrip(t *testing.T) {
	for _, text := range []string{
		"Users are logged out after a token refresh.",
		"First line\nsecond line\n\nA second paragraph.\n- a list line\n  indented",
		"",
	} {
		if got := adfToText(textToADF(text)); got != text {
			t.Errorf("round trip of %q = %q", text, got)
		}
	}
	// Extra blank lines and CRLF settle after one trip.
	once := adfToText(textToADF("a\r\n\r\n\r\nb  \r\n"))
	if once != "a\n\nb" || adfToText(textToADF(once)) != once {
		t.Fatalf("settled text = %q", once)
	}
	if textToADF("  \n ") != nil {
		t.Fatal("empty text has no document")
	}
}

func TestRateLimitedPullSaysUntilWhen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		http.Error(w, `{"errorMessages":["Rate limit exceeded."]}`, http.StatusTooManyRequests)
	}))
	defer srv.Close()
	j, err := New(Config{Site: srv.URL, Project: "PLAT"}, tokens{hostOf(t, srv.URL): "pat"}, ratelimit.Client(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	_, _, err = j.Pull(context.Background(), "")
	var rl *ratelimit.Error
	if !errors.As(err, &rl) || rl.Until.Before(before.Add(9*time.Minute)) || rl.Status != http.StatusTooManyRequests {
		t.Fatalf("pull: %v", err)
	}
}

func TestConfigRefusals(t *testing.T) {
	for _, cfg := range []Config{{Project: "PLAT"}, {Site: "acme.atlassian.net", Project: "PLAT"}, {Site: "https://acme.atlassian.net"},
		{Site: "https://acme.atlassian.net", Project: `PLAT" OR project = "X`}} {
		if _, err := New(cfg, nil, nil); err == nil {
			t.Errorf("config %+v was accepted", cfg)
		}
	}
}

func TestContract(t *testing.T) {
	fake := newFakeJira(t)
	j, err := New(Config{Site: fake.srv.URL, Project: "PLAT", Email: "bot@acme.test", ClaimAs: fakeClaimAs}, tokens{hostOf(t, fake.srv.URL): "tok"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	trackertest.Run(t, j, fake)
}

const fakeClaimAs = "557058:syre-bot"

// fakeStatuses is the fake's workflow: any status is reachable from any other.
var fakeStatuses = []struct {
	name string
	cat  statusCategory
}{
	{"Backlog", categoryNew}, {"To Do", categoryNew}, {"In Progress", categoryIndeterminate},
	{"In Review", categoryIndeterminate}, {"Done", categoryDone}, {"Won't Do", categoryDone},
}

func fakeStatus(name string) jiraStatus {
	var s jiraStatus
	s.Name = name
	for _, st := range fakeStatuses {
		if st.name == name {
			s.StatusCategory.Key = st.cat
		}
	}
	return s
}

// fakeJira is the part of Jira's REST API v3 the adapter uses, over issues in memory, in
// an account whose time zone is Europe/Berlin. Every write moves the clock a second.
type fakeJira struct {
	srv  *httptest.Server
	zone *time.Location

	mu     sync.Mutex
	clock  time.Time
	issues map[string]*jiraIssue
	next   int
	writes int
}

func newFakeJira(t *testing.T) *fakeJira {
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeJira{zone: zone, clock: time.Date(2026, 12, 6, 9, 0, 0, 0, zone), issues: map[string]*jiraIssue{}, next: 1}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJira) tick() jiraTime {
	f.clock = f.clock.Add(time.Second)
	f.writes++
	return jiraTime{f.clock}
}

var jqlSince = regexp.MustCompile(`updated >= "([^"]+)"`)

func (f *fakeJira) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte(basicAuth)) {
		http.Error(w, `{"errorMessages":["Client must be authenticated"]}`, http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	switch {
	case path == "/rest/api/3/myself":
		writeJSON(w, map[string]string{"accountId": fakeClaimAs, "timeZone": "Europe/Berlin"})
	case path == "/rest/api/3/search/jql":
		f.search(w, r)
	case path == "/rest/api/3/issue" && r.Method == http.MethodPost:
		var in struct {
			Fields jiraFields `json:"fields"`
		}
		var raw struct {
			Fields struct {
				Project keyed `json:"project"`
			} `json:"fields"`
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(body, &in) != nil || json.Unmarshal(body, &raw) != nil || raw.Fields.Project.Key != "PLAT" {
			http.Error(w, `{"errorMessages":["bad request"]}`, http.StatusBadRequest)
			return
		}
		if !slices.Contains([]string{"Task", "Bug", "Epic", "Story"}, in.Fields.IssueType.Name) {
			http.Error(w, `{"errorMessages":[],"errors":{"issuetype":"Specify a valid issue type"}}`, http.StatusBadRequest)
			return
		}
		key := "PLAT-" + strconv.Itoa(f.next)
		f.next++
		in.Fields.Status, in.Fields.Updated = fakeStatus("Backlog"), f.tick()
		if in.Fields.Labels == nil {
			in.Fields.Labels = []string{}
		}
		f.issues[key] = &jiraIssue{ID: strconv.Itoa(10000 + f.next), Key: key, Fields: in.Fields}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]string{"id": f.issues[key].ID, "key": key, "self": f.srv.URL + "/rest/api/3/issue/" + key})
	case strings.HasPrefix(path, "/rest/api/3/issue/"):
		parts := strings.Split(strings.TrimPrefix(path, "/rest/api/3/issue/"), "/")
		is := f.issues[parts[0]]
		if is == nil {
			http.Error(w, `{"errorMessages":["Issue does not exist or you do not have permission to see it."]}`, http.StatusNotFound)
			return
		}
		f.issue(w, r, is, parts[1:])
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeJira) issue(w http.ResponseWriter, r *http.Request, is *jiraIssue, rest []string) {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		writeJSON(w, is)
	case len(rest) == 0 && r.Method == http.MethodPut:
		var in struct {
			Fields map[string]jsonRaw `json:"fields"`
		}
		if json.UnmarshalRead(r.Body, &in) != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		for k, v := range in.Fields {
			var err error
			switch k {
			case "summary":
				err = json.Unmarshal(v, &is.Fields.Summary)
			case "description":
				is.Fields.Description = nil
				err = json.Unmarshal(v, &is.Fields.Description)
			case "labels":
				err = json.Unmarshal(v, &is.Fields.Labels)
			case "priority":
				err = json.Unmarshal(v, &is.Fields.Priority)
			default:
				http.Error(w, `{"errors":{"`+k+`":"Field cannot be set."}}`, http.StatusBadRequest)
				return
			}
			if err != nil {
				http.Error(w, "bad field", http.StatusBadRequest)
				return
			}
		}
		is.Fields.Updated = f.tick()
		w.WriteHeader(http.StatusNoContent)
	case len(rest) == 1 && rest[0] == "transitions" && r.Method == http.MethodGet:
		type transition struct {
			ID string     `json:"id"`
			To jiraStatus `json:"to"`
		}
		list := []transition{}
		for i, st := range fakeStatuses {
			if st.name != is.Fields.Status.Name {
				list = append(list, transition{ID: strconv.Itoa(11 + i), To: fakeStatus(st.name)})
			}
		}
		writeJSON(w, map[string]any{"transitions": list})
	case len(rest) == 1 && rest[0] == "transitions" && r.Method == http.MethodPost:
		var in struct {
			Transition struct {
				ID string `json:"id"`
			} `json:"transition"`
		}
		n := 0
		if json.UnmarshalRead(r.Body, &in) == nil {
			n, _ = strconv.Atoi(in.Transition.ID)
		}
		if n < 11 || n-11 >= len(fakeStatuses) {
			http.Error(w, `{"errorMessages":["Transition id is not valid"]}`, http.StatusBadRequest)
			return
		}
		st := fakeStatuses[n-11]
		is.Fields.Status, is.Fields.Resolution = fakeStatus(st.name), nil
		if st.cat == categoryDone {
			is.Fields.Resolution = &named{Name: st.name}
		}
		is.Fields.Updated = f.tick()
		w.WriteHeader(http.StatusNoContent)
	case len(rest) == 1 && rest[0] == "assignee" && r.Method == http.MethodPut:
		var in struct {
			AccountID *string `json:"accountId"`
		}
		if json.UnmarshalRead(r.Body, &in) != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		is.Fields.Assignee = nil
		if in.AccountID != nil {
			is.Fields.Assignee = &jiraUser{AccountID: *in.AccountID, DisplayName: "Syre Bot"}
		}
		is.Fields.Updated = f.tick()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected", http.StatusMethodNotAllowed)
	}
}

// writeJSON answers v; a failed write to the test's client has nothing to recover.
func writeJSON(w http.ResponseWriter, v any) {
	if err := json.MarshalWrite(w, v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// jsonRaw is a field's JSON value, decoded by name.
type jsonRaw []byte

func (j *jsonRaw) UnmarshalJSON(b []byte) error { *j = append((*j)[:0], b...); return nil }

// search serves the project's issues updated at or after the JQL's minute (in the
// account's zone), oldest first, two a page.
func (f *fakeJira) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var since time.Time
	if m := jqlSince.FindStringSubmatch(q.Get("jql")); m != nil {
		var err error
		if since, err = time.ParseInLocation("2006/01/02 15:04", m[1], f.zone); err != nil {
			http.Error(w, `{"errorMessages":["bad date"]}`, http.StatusBadRequest)
			return
		}
	}
	var all []jiraIssue
	for _, is := range f.issues {
		if !is.Fields.Updated.Before(since) {
			all = append(all, *is)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Fields.Updated.Before(all[j].Fields.Updated.Time) })
	off, _ := strconv.Atoi(q.Get("nextPageToken"))
	const size = 2
	lo, hi := min(off, len(all)), min(off+size, len(all))
	page := map[string]any{"issues": all[lo:hi], "isLast": hi >= len(all)}
	if hi < len(all) {
		page["nextPageToken"] = strconv.Itoa(hi)
	}
	writeJSON(w, page)
}

// The person's side of the contract.

func (f *fakeJira) Create(t *testing.T, in trackertest.Issue) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := "PLAT-" + strconv.Itoa(f.next)
	f.next++
	status := "Backlog"
	if in.Status == store.IssueStatusReady {
		status = "To Do"
	}
	fields := jiraFields{Summary: in.Title, Description: textToADF(in.Body), Status: fakeStatus(status), Labels: append([]string{}, in.Labels...),
		IssueType: named{Name: "Task"}, Updated: f.tick()}
	if p := priorityFor(in.Priority); p != "" {
		fields.Priority = &named{Name: string(p)}
	}
	f.issues[key] = &jiraIssue{Key: key, Fields: fields}
	return key
}

func (f *fakeJira) Retitle(t *testing.T, id, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues[id].Fields.Summary = title
	f.issues[id].Fields.Updated = f.tick()
}

func (f *fakeJira) Get(t *testing.T, id string) trackertest.Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.issues[id]
	if is == nil {
		t.Fatalf("no issue %s", id)
	}
	out := trackertest.Issue{Title: is.Fields.Summary, Body: adfToText(is.Fields.Description), Labels: is.Fields.Labels,
		Status:  statusOf(is.Fields.Status.StatusCategory.Key, is.Fields.Status.Name, is.Fields.Resolution),
		Claimed: is.Fields.Assignee != nil && is.Fields.Assignee.AccountID == fakeClaimAs}
	if is.Fields.Priority != nil {
		out.Priority = priorityOf(is.Fields.Priority.Name)
	}
	return out
}

func (f *fakeJira) Writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

var _ tracker.Tracker = (*Tracker)(nil)
