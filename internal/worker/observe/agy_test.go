package observe

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// pb builds protobuf wire bytes for tests: pb(1, 14, 5, pb(...), 19, "text").
func pb(kv ...any) []byte {
	var out []byte
	varint := func(x uint64) {
		for x >= 0x80 {
			out = append(out, byte(x)|0x80)
			x >>= 7
		}
		out = append(out, byte(x))
	}
	for i := 0; i+1 < len(kv); i += 2 {
		num := uint64(kv[i].(int))
		switch v := kv[i+1].(type) {
		case int:
			varint(num << 3)
			varint(uint64(v))
		case string:
			varint(num<<3 | 2)
			varint(uint64(len(v)))
			out = append(out, v...)
		case []byte:
			varint(num<<3 | 2)
			varint(uint64(len(v)))
			out = append(out, v...)
		}
	}
	return out
}

func agyMeta(sec int) []byte { return pb(1, pb(1, sec, 2, 0)) }

func agyUserStep(sec int, prompt string) []byte {
	return pb(1, 14, 4, 3, 5, agyMeta(sec), 19, pb(2, prompt, 3, pb(1, prompt)))
}

func agyModelStep(sec int, text string, calls ...[]byte) []byte {
	resp := pb(1, text, 3, "thinking summary", 6, "msg-id")
	for _, c := range calls {
		resp = append(resp, pb(7, c)...)
	}
	meta := append(agyMeta(sec), pb(9, pb(1, 1532, 2, 1200, 3, 34))...)
	return pb(1, 15, 4, 3, 5, meta, 20, resp)
}

func agyCall(id, name, args string) []byte { return pb(1, id, 2, name, 3, args) }

func agyToolStep(sec int, call []byte, result string) []byte {
	meta := append(agyMeta(sec), pb(4, call)...)
	return pb(1, 132, 5, meta, 140, pb(1, pb(1, "toolSummary", 2, "List files"), 2, pb(1, result)))
}

type agyFixture struct {
	t    *testing.T
	path string
	db   *sql.DB
}

func newAgyFixture(t *testing.T, dir, id, cwd string) *agyFixture {
	t.Helper()
	path := filepath.Join(dir, "conversations", id+".db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		"CREATE TABLE `steps` (`idx` integer,`step_type` integer NOT NULL DEFAULT 0,`status` integer NOT NULL DEFAULT 0,`has_subtrajectory` numeric NOT NULL DEFAULT false,`metadata` blob,`error_details` blob,`permissions` blob,`task_details` blob,`render_info` blob,`step_payload` blob,`step_format` integer NOT NULL DEFAULT 0,PRIMARY KEY (`idx`))",
		"CREATE TABLE `gen_metadata` (`idx` integer,`data` blob,`size` integer NOT NULL DEFAULT 0,PRIMARY KEY (`idx`))",
		"CREATE TABLE `trajectory_metadata_blob` (`id` text DEFAULT \"main\",`data` blob,PRIMARY KEY (`id`))",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// agy 1.5.19 writes no workspace into the blob (fields 2, 3, 6, 15, 18 and 25):
	// cwd "" builds one like it.
	blob := pb(2, "c0ffee", 3, pb(1, 1), 6, 1, 18, "default-cli-project", 25, 1)
	if cwd != "" {
		uri := "file://" + filepath.ToSlash(cwd)
		if runtime.GOOS == "windows" {
			uri = "file:///" + filepath.ToSlash(cwd)
		}
		blob = pb(1, pb(1, uri), 7, uri)
	}
	if _, err := db.Exec("INSERT INTO trajectory_metadata_blob VALUES ('main', ?)", blob); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO gen_metadata VALUES (0, ?, 0)", pb(3, pb(2, "gemini-4-neon-high"))); err != nil {
		t.Fatal(err)
	}
	return &agyFixture{t: t, path: path, db: db}
}

