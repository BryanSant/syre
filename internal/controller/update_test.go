package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/store"
)

var (
	updSiteOnce sync.Once
	updSite     *release.TestSite
)

// updateSite returns a fresh release site sharing one generated key.
func updateSite(t *testing.T) *release.TestSite {
	t.Helper()
	updSiteOnce.Do(func() {
		s, err := release.NewTestSite("")
		if err != nil {
			t.Fatal(err)
		}
		updSite = s
	})
	s := *updSite
	s.Dir = t.TempDir()
	t.Cleanup(release.SetKeyForTest(s.SPKI))
	return &s
}

func updateHub(t *testing.T, site *release.TestSite, version string) *testHub {
	t.Helper()
	t.Setenv("SYRE_UPDATE_ANY_BUILD", "")
	th := newTestHub(t)
	th.h.version = version
	u := th.h.updates
	c := release.NewClient("test")
	c.Bases = []string{site.URL()}
	u.client = c
	u.host.DataDir = t.TempDir()
	return th
}

var hubPlatform = release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}

func TestUpdateCheckStagesAndAppliesHub(t *testing.T) {
	site := updateSite(t)
	files := map[string][]byte{"syre": []byte("new hub"), "syred": []byte("new daemon")}
	if err := site.Publish("0.6.0", []release.Platform{hubPlatform, {OS: "linux", Arch: "arm64"}}, files, true); err != nil {
		t.Fatal(err)
	}
	th := updateHub(t, site, "0.5.0")
	u := th.h.updates
	var applied *stagedRelease
	u.applyHub = func(_ context.Context, s *stagedRelease) error { applied = s; return nil }

	u.check(context.Background(), false)
	if applied == nil || applied.version != "0.6.0" {
		t.Fatalf("hub update not applied: %+v (status %+v)", applied, u.Status(context.Background()))
	}
	arch := applied.hub
	if arch == "" {
		t.Fatal("no archive staged for the hub's platform")
	}
	want := applied.sums.Sums[release.ArchiveName("0.6.0", hubPlatform)]
	if got, _ := release.FileSHA256(arch); got != want {
		t.Fatalf("staged archive hash %s, want %s", got, want)
	}
	st := u.Status(context.Background())
	if !st.Available || st.Latest != "0.6.0" {
		t.Fatalf("status %+v", st)
	}
}

// A release with another database schema is not installed; the error tells the user to
// set up a fresh home instead of being reported as a release that failed to start.
func TestSchemaChangeErr(t *testing.T) {
	t.Parallel()
	if err := schemaChangeErr("0.7.0", "/h/.syre", "abc", "abc", nil); err != nil {
		t.Fatalf("same schema: %v", err)
	}
	err := schemaChangeErr("0.7.0", "/h/.syre", "abc", "def", nil)
	if err == nil || !strings.Contains(err.Error(), "delete your Syre home (/h/.syre)") || !strings.Contains(err.Error(), "syre setup") {
		t.Fatalf("schema change: %v", err)
	}
	if err := schemaChangeErr("0.7.0", "/h/.syre", "abc", "", errors.New("unknown command")); err == nil {
		t.Fatal("an unreadable schema was accepted")
	}
}

