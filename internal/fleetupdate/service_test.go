package fleetupdate

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/pkgmgr"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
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

// sent is one message the fake links queued.
type sent struct {
	machine string
	link    fleet.Link
	msgType string
	payload any
}

// fakeLinks is the machines' links: the linked set and what was sent.
type fakeLinks struct {
	mu     sync.Mutex
	linked map[string]bool
	sent   []sent
}

func (l *fakeLinks) Linked(machine string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.linked[machine]
}

func (l *fakeLinks) Send(machine, msgType string, payload any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.linked[machine] {
		return fleet.ErrNoLink
	}
	l.sent = append(l.sent, sent{machine: machine, msgType: msgType, payload: payload})
	return nil
}

func (l *fakeLinks) SendOn(link fleet.Link, msgType string, payload any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sent = append(l.sent, sent{machine: link.Machine, link: link, msgType: msgType, payload: payload})
	return nil
}

func (l *fakeLinks) Label(_ context.Context, machine string) string { return machine }

// take returns and forgets the messages of msgType sent so far.
func (l *fakeLinks) take(msgType string) []sent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out, rest []sent
	for _, s := range l.sent {
		if s.msgType == msgType {
			out = append(out, s)
		} else {
			rest = append(rest, s)
		}
	}
	l.sent = rest
	return out
}

// fakeChats records the turns sent and the events emitted.
type fakeChats struct {
	mu      sync.Mutex
	sends   []hubchat.SendRequest
	emitted []protocol.AgentChatEvent
}

func (c *fakeChats) Send(_ context.Context, _ store.ChatSession, req hubchat.SendRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sends = append(c.sends, req)
	return nil
}

func (c *fakeChats) Emit(_ context.Context, _ string, ev protocol.AgentChatEvent, _ hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.emitted = append(c.emitted, ev)
	return ev, true
}

// fakeSessions is what runs on the machines.
type fakeSessions struct {
	pty map[string]int
}

func (s *fakeSessions) ActivityList() []protocol.SessionActivity { return nil }
func (s *fakeSessions) PTYTaskCounts() map[string]int            { return s.pty }

// nopBrowsers drops broadcasts.
type nopBrowsers struct{}

func (nopBrowsers) BroadcastJSON(string, any) {}

// inlineBackground runs background work at once, on the caller's goroutine.
type inlineBackground struct{}

func (inlineBackground) Go(fn func(ctx context.Context)) bool { fn(context.Background()); return true }

// testUpdate is a Service on fakes and a real store, with its version and release site.
type testUpdate struct {
	*Service
	st       store.Store
	links    *fakeLinks
	chats    *fakeChats
	sessions *fakeSessions
	version  string
}

// newTestUpdate returns the update of a hub on version that reads releases from site.
func newTestUpdate(t *testing.T, site *release.TestSite, version string) *testUpdate {
	t.Helper()
	t.Setenv("SYRE_UPDATE_ANY_BUILD", "")
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tu := &testUpdate{st: st, links: &fakeLinks{linked: map[string]bool{}}, chats: &fakeChats{}, sessions: &fakeSessions{}, version: version}
	tu.Service = New(Deps{
		Store: st, Links: tu.links, Chats: tu.chats, Sessions: tu.sessions, Browsers: nopBrowsers{},
		Background: inlineBackground{}, Logger: slog.New(slog.DiscardHandler), Context: ctx,
		Version: func() string { return tu.version }, NotePrefix: "[Syre]",
	})
	c := release.NewClient("test")
	c.Bases = []string{site.URL()}
	tu.client = c
	tu.host.DataDir = t.TempDir()
	return tu
}

// link registers a linked machine on version (its hello).
func (tu *testUpdate) link(t *testing.T, id, version string) {
	t.Helper()
	if err := tu.st.UpsertWorker(context.Background(), store.Worker{ID: id, Name: id, OS: "linux", Arch: "amd64", Version: version}); err != nil {
		t.Fatal(err)
	}
	tu.links.mu.Lock()
	tu.links.linked[id] = true
	tu.links.mu.Unlock()
	tu.OnWorkerHello(id, version)
}

// machineState is machine id's state ("" when it has none).
func machineState(u *Service, id string) MachineUpdateState {
	u.mu.Lock()
	defer u.mu.Unlock()
	if m := u.machines[id]; m != nil {
		return m.state
	}
	return ""
}

var hubPlatform = release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}