func (f *agyFixture) step(idx, typ, status int, payload []byte, errDetails []byte) {
	f.t.Helper()
	if _, err := f.db.Exec("INSERT OR REPLACE INTO steps (idx, step_type, status, step_payload, error_details) VALUES (?, ?, ?, ?, ?)", idx, typ, status, payload, errDetails); err != nil {
		f.t.Fatal(err)
	}
}

func agyKinds(evs []protocol.AgentChatEvent) string {
	var out []string
	for _, e := range evs {
		k := string(e.Kind)
		switch {
		case e.Kind == protocol.EventStatus:
			k += ":" + string(e.Status)
		case e.ToolCall != nil:
			k += ":" + string(e.ToolCall.Status)
		}
		out = append(out, k)
	}
	return strings.Join(out, " ")
}

func TestAgySourceReadsTheConversation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "antigravity cli") // opened by URI: escaped
	cwd := filepath.Join(t.TempDir(), "work")
	f := newAgyFixture(t, dir, "conv-1", cwd)
	call := agyCall("call_1", "run_command", `{"CommandLine":"ls -la","toolSummary":"List files"}`)
	f.step(0, 14, agyDone, agyUserStep(1795378594, "List the files"), nil)
	f.step(1, 15, agyDone, agyModelStep(1795378595, "", call), nil)
	f.step(2, 132, agyRunning, agyToolStep(1795378596, call, ""), nil)
	f.step(3, 15, agyGenerating, agyModelStep(1795378597, ""), nil) // after the running tool: not read yet

	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }}
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 || got[0].ID != "conv-1" || got[0].Cwd != cwd || got[0].Agent != "agy" {
		t.Fatalf("discover: %+v, %v (want cwd %q)", got, err, cwd)
	}
	s := got[0]
	evs, next, err := src.Read(context.Background(), s, 0)
	if err != nil || next != 2 {
		t.Fatalf("read: next %d (want 2: the running tool is read again), %v", next, err)
	}
	if k := agyKinds(evs); k != "user_message status:working usage tool_call:running" {
		t.Fatalf("events %q", k)
	}
	if evs[0].Text != "List the files" || !evs[0].At.Equal(time.Unix(1795378594, 0)) || evs[0].Model != "gemini-4-neon-high" ||
		evs[2].Usage.InputTokens != 1200 || evs[2].Usage.OutputTokens != 34 || evs[3].ToolCall.Title != "Run: ls -la" || evs[3].ToolCall.Kind != "execute" {
		t.Fatalf("event content: %+v", evs)
	}

	// The tool finishes and the model answers: the rest of the turn, then its end.
	f.step(2, 132, agyDone, agyToolStep(1795378596, call, "a.go\nb.go"), nil)
	f.step(3, 15, agyDone, agyModelStep(1795378598, "Two files: a.go and b.go."), nil)
	if evs, n, _ := src.Read(context.Background(), s, next); len(evs) != 0 || n != next {
		t.Fatalf("an unchanged conversation read again: %d events, next %d", len(evs), n)
	}
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour)) // sees the change
	s = got[0]
	evs, next, err = src.Read(context.Background(), s, next)
	if err != nil || next != 4 {
		t.Fatalf("read on: next %d, %v", next, err)
	}
	if k := agyKinds(evs); k != "tool_call:completed status:working message usage turn_end status:idle" {
		t.Fatalf("events %q", k)
	}
	if evs[0].ToolCall.Output != "a.go\nb.go" || evs[2].Text != "Two files: a.go and b.go." {
		t.Fatalf("content: %+v", evs)
	}

	// agy closed the conversation (no -wal): it is still read, immutably.
	f.db.Close()
	if _, err := os.Stat(f.path + "-wal"); err == nil {
		t.Fatalf("the WAL should be gone after close")
	}
	evs, next2, err := src.Read(context.Background(), s, 0)
	if err != nil || next2 != 4 || len(evs) == 0 {
		t.Fatalf("closed store: next %d, %v, %d events", next2, err, len(evs))
	}
}