// A release with another database schema is found once: later checks, automatic or
// asked for, neither stage nor test it again and keep one stable status (available, but
// needs a fresh Syre home). A newer release is evaluated as usual.
func TestUpdateSchemaChangeIsRememberedPerVersion(t *testing.T) {
	site := updateSite(t)
	files := map[string][]byte{"syre": []byte("new hub"), "syred": []byte("new daemon")}
	if err := site.Publish("0.6.0", []release.Platform{hubPlatform}, files, true); err != nil {
		t.Fatal(err)
	}
	th := updateHub(t, site, "0.5.0")
	u := th.h.updates
	u.host.Home = "/h/.syre"
	var tried []string
	u.applyHub = func(_ context.Context, s *stagedRelease) error {
		tried = append(tried, s.version)
		return schemaChangeErr(s.version, "/h/.syre", "abc", "def", nil)
	}
	ctx := context.Background()
	wantStable := func(when string) {
		t.Helper()
		st := u.Status(ctx)
		if st.Phase != UpdatePhaseUnsupported || st.Error != "" || !st.Available || st.Latest != "0.6.0" ||
			!strings.HasPrefix(st.Detail, "It uses a different database schema") ||
			!strings.Contains(st.Detail, "delete your Syre home (/h/.syre) and re-run `syre setup`") {
			t.Fatalf("%s: status %+v", when, st)
		}
	}

	u.check(ctx, false)
	if len(tried) != 1 {
		t.Fatalf("first check tried %v", tried)
	}
	wantStable("first check")
	staged := filepath.Join(u.host.DataDir, "updates")
	if err := os.RemoveAll(staged); err != nil {
		t.Fatal(err)
	}

	u.check(ctx, false) // the periodic check
	u.check(ctx, true)  // Check again / Update now
	if len(tried) != 1 {
		t.Fatalf("0.6.0 was tested again: %v", tried)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("0.6.0 was staged again: %v", err)
	}
	wantStable("later checks")

	if err := site.Publish("0.7.0", []release.Platform{hubPlatform}, files, true); err != nil {
		t.Fatal(err)
	}
	u.check(ctx, false)
	if len(tried) != 2 || tried[1] != "0.7.0" {
		t.Fatalf("0.7.0 not evaluated: %v", tried)
	}
}

func TestUpdateCheckUpToDateAndNoRelease(t *testing.T) {
	site := updateSite(t)
	th := updateHub(t, site, "0.6.0")
	u := th.h.updates
	u.check(context.Background(), false)
	if got := u.Status(context.Background()).Phase; got != UpdatePhaseNoRelease {
		t.Fatalf("phase %q, want no_release", got)
	}
	if err := site.Publish("0.6.0", []release.Platform{hubPlatform}, map[string][]byte{"syre": nil, "syred": nil}, true); err != nil {
		t.Fatal(err)
	}
	u.check(context.Background(), false)
	if got := u.Status(context.Background()).Phase; got != UpdatePhaseUpToDate {
		t.Fatalf("phase %q, want up_to_date", got)
	}
}

func TestUpdateDevHubIsUnsupported(t *testing.T) {
	site := updateSite(t)
	if err := site.Publish("0.6.0", []release.Platform{hubPlatform}, map[string][]byte{"syre": nil, "syred": nil}, true); err != nil {
		t.Fatal(err)
	}
	th := updateHub(t, site, "dev")
	th.h.updates.check(context.Background(), false)
	st := th.h.updates.Status(context.Background())
	if st.Phase != UpdatePhaseUnsupported || !strings.Contains(st.Detail, "development build") {
		t.Fatalf("status %+v", st)
	}
}

// TestUpdateMachine walks one outdated syred through the update: closed to new work,
// worker.update, the archive pulled in chunks, the restart, and back on the new version.
func TestUpdateMachine(t *testing.T) {
	site := updateSite(t)
	linux := release.Platform{OS: "linux", Arch: "amd64"}
	if err := site.Publish("0.6.0", []release.Platform{linux}, map[string][]byte{"syre": []byte("h"), "syred": bytes.Repeat([]byte("d"), 3<<20)}, true); err != nil {
		t.Fatal(err)
	}
	th := updateHub(t, site, "0.6.0")
	u := th.h.updates
	ctx := context.Background()

	info := testWorkerInfo("w-upd", "box")
	info.Version = "0.5.0"
	fw := th.connectWorker(t, info, nil, "w-upd")
	waitFor(t, 3*time.Second, "machine closed for the update", func() bool { return u.closed("w-upd") })
	if th.h.acceptsNewWork("w-upd") {
		t.Fatal("an outdated machine accepts new work")
	}

	u.advanceMachines(ctx) // idle: starts at once
	env := fw.expect(protocol.MsgWorkerUpdate, 10*time.Second)
	req, err := protocol.DecodePayload[protocol.WorkerUpdate](env)
	if err != nil {
		t.Fatal(err)
	}
	if req.Version != "0.6.0" || req.Archive != release.SyredArchiveName("0.6.0", linux) || req.Size == 0 {
		t.Fatalf("worker.update %+v", req)
	}
	sums, err := release.ParseSums([]byte(req.Sums), req.SumsSig)
	if err != nil {
		t.Fatal(err)
	}
	// Pull the archive the way syred does.
	var got bytes.Buffer
	for {
		fw.send(protocol.MsgWorkerUpdateChunkRequest, protocol.WorkerUpdateChunkRequest{Version: req.Version, Archive: req.Archive, Offset: int64(got.Len()), Length: 1 << 20})
		c, err := protocol.DecodePayload[protocol.WorkerUpdateChunk](fw.expect(protocol.MsgWorkerUpdateChunk, 5*time.Second))
		if err != nil || c.Error != "" {
			t.Fatalf("chunk: %v %s", err, c.Error)
		}
		got.Write(c.Data)
		if c.EOF {
			break
		}
	}
	sum := sha256.Sum256(got.Bytes())
	if hex.EncodeToString(sum[:]) != sums[req.Archive] {
		t.Fatal("the archive pulled over the link does not match SHA256SUMS")
	}

	fw.send(protocol.MsgWorkerUpdateStatus, protocol.WorkerUpdateStatus{Version: "0.6.0", State: protocol.UpdateStateRestarting})
	waitFor(t, 3*time.Second, "restarting state", func() bool {
		return u.machines["w-upd"] != nil && machineState(u, "w-upd") == MachineUpdateRestarting
	})
	fw.close()

	info.Version = "0.6.0"
	th.connectWorker(t, info, nil, "w-upd")
	waitFor(t, 3*time.Second, "machine current again", func() bool { return !u.closed("w-upd") })
	if !th.h.acceptsNewWork("w-upd") {
		t.Fatal("an updated machine takes no new work")
	}
}

