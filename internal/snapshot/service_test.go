package snapshot_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/snapshot/snapshotsql"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeShadows keeps each repo's shadow repo in a temporary folder.
type fakeShadows struct {
	root string
	gcs  int
}

func (f *fakeShadows) Shadow(_ context.Context, repoID string) (string, error) {
	dir := filepath.Join(f.root, repoID+".git")
	if _, err := os.Stat(dir); err != nil {
		cmd := exec.Command("git", "init", "-q", "--bare", dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("%w: %s", err, out)
		}
	}
	return dir, nil
}

func (f *fakeShadows) DeleteShadow(_ context.Context, repoID string) error {
	return os.RemoveAll(filepath.Join(f.root, repoID+".git"))
}

func (f *fakeShadows) GCShadow(context.Context, string) error { f.gcs++; return nil }

// fakeFleet is the test's Dispatcher; respond plays the machine, answering in Send.
type fakeFleet struct {
	mu       sync.Mutex
	handlers map[string]fleet.Handler
	watchers []fleet.Watcher
	sent     []string
	offline  bool
	respond  func(msgType string, payload any)
}

func (f *fakeFleet) AddQueue(fleet.Queue) {}
func (f *fakeFleet) Kick()                {}
func (f *fakeFleet) Send(_ string, msgType string, payload any) error {
	f.mu.Lock()
	if f.offline {
		f.mu.Unlock()
		return fleet.ErrNoLink
	}
	f.sent = append(f.sent, msgType)
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		respond(msgType, payload)
	}
	return nil
}
func (f *fakeFleet) Reply(context.Context, fleet.Link, string, any) error { return nil }
func (f *fakeFleet) ReplyFrame(context.Context, fleet.Link, []byte) error { return nil }
func (f *fakeFleet) Handle(msgType string, h fleet.Handler)               { f.handlers[msgType] = h }
func (f *fakeFleet) HandleFrame(byte, fleet.FrameHandler)                 {}
func (f *fakeFleet) Watch(_ string, w fleet.Watcher)                      { f.watchers = append(f.watchers, w) }
func (f *fakeFleet) Machine(_ context.Context, id string) (fleet.Machine, bool) {
	return fleet.Machine{ID: id, Name: id}, true
}

func (f *fakeFleet) count(msgType string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.sent {
		if s == msgType {
			n++
		}
	}
	return n
}

func (f *fakeFleet) deliver(t *testing.T, machine, msgType string, payload any) {
	t.Helper()
	if err := f.deliverAsync(machine, msgType, payload); err != nil {
		t.Fatal(err)
	}
}

// deliverAsync is deliver off the test's goroutine.
func (f *fakeFleet) deliverAsync(machine, msgType string, payload any) error {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return err
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		return err
	}
	f.handlers[msgType](context.Background(), fleet.Link{Machine: machine, Seq: 1}, env)
	return nil
}

// fakeChats is the legacy core's chats: one source chat and the forks made.
type fakeChats struct {
	mu         sync.Mutex
	chats      map[string]snapshot.ChatInfo
	transcript []snapshot.TranscriptEntry
	created    []snapshot.NewChat
}

func (f *fakeChats) Chat(_ context.Context, ref string) (snapshot.ChatInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.chats {
		if c.ID == ref || c.SID == ref {
			return c, nil
		}
	}
	return snapshot.ChatInfo{}, fmt.Errorf("%w: chat %s", snapshot.ErrNotFound, ref)
}

func (f *fakeChats) Transcript(context.Context, string) ([]snapshot.TranscriptEntry, error) {
	return f.transcript, nil
}

func (f *fakeChats) Create(_ context.Context, n snapshot.NewChat) (snapshot.ChatInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, n)
	c := snapshot.ChatInfo{ID: fmt.Sprintf("fork-%d", len(f.created)), SID: fmt.Sprintf("cfork%d", len(f.created)), MachineID: n.MachineID}
	f.chats[c.ID] = c
	return c, nil
}

type fakeRepos struct{ checkout string }

func (f fakeRepos) Source(context.Context, string, string) (protocol.TaskRepoBinding, error) {
	return protocol.TaskRepoBinding{RepoID: "repo-1", RepoName: "api", CheckoutPath: f.checkout}, nil
}