func TestAgyEventsFailuresAndCancel(t *testing.T) {
	call := agyCall("c1", "edit_file", `{"Path":"/w/a.go","Target":"x","Replacement":"y"}`)
	steps := []agyStep{
		{Idx: 5, Type: 14, Status: agyDone, Payload: agyUserStep(10, "Fix it")},
		{Idx: 6, Type: 101, Status: agyDone, Payload: pb(1, 101)}, // an injected reminder
		{Idx: 7, Type: 132, Status: agyFailed, Payload: agyToolStep(11, call, ""), Error: pb(2, "target content not found in the file")},
		{Idx: 8, Type: 15, Status: agyCancelled, Payload: agyModelStep(12, "")},
	}
	evs, next := AgyEvents("s", steps, 5)
	if next != 9 {
		t.Fatalf("next %d", next)
	}
	if k := agyKinds(evs); k != "user_message status:working tool_call:failed usage turn_end status:idle" {
		t.Fatalf("events %q", k)
	}
	tc := evs[2].ToolCall
	if tc.Kind != "edit" || tc.Title != "Edit: /w/a.go" || !strings.Contains(tc.Output, "target content not found") || evs[4].StopReason != "cancelled" {
		t.Fatalf("content: %+v / %+v", tc, evs[4])
	}
}

func TestAgyDiscoverMarksTheHoldingProcessAlive(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir() // a real path on every OS (the fixture writes it as a file URI)
	f := newAgyFixture(t, dir, "c1", work)
	f.step(0, 14, agyDone, agyUserStep(10, "hi"), nil)
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{f.path, f.path + "-wal", f.path + "-shm"} {
		_ = os.Chtimes(p, old, old)
	}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{
		{PID: 1}, {PID: 40, PPID: 1, Name: "zsh"},
		{PID: 50, PPID: 40, Name: "agy"},
		{PID: 60, PPID: 40, Name: "agy"}, // Syre's own chat: agy acp
	}}, argv: map[int][]string{50: {"agy"}, 60: {"agy", "acp"}}}
	open := map[int][]string{50: {f.path + "-wal"}, 60: {filepath.Join(dir, "conversations", "other.db")}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		OpenFiles: func(pid int) []string { return open[pid] }}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || !got[0].Alive || got[0].PID != 50 {
		t.Fatalf("live: %+v", got)
	}
	delete(open, 50)
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after exit: %+v", got)
	}

	// Where open files aren't listed (macOS), the only agy in the cwd that isn't Syre's.
	byCwd := &AgySource{Dirs: src.Dirs, Procs: procs, ProcTTL: -1, Cwd: func(int) string { return work }}
	got, _ = byCwd.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || !got[0].Alive || got[0].PID != 50 {
		t.Fatalf("by cwd: %+v", got)
	}
}

func TestPBWireToleratesGarbage(t *testing.T) {
	b := pb(1, 15, 20, pb(1, "text", 7, pb(2, "run_command"), 7, pb(2, "read_file")))
	if pbInt(b, 1) != 15 || pbString(b, 20, 1) != "text" || len(pbAll(b, 20, 7)) != 2 || pbString(b, 20, 7, 2) != "run_command" {
		t.Fatalf("decode: %v", pbAll(b, 20, 7))
	}
	for _, junk := range [][]byte{nil, {0xff}, {0x0a, 0x50, 1}, {0x08}, {0x00, 0x01}, append([]byte{0x0a, 0x02}, 0x0a)} {
		_ = pbAll(junk, 1, 2, 3)
		_ = pbString(junk, 1)
		_ = agyStepTime(junk)
		_ = agyToolCall(junk)
		_ = agyModel(junk)
	}
}

