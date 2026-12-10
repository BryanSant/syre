package githost_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/githost/githosthttp"
	"github.com/BryanSant/syre/internal/githost/githostsql"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// The git host against a fake of the legacy core's repos, over its own SQLite store,
// served by its smart HTTP handler on an httptest server and driven by a real git
// client: no hub runs.

type fakeRepos struct{ repos []githost.CoreRepo }

func (f fakeRepos) Repo(_ context.Context, id string) (githost.CoreRepo, error) {
	for _, r := range f.repos {
		if r.ID == id {
			return r, nil
		}
	}
	return githost.CoreRepo{}, fmt.Errorf("%w: repo %s", githost.ErrNotFound, id)
}

func (f fakeRepos) Find(_ context.Context, project, repo string) (githost.CoreRepo, error) {
	for _, r := range f.repos {
		if !strings.EqualFold(r.Name, repo) && r.SID != repo {
			continue
		}
		for _, p := range r.Projects {
			if strings.EqualFold(p.Name, project) || p.SID == project {
				return r, nil
			}
		}
	}
	return githost.CoreRepo{}, fmt.Errorf("%w: %s/%s", githost.ErrNotFound, project, repo)
}

// tokens is the test's Authenticator: a Basic password (or bearer) names a principal.
type tokens map[string]hubapi.Principal

func (t tokens) Principal(r *http.Request) (hubapi.Principal, error) {
	tok := ""
	if _, pw, ok := r.BasicAuth(); ok {
		tok = pw
	} else if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		tok = b
	}
	if p, ok := t[tok]; ok && tok != "" {
		return p, nil
	}
	return hubapi.Principal{}, hubapi.ErrUnauthorized
}

type world struct {
	svc  *githost.Service
	bus  *events.Bus
	ts   *httptest.Server
	repo githost.Repo
	mu   sync.Mutex
	got  []githost.RefsUpdated
}

const (
	personToken  = "sdv_person"
	machineToken = "smc_machine"
	mcpToken     = "sdv_mcp"
)

var proj = githost.Project{ID: "proj-1", SID: "p7qk3m", Name: "Factory"}

func newWorld(t *testing.T, opts ...func(*githost.Deps)) *world {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	bus := events.New(ob, nil)
	repos := fakeRepos{repos: []githost.CoreRepo{
		{ID: "repo-1", SID: "r8x2k1", Name: "api", DefaultBranch: "main", Hosted: true, Projects: []githost.Project{proj}},
		{ID: "repo-2", SID: "r9m3n4", Name: "web", Hosted: false, Projects: []githost.Project{proj}},
	}}
	deps := githost.Deps{Store: githostsql.New(db.DB(), ob), Repos: repos, Events: bus,
		Dir: filepath.Join(t.TempDir(), "git"), Config: githost.Config{MaxRequestBytes: 64 << 20}}
	for _, o := range opts {
		o(&deps)
	}
	svc, err := githost.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{svc: svc, bus: bus}
	events.On(bus, "test.refs", func(_ context.Context, _ events.Meta, ev githost.RefsUpdated) error {
		w.mu.Lock()
		w.got = append(w.got, ev)
		w.mu.Unlock()
		return nil
	})
	auth := tokens{
		personToken:  {Kind: hubapi.PrincipalPerson, Name: "laptop"},
		machineToken: {Kind: hubapi.PrincipalMachine, Name: "builder", MachineID: "m-1"},
		mcpToken:     {Kind: hubapi.PrincipalMCP, Name: "orchestrator"},
	}
	w.ts = httptest.NewServer(githosthttp.New(svc, auth, nil))
	t.Cleanup(w.ts.Close)
	w.repo, err = svc.Create(ctx, "repo-1", "proj-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// url is the repo's URL with token as the Basic password ("" for none).
func (w *world) url(t *testing.T, token string) string {
	t.Helper()
	p, err := w.svc.URLPath(context.Background(), "repo-1")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(w.ts.URL + p)
	if token != "" {
		u.User = url.UserPassword("syre", token)
	}
	return u.String()
}

func (w *world) events(t *testing.T) []githost.RefsUpdated {
	t.Helper()
	if err := w.bus.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.got)
}

// commit makes a commit with one file in dir.
func commit(t *testing.T, dir, name, text string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "add", name)
	gittest.Run(t, dir, "commit", "-q", "-m", "add "+name)
	return gittest.Run(t, dir, "rev-parse", "HEAD")
}

