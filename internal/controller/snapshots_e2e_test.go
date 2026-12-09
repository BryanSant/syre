package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// startSnapshotDaemon runs a real syred with the mock agent that connects out as id, with
// its workdir root and state in fixed folders (so it can stop and come back); the
// returned func stops it.
func startSnapshotDaemon(t *testing.T, cs *chatServer, id, root, state string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID, wCfg.Name, wCfg.HostGroup = id, id, id
	wCfg.EnableMockDriver = true
	wCfg.AllowedRoots = []string{root}
	wCfg.StateDir = state
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
		}
	}
	t.Cleanup(stop)
	waitFor(t, 10*time.Second, id+" linked", func() bool { return cs.h.IsWorkerConnected(id) })
	return stop
}

// The D1 exit criterion (docs/design/snapshots.md): an issue chat runs two turns on a real
// syred in its managed checkout of an external repo; each turn's snapshots reach the
// hub's shadow repo over the machine's link. With the machine disconnected the hub still
// serves the diffs. A fork from turn 1 onto a second machine checks out exactly turn 1's
// end there, starts with the history up to turn 1, and its own turns are snapshotted; a
// revert puts the first machine's checkout back to turn 1.
func TestTurnSnapshotsEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	rest := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}

	// An external repo: a bare repository the machines clone by its path.
	origin := filepath.Join(t.TempDir(), "api.git")
	gittest.Run(t, t.TempDir(), "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(t.TempDir(), "seed")
	gittest.Run(t, t.TempDir(), "clone", "-q", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("api\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "init")
	gittest.Run(t, seed, "push", "-q", "origin", "HEAD:main")
	base := gittest.Run(t, seed, "rev-parse", "HEAD")

	var proj store.Project
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects", map[string]any{"name": "Snap", "autopilot": true}, http.StatusCreated), &proj)
	var repo store.Repo
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"name": "api", "remote_url": origin}, http.StatusCreated), &repo)
	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "mock"}); err != nil {
		t.Fatal(err)
	}
	// syred names checkouts under its roots resolved: on macOS /var is a link to /private/var.
	resolved := func() string {
		t.Helper()
		d, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	rootA, stateA, rootB := resolved(), t.TempDir(), resolved()
	stopA := startSnapshotDaemon(t, cs, "w-a", rootA, stateA)

	// Turn 1: the issue's run writes notes.md.
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Write notes",
		Body: "mock_write notes.md turn one", Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock", Machine: "w-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	cs.h.kickScheduler()
	var chat store.ChatSession
	waitFor(t, 60*time.Second, "the issue's chat to finish its turn", func() bool {
		cur, err := cs.st.GetIssue(ctx, tk.ID)
		if err != nil || cur.Status != store.IssueStatusReview {
			return false
		}
		chats, _ := cs.st.ListChatSessions(ctx, 1000)
		for _, c := range chats {
			if c.IssueID == tk.ID {
				chat = c
			}
		}
		return chat.ID != ""
	})
	listView := func() snapshot.ChatView {
		var v snapshot.ChatView
		_ = json.Unmarshal(rest(http.MethodGet, "/api/chats/"+chat.SID+"/snapshots", nil, http.StatusOK), &v)
		return v
	}
	waitStored := func(n int) snapshot.ChatView {
		t.Helper()
		var v snapshot.ChatView
		waitFor(t, 30*time.Second, "stored turns", func() bool {
			v = listView()
			if len(v.Turns) < n {
				return false
			}
			for _, turn := range v.Turns[:n] {
				if len(turn.Repos) != 1 || turn.Repos[0].State != snapshot.StateStored {
					return false
				}
			}
			return true
		})
		return v
	}
	v := waitStored(1)
	t1 := v.Turns[0].Repos[0]
	if t1.Base != base || t1.Before != base || t1.Stats.FilesChanged != 1 || t1.Files[0].Path != "notes.md" || t1.Repo != "api" {
		t.Fatalf("turn 1 %+v", t1)
	}

	// Turn 2, from the chat.
	cs.send(t, chat, "mock_write notes.md turn two\nmock_write extra.txt extra")
	v = waitStored(2)
	t2 := v.Turns[1].Repos[0]
	if t2.Seq != 2 || t2.Before != t1.After || t2.Stats.FilesChanged != 2 {
		t.Fatalf("turn 2 %+v (turn 1 %+v)", t2, t1)
	}
	// The Orchestrator's view: inspect kind=snapshot, one line per turn and repo.
	ins, err := cs.svc.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindSnapshot, Target: chat.SID})
	if err != nil || !strings.Contains(ins.Text, "#1 api stored 1 files +1 -0") || !strings.Contains(ins.Text, "#2 api stored 2 files") {
		t.Fatalf("inspect snapshot: %q %v", ins.Text, err)
	}
	tokenbudgettest.Assert(t, "inspect kind=snapshot, two turns", ins.Text, 250)
	checkout := gitutil.CheckoutPath(rootA, tk.SID, "api")
	if refs := gittest.Run(t, checkout, "for-each-ref", "refs/syre/turns/"); strings.Contains(refs, "/1/api/") {
		t.Fatalf("the machine kept a stored turn's refs:\n%s", refs)
	}

	// The machine goes away; the hub serves the diffs from its shadow repo.
	stopA()
	waitFor(t, 10*time.Second, "w-a gone", func() bool { return !cs.h.IsWorkerConnected("w-a") })
	var d snapshot.DiffView
	_ = json.Unmarshal(rest(http.MethodGet, "/api/chats/"+chat.SID+"/snapshots/diff?scope=last_turn", nil, http.StatusOK), &d)
	if d.From != t2.Before || d.To != t2.After || d.Stats.FilesChanged != 2 {
		t.Fatalf("last turn diff %+v", d)
	}
	_ = json.Unmarshal(rest(http.MethodGet, "/api/chats/"+chat.SID+"/snapshots/diff?scope=turn_range&from_seq=1&repo=api", nil, http.StatusOK), &d)
	if d.From != base || d.Stats.FilesChanged != 2 {
		t.Fatalf("diff from turn 1 %+v", d)
	}
	var f snapshot.FileView
	_ = json.Unmarshal(rest(http.MethodGet, "/api/chats/"+chat.SID+"/snapshots/file?scope=last_turn&path=notes.md", nil, http.StatusOK), &f)
	if f.Before.Text != "turn one\n" || f.After.Text != "turn two\n" {
		t.Fatalf("file %+v", f)
	}
	rest(http.MethodGet, "/api/chats/"+chat.SID+"/snapshots/file?path=../etc/passwd", nil, http.StatusBadRequest)
	rest(http.MethodPost, "/api/chats/"+chat.SID+"/snapshots/revert", map[string]any{"seq": 1}, http.StatusConflict) // its machine is offline

	// Fork from turn 1 onto another machine, which has no copy of the repo yet.
	startSnapshotDaemon(t, cs, "w-b", rootB, t.TempDir())
	var fork snapshot.ForkResult
	_ = json.Unmarshal(rest(http.MethodPost, "/api/chats/"+chat.SID+"/snapshots/fork", map[string]any{"seq": 1, "machine": "w-b"}, http.StatusCreated), &fork)
	if fork.Native || fork.MachineID != "w-b" || len(fork.Repos) != 1 || !strings.HasPrefix(fork.Cwd, rootB) {
		t.Fatalf("fork %+v", fork)
	}
	shadow, err := cs.h.mods.githost.Shadow(ctx, repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The fork's checkout is turn 1's end: every file of the snapshot, as it was, and
	// nothing else; HEAD is the turn's HEAD and the change is uncommitted again.
	want := map[string]string{}
	for _, line := range strings.Split(gittest.Run(t, shadow, "ls-tree", "-r", t1.After), "\n") {
		meta, path, _ := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		want[path] = fields[2]
	}
	got := map[string]string{}
	for _, path := range strings.Split(gittest.Run(t, fork.Cwd, "ls-files", "--cached", "--others", "--exclude-standard"), "\n") {
		got[path] = gittest.Run(t, fork.Cwd, "hash-object", path)
	}
	if len(got) != len(want) {
		t.Fatalf("fork files %v, snapshot %v", got, want)
	}
	for p, h := range want {
		if got[p] != h {
			t.Fatalf("fork %s is %s, snapshot %s", p, got[p], h)
		}
	}
	if head := gittest.Run(t, fork.Cwd, "rev-parse", "HEAD"); head != t1.AfterHead {
		t.Fatalf("fork HEAD %s, want %s", head, t1.AfterHead)
	}
	if st := gittest.Run(t, fork.Cwd, "status", "--porcelain"); !strings.Contains(st, "notes.md") {
		t.Fatalf("fork status %q", st)
	}
	forked, err := cs.st.GetChatSession(ctx, fork.ChatID)
	if err != nil || forked.WorkerID != "w-b" || forked.Cwd != fork.Cwd || forked.IssueID != "" || forked.ForkOf != "" {
		t.Fatalf("forked chat %+v %v", forked, err)
	}
	// Its first prompt carries the history to turn 1; its turns are snapshotted too.
	cs.send(t, forked, "mock_write fork.txt forked")
	cs.waitReply(t, forked.ID, "Edited the files")
	evs, _ := cs.st.ListChatEvents(ctx, forked.ID, 0, 100)
	sawHistory := false
	for _, e := range evs {
		if e.Kind == protocol.EventSyreNote && strings.Contains(e.JSON, "syre-session-history") && strings.Contains(e.JSON, "turn one") &&
			!strings.Contains(e.JSON, "turn two") {
			sawHistory = true
		}
	}
	if !sawHistory {
		t.Fatal("the fork's first prompt did not carry the history up to turn 1")
	}
	waitFor(t, 30*time.Second, "the fork's turn stored", func() bool {
		var fv snapshot.ChatView
		_ = json.Unmarshal(rest(http.MethodGet, "/api/chats/"+forked.SID+"/snapshots", nil, http.StatusOK), &fv)
		return fv.Fork != nil && fv.Fork.FromSeq == 1 && len(fv.Turns) == 1 && fv.Turns[0].Repos[0].State == snapshot.StateStored &&
			fv.Turns[0].Repos[0].Stats.FilesChanged == 1
	})

	// Revert the original chat's checkout to turn 1, on its machine.
	startSnapshotDaemon(t, cs, "w-a", rootA, stateA)
	var rev snapshot.RevertResult
	_ = json.Unmarshal(rest(http.MethodPost, "/api/chats/"+chat.SID+"/snapshots/revert", map[string]any{"seq": 1}, http.StatusOK), &rev)
	if len(rev.Repos) != 1 {
		t.Fatalf("revert %+v", rev)
	}
	if b, _ := os.ReadFile(filepath.Join(checkout, "notes.md")); string(b) != "turn one\n" {
		t.Fatalf("reverted notes %q", b)
	}
	if _, err := os.Stat(filepath.Join(checkout, "extra.txt")); !os.IsNotExist(err) {
		t.Fatal("the revert kept turn 2's file")
	}

	// Deleting the chat reaps its snapshots.
	rest(http.MethodDelete, "/api/chats/"+chat.ID, nil, http.StatusOK)
	flushEvents(t, cs.testHub)
	if refs := gittest.Run(t, shadow, "for-each-ref", "refs/syre/turns/"+chat.SID+"/"); refs != "" {
		t.Fatalf("the shadow kept a deleted chat's refs:\n%s", refs)
	}
}
