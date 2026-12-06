package observe

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

func copyAgyHistory(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/agy-history.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "history.jsonl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestAgyHistoryReadsTheLineShapes(t *testing.T) {
	dir := t.TempDir()
	path := copyAgyHistory(t, dir)
	h := &agyHistory{path: path}
	h.update()
	for id, want := range map[string]string{
		"1610246e-a231-47ed-8903-1bdb5fac70bc": "/home/user/Downloads", // a slash command naming it
		"f33b98d6-e2c3-4e5e-aca4-9f570b170200": "/home/user/Downloads", // a prompt
		"301d4633-3cb9-4d09-94fa-9c6f168bbfb7": "/home/user/src/app",
		"853395c4-e4f7-42ed-88d7-dd3298886183": "/var/tmp/syre-8fyen/s-agy", // only its /exit
	} {
		if got := h.cwd(id, time.Time{}); got != want {
			t.Errorf("cwd(%s) = %q, want %q", id, got, want)
		}
	}
	// A first prompt has no conversation id: it is matched by the first step's time.
	first := time.Unix(1795913464, 120_000_000)
	if got := h.cwd("ef114824-new", first); got != "/var/tmp/syre-x667e/w1" {
		t.Errorf("by first step time: %q", got)
	}
	if got := h.cwd("ef114824-new", first.Add(time.Minute)); got != "" {
		t.Errorf("a minute off matched %q", got)
	}
	// Live: an agy -i conversation created 6.6 s before another agy's first prompt must
	// not take that prompt's dir.
	if got := h.cwd("started-earlier", time.UnixMilli(1795913464476-6600)); got != "" {
		t.Errorf("a conversation created before the line took it: %q", got)
	}
	// A line goes to one conversation: the one created nearest to it.
	if got := h.cwd("further", time.UnixMilli(1795913464476+1500)); got != "" {
		t.Errorf("a line already matched nearer went to another conversation too: %q", got)
	}
	if got := h.cwd("unknown", time.Time{}); got != "" {
		t.Errorf("unknown id: %q", got)
	}

	// Appended lines are read from where it stopped; a line still being written waits.
	before := h.offset
	appendFile(t, path, `{"display":"go","timestamp":1795913500000,"workspace":"/w/two","conversationId":"c-2"}`+"\n"+`{"display":"half","workspace":"/w/th`)
	h.update()
	if h.cwd("c-2", time.Time{}) != "/w/two" || h.offset <= before {
		t.Fatalf("appended line: %q, offset %d", h.cwd("c-2", time.Time{}), h.offset)
	}
	mid := h.offset
	h.update() // nothing new: nothing read
	if h.offset != mid {
		t.Fatalf("offset moved without a change")
	}
	appendFile(t, path, `ree","timestamp":1795913600000,"conversationId":"c-3"}`+"\n")
	h.update()
	if got := h.cwd("c-3", time.Time{}); got != "/w/three" {
		t.Fatalf("completed line: %q", got)
	}

	// Rewritten shorter: read again from the start.
	if err := os.WriteFile(path, []byte(`{"display":"x","timestamp":1,"workspace":"/w/new","conversationId":"c-4"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.update()
	if h.cwd("c-4", time.Time{}) != "/w/new" || h.cwd("c-2", time.Time{}) != "" {
		t.Fatalf("after a rewrite: %q %q", h.cwd("c-4", time.Time{}), h.cwd("c-2", time.Time{}))
	}
}

// agyLocks fakes presence locks: held while the id is in the set; a lock file that
// doesn't exist is unknown, as with the real probe.
type agyLocks struct {
	mu   sync.Mutex
	held map[string]bool
}

func (l *agyLocks) probe(path string) agyLock {
	if _, err := os.Stat(path); err != nil {
		return agyLockUnknown
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[filepath.Base(path)] {
		return agyLockHeld
	}
	return agyLockFree
}

func (l *agyLocks) set(id string, held bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[string]bool{}
	}
	l.held[id+".lock"] = held
}

func touchLock(t *testing.T, dir, id string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "presence", id+".lock"), "", time.Now())
}

func agyHistoryLine(t *testing.T, dir, id, workspace string, at time.Time) {
	t.Helper()
	path := filepath.Join(dir, "history.jsonl")
	if _, err := os.Stat(path); err != nil {
		writeFile(t, path, "", time.Now())
	}
	idPart := ""
	if id != "" {
		idPart = `,"conversationId":"` + id + `"`
	}
	appendFile(t, path, `{"display":"hi","timestamp":`+strconv.FormatInt(at.UnixMilli(), 10)+`,"workspace":`+strconv.Quote(workspace)+idPart+"}\n")
}

func byID(ss []Session) map[string]Session {
	m := map[string]Session{}
	for _, s := range ss {
		m[s.ID] = s
	}
	return m
}

// The 1.5.19 case on macOS: no workspace in the blob, no open files listed. The cwd
// comes from history, the presence lock tells liveness: running, idle while agy stays
// open, done after it exits.
func TestAgyLivenessFromThePresenceLock(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	f := newAgyFixture(t, dir, "c1", "")
	created := time.Now().Add(-time.Minute).Truncate(time.Second)
	f.step(0, 14, agyDone, agyUserStep(int(created.Unix()), "reply with marmalade backwards"), nil)
	agyHistoryLine(t, dir, "", work, created.Add(400*time.Millisecond)) // the first prompt: no id
	touchLock(t, dir, "c1")
	locks := &agyLocks{}
	locks.set("c1", true)
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 40, PPID: 1, Name: "zsh"}, {PID: 50, PPID: 40, Name: "agy"}}},
		argv: map[int][]string{50: {"agy", "--model", "gemini-4-neon-high"}}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		Cwd: func(int) string { return work }, LockProbe: locks.probe}
	ctx := context.Background()
	since := time.Now().Add(-time.Hour)

	got, _ := src.Discover(ctx, since)
	if len(got) != 1 || got[0].Cwd != work || !got[0].Alive || got[0].PID != 50 {
		t.Fatalf("running: %+v (want cwd %q)", got, work)
	}
	// The turn ends; agy sits at its prompt, holding the lock but not the db.
	f.step(1, 15, agyDone, agyModelStep(int(created.Unix())+2, "edalamram"), nil)
	if _, _, err := src.Read(ctx, got[0], 0); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		got, _ = src.Discover(ctx, since)
		if len(got) != 1 || !got[0].Alive || got[0].Status != "" {
			t.Fatalf("idle while open: %+v", got)
		}
	}
	// /exit: the lock is free and the process gone.
	locks.set("c1", false)
	procs.procs = procs.procs[:2]
	got, _ = src.Discover(ctx, since)
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone || got[0].Cwd != work {
		t.Fatalf("after exit: %+v", got)
	}
	got, _ = src.Discover(ctx, since)
	if len(got) != 1 || got[0].Status != "" || got[0].Alive {
		t.Fatalf("done is reported once, then it's history: %+v", got)
	}
}

// The Linux bug: agy doesn't hold the db between writes. While the lock is held the
// conversation stays alive even with no open file pointing at it.
func TestAgyLinuxIdleWithoutTheDBOpenIsNotDone(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	f := newAgyFixture(t, dir, "c1", "")
	f.step(0, 14, agyDone, agyUserStep(int(time.Now().Unix()), "hi"), nil)
	agyHistoryLine(t, dir, "c1", work, time.Now())
	touchLock(t, dir, "c1")
	locks := &agyLocks{}
	locks.set("c1", true)
	open := map[int][]string{50: {f.path + "-wal"}}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}}}, argv: map[int][]string{50: {"agy"}}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		OpenFiles: func(pid int) []string { return open[pid] }, Cwd: func(int) string { return work }, LockProbe: locks.probe}
	since := time.Now().Add(-time.Hour)
	got, _ := src.Discover(context.Background(), since)
	if len(got) != 1 || !got[0].Alive || got[0].PID != 50 {
		t.Fatalf("writing: %+v", got)
	}
	delete(open, 50) // between writes
	for range 3 {
		got, _ = src.Discover(context.Background(), since)
		if len(got) != 1 || !got[0].Alive || got[0].Status == protocol.ChatStatusDone || got[0].PID != 50 {
			t.Fatalf("idle, db closed: %+v", got)
		}
	}
	locks.set("c1", false)
	got, _ = src.Discover(context.Background(), since)
	if len(got) != 1 || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after exit: %+v", got)
	}
}

// Two agy sessions at once, in two dirs, plus an old conversation in one of them: each
// process is matched to its own conversation and the old one stays history.
func TestAgyTwoConcurrentSessions(t *testing.T) {
	dir := t.TempDir()
	workA, workB := t.TempDir(), t.TempDir()
	old := newAgyFixture(t, dir, "old", "")
	old.step(0, 14, agyDone, agyUserStep(100, "long ago"), nil)
	agyHistoryLine(t, dir, "old", workA, time.Unix(100, 0))
	stale := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{old.path, old.path + "-wal", old.path + "-shm"} {
		_ = os.Chtimes(p, stale, stale)
	}
	touchLock(t, dir, "old")
	now := time.Now().Truncate(time.Second)
	a := newAgyFixture(t, dir, "a", "")
	// a was started with its prompt on the command line (agy -i): no history line. b's
	// first prompt, typed 7 s later, has no conversation id yet (seen live).
	a.step(0, 14, agyDone, agyUserStep(int(now.Unix())-10, "one"), nil)
	b := newAgyFixture(t, dir, "b", "")
	b.step(0, 14, agyDone, agyUserStep(int(now.Unix())-3, "two"), nil)
	agyHistoryLine(t, dir, "", workB, now.Add(-3*time.Second-10*time.Millisecond))
	for _, id := range []string{"a", "b"} {
		touchLock(t, dir, id)
	}
	locks := &agyLocks{}
	locks.set("a", true)
	locks.set("b", true)
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}, {PID: 60, PPID: 1, Name: "agy"}}},
		argv: map[int][]string{50: {"agy"}, 60: {"agy"}}}
	cwds := map[int]string{50: workA, 60: workB}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		Cwd: func(pid int) string { return cwds[pid] }, LockProbe: locks.probe}
	since := time.Now().Add(-time.Hour)
	got := byID(func() []Session { s, _ := src.Discover(context.Background(), since); return s }())
	if len(got) != 2 || got["a"].PID != 50 || got["a"].Cwd != workA || got["b"].PID != 60 || got["b"].Cwd != workB || !got["a"].Alive || !got["b"].Alive {
		t.Fatalf("two sessions: %+v", got)
	}
	if _, ok := got["old"]; ok {
		t.Fatalf("an old conversation in a live agy's dir was reported: %+v", got["old"])
	}
	// b exits; a stays.
	locks.set("b", false)
	procs.procs = procs.procs[:2]
	got = byID(func() []Session { s, _ := src.Discover(context.Background(), since); return s }())
	if !got["a"].Alive || got["a"].PID != 50 || got["b"].Status != protocol.ChatStatusDone || got["b"].Alive {
		t.Fatalf("after b exits: %+v", got)
	}
}

// A conversation started with its prompt on the command line has no history line: the
// only agy not matched elsewhere gives it its cwd.
func TestAgyCwdFromTheOnlyUnmatchedProcess(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	f := newAgyFixture(t, dir, "c1", "")
	f.step(0, 14, agyDone, agyUserStep(int(time.Now().Unix()), "from argv"), nil)
	touchLock(t, dir, "c1")
	locks := &agyLocks{}
	locks.set("c1", true)
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}}}, argv: map[int][]string{50: {"agy", "-i", "from argv"}}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		Cwd: func(int) string { return work }, LockProbe: locks.probe}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Cwd != work || got[0].PID != 50 || !got[0].Alive {
		t.Fatalf("argv prompt: %+v", got)
	}
}

// Live on macOS: the cached process list predates the new conversation and holds only
// Syre's own `agy -p /usage`. The conversation must not take that process's dir.
func TestAgyCwdFromProcessUsesAFreshList(t *testing.T) {
	dir := t.TempDir()
	work, usage := t.TempDir(), t.TempDir()
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 70, PPID: 1, Name: "agy"}}},
		argv: map[int][]string{50: {"agy", "-i", "go"}, 70: {"agy", "-p", "/usage", "--output-format", "json"}}}
	cwds := map[int]string{50: work, 70: usage}
	locks := &agyLocks{}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: time.Hour,
		Cwd: func(pid int) string { return cwds[pid] }, LockProbe: locks.probe}
	ctx, since := context.Background(), time.Now().Add(-time.Hour)
	if _, err := src.Discover(ctx, since); err != nil { // caches [usage]
		t.Fatal(err)
	}

	procs.procs = append(procs.procs, shells.Proc{PID: 50, PPID: 1, Name: "agy"})
	f := newAgyFixture(t, dir, "c1", "")
	f.step(0, 14, agyDone, agyUserStep(int(time.Now().Unix()), "go"), nil)
	touchLock(t, dir, "c1")
	locks.set("c1", true)
	got, _ := src.Discover(ctx, since)
	if len(got) != 1 || !got[0].Alive || got[0].Cwd == usage || got[0].PID == 70 {
		t.Fatalf("took the usage probe's dir: %+v", got)
	}
	procs.procs = []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}} // /usage finished
	got, _ = src.Discover(ctx, since)
	if len(got) != 1 || got[0].Cwd != work || got[0].PID != 50 {
		t.Fatalf("once it's the only agy: %+v", got)
	}
}

// Where the lock can't be probed (Windows): a conversation whose last step is still
// running stays alive while an agy runs, even when no process matches it; once the step
// finished and nothing matches, it's done.
func TestAgyNoLockKeepsAnUnfinishedTurnAlive(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	f := newAgyFixture(t, dir, "c1", "")
	f.step(0, 14, agyDone, agyUserStep(int(time.Now().Unix()), "hi"), nil)
	f.step(1, 15, agyGenerating, agyModelStep(int(time.Now().Unix()), ""), nil)
	agyHistoryLine(t, dir, "c1", work, time.Now())
	cwd := work
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}}}, argv: map[int][]string{50: {"agy"}}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		Cwd: func(int) string { return cwd }} // no presence dir: the real probe says unknown
	ctx, since := context.Background(), time.Now().Add(-time.Hour)
	got, _ := src.Discover(ctx, since)
	if len(got) != 1 || !got[0].Alive || got[0].PID != 50 {
		t.Fatalf("by cwd: %+v", got)
	}
	if _, _, err := src.Read(ctx, got[0], 0); err != nil {
		t.Fatal(err)
	}
	cwd = t.TempDir() // the process can't be matched any more (say, it cd'd)
	got, _ = src.Discover(ctx, since)
	if len(got) != 1 || !got[0].Alive {
		t.Fatalf("unfinished turn: %+v", got)
	}
	f.step(1, 15, agyDone, agyModelStep(int(time.Now().Unix()), "done"), nil)
	got, _ = src.Discover(ctx, since)
	if _, _, err := src.Read(ctx, got[0], 1); err != nil {
		t.Fatal(err)
	}
	got, _ = src.Discover(ctx, since)
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("finished, unmatched: %+v", got)
	}
}

// With an old agy running, discovery reads each conversation's database once: an
// unchanged one isn't opened again on the next poll.
func TestAgyDiscoverDoesNotReopenUnchangedConversations(t *testing.T) {
	dir := t.TempDir()
	stale := time.Now().Add(-48 * time.Hour)
	for _, id := range []string{"a", "b", "c"} {
		f := newAgyFixture(t, dir, id, "")
		f.step(0, 14, agyDone, agyUserStep(100, "old"), nil)
		f.db.Close()
		for _, p := range []string{f.path, f.path + "-wal", f.path + "-shm"} {
			_ = os.Chtimes(p, stale, stale)
		}
	}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}}}, argv: map[int][]string{50: {"agy"}}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		Cwd: func(int) string { return "/somewhere/else" }}
	since := time.Now().Add(-time.Hour)
	if got, _ := src.Discover(context.Background(), since); len(got) != 0 {
		t.Fatalf("old conversations reported: %+v", got)
	}
	opens := src.metaOpens
	if opens != 3 {
		t.Fatalf("first poll opened %d databases, want 3", opens)
	}
	for range 5 {
		if _, err := src.Discover(context.Background(), since); err != nil {
			t.Fatal(err)
		}
	}
	if src.metaOpens != opens {
		t.Fatalf("unchanged conversations reopened: %d opens after %d", src.metaOpens, opens)
	}
}

// Without presence locks and with two agy processes in the same directory, a conversation
// that pauses past `since` must not be claimed by the non-candidate fallback only to flip
// to done on the next write when inCwd refuses to match two processes.
func TestAgyTwoProcsSameCwdNoLockDoesNotOscillateToDone(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	f := newAgyFixture(t, dir, "c1", "")
	t0 := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	f.step(0, 14, agyDone, agyUserStep(int(t0.Unix()), "hi"), nil)
	agyHistoryLine(t, dir, "c1", work, t0)
	procs := &argvProcs{
		fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}, {PID: 60, PPID: 1, Name: "agy"}}},
		argv:      map[int][]string{50: {"agy"}, 60: {"agy"}},
	}
	src := &AgySource{
		Dirs:      func() []AgyDir { return []AgyDir{{Dir: dir}} },
		Procs:     procs,
		ProcTTL:   -1,
		Cwd:       func(int) string { return work },
		LockProbe: func(string) agyLock { return agyLockUnknown },
	}
	ctx := context.Background()

	// Poll 1: conversation is a candidate (changed within since).
	got, _ := src.Discover(ctx, t0.Add(-time.Second))
	if len(got) != 1 || got[0].Status == protocol.ChatStatusDone {
		t.Fatalf("poll 1: %+v", got)
	}
	if _, _, err := src.Read(ctx, got[0], 0); err != nil {
		t.Fatal(err)
	}

	// Poll 2: quiet past since -> non-candidate. Must not be claimed by the rest loop.
	got, _ = src.Discover(ctx, time.Now().Add(time.Minute))
	if len(got) != 0 {
		t.Fatalf("poll 2 (quiet, ambiguous cwd) unexpectedly claimed: %+v", got)
	}

	// Poll 3: new step written -> candidate again. Must not report done.
	call := agyCall("tc-1", "read_file", `{"Path":"a.go"}`)
	f.step(1, 15, agyDone, agyModelStep(int(t0.Unix())+2, "", call), nil)
	f.step(2, 132, agyDone, agyToolStep(int(t0.Unix())+3, call, "ok"), nil)
	got, _ = src.Discover(ctx, t0.Add(-time.Second))
	if len(got) != 1 || got[0].Status == protocol.ChatStatusDone {
		t.Fatalf("poll 3 reported done: %+v", got)
	}
}

// Without presence locks, a conversation that is mid-turn between finished steps (after a
// completed tool call, before the next model response row is inserted) stays alive while
// an agy runs, and only becomes done after a turn-ending model response with no tool calls.
func TestAgyNoLockStaysAliveBetweenToolCalls(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	f := newAgyFixture(t, dir, "c1", "")
	now := int(time.Now().Unix())
	call := agyCall("tc-1", "read_file", `{"Path":"a.go"}`)
	f.step(0, 14, agyDone, agyUserStep(now, "hi"), nil)
	f.step(1, 15, agyDone, agyModelStep(now+1, "", call), nil)
	f.step(2, 132, agyDone, agyToolStep(now+2, call, "contents"), nil)
	agyHistoryLine(t, dir, "c1", work, time.Now())
	cwd := work
	procs := &argvProcs{
		fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 50, PPID: 1, Name: "agy"}}},
		argv:      map[int][]string{50: {"agy"}},
	}
	src := &AgySource{
		Dirs:      func() []AgyDir { return []AgyDir{{Dir: dir}} },
		Procs:     procs,
		ProcTTL:   -1,
		Cwd:       func(int) string { return cwd },
		LockProbe: func(string) agyLock { return agyLockUnknown },
	}
	ctx, since := context.Background(), time.Now().Add(-time.Hour)

	got, _ := src.Discover(ctx, since)
	if len(got) != 1 || !got[0].Alive {
		t.Fatalf("initial discover: %+v", got)
	}
	if _, _, err := src.Read(ctx, got[0], 0); err != nil {
		t.Fatal(err)
	}
	// Process can no longer be matched by cwd; last step is a completed tool call, so turn is still open.
	cwd = t.TempDir()
	got, _ = src.Discover(ctx, since)
	if len(got) != 1 || !got[0].Alive || got[0].Status == protocol.ChatStatusDone {
		t.Fatalf("mid-turn after completed tool call: %+v", got)
	}
	// Model finishes with a final response (no tool calls) -> turn closed -> done when unmatched.
	f.step(3, 15, agyDone, agyModelStep(now+4, "all done"), nil)
	got, _ = src.Discover(ctx, since)
	if _, _, err := src.Read(ctx, got[0], 3); err != nil {
		t.Fatal(err)
	}
	got, _ = src.Discover(ctx, since)
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after final response: %+v", got)
	}
}