// A repo is created bare under <git dir>/<project sid>/<repo sid>.git; a person clones
// it over smart HTTP, pushes main and a branch, and a machine clones what was pushed.
// Each push is one RefsUpdated with the old and new commit of every ref it changed.
func TestCloneAndPushOverHTTP(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if want := filepath.Join(w.svc.Dir(), "p7qk3m", "r8x2k1.git"); w.svc.Path(w.repo) != want {
		t.Fatalf("path %s, want %s", w.svc.Path(w.repo), want)
	}
	if b, err := w.svc.DefaultBranch(ctx, "repo-1"); err != nil || b != "main" {
		t.Fatalf("default branch %q %v", b, err)
	}
	if p, _ := w.svc.URLPath(ctx, "repo-1"); p != "/git/Factory/api.git" {
		t.Fatalf("url path %s", p)
	}

	work := filepath.Join(t.TempDir(), "work")
	gittest.Run(t, t.TempDir(), "clone", "-q", w.url(t, personToken), work) // an empty repo clones
	first := commit(t, work, "README.md", "hello\n")
	gittest.Run(t, work, "push", "-q", "origin", "main")
	evs := w.events(t)
	if len(evs) != 1 || evs[0].RepoID != "repo-1" || evs[0].DefaultBranch != "main" || evs[0].Pusher != "laptop" ||
		!slices.Equal(evs[0].Changes, []githost.RefChange{{Ref: "refs/heads/main", New: first}}) {
		t.Fatalf("first push: %+v", evs)
	}

	second := commit(t, work, "main.go", "package main\n")
	gittest.Run(t, work, "checkout", "-q", "-b", "feature")
	third := commit(t, work, "feature.go", "package main\n")
	gittest.Run(t, work, "push", "-q", "origin", "main", "feature")
	evs = w.events(t)
	if len(evs) != 2 || !slices.Equal(evs[1].Changes, []githost.RefChange{
		{Ref: "refs/heads/feature", New: third}, {Ref: "refs/heads/main", Old: first, New: second}}) {
		t.Fatalf("second push: %+v", evs)
	}
	if c := evs[1].Changes[0]; c.Branch() != "feature" {
		t.Fatalf("branch of %+v", c)
	}

	// A machine clones it (protocol v2 through the Git-Protocol header) and has both.
	clone := filepath.Join(t.TempDir(), "clone")
	gittest.Run(t, t.TempDir(), "clone", "-q", w.url(t, machineToken), clone)
	if head := gittest.Run(t, clone, "rev-parse", "HEAD"); head != second {
		t.Fatalf("clone head %s, want %s", head, second)
	}
	if out := gittest.Run(t, clone, "ls-remote", "origin", "feature"); !strings.HasPrefix(out, third) {
		t.Fatalf("ls-remote: %s", out)
	}

	// Deleting a branch is a change with no new commit; a push that changes nothing is
	// no event.
	gittest.Run(t, work, "push", "-q", "origin", ":feature")
	gittest.Run(t, work, "push", "-q", "origin", "main")
	evs = w.events(t)
	if len(evs) != 3 || !slices.Equal(evs[2].Changes, []githost.RefChange{{Ref: "refs/heads/feature", Old: third}}) {
		t.Fatalf("delete: %+v", evs)
	}
	if n, err := w.svc.Size(ctx, "repo-1"); err != nil || n <= 0 {
		t.Fatalf("size %d %v", n, err)
	}

	// A gzip request body (git compresses large ones): a protocol v2 ls-refs by hand.
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	_, _ = zw.Write([]byte("0014command=ls-refs\n" + "0001" + "0000"))
	_ = zw.Close()
	req, _ := http.NewRequest(http.MethodPost, w.ts.URL+"/git/Factory/api.git/git-upload-pack", &body)
	req.SetBasicAuth("syre", machineToken)
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Git-Protocol", "version=2")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), second+" refs/heads/main") {
		t.Fatalf("gzip ls-refs: %d %q", resp.StatusCode, raw)
	}
}