func machineState(u *updateMgr, id string) MachineUpdateState {
	u.mu.Lock()
	defer u.mu.Unlock()
	if m := u.machines[id]; m != nil {
		return m.state
	}
	return ""
}

func TestUpdateMachineWaitsForBusyUntilDeadline(t *testing.T) {
	site := updateSite(t)
	linux := release.Platform{OS: "linux", Arch: "amd64"}
	if err := site.Publish("0.6.0", []release.Platform{linux}, map[string][]byte{"syre": []byte("h"), "syred": []byte("d")}, true); err != nil {
		t.Fatal(err)
	}
	th := updateHub(t, site, "0.6.0")
	u := th.h.updates
	ctx := context.Background()
	now := time.Now()
	u.now = func() time.Time { return now }

	info := testWorkerInfo("w-busy", "busy")
	info.Version = "0.5.0"
	fw := th.connectWorker(t, info, []protocol.ActiveTaskInfo{{TaskID: "t-1", Status: protocol.TaskStatusRunning}}, "w-busy")
	waitFor(t, 3*time.Second, "machine waiting", func() bool { return machineState(u, "w-busy") == MachineUpdateWaiting })

	u.advanceMachines(ctx)
	if envs := fw.drain(protocol.MsgWorkerUpdate, 300*time.Millisecond); len(envs) > 0 {
		t.Fatal("a busy machine was updated before the deadline")
	}
	now = now.Add(defaultUpdateDeadline + time.Second)
	u.advanceMachines(ctx)
	fw.expect(protocol.MsgWorkerUpdate, 5*time.Second)
}

func TestUpdateHoldsPromptsForClosedMachine(t *testing.T) {
	site := updateSite(t)
	th := updateHub(t, site, "0.6.0")
	u := th.h.updates
	ctx := context.Background()
	if err := th.st.CreateChatSession(ctx, store.ChatSession{ID: "c-1", Backend: store.ChatBackendAgent, WorkerID: "w-1", Agent: "mock", Status: protocol.ChatStatusIdle}); err != nil {
		t.Fatal(err)
	}
	cs, _ := th.st.GetChatSession(ctx, "c-1")
	if u.hold(ctx, cs, hubchat.SendRequest{SessionID: "c-1", Content: "hi"}) {
		t.Fatal("held a prompt for a machine that is not updating")
	}
	u.setMachine("w-1", MachineUpdateRestarting, "", 0, 0)
	if !u.hold(ctx, cs, hubchat.SendRequest{SessionID: "c-1", Content: "hi"}) {
		t.Fatal("did not hold a prompt for a restarting machine")
	}
	if n := u.Status(ctx); len(u.queued["w-1"]) != 1 {
		t.Fatalf("queued %d (status %+v)", len(u.queued["w-1"]), n)
	}
}

