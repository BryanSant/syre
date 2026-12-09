package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
	wgithost "github.com/BryanSant/syre/internal/worker/githost"
)

// startMirrorDaemon runs a real syred that connects out as machine id with its state in
// stateDir; the returned func stops it.
func startMirrorDaemon(t *testing.T, cs *chatServer, id, stateDir string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID, wCfg.Name, wCfg.HostGroup = id, id, id
	wCfg.StateDir = stateDir
	wCfg.AllowedRoots = []string{t.TempDir()}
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

// A hosted repo mirrored to a real syred: the bundle goes over the machine's link (no
// route to the hub's git URL is used), the mirror under <state>/mirrors equals the hub's
// repo ref for ref; a push while the machine is offline leaves the mirror pending, and it
// catches up when the machine links again. The repo views show the mirror.
func TestHostedRepoMirror(t *testing.T) {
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
	var proj store.Project
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects", map[string]any{"name": "Hosted"}, http.StatusCreated), &proj)
	var created struct {
		store.Repo
		CloneURL string `json:"clone_url"`
	}
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "api"}, http.StatusCreated), &created)
	hosted, err := cs.h.mods.githost.Get(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	hubRepo := cs.h.mods.githost.Path(hosted)

	work := filepath.Join(t.TempDir(), "work")
	gittest.Run(t, t.TempDir(), "clone", "-q", created.CloneURL, work)
	commitFile := func(name string) string {
		if err := os.WriteFile(filepath.Join(work, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, work, "add", name)
		gittest.Run(t, work, "commit", "-q", "-m", name)
		return gittest.Run(t, work, "rev-parse", "HEAD")
	}
	commitFile("README.md")
	gittest.Run(t, work, "push", "-q", "origin", "main")
	gittest.Run(t, work, "tag", "v1")
	gittest.Run(t, work, "push", "-q", "origin", "v1")
	flushEvents(t, cs.testHub)

	stateDir := t.TempDir()
	stop := startMirrorDaemon(t, cs, "w-mirror", stateDir)
	rest(http.MethodPut, "/api/git/repos/"+created.ID+"/mirror", map[string]any{"machine": "nobody"}, http.StatusNotFound)
	var got struct {
		Mirror *githost.MirrorView `json:"mirror"`
	}
	_ = json.Unmarshal(rest(http.MethodPut, "/api/git/repos/"+created.ID+"/mirror", map[string]any{"machine": "w-mirror"}, http.StatusOK), &got)
	if got.Mirror == nil || got.Mirror.MachineID != "w-mirror" {
		t.Fatalf("set mirror: %+v", got)
	}
	mirror := filepath.Join(stateDir, wgithost.MirrorsDir, filepath.FromSlash(hosted.Dir))
	waitSynced := func(what, head string) {
		t.Helper()
		waitFor(t, 30*time.Second, what, func() bool {
			_ = json.Unmarshal(rest(http.MethodGet, "/api/git/repos/"+created.ID+"/mirror", nil, http.StatusOK), &got)
			if got.Mirror == nil || got.Mirror.State != githost.MirrorSynced {
				return false
			}
			out, err := gittest.Try(t, mirror, "rev-parse", "main")
			return err == nil && out == head
		})
		hubRefs, _ := gittest.Try(t, hubRepo, "for-each-ref", "--format=%(objectname) %(refname)")
		mirrorRefs, _ := gittest.Try(t, mirror, "for-each-ref", "--format=%(objectname) %(refname)")
		if hubRefs != mirrorRefs || got.Mirror.Path != mirror {
			t.Fatalf("%s: the mirror has\n%s\nthe hub\n%s\n(%+v)", what, mirrorRefs, hubRefs, got.Mirror)
		}
	}
	first, _ := gittest.Try(t, work, "rev-parse", "HEAD")
	waitSynced("the first sync", first)

	// Offline: the push waits; linking again catches the mirror up.
	stop()
	waitFor(t, 10*time.Second, "w-mirror gone", func() bool { return !cs.h.IsWorkerConnected("w-mirror") })
	second := commitFile("main.go")
	gittest.Run(t, work, "push", "-q", "origin", "main", ":refs/tags/v1")
	flushEvents(t, cs.testHub)
	_ = json.Unmarshal(rest(http.MethodGet, "/api/git/repos/"+created.ID+"/mirror", nil, http.StatusOK), &got)
	if got.Mirror == nil || got.Mirror.State != githost.MirrorPending {
		t.Fatalf("offline: %+v", got.Mirror)
	}
	startMirrorDaemon(t, cs, "w-mirror", stateDir)
	waitSynced("the sync after linking", second)

	var list struct {
		Repos []struct {
			ID     string              `json:"id"`
			Mirror *githost.MirrorView `json:"mirror"`
		} `json:"repos"`
	}
	_ = json.Unmarshal(rest(http.MethodGet, "/api/projects/"+proj.SID+"/repos", nil, http.StatusOK), &list)
	if len(list.Repos) != 1 || list.Repos[0].Mirror == nil || list.Repos[0].Mirror.Machine != "w-mirror" || list.Repos[0].Mirror.SyncedAt.IsZero() {
		t.Fatalf("repo view %+v", list)
	}
}