func TestFileURIPath(t *testing.T) {
	cases := map[string]string{
		"file:///Users/me/src/app": filepath.FromSlash("/Users/me/src/app"),
		"file:///a%20b":            filepath.FromSlash("/a b"),
		"https://x/y":              "",
		"":                         "",
	}
	if runtime.GOOS == "windows" {
		cases["file:///C:/src/app"] = `C:\src\app`
	}
	for in, want := range cases {
		if got := fileURIPath(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	if !isAgyName("agy") || !isAgyName("/opt/homebrew/bin/agy") || !isAgyName("agy.exe") || isAgyName("agyx") {
		t.Fatal("isAgyName")
	}
}

func TestSamePathThroughSymlinks(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if !samePath(link, real) || !samePath(real+string(filepath.Separator), real) || samePath(real, t.TempDir()) {
		t.Fatal("samePath")
	}
}

// TestAgySummariesTitleAndRegistryUpdate verifies that AgySource populates Session.Title
// from conversation_summaries.db and that observe.Registry emits an update when a title
// arrives asynchronously without the conversation's own .db changing.
func TestAgySummariesTitleAndRegistryUpdate(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	fix := newAgyFixture(t, dir, "conv-title-1", work)
	fix.step(0, 14, agyDone, agyUserStep(1795800000, "Go research delta.dev"), nil)
	convDB := fix.path
	sumPath := newAgySummaries(t, dir, agySummariesDDL)

	src := &AgySource{
		Dirs:      func() []AgyDir { return []AgyDir{{Dir: dir}} },
		LockProbe: func(string) agyLock { return agyLockHeld },
	}
	var updates []Update
	reg := New(Config{
		Sources: []Source{src},
		Grace:   -1,
		Emit:    func(u Update) { updates = append(updates, u) },
	})
	reg.Poll(context.Background())
	if len(updates) != 1 || updates[0].Session.Title != "" {
		t.Fatalf("initial poll: %+v", updates)
	}

	// Write the generated title to conversation_summaries.db without touching convDB.
	infoBefore, err := os.Stat(convDB)
	if err != nil {
		t.Fatal(err)
	}
	execAgySummaries(t, sumPath, `INSERT INTO conversation_summaries(conversation_id, title) VALUES ('conv-title-1', 'Delta.dev Product Research')`)
	// Bump mtime past filesystem timestamp granularity so the cache sees the change.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(sumPath, future, future); err != nil {
		t.Fatal(err)
	}

	reg.Poll(context.Background())
	infoAfter, err := os.Stat(convDB)
	if err != nil {
		t.Fatal(err)
	}
	if !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
		t.Fatal("test precondition violated: convDB changed")
	}
	if len(updates) != 2 || updates[1].Session.Title != "Delta.dev Product Research" {
		t.Fatalf("after summary title written: %+v", updates)
	}

	// Nothing changed: the cached titles serve without opening the database, and the
	// registry reports nothing new.
	reg.Poll(context.Background())
	if len(updates) != 2 {
		t.Fatalf("unchanged poll reported: %+v", updates[2:])
	}
}