func TestUpdateCheckStagesAndAppliesHub(t *testing.T) {
	site := updateSite(t)
	files := map[string][]byte{"syre": []byte("new hub"), "syred": []byte("new daemon")}
	if err := site.Publish("0.6.0", []release.Platform{hubPlatform, {OS: "linux", Arch: "arm64"}}, files, true); err != nil {
		t.Fatal(err)
	}
	u := newTestUpdate(t, site, "0.5.0")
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
	u := newTestUpdate(t, site, "0.5.0")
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
	u := newTestUpdate(t, site, "0.6.0")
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
	u := newTestUpdate(t, site, "dev")
	u.check(context.Background(), false)
	st := u.Status(context.Background())
	if st.Phase != UpdatePhaseUnsupported || !strings.Contains(st.Detail, "development build") {
		t.Fatalf("status %+v", st)
	}
}

func TestUpdateMachineWaitsForBusyUntilDeadline(t *testing.T) {
	site := updateSite(t)
	linux := release.Platform{OS: "linux", Arch: "amd64"}
	if err := site.Publish("0.6.0", []release.Platform{linux}, map[string][]byte{"syre": []byte("h"), "syred": []byte("d")}, true); err != nil {
		t.Fatal(err)
	}
	u := newTestUpdate(t, site, "0.6.0")
	ctx := context.Background()
	now := time.Now()
	u.now = func() time.Time { return now }

	u.sessions.pty = map[string]int{"w-busy": 1}
	u.link(t, "w-busy", "0.5.0")
	if got := machineState(u.Service, "w-busy"); got != MachineUpdateWaiting {
		t.Fatalf("state %q, want waiting", got)
	}

	u.advanceMachines(ctx)
	if got := u.links.take(protocol.MsgWorkerUpdate); len(got) > 0 {
		t.Fatal("a busy machine was updated before the deadline")
	}
	now = now.Add(defaultUpdateDeadline + time.Second)
	u.advanceMachines(ctx)
	if got := u.links.take(protocol.MsgWorkerUpdate); len(got) != 1 {
		t.Fatalf("worker.update sent %d times past the deadline", len(got))
	}
}

