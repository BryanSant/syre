package ghissues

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

// A recorded page of GET /repos/{owner}/{repo}/issues: pull requests are skipped, labels
// carry kind, priority and readiness, the body's task list is the acceptance, and the
// claim_as assignee is Syre's claim.
func TestPullMapsARecordedPage(t *testing.T) {
	page, err := os.ReadFile("testdata/issues_page.json")
	if err != nil {
		t.Fatal(err)
	}
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/repos/acme/api/issues" {
			http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
			return
		}
		gotQuery = r.URL.RawQuery
		w.Write(page)
	}))
	defer srv.Close()
	g, err := New(Config{Repo: "acme/api", APIURL: srv.URL, ClaimAs: "syre-bot"}, tokens{"github.com": "tok"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	items, next, err := g.Pull(context.Background(), "2026-12-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotQuery, "since=2026-12-01T00%3A00%3A00Z") || !strings.Contains(gotQuery, "state=all") {
		t.Fatalf("query %q", gotQuery)
	}
	if len(items) != 2 || next != "2026-12-05T18:22:31Z" {
		t.Fatalf("%d items, cursor %q", len(items), next)
	}
	a := items[0]
	if a.ExternalID != "api#41" || a.Kind != store.IssueKindBug || a.Priority != "P1" || a.Status != store.IssueStatusReady ||
		!slices.Equal(a.Labels, []string{"backend"}) || a.Body != "Users are logged out after the access token refreshes." ||
		len(a.Acceptance) != 2 || !a.Acceptance[0].Done || a.Assignee != "maria" || a.Claim == nil || a.URL != "https://github.com/acme/api/issues/41" {
		t.Fatalf("issue 41 = %+v", a)
	}
	b := items[1]
	if b.ExternalID != "api#38" || b.Status != store.IssueStatusCanceled || b.Kind != store.IssueKindFeature || b.Acceptance != nil || b.Claim != nil {
		t.Fatalf("issue 38 = %+v", b)
	}
}

func TestRateLimitedPullSaysUntilWhen(t *testing.T) {
	reset := time.Now().Add(30 * time.Minute).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	g, err := New(Config{Repo: "acme/api", APIURL: srv.URL}, tokens{"github.com": "tok"}, ratelimit.Client(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = g.Pull(context.Background(), "")
	var rl *ratelimit.Error
	if !errors.As(err, &rl) || rl.Until.Unix() != reset {
		t.Fatalf("pull: %v", err)
	}
}

// A create whose follow-up assign fails still reports the issue it created, so the
// syncer edits it next time instead of filing another.
func TestPushReportsTheCreatedIssueWhenAssignFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/issues":
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"number":7,"html_url":"https://github.com/acme/api/issues/7","title":"Work","state":"open"}`))
		default:
			http.Error(w, `{"message":"Server Error"}`, http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	g, err := New(Config{Repo: "acme/api", APIURL: srv.URL, ClaimAs: "syre-bot"}, tokens{"github.com": "tok"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	it := tracker.Item{Title: "Work", Status: store.IssueStatusRunning, Claim: &tracker.Claim{Authority: tracker.SyreAuthority}}
	res, err := g.Push(context.Background(), []tracker.PushItem{{IssueID: "i1", Item: it}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Err == nil || res[0].ExternalID != "api#7" || res[0].Version != "" {
		t.Fatalf("push result = %+v", res)
	}
}

func TestContract(t *testing.T) {
	fake := newFakeGitHub(t, "tok")
	g, err := New(Config{Repo: "acme/api", APIURL: fake.srv.URL, ClaimAs: "syre-bot"}, tokens{"github.com": "tok"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	trackertest.Run(t, g, fake)
}

// fakeGitHub is the part of GitHub's REST API the adapter uses, over issues in memory.
// Every write moves the clock a second, as updated_at has one-second resolution.
type fakeGitHub struct {
	srv   *httptest.Server
	token string

	mu     sync.Mutex
	clock  time.Time
	issues map[int]*ghIssue
	next   int
	writes int
}

func newFakeGitHub(t *testing.T, token string) *fakeGitHub {
	f := &fakeGitHub{token: token, clock: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC), issues: map[int]*ghIssue{}, next: 1}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) tick() time.Time {
	f.clock = f.clock.Add(time.Second)
	f.writes++
	return f.clock
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rest, ok := strings.CutPrefix(r.URL.Path, "/repos/acme/api/issues")
	if !ok {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	switch {
	case rest == "" && r.Method == http.MethodGet:
		f.list(w, r)
	case rest == "" && r.Method == http.MethodPost:
		var in struct {
			Title  string   `json:"title"`
			Body   string   `json:"body"`
			Labels []string `json:"labels"`
		}
		if json.UnmarshalRead(r.Body, &in) != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		is := &ghIssue{Number: f.next, Title: in.Title, Body: in.Body, State: stateOpen, UpdatedAt: f.tick()}
		is.HTMLURL = "https://github.com/acme/api/issues/" + strconv.Itoa(is.Number)
		setLabels(is, in.Labels)
		f.issues[is.Number] = is
		f.next++
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, is)
	default:
		n, err := strconv.Atoi(parts[0])
		is := f.issues[n]
		if err != nil || is == nil {
			http.NotFound(w, r)
			return
		}
		switch {
		case len(parts) == 1 && r.Method == http.MethodPatch:
			var in map[string]any
			if json.UnmarshalRead(r.Body, &in) != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			if v, ok := in["title"].(string); ok {
				is.Title = v
			}
			if v, ok := in["body"].(string); ok {
				is.Body = v
			}
			if v, ok := in["labels"].([]any); ok {
				var ls []string
				for _, l := range v {
					ls = append(ls, l.(string))
				}
				setLabels(is, ls)
			}
			if v, ok := in["state"].(string); ok {
				is.State, is.StateReason = issueState(v), reasonNone
				if v == string(stateClosed) {
					if s, ok := in["state_reason"].(string); ok {
						is.StateReason = stateReason(s)
					}
				}
			}
			is.UpdatedAt = f.tick()
		case len(parts) == 2 && parts[1] == "assignees":
			var in struct {
				Assignees []string `json:"assignees"`
			}
			if json.UnmarshalRead(r.Body, &in) != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			for _, login := range in.Assignees {
				i := slices.IndexFunc(is.Assignees, func(u ghUser) bool { return u.Login == login })
				switch {
				case r.Method == http.MethodPost && i < 0:
					is.Assignees = append(is.Assignees, ghUser{Login: login})
				case r.Method == http.MethodDelete && i >= 0:
					is.Assignees = slices.Delete(is.Assignees, i, i+1)
				}
			}
			is.UpdatedAt = f.tick()
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
			}
		default:
			http.Error(w, "unexpected", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, is)
	}
}

// writeJSON answers v; the adapter under test reads it, and a failed write fails it there.
func writeJSON(w http.ResponseWriter, v any) {
	_ = json.MarshalWrite(w, v) // the client sees a short body and fails the test
}

func setLabels(is *ghIssue, names []string) {
	is.Labels = is.Labels[:0]
	for _, n := range names {
		is.Labels = append(is.Labels, struct {
			Name string `json:"name"`
		}{n})
	}
}

// list serves one page of two issues at a time, oldest update first, with a Link to the
// next page.
func (f *fakeGitHub) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var since time.Time
	if s := q.Get("since"); s != "" {
		since, _ = time.Parse(time.RFC3339, s)
	}
	var all []*ghIssue
	for _, is := range f.issues {
		if !is.UpdatedAt.Before(since) {
			all = append(all, is)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].UpdatedAt.Before(all[j].UpdatedAt) })
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	const size = 2
	lo, hi := min((page-1)*size, len(all)), min(page*size, len(all))
	if hi < len(all) {
		q.Set("page", strconv.Itoa(page+1))
		w.Header().Set("Link", `<`+f.srv.URL+r.URL.Path+"?"+q.Encode()+`>; rel="next"`)
	}
	writeJSON(w, all[lo:hi])
}

// The person's side of the contract.

func (f *fakeGitHub) Create(t *testing.T, in trackertest.Issue) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	lf := tracker.LabelFields{Priority: in.Priority, Ready: in.Status == store.IssueStatusReady, Rest: in.Labels}
	is := &ghIssue{Number: f.next, Title: in.Title, Body: tracker.JoinAcceptance(in.Body, in.Acceptance), State: stateOpen, UpdatedAt: f.tick()}
	setLabels(is, lf.Labels(DefaultReadyLabel))
	f.issues[is.Number] = is
	f.next++
	return "api#" + strconv.Itoa(is.Number)
}

func (f *fakeGitHub) Retitle(t *testing.T, id, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, _ := number(id)
	f.issues[n].Title = title
	f.issues[n].UpdatedAt = f.tick()
}

func (f *fakeGitHub) Get(t *testing.T, id string) trackertest.Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := number(id)
	is := f.issues[n]
	if err != nil || is == nil {
		t.Fatalf("no issue %s", id)
	}
	var names []string
	for _, l := range is.Labels {
		names = append(names, l.Name)
	}
	lf := tracker.ReadLabels(names, DefaultReadyLabel)
	body, acc, _ := tracker.SplitAcceptance(is.Body)
	out := trackertest.Issue{Title: is.Title, Body: body, Labels: lf.Rest, Priority: lf.Priority, Acceptance: acc,
		Claimed: slices.ContainsFunc(is.Assignees, func(u ghUser) bool { return u.Login == "syre-bot" })}
	switch {
	case is.State == stateClosed && is.StateReason == reasonNotPlanned:
		out.Status = store.IssueStatusCanceled
	case is.State == stateClosed:
		out.Status = store.IssueStatusDone
	case lf.Ready:
		out.Status = store.IssueStatusReady
	}
	return out
}

func (f *fakeGitHub) Writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}
