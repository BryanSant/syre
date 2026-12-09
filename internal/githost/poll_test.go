package githost_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
)

// fakeRemotes is one repo whose remote is a local bare repository.
type fakeRemotes struct {
	mu    sync.Mutex
	repos []githost.RemoteRepo
}

func (f *fakeRemotes) RemoteRepos(context.Context) ([]githost.RemoteRepo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]githost.RemoteRepo(nil), f.repos...), nil
}

func (f *fakeRemotes) GitEnv(context.Context, string) []string { return nil }

// newRemote makes a bare repository with one commit on main and a clone to push from.
func newRemote(t *testing.T) (bare, work, first string) {
	t.Helper()
	root := t.TempDir()
	bare, work = filepath.Join(root, "remote.git"), filepath.Join(root, "work")
	gittest.Run(t, root, "init", "-q", "--bare", "-b", "main", bare)
	gittest.Run(t, root, "clone", "-q", bare, work)
	first = commit(t, work, "README.md", "hello\n")
	gittest.Run(t, work, "push", "-q", "origin", "HEAD:main")
	return bare, work, first
}

// The first poll records the remote's head; a push outside Syre is one RefsUpdated
// (Polled) with the old and new commit; an unchanged remote publishes nothing; a remote
// that fails is asked again after a doubling wait; a merge Syre delivered is recorded as
// the head, so the next poll publishes nothing.
func TestPollRemotes(t *testing.T) {
	bare, work, first := newRemote(t)
	remotes := &fakeRemotes{repos: []githost.RemoteRepo{{ID: "repo-2", ProjectID: "proj-1", Name: "web", RemoteURL: bare}}}
	w := newWorld(t, func(d *githost.Deps) {
		d.Remotes = remotes
		d.Config.PollInterval = time.Minute
	})
	ctx := context.Background()
	t0 := time.Now().UTC()
	poll := func(at time.Time) {
		t.Helper()
		if err := w.svc.PollRemotes(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	polled := func() []githost.RefsUpdated {
		var out []githost.RefsUpdated
		for _, ev := range w.events(t) {
			if ev.Polled {
				out = append(out, ev)
			}
		}
		return out
	}

	poll(t0)
	heads, err := w.svc.RemoteHeads(ctx)
	if err != nil || len(heads) != 1 || heads[0].SHA != first || heads[0].Branch != "main" || !heads[0].NextAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("baseline: %+v %v", heads, err)
	}
	if got := polled(); len(got) != 0 {
		t.Fatalf("the first look published %+v", got)
	}

	// A push from outside, polled before it is due: nothing; when due: one event.
	second := commit(t, work, "a.txt", "a\n")
	gittest.Run(t, work, "push", "-q", "origin", "HEAD:main")
	poll(t0.Add(30 * time.Second))
	if got := polled(); len(got) != 0 {
		t.Fatalf("a poll before it was due published %+v", got)
	}
	poll(t0.Add(time.Minute))
	got := polled()
	if len(got) != 1 || got[0].RepoID != "repo-2" || got[0].ProjectID != "proj-1" || got[0].DefaultBranch != "main" ||
		len(got[0].Changes) != 1 || got[0].Changes[0] != (githost.RefChange{Ref: "refs/heads/main", Old: first, New: second}) {
		t.Fatalf("push polled: %+v", got)
	}
	poll(t0.Add(2 * time.Minute))
	if n := len(polled()); n != 1 {
		t.Fatalf("an unchanged remote published again (%d events)", n)
	}

	// Syre merges and pushes: its MergeLanded records the merge, the poll sees no push.
	merged := commit(t, work, "b.txt", "b\n")
	gittest.Run(t, work, "push", "-q", "origin", "HEAD:main")
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 7, At: t0.Add(150 * time.Second)}, events.MergeLanded{ProjectID: "proj-1", RepoID: "repo-2", Branch: "main", SHA: merged}); err != nil {
		t.Fatal(err)
	}
	poll(t0.Add(3 * time.Minute))
	if n := len(polled()); n != 1 {
		t.Fatalf("a merge Syre made was taken for a push (%d events)", n)
	}
	// A merge whose commit the forge did not name: the remote is read at once.
	ff := commit(t, work, "c.txt", "c\n")
	gittest.Run(t, work, "push", "-q", "origin", "HEAD:main")
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 8, At: t0.Add(200 * time.Second)}, events.MergeLanded{ProjectID: "proj-1", RepoID: "repo-2", Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	poll(t0.Add(4 * time.Minute))
	if n := len(polled()); n != 1 {
		t.Fatalf("a fast-forward merge Syre made was taken for a push (%d events)", n)
	}
	if heads, _ := w.svc.RemoteHeads(ctx); heads[0].SHA != ff {
		t.Fatalf("head after the merges = %s, want %s", heads[0].SHA, ff)
	}

	// The remote goes away: failures back off, doubling.
	if err := os.Rename(bare, bare+".gone"); err != nil {
		t.Fatal(err)
	}
	poll(t0.Add(5 * time.Minute))
	heads, _ = w.svc.RemoteHeads(ctx)
	if heads[0].Failures != 1 || heads[0].Error == "" || !heads[0].NextAt.Equal(t0.Add(7*time.Minute)) {
		t.Fatalf("after a failed poll: %+v", heads[0])
	}
	poll(t0.Add(7 * time.Minute))
	if heads, _ = w.svc.RemoteHeads(ctx); heads[0].Failures != 2 || !heads[0].NextAt.Equal(t0.Add(11*time.Minute)) {
		t.Fatalf("after two failed polls: %+v", heads[0])
	}
	if err := os.Rename(bare+".gone", bare); err != nil {
		t.Fatal(err)
	}
	poll(t0.Add(11 * time.Minute))
	if heads, _ = w.svc.RemoteHeads(ctx); heads[0].Failures != 0 || heads[0].Error != "" || heads[0].SHA != ff {
		t.Fatalf("after the remote came back: %+v", heads[0])
	}

	// A deleted repo is forgotten.
	if err := w.svc.OnRepoDeleted(ctx, events.Meta{}, events.RepoDeleted{RepoID: "repo-2"}); err != nil {
		t.Fatal(err)
	}
	if heads, _ = w.svc.RemoteHeads(ctx); len(heads) != 0 {
		t.Fatalf("heads after the repo was deleted: %+v", heads)
	}
}

// The configured default branch is read by name; a remote without it fails the poll.
func TestPollNamedBranch(t *testing.T) {
	bare, _, first := newRemote(t)
	remotes := &fakeRemotes{repos: []githost.RemoteRepo{{ID: "repo-2", ProjectID: "proj-1", Name: "web", RemoteURL: bare, DefaultBranch: "main"}}}
	w := newWorld(t, func(d *githost.Deps) { d.Remotes = remotes })
	ctx := context.Background()
	if err := w.svc.PollRemotes(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	heads, _ := w.svc.RemoteHeads(ctx)
	if len(heads) != 1 || heads[0].SHA != first {
		t.Fatalf("heads %+v", heads)
	}
	remotes.mu.Lock()
	remotes.repos[0].DefaultBranch = "release"
	remotes.mu.Unlock()
	if err := w.svc.PollRemotes(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	heads, _ = w.svc.RemoteHeads(ctx)
	if heads[0].Failures != 1 || !strings.Contains(heads[0].Error, "no branch release") {
		t.Fatalf("a missing branch: %+v", heads[0])
	}
}