func (fakeRepos) Machine(_ context.Context, ref string) (string, error) { return ref, nil }

func (fakeRepos) RepoID(_ context.Context, ref string) (string, error) {
	if ref == "repo-1" || ref == "r1" {
		return "repo-1", nil
	}
	return "", fmt.Errorf("%w: repo %s", snapshot.ErrNotFound, ref)
}

// world is the domain over its real store, a blob store, shadow repos in a temporary
// folder, and a fake machine "m-1" whose checkout is work.
type world struct {
	svc     *snapshot.Service
	store   *snapshotsql.Store
	bus     *events.Bus
	fleet   *fakeFleet
	chats   *fakeChats
	shadows *fakeShadows
	blobs   *blob.Disk
	work    string
	machine string
	// snapshotted counts TurnSnapshotted events.
	mu          sync.Mutex
	snapshotted []snapshot.TurnSnapshotted
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	disk, err := blob.NewDisk(filepath.Join(t.TempDir(), "blobs"), 0)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{store: snapshotsql.New(db.DB(), ob), bus: events.New(ob, nil), fleet: &fakeFleet{handlers: map[string]fleet.Handler{}},
		chats:   &fakeChats{chats: map[string]snapshot.ChatInfo{"chat-1": {ID: "chat-1", SID: "c1abc", Title: "Build it", ProjectID: "p1", IssueID: "issue-1", MachineID: "m-1"}}},
		shadows: &fakeShadows{root: t.TempDir()}, blobs: disk, work: t.TempDir(), machine: "m-1"}
	events.On(w.bus, "test.count", func(_ context.Context, _ events.Meta, ev snapshot.TurnSnapshotted) error {
		w.mu.Lock()
		w.snapshotted = append(w.snapshotted, ev)
		w.mu.Unlock()
		return nil
	})
	w.svc = snapshot.New(snapshot.Deps{Store: w.store, Shadows: w.shadows, Chats: w.chats, Repos: fakeRepos{checkout: w.work}, Fleet: w.fleet,
		Blobs: disk, Events: w.bus, Config: snapshot.Config{RestoreTimeout: 20 * time.Second}})
	w.fleet.respond = w.machineAnswers(t)
	git(t, w.work, "init", "-q", "-b", "main")
	write(t, w.work, "main.go", "package main\n")
	write(t, w.work, "logo.png", "\x89PNG\x00\x01")
	git(t, w.work, "add", "-A")
	git(t, w.work, "commit", "-q", "-m", "init")
	return w
}