func TestUpdateHoldsPromptsForClosedMachine(t *testing.T) {
	site := updateSite(t)
	u := newTestUpdate(t, site, "0.6.0")
	ctx := context.Background()
	cs := store.ChatSession{ID: "c-1", Backend: store.ChatBackendAgent, WorkerID: "w-1", Agent: "mock", Status: protocol.ChatStatusIdle}
	if u.Hold(ctx, cs, hubchat.SendRequest{SessionID: "c-1", Content: "hi"}) {
		t.Fatal("held a prompt for a machine that is not updating")
	}
	u.setMachine("w-1", MachineUpdateRestarting, "", 0, 0)
	if !u.Hold(ctx, cs, hubchat.SendRequest{SessionID: "c-1", Content: "hi"}) {
		t.Fatal("did not hold a prompt for a restarting machine")
	}
	if n := u.Status(ctx); len(u.queued["w-1"]) != 1 {
		t.Fatalf("queued %d (status %+v)", len(u.queued["w-1"]), n)
	}
	if len(u.chats.emitted) != 1 || u.chats.emitted[0].Kind != protocol.EventSyreNote {
		t.Fatalf("the chat was not told its message waits: %+v", u.chats.emitted)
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
	n := interruptNote("[Syre]", a, "0.6.0", time.Date(2026, 12, 1, 14, 2, 0, 0, time.Local), "box")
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
	u := newTestUpdate(t, site, "0.6.0")
	ctx := context.Background()
	u.recordInterrupted(ctx, "w-1", protocol.WorkerUpdateStatus{Version: "0.6.0", State: protocol.UpdateStateStopping,
		Interrupted:      []protocol.SessionActivity{{ChatID: "c-9", State: "working", Tool: "Bash"}},
		InterruptedTasks: []string{"t-9"}})
	if n := u.TakeNote(ctx, "c-9"); !strings.Contains(n, "Bash") {
		t.Fatalf("note %q", n)
	}
	if n := u.TakeNote(ctx, "c-9"); n != "" {
		t.Fatalf("note not forgotten: %q", n)
	}
	if !u.TaskStoppedByUpdate("t-9") || u.TaskStoppedByUpdate("t-9") {
		t.Fatal("stopped task not recorded once")
	}
}

func TestUpdateNowRetriesRolledBackMachineOnce(t *testing.T) {
	site := updateSite(t)
	linux := release.Platform{OS: "linux", Arch: "amd64"}
	if err := site.Publish("0.6.0", []release.Platform{linux}, map[string][]byte{"syre": []byte("h"), "syred": []byte("d")}, true); err != nil {
		t.Fatal(err)
	}
	u := newTestUpdate(t, site, "0.6.0")
	ctx := context.Background()
	u.link(t, "w-rb", "0.5.0")
	if got := machineState(u.Service, "w-rb"); got != MachineUpdateWaiting {
		t.Fatalf("state %q, want waiting", got)
	}
	u.advanceMachines(ctx)
	if got := u.links.take(protocol.MsgWorkerUpdate); len(got) != 1 {
		t.Fatalf("worker.update sent %d times", len(got))
	}
	raw, err := json.Marshal(protocol.WorkerUpdateStatus{Version: "0.6.0", State: protocol.UpdateStateFailed, Error: "did not start", RolledBack: true})
	if err != nil {
		t.Fatal(err)
	}
	u.OnStatus(ctx, fleet.Link{Machine: "w-rb", Seq: 1}, protocol.Envelope{Type: protocol.MsgWorkerUpdateStatus, Payload: raw})
	if got := machineState(u.Service, "w-rb"); got != MachineUpdateFailed {
		t.Fatalf("state %q, want failed", got)
	}
	if u.Closed("w-rb") {
		t.Fatal("a machine whose update rolled back takes no work")
	}
	u.now = func() time.Time { return time.Now().Add(time.Hour) }
	u.advanceMachines(ctx)
	if got := u.links.take(protocol.MsgWorkerUpdate); len(got) > 0 {
		t.Fatal("a rolled-back version was retried on its own")
	}
	u.UpdateNow(ctx)
	if got := u.links.take(protocol.MsgWorkerUpdate); len(got) != 1 {
		t.Fatalf("Update now sent worker.update %d times", len(got))
	}
	u.advanceMachines(ctx)
	if got := u.links.take(protocol.MsgWorkerUpdate); len(got) > 0 {
		t.Fatal("Update now retried more than once")
	}
}

// A package-manager install never runs the upgrade for a release with another
// database schema: the staged release is checked first, and the package manager left
// alone, so the installed binary still opens the hub's database.
func TestPackageUpdateChecksSchemaBeforeUpgrading(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake syre is a shell script")
	}
	site := updateSite(t)
	syre := []byte("#!/bin/sh\ncase \"$1\" in\n--version) echo 'syre 0.6.0' ;;\n" + selfupdate.SchemaCommand + ") echo def ;;\nesac\n")
	if err := site.Publish("0.6.0", []release.Platform{hubPlatform}, map[string][]byte{"syre": syre, "syred": []byte("d")}, true); err != nil {
		t.Fatal(err)
	}
	u := newTestUpdate(t, site, "0.5.0")
	u.host.Home = "/h/.syre"
	u.host.SchemaChecksum = "abc"
	ctx := context.Background()
	s, err := u.stage(ctx, "0.6.0", true)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "upgraded")
	pkg := selfupdate.Package{Install: pkgmgr.Install{Manager: pkgmgr.Homebrew, Upgrade: "touch " + marker}}
	err = u.applyPackage(ctx, s, pkg)
	var sc *schemaChangeError
	if !errors.As(err, &sc) {
		t.Fatalf("applyPackage = %v, want a schema change", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the package manager upgraded to a release that cannot open the hub's database")
	}
}

// lockCheckStore fails the test when the update window setting is read or written while
// the service's mutex is held.
type lockCheckStore struct {
	Store
	t *testing.T
	u *Service
}

func (s lockCheckStore) held(op string) {
	if s.u.mu.TryLock() {
		s.u.mu.Unlock()
		return
	}
	s.t.Errorf("%s while the update mutex is held", op)
}

func (s lockCheckStore) GetSetting(ctx context.Context, key string) (string, bool, error) {
	if key == updateWindowSetting {
		s.held("read " + key)
	}
	return s.Store.GetSetting(ctx, key)
}

func (s lockCheckStore) SetSettings(ctx context.Context, kv map[string]string) error {
	if _, ok := kv[updateWindowSetting]; ok {
		s.held("wrote " + updateWindowSetting)
	}
	return s.Store.SetSettings(ctx, kv)
}

// Status shows a waiting machine's deadline, starting the update window if needed,
// without touching the store under the update mutex.
func TestStatusDeadlineReadsTheWindowOutsideTheLock(t *testing.T) {
	site := updateSite(t)
	u := newTestUpdate(t, site, "0.6.0")
	u.store = lockCheckStore{Store: u.store, t: t, u: u.Service}
	u.sessions.pty = map[string]int{"w-busy": 1}
	u.link(t, "w-busy", "0.5.0")
	if st := u.Status(context.Background()); st.Deadline == nil {
		t.Fatalf("no deadline for a waiting machine: %+v", st)
	}
}