// No credential, or a wrong one, is 401 (git asks its credential helper); an MCP
// credential clones but cannot push; a repo that is not hosted, or not there, is 404.
func TestAuthRefusals(t *testing.T) {
	w := newWorld(t)
	work := filepath.Join(t.TempDir(), "work")
	gittest.Run(t, t.TempDir(), "clone", "-q", w.url(t, personToken), work)
	commit(t, work, "README.md", "hello\n")
	gittest.Run(t, work, "push", "-q", "origin", "main")

	for _, tok := range []string{"", "sdv_wrong"} {
		out, err := gittest.Try(t, t.TempDir(), "clone", "-q", w.url(t, tok), "x")
		if err == nil || !strings.Contains(out, "Authentication failed") && !strings.Contains(out, "could not read Username") {
			t.Fatalf("clone with %q: %v %s", tok, err, out)
		}
	}
	resp, err := http.Get(w.ts.URL + "/git/Factory/api.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("no credential: %d %v", resp.StatusCode, resp.Header)
	}

	// MCP: read-only.
	mcpClone := filepath.Join(t.TempDir(), "mcp")
	gittest.Run(t, t.TempDir(), "clone", "-q", w.url(t, mcpToken), mcpClone)
	commit(t, mcpClone, "evil.txt", "x\n")
	if out, err := gittest.Try(t, mcpClone, "push", "-q", "origin", "main"); err == nil || !strings.Contains(out, "403") {
		t.Fatalf("an MCP push: %v %s", err, out)
	}
	if evs := w.events(t); len(evs) != 1 {
		t.Fatalf("the MCP push changed something: %+v", evs)
	}
	if err := githost.Authorize(hubapi.Principal{Kind: hubapi.PrincipalMCP}, githost.ReceivePack); !errors.Is(err, githost.ErrForbidden) {
		t.Fatalf("authorize mcp push: %v", err)
	}

	for _, path := range []string{"/git/Factory/web.git", "/git/Factory/nope.git", "/git/Other/api.git"} {
		req, _ := http.NewRequest(http.MethodGet, w.ts.URL+path+"/info/refs?service=git-upload-pack", nil)
		req.SetBasicAuth("syre", personToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	// The dumb protocol is not served.
	req, _ := http.NewRequest(http.MethodGet, w.ts.URL+"/git/Factory/api.git/info/refs", nil)
	req.SetBasicAuth("syre", personToken)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("dumb protocol: %v %v", resp, err)
	}
}

// Refs that changed without being recorded (the hub stopped after a push) are published
// when it starts; an import fetches every branch and tag of another repository and
// points HEAD at its default branch.
// Only another host's repository is an import source: never a path on the hub, a
// file:// URL or one of git's transport helpers.
func TestRemoteSource(t *testing.T) {
	for source, want := range map[string]bool{
		"https://github.com/acme/api.git": true,
		"HTTP://git.example/x":            true,
		"ssh://git@host:2222/acme/api":    true,
		"git://host/acme/api.git":         true,
		"git@github.com:acme/api.git":     true,
		"host:acme/api.git":               true,
		"":                                false,
		"/home/bsant/secret":              false,
		"./secret":                        false,
		"../secret":                       false,
		"secret":                          false,
		`C:\Users\bryan\secret`:           false,
		"C:/Users/bryan/secret":           false,
		"c:secret":                        false,
		"file:///home/bsant/secret":       false,
		"ext::sh -c id":                   false,
		"fd::3":                           false,
		"--upload-pack=id":                false,
		"https://":                        false,
		"dir/with:colon":                  false,
	} {
		if got := githost.RemoteSource(source); got != want {
			t.Errorf("RemoteSource(%q) = %v, want %v", source, got, want)
		}
	}
}

func TestReconcileAndImport(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src")
	gittest.Run(t, t.TempDir(), "init", "-q", "-b", "trunk", src)
	head := commit(t, src, "a.txt", "a\n")
	gittest.Run(t, src, "tag", "v1")

	// A path on the hub is not a source: only another host's repository is.
	if _, err := w.svc.Import(ctx, "repo-1", src); !errors.Is(err, githost.ErrInvalid) {
		t.Fatalf("import from a hub path: %v", err)
	}
	if evs := w.events(t); len(evs) != 0 {
		t.Fatalf("a refused import recorded events: %+v", evs)
	}
	// The source served as a remote (git's dumb HTTP transport).
	gittest.Run(t, src, "update-server-info")
	remote := httptest.NewServer(http.FileServer(http.Dir(filepath.Join(src, ".git"))))
	t.Cleanup(remote.Close)

	branch, err := w.svc.Import(ctx, "repo-1", remote.URL)
	if err != nil || branch != "trunk" {
		t.Fatalf("import: %q %v", branch, err)
	}
	evs := w.events(t)
	if len(evs) != 1 || evs[0].DefaultBranch != "trunk" || !slices.Equal(evs[0].Changes, []githost.RefChange{
		{Ref: "refs/heads/trunk", New: head}, {Ref: "refs/tags/v1", New: head}}) {
		t.Fatalf("import event: %+v", evs)
	}

	// A ref moved behind the hub's back (as a push whose record was lost).
	gittest.Run(t, w.svc.Path(w.repo), "update-ref", "refs/heads/side", head)
	if err := w.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.Reconcile(ctx); err != nil { // nothing more the second time
		t.Fatal(err)
	}
	evs = w.events(t)
	if len(evs) != 2 || evs[1].Pusher != "" || !slices.Equal(evs[1].Changes, []githost.RefChange{{Ref: "refs/heads/side", New: head}}) {
		t.Fatalf("reconcile: %+v", evs)
	}

	// Deleting the repo keeps its repository under deleted/.
	if err := w.svc.OnRepoDeleted(ctx, events.Meta{}, events.RepoDeleted{RepoID: "repo-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.svc.Path(w.repo)); !os.IsNotExist(err) {
		t.Fatalf("the repo is still in place: %v", err)
	}
	kept, _ := filepath.Glob(filepath.Join(w.svc.Dir(), githost.DeletedDir, "r8x2k1-*.git"))
	if len(kept) != 1 {
		t.Fatalf("deleted repo kept as %v", kept)
	}
	if _, err := w.svc.Get(ctx, "repo-1"); !errors.Is(err, githost.ErrNotFound) {
		t.Fatalf("get after delete: %v", err)
	}
}

func TestDiff(t *testing.T) {
	got := githost.Diff(githost.Refs{"refs/heads/a": "1", "refs/heads/b": "2", "refs/tags/t": "3"},
		githost.Refs{"refs/heads/a": "1", "refs/heads/b": "4", "refs/heads/c": "5"})
	want := []githost.RefChange{{Ref: "refs/heads/b", Old: "2", New: "4"}, {Ref: "refs/heads/c", New: "5"}, {Ref: "refs/tags/t", Old: "3"}}
	if !slices.Equal(got, want) {
		t.Fatalf("diff %+v", got)
	}
	if !githost.ValidName("api-v2.x") || githost.ValidName("a b") || githost.ValidName("x.git") || githost.ValidName("..") {
		t.Fatal("ValidName")
	}
	if githost.ValidBranch("syre/x") || !githost.ValidBranch("release/1.0") || githost.ValidBranch("-x") {
		t.Fatal("ValidBranch")
	}
}

// PushFrom fast-forwards a branch; one that moved on since is ErrConflict (git's
// porcelain says so on stdout).
func TestPushFromRefusesABranchThatMovedOn(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	by := hubapi.Principal{Kind: hubapi.PrincipalPerson, Name: "laptop"}
	first := t.TempDir()
	gittest.Run(t, first, "init", "-q")
	commit(t, first, "a.txt", "a")
	if err := w.svc.PushFrom(ctx, "repo-1", first, "main", by); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	gittest.Run(t, other, "init", "-q")
	commit(t, other, "b.txt", "b")
	if err := w.svc.PushFrom(ctx, "repo-1", other, "main", by); !errors.Is(err, githost.ErrConflict) {
		t.Fatalf("push of a branch that moved on: %v", err)
	}
}

// group is the hub's background group in small: Go runs fn on a goroutine with the
// group's context; close (the test's cleanup, before the database closes) cancels that
// context and waits for every fn, and Go refuses from then on.
type group struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

func newGroup(t *testing.T) *group {
	ctx, cancel := context.WithCancel(context.Background())
	g := &group{ctx: ctx, cancel: cancel}
	t.Cleanup(g.close)
	return g
}

func (g *group) Go(fn func(ctx context.Context)) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		fn(g.ctx)
	}()
	return true
}

func (g *group) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.cancel()
	g.wg.Wait()
}