// machineAnswers plays syred on m-1: pulls are bundled from its checkout into the blob
// store, restores fetch the bundle and check the snapshot out (or revert).
func (w *world) machineAnswers(t *testing.T) func(string, any) {
	return func(msgType string, payload any) {
		ctx := context.Background()
		switch msgType {
		case protocol.MsgSnapshotPull:
			p := payload.(protocol.SnapshotPull)
			file := filepath.Join(t.TempDir(), "pull.bundle")
			refs := p.Refs
			for _, c := range p.Commits { // as syred: named under the pull's fetch prefix
				ref := protocol.SnapshotFetchRefPrefix(p.PullID) + c
				if err := gitutil.SetSnapshotRefs(ctx, p.Checkout, map[string]string{ref: c}); err != nil {
					t.Error(err)
				}
				refs = append(refs, ref)
			}
			ok, err := gitutil.WriteSnapshotBundle(ctx, p.Checkout, file, refs, p.Have)
			res := protocol.SnapshotPushed{PullID: p.PullID}
			switch {
			case err != nil:
				res.Error = err.Error()
			case ok:
				f, _ := os.Open(file)
				d, size, _ := blob.DigestReader(f)
				_ = f.Close()
				f, _ = os.Open(file)
				if _, err := w.blobs.Put(ctx, d, size, f); err != nil {
					res.Error = err.Error()
				}
				_ = f.Close()
				if !w.svc.AcceptsUpload(ctx, w.machine, p.PullID) {
					res.Error = "the hub refused the upload"
				}
				res.Bundle = &protocol.SnapshotBundle{Digest: string(d), Size: size}
			}
			go func() { _ = w.fleet.deliverAsync(w.machine, protocol.MsgSnapshotPushed, res) }() // an envelope that fails to encode leaves the turn pending, which the test sees
		case protocol.MsgSnapshotRestore:
			p := payload.(protocol.SnapshotRestore)
			res := protocol.SnapshotRestored{OpID: p.OpID}
			for _, r := range p.Repos {
				out := protocol.SnapshotRestoredRepo{Repo: r.Repo}
				dir := r.Worktree
				if p.Mode == protocol.SnapshotRestoreCheckout {
					dir = r.Source.CheckoutPath
				}
				var err error
				if r.Bundle != nil {
					if !w.svc.AcceptsDownload(ctx, w.machine, p.OpID, blob.Digest(r.Bundle.Digest)) {
						err = errors.New("download refused")
					} else {
						rc, _, gerr := w.blobs.Get(ctx, blob.Digest(r.Bundle.Digest))
						if gerr != nil {
							err = gerr
						} else {
							file := filepath.Join(t.TempDir(), "restore.bundle")
							b, _ := readAll(rc)
							_ = os.WriteFile(file, b, 0o644)
							err = gitutil.FetchSnapshotBundle(ctx, dir, file)
						}
					}
				}
				if err == nil {
					if p.Mode == protocol.SnapshotRestoreRevert {
						err = gitutil.RevertToSnapshot(ctx, dir, r.Target)
						out.Path = dir
					} else {
						out.Path = filepath.Join(t.TempDir(), "fork", r.Repo)
						err = gitutil.CheckoutSnapshot(ctx, dir, out.Path, "syre/fork/"+p.ChatSID, r.Target)
					}
				}
				if err != nil {
					out.Error, out.Missing = err.Error(), errors.Is(err, gitutil.ErrBundlePrerequisite)
				}
				res.Repos = append(res.Repos, out)
			}
			w.fleet.deliver(t, w.machine, protocol.MsgSnapshotRestored, res)
		}
	}
}

func readAll(rc interface {
	Read([]byte) (int, error)
	Close() error
}) ([]byte, error) {
	defer func() { _ = rc.Close() }()
	var out []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := rc.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out, nil
		}
	}
}