// TestAgySummariesStatusCancelUpdate verifies that a Ctrl-C cancellation in agy
// (which flips conversation_summaries.status from CASCADE_RUN_STATUS_RUNNING to
// CASCADE_RUN_STATUS_IDLE without appending a cancelled step to conversations/<id>.db)
// immediately transitions the observed session from working to idle.
func TestAgySummariesStatusCancelUpdate(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	fix := newAgyFixture(t, dir, "conv-cancel-1", work)
	// Prompt + model tool request + completed tool call, with no follow-up model step
	// (the exact state left on disk when Ctrl-C interrupts between a tool result and the
	// next model response).
	call := pb(1, "tc-1", 2, "read_file", 3, `{"Path":"a.go"}`)
	fix.step(0, 14, agyDone, agyUserStep(1795800000, "Fix the flicker"), nil)
	fix.step(1, 132, agyDone, agyToolStep(1795800001, call, "ok"), nil)
	sumPath := newAgySummaries(t, dir, agySummariesDDL)
	execAgySummaries(t, sumPath, `INSERT INTO conversation_summaries(conversation_id, title, step_count, status) VALUES ('conv-cancel-1', 'Fixing Flicker', 2, 'CASCADE_RUN_STATUS_RUNNING')`)

	src := &AgySource{
		Dirs:      func() []AgyDir { return []AgyDir{{Dir: dir}} },
		LockProbe: func(string) agyLock { return agyLockHeld },
	}
	var updates []Update
	reg := New(Config{
		Sources: []Source{src},
		Grace:   -1,
		Emit:    func(u Update) { updates = append(updates, u) },
	})
	reg.Poll(context.Background())
	if len(updates) != 1 || updates[0].Session.Status != protocol.ChatStatusWorking {
		t.Fatalf("initial poll: %+v", updates)
	}

	// Ctrl-C in agy: conversation_summaries flips to IDLE without touching convDB.
	execAgySummaries(t, sumPath, `UPDATE conversation_summaries SET status = 'CASCADE_RUN_STATUS_IDLE' WHERE conversation_id = 'conv-cancel-1'`)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(sumPath, future, future); err != nil {
		t.Fatal(err)
	}

	reg.Poll(context.Background())
	if len(updates) != 2 || updates[1].Session.Status != protocol.ChatStatusIdle {
		t.Fatalf("after Ctrl-C summary update: %+v", updates)
	}
}

// Concurrent discoveries share one summaries cache (run with -race).
func TestAgySummariesConcurrentSnapshots(t *testing.T) {
	dir := t.TempDir()
	sumPath := newAgySummaries(t, dir, agySummariesDDL)
	execAgySummaries(t, sumPath, `INSERT INTO conversation_summaries(conversation_id, title, step_count, status) VALUES ('c1', ' Title one ', 4, 'CASCADE_RUN_STATUS_RUNNING'), ('c2', '', 9, 'CASCADE_RUN_STATUS_IDLE'), ('c3', '', 0, '')`)
	src := &AgySource{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := src.summaries(context.Background(), dir)
			if len(got) != 2 || got["c1"] != (agySummary{title: "Title one", status: agyRunRunning, steps: 4}) || got["c2"] != (agySummary{status: agyRunIdle, steps: 9}) {
				t.Errorf("summaries = %v", got)
			}
		}()
	}
	wg.Wait()
	if got := src.summaries(context.Background(), t.TempDir()); got != nil {
		t.Fatalf("no summaries database: summaries = %v", got)
	}
}

// Re-reading an unchanged conversation from offset 0 (as Transcript/ToolDetail do)
// returns its events every time; only a read continuing from next short-circuits.
func TestAgyReadFromZeroRepeatsOnUnchangedDB(t *testing.T) {
	dir := t.TempDir()
	f := newAgyFixture(t, dir, "conv-idle", filepath.Join(t.TempDir(), "proj"))
	f.step(0, 14, agyDone, agyUserStep(1795378600, "Explain the login error"), nil)
	f.step(1, 15, agyDone, agyModelStep(1795378605, "The refresh token was stripped."), nil)
	f.db.Close()

	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }}
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("discover: %+v, %v", got, err)
	}
	s := got[0]

	evs1, next1, err := src.Read(context.Background(), s, 0)
	if err != nil || next1 != 2 || len(evs1) == 0 {
		t.Fatalf("first read: %d events, next %d, %v", len(evs1), next1, err)
	}
	// Continuing from next on the unchanged DB is a no-op.
	if evs, n, err := src.Read(context.Background(), s, next1); err != nil || len(evs) != 0 || n != next1 {
		t.Fatalf("poll at next: %d events, next %d, %v", len(evs), n, err)
	}
	// Re-reading from 0 on the same unchanged DB must still return the full transcript.
	evs2, next2, err := src.Read(context.Background(), s, 0)
	if err != nil || next2 != 2 || len(evs2) != len(evs1) {
		t.Fatalf("second read from 0: %d events (want %d), next %d, %v", len(evs2), len(evs1), next2, err)
	}
}
