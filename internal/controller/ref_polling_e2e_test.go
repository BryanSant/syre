package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// newChatServerPolling is newChatServer with ref polling on, every interval.
func newChatServerPolling(t *testing.T, seconds int) *chatServer {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	st, err := sqlitetest.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	cfg.Git.PollSeconds = seconds
	srv := mustNewServer(t, cfg, st, nil, "test")
	th := &testHub{h: srv.hub, st: st, svc: srv.service, ts: httptest.NewServer(srv), dbPath: dbPath}
	t.Cleanup(th.stop)
	return &chatServer{testHub: th, srv: srv}
}

// gitIn runs git in dir with a fixed identity and no prompts or helpers.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper=", "-c", "user.name=T", "-c", "user.email=t@example.com",
		"-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// pushCommit commits a file in work and pushes it to main.
func pushCommit(t *testing.T, work, name string) string {
	t.Helper()
	sha := commitFile(t, work, name)
	gitIn(t, work, "push", "-q", "origin", "HEAD:main")
	return sha
}

// commitFile commits a file in work, without pushing it, and returns the commit.
func commitFile(t *testing.T, work, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", name)
	gitIn(t, work, "commit", "-q", "-m", "add "+name)
	return gitIn(t, work, "rev-parse", "HEAD")
}

// answerMergesTo is answerMerges for a repo whose remote is remote.
func answerMergesTo(w *fakeWorker, remote, mergeSHA string) func() {
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case env, ok := <-w.frames:
				if !ok {
					return
				}
				var reply any
				var typ string
				switch env.Type {
				case protocol.MsgGitInfo:
					typ, reply = protocol.MsgGitInfoResult, protocol.GitInfoResult{OK: true, IsGitRepo: true, Branch: "syre/x", DefaultBranch: "main", HasRemote: true, RemoteURL: remote, RemoteName: "origin"}
				case protocol.MsgGitMerge:
					typ, reply = protocol.MsgGitMergeResult, protocol.GitMergeResult{OK: true, Merged: true, Pushed: true, TargetBranch: "main", MergeSHA: mergeSHA}
				default:
					continue
				}
				raw, _ := protocol.NewEnvelope(typ, env.ID, reply)
				_ = w.conn.Write(w.ctx, websocket.MessageText, raw)
			}
		}
	}()
	return func() { close(done) }
}

// Ref polling (docs/design/githost.md, "Pushes made outside Syre"), with a local bare
// repository as a repo's external remote and polling every second: a push from outside
// starts one pipeline run at its commit; the next polls of an unchanged remote start
// none; a merge Syre delivers itself runs once (by its delivery event), not again when a
// poll sees it on the remote.
func TestRefPollingEndToEnd(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	cs := newChatServerPolling(t, 1)
	ctx := context.Background()
	root := t.TempDir()
	remote, work := filepath.Join(root, "remote.git"), filepath.Join(root, "work")
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", remote)
	gitIn(t, root, "clone", "-q", remote, work)
	first := pushCommit(t, work, "README.md")

	devInfo := testWorkerInfo("w-dev", "dev")
	devInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		Checkouts: []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: remote}}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	if err := cs.st.SetWorkerPolicy(ctx, "w-dev", `{"role":"interactive","allowed_work":["chat","task","issue"]}`); err != nil {
		t.Fatal(err)
	}
	f := newPipelineFixture(t, cs.st, "w-dev")
	f.repo.RemoteURL = remote
	if err := cs.st.UpdateRepo(ctx, f.repo); err != nil {
		t.Fatal(err)
	}

	runs := func() []pipeline.Run {
		t.Helper()
		flushEvents(t, cs.testHub)
		list, err := cs.h.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: f.repo.ID})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	waitFor(t, 10*time.Second, "the first poll of the remote", func() bool {
		heads, _ := cs.h.mods.githost.RemoteHeads(ctx)
		return len(heads) == 1 && heads[0].SHA == first
	})
	if got := runs(); len(got) != 0 {
		t.Fatalf("the first look at the remote started runs: %+v", got)
	}

	// A push from outside Syre: one run at its commit, sent to the build machine.
	pushed := pushCommit(t, work, "a.txt")
	var run pipeline.Run
	waitFor(t, 10*time.Second, "a run at the pushed commit", func() bool {
		if got := runs(); len(got) == 1 {
			run = got[0]
			return true
		}
		return false
	})
	if run.SHA != pushed || run.Ref != "main" || run.Trigger != pipeline.TriggerPush {
		t.Fatalf("run %+v", run)
	}
	if sent, err := protocol.DecodePayload[protocol.PipelineRun](build.expect(protocol.MsgPipelineRun, 5*time.Second)); err != nil || sent.SHA != pushed {
		t.Fatalf("pipeline.run %+v %v", sent, err)
	}
	time.Sleep(2500 * time.Millisecond) // two more polls of an unchanged remote
	if got := runs(); len(got) != 1 {
		t.Fatalf("an unchanged remote started more runs: %+v", got)
	}

	// Syre delivers a merge (the commit below): one run, by the merge. The commit reaches
	// the remote once the merge's run is queued: a poll that saw it before the hub heard
	// of the merge would rightly take it for a push made outside Syre.
	merged := commitFile(t, work, "b.txt")
	stop := answerMergesTo(dev, remote, merged)
	defer stop()
	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.task.ID+"/review", map[string]any{"decision": "approved"}); code != http.StatusOK {
		t.Fatalf("approve review: %d %s", code, raw)
	}
	waitFor(t, 10*time.Second, "the merge's run", func() bool { return len(runs()) == 2 })
	gitIn(t, work, "push", "-q", "origin", "HEAD:main")
	waitFor(t, 10*time.Second, "a poll that sees the merge on the remote", func() bool {
		heads, _ := cs.h.mods.githost.RemoteHeads(ctx)
		return len(heads) == 1 && heads[0].SHA == merged
	})
	time.Sleep(1500 * time.Millisecond) // more polls of the merged remote
	got := runs()
	if len(got) != 2 || got[0].SHA != merged || got[0].Trigger != pipeline.TriggerMerge || got[1].SHA != pushed {
		t.Fatalf("runs after Syre's own merge: %+v", got)
	}
	if heads, _ := cs.h.mods.githost.RemoteHeads(ctx); len(heads) != 1 || heads[0].SHA != merged || heads[0].Failures != 0 {
		t.Fatalf("polled head %+v", heads)
	}
}