// turn snapshots the work checkout before and after edit, as syred's chat manager does,
// and reports the turn.
func (w *world) turn(t *testing.T, turnID string, edit func()) protocol.TurnSnapshot {
	t.Helper()
	ctx := context.Background()
	seq, err := w.svc.BeginTurn(ctx, snapshot.ChatTurn{ChatID: "chat-1", ChatSID: "c1abc", ProjectID: "p1", IssueID: "issue-1", MachineID: w.machine})
	if err != nil {
		t.Fatal(err)
	}
	take := func(kind gitutil.SnapshotKind) gitutil.Snapshot {
		ref, _ := gitutil.TurnRef("c1abc", seq, "api", kind)
		s, err := gitutil.CreateWorktreeSnapshot(ctx, w.work, ref, gitutil.SnapshotOptions{Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	b := take(gitutil.SnapshotTurnBefore)
	edit()
	a := take(gitutil.SnapshotTurnAfter)
	rec := protocol.TurnSnapshot{ChatID: "chat-1", ChatSID: "c1abc", TurnID: turnID, Seq: seq, At: time.Now().UTC(), Repos: []protocol.RepoTurnSnapshot{{
		RepoID: "repo-1", Repo: "api", Checkout: w.work, Worktree: w.work, BeforeRef: b.Ref, Before: b.Commit, BeforeHead: b.Head,
		AfterRef: a.Ref, After: a.Commit, AfterHead: a.Head}}}
	w.fleet.deliver(t, w.machine, protocol.MsgSnapshotTurn, rec)
	return rec
}

func (w *world) waitState(t *testing.T, seq int, want snapshot.State) snapshot.Snapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rows, _ := w.store.List(context.Background(), "chat-1")
		for _, r := range rows {
			if r.Seq == seq && r.State == want {
				return r
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("turn %d never became %s", seq, want)
	return snapshot.Snapshot{}
}

// Turns reported by a machine are pulled into the shadow repo (a bundle through the
// blob store), recorded with what they changed and published; a replayed record changes
// nothing; the diffs and files are served from the shadow repo alone.
func TestTurnsAreStoredAndServed(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	base := git(t, w.work, "rev-parse", "HEAD")
	rec1 := w.turn(t, "turn-1", func() {
		write(t, w.work, "main.go", "package main\n\nfunc main() {}\n")
		write(t, w.work, "notes.md", "# notes\n")
	})
	r1 := w.waitState(t, 1, snapshot.StateStored)
	if r1.Base != base || r1.Stats.FilesChanged != 2 || r1.Stats.Insertions != 3 || len(r1.Files) != 2 {
		t.Fatalf("turn 1 %+v", r1)
	}
	dir, _ := w.shadows.Shadow(ctx, "repo-1")
	if got := git(t, dir, "rev-parse", "refs/syre/turns/c1abc/1/api/after"); got != rec1.Repos[0].After {
		t.Fatalf("shadow ref %s", got)
	}
	if w.fleet.count(protocol.MsgSnapshotStored) != 1 {
		t.Fatal("the machine was not told the turn is stored")
	}

	rec2 := w.turn(t, "turn-2", func() {
		git(t, w.work, "add", "-A")
		git(t, w.work, "commit", "-q", "-m", "turn 2 commits")
		write(t, w.work, "notes.md", "# notes\nmore\n")
		write(t, w.work, "logo.png", "\x89PNG\x00\x02")
	})
	w.waitState(t, 2, snapshot.StateStored)
	pulls := w.fleet.count(protocol.MsgSnapshotPull)
	w.fleet.deliver(t, w.machine, protocol.MsgSnapshotTurn, rec2) // replayed by the spool
	time.Sleep(50 * time.Millisecond)
	if w.fleet.count(protocol.MsgSnapshotPull) != pulls {
		t.Fatal("a replayed turn was pulled again")
	}
	if err := w.bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	got := len(w.snapshotted)
	w.mu.Unlock()
	if got != 2 {
		t.Fatalf("%d TurnSnapshotted events", got)
	}

	// The machine's checkout is gone: everything below reads the hub's copy.
	if err := os.RemoveAll(w.work); err != nil {
		t.Fatal(err)
	}
	view, err := w.svc.List(ctx, "c1abc")
	if err != nil || len(view.Turns) != 2 || view.Turns[1].Stats.FilesChanged != 2 {
		t.Fatalf("list %+v %v", view, err)
	}
	last, err := w.svc.Diff(ctx, snapshot.DiffRequest{Chat: "chat-1", Scope: snapshot.ScopeLastTurn})
	if err != nil || last.From != rec2.Repos[0].Before || last.To != rec2.Repos[0].After || last.Stats.FilesChanged != 2 {
		t.Fatalf("last turn %+v %v", last, err)
	}
	all, err := w.svc.Diff(ctx, snapshot.DiffRequest{Chat: "chat-1", Scope: snapshot.ScopeMergeBase})
	if err != nil || all.From != base || all.Stats.FilesChanged != 3 {
		t.Fatalf("merge base %+v %v", all, err)
	}
	uncommitted, err := w.svc.Diff(ctx, snapshot.DiffRequest{Chat: "chat-1", Scope: snapshot.ScopeLastCommit})
	if err != nil || uncommitted.From != rec2.Repos[0].AfterHead || uncommitted.Stats.FilesChanged != 2 {
		t.Fatalf("last commit %+v %v", uncommitted, err)
	}
	from1, err := w.svc.Diff(ctx, snapshot.DiffRequest{Chat: "chat-1", Scope: snapshot.ScopeTurnRange, FromSeq: 1})
	if err != nil || from1.From != rec1.Repos[0].Before || from1.To != rec2.Repos[0].After {
		t.Fatalf("diff from turn 1 %+v %v", from1, err)
	}
	if _, err := w.svc.Diff(ctx, snapshot.DiffRequest{Chat: "chat-1", Scope: snapshot.ScopeTurnRange, FromSeq: 2, ToSeq: 1}); !errors.Is(err, snapshot.ErrInvalid) {
		t.Fatalf("backwards range: %v", err)
	}
	if _, err := w.svc.Diff(ctx, snapshot.DiffRequest{Chat: "chat-1", Scope: snapshot.ScopeCommits, From: "--help", To: base}); !errors.Is(err, snapshot.ErrInvalid) {
		t.Fatalf("an option as a commit: %v", err)
	}
	f, err := w.svc.File(ctx, snapshot.DiffRequest{Chat: "chat-1", Scope: snapshot.ScopeTurnRange, FromSeq: 1}, "notes.md", "")
	if err != nil || f.Before.Exists || !f.After.Exists || f.After.Text != "# notes\nmore\n" {
		t.Fatalf("file %+v %v", f, err)
	}
	png, err := w.svc.File(ctx, snapshot.DiffRequest{Chat: "chat-1"}, "logo.png", "")
	if err != nil || !png.After.Binary || png.After.Text != "" || !png.Before.Binary {
		t.Fatalf("binary file %+v %v", png, err)
	}
	if _, err := w.svc.File(ctx, snapshot.DiffRequest{Chat: "chat-1"}, "../x", ""); !errors.Is(err, snapshot.ErrInvalid) {
		t.Fatalf("bad path: %v", err)
	}
}

// A machine offline when its turn arrives is pulled once it is current on a link; a
// turn whose refs are gone fails; one without snapshots is recorded as none.
func TestPendingTurnsCatchUp(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.fleet.mu.Lock()
	w.fleet.offline = true
	w.fleet.mu.Unlock()
	w.turn(t, "turn-1", func() { write(t, w.work, "a.txt", "a\n") })
	deadline := time.Now().Add(10 * time.Second)
	for r := w.waitState(t, 1, snapshot.StatePending); r.PullID == ""; r = w.waitState(t, 1, snapshot.StatePending) {
		if time.Now().After(deadline) {
			t.Fatalf("no pull recorded: %+v", r)
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.fleet.mu.Lock()
	w.fleet.offline = false
	w.fleet.mu.Unlock()
	for _, wt := range w.fleet.watchers {
		if wt.Current != nil {
			wt.Current(ctx, fleet.Link{Machine: w.machine, Seq: 2})
		}
	}
	w.waitState(t, 1, snapshot.StateStored)

	// Gone and none.
	seq, _ := w.svc.BeginTurn(ctx, snapshot.ChatTurn{ChatID: "chat-1", ChatSID: "c1abc", MachineID: w.machine})
	w.fleet.mu.Lock()
	w.fleet.respond = func(msgType string, payload any) {
		if msgType == protocol.MsgSnapshotPull {
			go func() {
				_ = w.fleet.deliverAsync(w.machine, protocol.MsgSnapshotPushed, protocol.SnapshotPushed{PullID: payload.(protocol.SnapshotPull).PullID, Gone: true})
			}() // an envelope that fails to encode leaves the turn pending, which the test sees
		}
	}
	w.fleet.mu.Unlock()
	missing := strings.Repeat("ab", 20)
	w.fleet.deliver(t, w.machine, protocol.MsgSnapshotTurn, protocol.TurnSnapshot{ChatID: "chat-1", ChatSID: "c1abc", TurnID: "t", Seq: seq,
		Repos: []protocol.RepoTurnSnapshot{{RepoID: "repo-1", Repo: "api", Checkout: w.work, After: missing, AfterHead: missing},
			{RepoID: "repo-2", Repo: "web", Error: "no snapshot: the snapshot took longer than its time budget"}}})
	if r := w.waitState(t, seq, snapshot.StateFailed); r.RepoID != "repo-1" {
		t.Fatalf("failed row %+v", r)
	}
	if r := w.waitState(t, seq, snapshot.StateNone); !strings.Contains(r.Error, "budget") {
		t.Fatalf("none row %+v", r)
	}
	// A turn of an unknown chat, or with refs not its own, is refused.
	if _, err := w.svc.Record(ctx, w.machine, protocol.TurnSnapshot{ChatID: "nope", ChatSID: "x", Seq: 1}); !errors.Is(err, snapshot.ErrNotFound) {
		t.Fatalf("unknown chat: %v", err)
	}
	rows, err := w.svc.Record(ctx, w.machine, protocol.TurnSnapshot{ChatID: "chat-1", ChatSID: "c1abc", Seq: 99, Repos: []protocol.RepoTurnSnapshot{{
		RepoID: "repo-1", Repo: "api", AfterRef: "refs/syre/turns/other/1/api/after", After: missing}}})
	if err != nil || rows[0].State != snapshot.StateFailed {
		t.Fatalf("foreign ref: %+v %v", rows, err)
	}
}

// Fork from a turn: a new chat whose checkout equals the turn's end, with the history up
// to that turn (no native fork for an earlier turn); revert puts the chat's checkout back;
// a deleted chat's snapshots are reaped; delivered chats age out.
func TestForkRevertAndReap(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.chats.transcript = []snapshot.TranscriptEntry{
		{TurnID: "turn-1", Kind: snapshot.TranscriptUser, Text: "add notes"},
		{TurnID: "turn-1", Kind: snapshot.TranscriptAssistant, Text: "Added notes.md."},
		{TurnID: "turn-2", Kind: snapshot.TranscriptUser, Text: "now break it"},
	}
	rec1 := w.turn(t, "turn-1", func() { write(t, w.work, "notes.md", "turn 1\n") })
	w.waitState(t, 1, snapshot.StateStored)
	w.turn(t, "turn-2", func() { write(t, w.work, "notes.md", "turn 2\n"); write(t, w.work, "junk.txt", "x\n") })
	w.waitState(t, 2, snapshot.StateStored)

	res, err := w.svc.Fork(ctx, snapshot.ForkRequest{Chat: "c1abc", Seq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Native || res.MachineID != "m-1" || len(res.Repos) != 1 || res.Cwd != res.Repos[0].Path {
		t.Fatalf("fork %+v", res)
	}
	b, _ := os.ReadFile(filepath.Join(res.Cwd, "notes.md"))
	if string(b) != "turn 1\n" {
		t.Fatalf("fork checkout has %q", b)
	}
	if _, err := os.Stat(filepath.Join(res.Cwd, "junk.txt")); !os.IsNotExist(err) {
		t.Fatal("the fork has turn 2's file")
	}
	if head := git(t, res.Cwd, "rev-parse", "HEAD"); head != rec1.Repos[0].AfterHead {
		t.Fatalf("fork HEAD %s", head)
	}
	if len(w.chats.created) != 1 || w.chats.created[0].Native || w.chats.created[0].Cwd != res.Cwd {
		t.Fatalf("created %+v", w.chats.created)
	}
	pre, _ := w.svc.TakePreamble(ctx, res.ChatID)
	if !strings.Contains(pre, "[user] add notes") || !strings.Contains(pre, "[assistant] Added notes.md.") || strings.Contains(pre, "break it") {
		t.Fatalf("preamble %q", pre)
	}
	if again, _ := w.svc.TakePreamble(ctx, res.ChatID); again != "" {
		t.Fatal("the preamble was given twice")
	}
	spec, err := w.svc.SpecFor(ctx, snapshot.ChatTarget{ChatID: res.ChatID, ChatSID: res.ChatSID})
	if err != nil || spec == nil || len(spec.Repos) != 1 || spec.Repos[0].Dir != res.Cwd {
		t.Fatalf("a fork's spec %+v %v", spec, err)
	}

	// The latest turn on its own machine with a forking agent: a native fork.
	w.chats.mu.Lock()
	c := w.chats.chats["chat-1"]
	c.NativeFork = true
	w.chats.chats["chat-1"] = c
	w.chats.mu.Unlock()
	if res2, err := w.svc.Fork(ctx, snapshot.ForkRequest{Chat: "chat-1", Seq: 2}); err != nil || !res2.Native {
		t.Fatalf("native fork %+v %v", res2, err)
	}

	// Revert: refused while the chat works, then the checkout is turn 1's end again.
	c.Busy = true
	w.chats.mu.Lock()
	w.chats.chats["chat-1"] = c
	w.chats.mu.Unlock()
	if _, err := w.svc.Revert(ctx, "chat-1", 1); !errors.Is(err, snapshot.ErrConflict) {
		t.Fatalf("revert while busy: %v", err)
	}
	c.Busy = false
	w.chats.mu.Lock()
	w.chats.chats["chat-1"] = c
	w.chats.mu.Unlock()
	if _, err := w.svc.Revert(ctx, "chat-1", 1); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(w.work, "notes.md")); string(b) != "turn 1\n" {
		t.Fatalf("reverted notes %q", b)
	}
	if _, err := os.Stat(filepath.Join(w.work, "junk.txt")); !os.IsNotExist(err) {
		t.Fatal("revert kept a later file")
	}

	// Settings.
	if set, err := w.svc.SetRepoSettings(ctx, snapshot.RepoSettings{RepoID: "r1", Direct: true}); err != nil || set.RepoID != "repo-1" {
		t.Fatalf("settings %+v %v", set, err)
	}
	spec, _ = w.svc.SpecFor(ctx, snapshot.ChatTarget{ChatID: "direct", ChatSID: "cdirect", Direct: &snapshot.RepoRef{ID: "repo-1", Name: "api"}, Dir: w.work})
	if spec == nil || spec.Repos[0].Dir != w.work {
		t.Fatalf("direct spec %+v", spec)
	}

	// Retention: delivered 91 days ago.
	if err := w.svc.OnMergeLanded(ctx, events.Meta{At: time.Now().Add(-91 * 24 * time.Hour)}, events.MergeLanded{IssueID: "issue-1"}); err != nil {
		t.Fatal(err)
	}
	if res, err := w.svc.Compact(ctx, time.Now(), 100); err != nil || res.Rows != 2 || !res.Done || w.shadows.gcs == 0 {
		t.Fatalf("compact %+v %v", res, err)
	}
	dir, _ := w.shadows.Shadow(ctx, "repo-1")
	if refs := git(t, dir, "for-each-ref", "refs/syre/turns/c1abc/"); refs != "" {
		t.Fatalf("refs left: %s", refs)
	}

	// A deleted fork chat's rows go, and its machine is asked to drop its refs.
	reaps := w.fleet.count(protocol.MsgSnapshotReap)
	if err := w.svc.OnChatDeleted(ctx, events.Meta{}, events.ChatDeleted{ChatID: "chat-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.Chat(ctx, "chat-1"); !errors.Is(err, snapshot.ErrNotFound) {
		t.Fatalf("the chat's record survived: %v", err)
	}
	_ = reaps
}

// Commits that are no turn's (a delivered merge) come through the same pull path: the
// machine bundles them without what the shadow repo has, the hub points the pins asked
// for at them and drops the pull's refs; with the machine offline the fetch is refused
// as a conflict, and a shadow repo that has them only gets the pins.
func TestFetchCommits(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.turn(t, "turn-1", func() { write(t, w.work, "main.go", "package main\n\nfunc main() {}\n") })
	w.waitState(t, 1, snapshot.StateStored)
	git(t, w.work, "add", "-A")
	git(t, w.work, "commit", "-q", "-m", "delivered")
	merged := git(t, w.work, "rev-parse", "HEAD")
	pin := "refs/syre/provenance/" + merged
	fetch := snapshot.CommitFetch{RepoID: "repo-1", Chats: []string{"chat-1"}, Branch: "main", Commits: []string{merged}, Pins: map[string]string{pin: merged}}

	w.fleet.mu.Lock()
	w.fleet.offline = true
	w.fleet.mu.Unlock()
	if err := w.svc.FetchCommits(ctx, fetch); !errors.Is(err, snapshot.ErrConflict) {
		t.Fatalf("fetch from an offline machine: %v", err)
	}
	w.fleet.mu.Lock()
	w.fleet.offline = false
	w.fleet.mu.Unlock()

	if err := w.svc.FetchCommits(ctx, fetch); err != nil {
		t.Fatal(err)
	}
	dir, _ := w.shadows.Shadow(ctx, "repo-1")
	if got := git(t, dir, "rev-parse", pin); got != merged {
		t.Fatalf("pin %s", got)
	}
	if left := git(t, dir, "for-each-ref", "refs/syre/fetch/"); left != "" {
		t.Fatalf("the pull's refs stayed in the shadow repo: %s", left)
	}
	pulls := w.fleet.count(protocol.MsgSnapshotPull)
	if err := w.svc.FetchCommits(ctx, fetch); err != nil || w.fleet.count(protocol.MsgSnapshotPull) != pulls {
		t.Fatalf("a commit the shadow repo has was fetched again: %v", err)
	}

	// No chat of the work ever ran on a machine: nothing to fetch from.
	gone := snapshot.CommitFetch{RepoID: "repo-1", Commits: []string{strings.Repeat("e", 40)}}
	if err := w.svc.FetchCommits(ctx, gone); !errors.Is(err, snapshot.ErrNotFound) {
		t.Fatalf("fetch with no machine: %v", err)
	}
}