func TestInterruptNote(t *testing.T) {
	t.Parallel()
	a := protocol.SessionActivity{
		ChatID: "c", State: "working", Label: "Run: npm test",
		Nodes: []protocol.ActivityNode{
			{ID: "a", Kind: protocol.NodeShell, Command: "npm run dev", State: protocol.NodeRunning},
			{ID: "b", Kind: protocol.NodeSubagent, Title: "refactor-auth", State: protocol.NodeWorking},
			{ID: "c", Kind: protocol.NodeShell, Command: "ls", State: protocol.NodeDone},
		},
	}
	n := interruptNote(a, "0.6.0", time.Date(2026, 12, 1, 14, 2, 0, 0, time.Local), "box")
	for _, want := range []string{"[Syre]", "box", "0.6.0", "npm test", "`npm run dev`", "`refactor-auth`", "continue"} {
		if !strings.Contains(n, want) {
			t.Errorf("note lacks %q: %s", want, n)
		}
	}
	if strings.Contains(n, "`ls`") {
		t.Errorf("note lists a finished job: %s", n)
	}
}

func TestUpdateRecordsAndTakesNotes(t *testing.T) {
	site := updateSite(t)
	th := updateHub(t, site, "0.6.0")
	u := th.h.updates
	ctx := context.Background()
	u.recordInterrupted(ctx, "w-1", protocol.WorkerUpdateStatus{Version: "0.6.0", State: protocol.UpdateStateStopping,
		Interrupted:      []protocol.SessionActivity{{ChatID: "c-9", State: "working", Tool: "Bash"}},
		InterruptedTasks: []string{"t-9"}})
	if n := u.takeNote(ctx, "c-9"); !strings.Contains(n, "Bash") {
		t.Fatalf("note %q", n)
	}
	if n := u.takeNote(ctx, "c-9"); n != "" {
		t.Fatalf("note not forgotten: %q", n)
	}
	if !u.taskStoppedByUpdate("t-9") || u.taskStoppedByUpdate("t-9") {
		t.Fatal("stopped task not recorded once")
	}
}

func TestUpdateNowRetriesRolledBackMachineOnce(t *testing.T) {
	site := updateSite(t)
	linux := release.Platform{OS: "linux", Arch: "amd64"}
	if err := site.Publish("0.6.0", []release.Platform{linux}, map[string][]byte{"syre": []byte("h"), "syred": []byte("d")}, true); err != nil {
		t.Fatal(err)
	}
	th := updateHub(t, site, "0.6.0")
	u := th.h.updates
	ctx := context.Background()
	info := testWorkerInfo("w-rb", "rb")
	info.Version = "0.5.0"
	fw := th.connectWorker(t, info, nil, "w-rb")
	waitFor(t, 3*time.Second, "machine waiting", func() bool { return machineState(u, "w-rb") == MachineUpdateWaiting })
	u.advanceMachines(ctx)
	fw.expect(protocol.MsgWorkerUpdate, 5*time.Second)
	fw.send(protocol.MsgWorkerUpdateStatus, protocol.WorkerUpdateStatus{Version: "0.6.0", State: protocol.UpdateStateFailed, Error: "did not start", RolledBack: true})
	waitFor(t, 3*time.Second, "failed", func() bool { return machineState(u, "w-rb") == MachineUpdateFailed })
	if u.closed("w-rb") {
		t.Fatal("a machine whose update rolled back takes no work")
	}
	u.now = func() time.Time { return time.Now().Add(time.Hour) }
	u.advanceMachines(ctx)
	if envs := fw.drain(protocol.MsgWorkerUpdate, 300*time.Millisecond); len(envs) > 0 {
		t.Fatal("a rolled-back version was retried on its own")
	}
	u.UpdateNow(ctx)
	fw.expect(protocol.MsgWorkerUpdate, 5*time.Second)
	u.advanceMachines(ctx)
	if envs := fw.drain(protocol.MsgWorkerUpdate, 300*time.Millisecond); len(envs) > 0 {
		t.Fatal("Update now retried more than once")
	}
}
