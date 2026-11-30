package observe

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// cursorStore writes a cursor-agent chat store the way cursor-agent lays it out:
// content-addressed message blobs, a protobuf root listing them, and meta "0".
type cursorStore struct {
	t    *testing.T
	db   *sql.DB
	ids  [][]byte
	name string
}

func newCursorStore(t *testing.T, path, name string) *cursorStore {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{`CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB)`, `CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return &cursorStore{t: t, db: db, name: name}
}

func (s *cursorStore) add(msgs ...any) {
	s.t.Helper()
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		sum := sha256.Sum256(b)
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO blobs VALUES (?, ?)`, hex.EncodeToString(sum[:]), b); err != nil {
			s.t.Fatal(err)
		}
		s.ids = append(s.ids, sum[:])
	}
	// Root: field 1 per message id, plus a varint and a string field cursor also writes.
	var root []byte
	for _, id := range s.ids {
		root = append(root, 0x0a, byte(len(id)))
		root = append(root, id...)
	}
	root = append(root, 0x50, 0x96, 0x01) // field 10, varint 150
	root = append(root, 0x92, 0x01, 3, 'a', 'b', 'c')
	sum := sha256.Sum256(root)
	rootID := hex.EncodeToString(sum[:])
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO blobs VALUES (?, ?)`, rootID, root); err != nil {
		s.t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"agentId": "a", "latestRootBlobId": rootID, "name": s.name, "mode": "default"})
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO meta VALUES ('0', ?)`, hex.EncodeToString(meta)); err != nil {
		s.t.Fatal(err)
	}
}

func cursorUser(query, ts string) map[string]any {
	return map[string]any{"role": "user", "content": []any{map[string]any{"type": "text",
		"text": "<timestamp>" + ts + "</timestamp>\n<user_query>\n" + query + "\n</user_query>"}}}
}

func cursorCall(id, tool string, args map[string]any) map[string]any {
	return map[string]any{"role": "assistant", "id": "m-" + id, "content": []any{
		map[string]any{"type": "reasoning", "text": "thinking"},
		map[string]any{"type": "tool-call", "toolCallId": id, "toolName": tool, "args": args}}}
}

func cursorResult(id, tool, result string) map[string]any {
	return map[string]any{"role": "tool", "id": "r-" + id, "content": []any{
		map[string]any{"type": "tool-result", "toolCallId": id, "toolName": tool, "result": result}}}
}

func cursorText(id, text string) map[string]any {
	return map[string]any{"role": "assistant", "id": id, "content": []any{map[string]any{"type": "text", "text": text}}}
}

func TestCursorSourceReadsTheChatStore(t *testing.T) {
	home := filepath.Join(t.TempDir(), "Cursor home #1") // the store is opened by URI: escaped
	dir := filepath.Join(home, "chats", "ws1", "chat-1")
	st := newCursorStore(t, filepath.Join(dir, "store.db"), "New Agent")
	writeFile(t, filepath.Join(dir, "meta.json"), `{"schemaVersion":1,"cwd":"/work/demo","hasConversation":true}`, time.Time{})
	st.add(
		map[string]any{"role": "system", "content": "You are an agent"},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "<user_info>OS: linux</user_info>"}}},
		cursorUser("Run the tests", "Friday, Nov 13, 2026, 7:54 PM (UTC-5)"),
		cursorCall("t1", "Shell", map[string]any{"command": "go test ./...", "description": "tests"}),
		cursorResult("t1", "Shell", "ok"),
		cursorText("m2", "All tests pass."),
	)
	// A sub-agent's chat (no meta.json) is part of its parent's work.
	newCursorStore(t, filepath.Join(home, "chats", "ws1", "sub-1", "store.db"), "New Agent").add(cursorText("x", "sub"))

	src := &CursorSource{Dirs: func() []CursorDir { return []CursorDir{{Dir: home}} }}
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 || got[0].ID != "chat-1" || got[0].Cwd != "/work/demo" || got[0].Agent != "cursor" {
		t.Fatalf("discover: %+v, %v", got, err)
	}
	s := got[0]
	evs, next, err := src.Read(context.Background(), s, 0)
	if err != nil || next != 6 {
		t.Fatalf("read: next %d, %v", next, err)
	}
	var kinds []string
	for _, e := range evs {
		k := e.Kind
		if e.Kind == protocol.EventStatus {
			k += ":" + e.Status
		}
		if e.ToolCall != nil {
			k += ":" + e.ToolCall.Status
		}
		kinds = append(kinds, k)
	}
	want := []string{"user_message", "status:working", "tool_call:running", "tool_call:completed", "message", "turn_end", "status:idle"}
	if len(kinds) != len(want) {
		t.Fatalf("events %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events %v, want %v", kinds, want)
		}
	}
	if evs[0].Text != "Run the tests" || evs[2].ToolCall.Title != "Run: go test ./..." || evs[2].ToolCall.Kind != "execute" ||
		evs[3].ToolCall.Output != "ok" || evs[4].Text != "All tests pass." {
		t.Fatalf("event content: %+v", evs)
	}
	// The last prompt's events take the store's write time; the prompt's own timestamp
	// is used for earlier turns.
	if !evs[0].At.Equal(s.ModTime) {
		t.Fatalf("at = %v, want the mod time %v", evs[0].At, s.ModTime)
	}

	// The conversation grows and cursor-agent names the chat: only the new messages, and
	// the title once.
	st.name = "Fix the tests"
	st.add(cursorUser("Now lint", "Friday, Nov 13, 2026, 8:10 PM (UTC-5)"), cursorCall("t2", "Read", map[string]any{"path": "/work/demo/a.go"}))
	evs, next2, err := src.Read(context.Background(), s, next)
	if err != nil || next2 != 8 || len(evs) < 3 || evs[0].Kind != protocol.EventTitle || evs[0].Text != "Fix the tests" ||
		evs[1].Text != "Now lint" || evs[len(evs)-1].ToolCall == nil || evs[len(evs)-1].ToolCall.Title != "Read: /work/demo/a.go" {
		t.Fatalf("grown: next %d, %v, %+v", next2, err, evs)
	}
	evs, _, _ = src.Read(context.Background(), s, next2)
	if len(evs) != 0 {
		t.Fatalf("nothing new, but %+v", evs)
	}
	// A retitle in meta without new messages still emits EventTitle.
	st.name = "Retitled chat"
	st.add()
	evs, _, err = src.Read(context.Background(), s, next2)
	if err != nil || len(evs) != 1 || evs[0].Kind != protocol.EventTitle || evs[0].Text != "Retitled chat" {
		t.Fatalf("retitle without new messages: %v, %+v", err, evs)
	}
	// A turn continued in a later read still ends.
	st.add(cursorResult("t2", "Read", "package a"), cursorText("m3", "Clean."))
	evs, _, _ = src.Read(context.Background(), s, next2)
	if n := len(evs); n < 2 || evs[n-2].Kind != protocol.EventTurnEnd || evs[n-1].Status != protocol.ChatStatusIdle {
		t.Fatalf("continued turn: %+v", evs)
	}
}

func TestCursorEventsTimesEarlierTurnsByTheirPrompt(t *testing.T) {
	msgs := []cursorMessage{}
	for i, m := range []any{
		cursorUser("one", "Friday, Nov 13, 2026, 7:54 PM (UTC-5)"), cursorText("a", "done"),
		cursorUser("two", "Friday, Nov 13, 2026, 9:00 PM (UTC-5)"), cursorText("b", "done too"),
	} {
		b, _ := json.Marshal(m)
		var cm cursorMessage
		_ = json.Unmarshal(b, &cm)
		cm.BlobID = string(rune('a' + i))
		msgs = append(msgs, cm)
	}
	mod := time.Date(2026, 11, 14, 3, 0, 0, 0, time.UTC)
	evs := CursorEvents("s", "", msgs, mod)
	want := time.Date(2026, 11, 14, 0, 54, 0, 0, time.UTC)
	if !evs[0].At.Equal(want) || !evs[len(evs)-1].At.Equal(mod) {
		t.Fatalf("times: first %v (want %v), last %v (want %v)", evs[0].At, want, evs[len(evs)-1].At, mod)
	}
}

func TestCursorTimestamp(t *testing.T) {
	for in, want := range map[string]time.Time{
		"Friday, Nov 13, 2026, 7:54 PM (UTC-5)":    time.Date(2026, 11, 14, 0, 54, 0, 0, time.UTC),
		"Monday, Jan 5, 2026, 12:05 AM (UTC+5:30)": time.Date(2026, 1, 4, 18, 35, 0, 0, time.UTC),
		"Tuesday, Mar 3, 2026, 9:00 AM (UTC)":      time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC),
		"yesterday":                                {},
		"Friday, Nov 13, 2026, 7:54 PM":            {},
		"Friday, Nov 13, 2026, 25:99 PM (UTC-5)":   {},
	} {
		if got := cursorTimestamp(in); !got.Equal(want) {
			t.Errorf("%q: got %v, want %v", in, got, want)
		}
	}
}

func TestCursorRootMessageIDsStopsAtGarbage(t *testing.T) {
	id := make([]byte, 32)
	id[0] = 0xab
	root := append([]byte{0x0a, 32}, id...)
	if got := cursorRootMessageIDs(root); len(got) != 1 || got[0][:2] != "ab" {
		t.Fatalf("ids: %v", got)
	}
	if got := cursorRootMessageIDs(append(root, 0x0a, 40, 1, 2)); len(got) != 1 {
		t.Fatalf("truncated field: %v", got)
	}
	if got := cursorRootMessageIDs([]byte{0xff, 0xff}); len(got) != 0 {
		t.Fatalf("garbage: %v", got)
	}
}

func TestCursorDiscoverMarksTheHoldingProcessAlive(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "chats", "ws", "c1")
	newCursorStore(t, filepath.Join(dir, "store.db"), "").add(cursorUser("hi", ""))
	writeFile(t, filepath.Join(dir, "meta.json"), `{"cwd":"/w"}`, time.Time{})
	old := time.Now().Add(-48 * time.Hour)
	for _, f := range []string{"store.db", "store.db-wal", "meta.json"} {
		_ = os.Chtimes(filepath.Join(dir, f), old, old)
	}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{
		{PID: 1}, {PID: 40, PPID: 1, Name: "zsh"},
		{PID: 50, PPID: 40, Name: "node"},   // cursor-agent's launcher execs node
		{PID: 60, PPID: 40, Name: "node"},   // Syre's own chat: cursor-agent acp
		{PID: 70, PPID: 40, Name: "Cursor"}, // the desktop app
		{PID: 80, PPID: 1, Name: "node"},    // the worker-server a chat leaves behind
	}}, argv: map[int][]string{
		50: {"/home/u/.local/bin/cursor-agent", "/home/u/.local/share/cursor-agent/versions/1/index.js"},
		60: {"/home/u/.local/bin/cursor-agent", "acp"},
		80: {"/home/u/.local/share/cursor-agent/versions/1/node", "/home/u/.local/share/cursor-agent/versions/1/index.js", "worker-server"},
	}}
	open := map[int][]string{50: {filepath.Join(dir, "store.db")}}
	src := &CursorSource{Dirs: func() []CursorDir { return []CursorDir{{Dir: home}} }, Procs: procs, ProcTTL: -1,
		OpenFiles: func(pid int) []string { return open[pid] }}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || !got[0].Alive || got[0].PID != 50 || len(got[0].Ancestors) == 0 || got[0].Ancestors[0] != 40 {
		t.Fatalf("live: %+v", got)
	}
	open[50] = []string{"/dev/null"} // still running, holding other files
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after it let go: %+v", got)
	}
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 0 {
		t.Fatalf("old and idle: %+v", got)
	}
}

func TestIsCursorProc(t *testing.T) {
	argv := func(a ...string) func() []string { return func() []string { return a } }
	for _, c := range []struct {
		name string
		argv []string
		want bool
	}{
		{"cursor-agent", nil, true},
		{"cursor-agent.exe", nil, true},
		{"node", []string{"/u/.local/bin/cursor-agent", "index.js"}, true},
		{"node", []string{"node", "/u/.local/share/cursor-agent/versions/2026.11.22/index.js"}, true},
		{"node", []string{"node", "server.js"}, false},
		{"node-MainThread", []string{"/u/.local/bin/cursor-agent", "index.js"}, true}, // Linux
		{"MainThread", []string{"/u/.local/bin/cursor-agent", "--use-system-ca", "/u/.local/share/cursor-agent/versions/1/index.js"}, true}, // Linux, 2026.11.22
		{"MainThread", []string{"/usr/bin/node", "server.js"}, false},
		{"Cursor", []string{"/Applications/Cursor.app/Contents/MacOS/Cursor"}, false},
		{"zsh", []string{"zsh", "-c", "cursor-agent"}, false},
	} {
		if got := isCursorProc(c.name, argv(c.argv...)); got != c.want {
			t.Errorf("%s %v: got %v", c.name, c.argv, got)
		}
	}
}

func TestCursorDiscoverByCwdIgnoresTheWorkerServer(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "chats", "ws", "c1")
	newCursorStore(t, filepath.Join(dir, "store.db"), "").add(cursorUser("hi", ""))
	writeFile(t, filepath.Join(dir, "meta.json"), `{"cwd":"/w"}`, time.Time{})
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{
		{PID: 1}, {PID: 40, PPID: 1, Name: "zsh"},
		{PID: 50, PPID: 40, Name: "node"}, // the chat (macOS: no open-file listing)
		{PID: 80, PPID: 1, Name: "node"},  // worker-server, same cwd
	}}, argv: map[int][]string{
		50: {"/u/.local/bin/cursor-agent", "--use-system-ca", "/u/.local/share/cursor-agent/versions/1/index.js", "-p"},
		80: {"/u/.local/share/cursor-agent/versions/1/node", "/u/.local/share/cursor-agent/versions/1/index.js", "worker-server"},
	}}
	src := &CursorSource{Dirs: func() []CursorDir { return []CursorDir{{Dir: home}} }, Procs: procs, ProcTTL: -1,
		Cwd: func(int) string { return "/w" }}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || !got[0].Alive || got[0].PID != 50 {
		t.Fatalf("live by cwd: %+v", got)
	}
}

// cursorChatAt writes a chat whose meta.json records cwd and createdAtMs, with a store
// last written at mod.
func cursorChatAt(t *testing.T, home, id, cwd string, created, mod time.Time) string {
	t.Helper()
	dir := filepath.Join(home, "chats", "ws", id)
	newCursorStore(t, filepath.Join(dir, "store.db"), "").add(cursorUser("hi "+id, ""))
	b, _ := json.Marshal(map[string]any{"cwd": cwd, "createdAtMs": created.UnixMilli()})
	writeFile(t, filepath.Join(dir, "meta.json"), string(b), time.Time{})
	for _, f := range []string{"store.db", "store.db-wal"} {
		_ = os.Chtimes(filepath.Join(dir, f), mod, mod)
	}
	return dir
}

// cursorAliveByID maps each session to its PID when alive, 0 when done, -1 otherwise.
func cursorAliveByID(got []Session) map[string]int {
	out := map[string]int{}
	for _, s := range got {
		switch {
		case s.Alive:
			out[s.ID] = s.PID
		case s.Status == protocol.ChatStatusDone:
			out[s.ID] = 0
		default:
			out[s.ID] = -1
		}
	}
	return out
}

// A cursor-agent that hides its open files and cwd (Linux: non-dumpable) is matched to
// the chat created since it started, and the chat goes done as soon as it exits, though
// the process list is cached (SYR-GWCQM).
func TestCursorDiscoverMatchesAHiddenProcessByStartTime(t *testing.T) {
	home := t.TempDir()
	t0 := time.Now().Add(-time.Minute)
	cursorChatAt(t, home, "old", "/w", t0.Add(-time.Hour), t0.Add(-time.Hour))
	cursorChatAt(t, home, "c1", "/w", t0.Add(10*time.Second), time.Now())
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{
		{PID: 1}, {PID: 40, PPID: 1, Name: "zsh"},
		{PID: 50, PPID: 40, Name: "MainThread", Start: t0},
		{PID: 51, PPID: 50, Name: "MainThread", Start: t0.Add(time.Second)}, // its worker-server
	}}, argv: map[int][]string{
		50: {"/u/.local/bin/cursor-agent", "--use-system-ca", "/u/.local/share/cursor-agent/versions/1/index.js"},
		51: {"/u/.local/share/cursor-agent/versions/1/node", "/u/.local/share/cursor-agent/versions/1/index.js", "worker-server"},
	}}
	exited := map[int]bool{}
	src := &CursorSource{Dirs: func() []CursorDir { return []CursorDir{{Dir: home}} }, Procs: procs,
		OpenFiles: func(int) []string { return nil }, // fd: permission denied
		Cwd: func(pid int) string {
			if pid == 40 {
				return "/w"
			}
			return "" // cwd: permission denied
		},
		Gone: func(pid int) bool { return exited[pid] }}
	since := time.Now().Add(-10 * time.Minute)
	got, _ := src.Discover(context.Background(), since)
	if a := cursorAliveByID(got); len(a) != 1 || a["c1"] != 50 {
		t.Fatalf("live: %v %+v", a, got)
	}
	// It exits: the next discovery sees it, within the cached list's TTL.
	exited[50], exited[51] = true, true
	procs.procs = procs.procs[:2]
	got, _ = src.Discover(context.Background(), since)
	if a := cursorAliveByID(got); len(a) != 1 || a["c1"] != 0 {
		t.Fatalf("after exit: %v", a)
	}
}

func TestCursorDiscoverMatchesHiddenProcessesToTheirOwnChats(t *testing.T) {
	home := t.TempDir()
	t0 := time.Now().Add(-10 * time.Minute)
	cursorChatAt(t, home, "a", "/a", t0.Add(5*time.Second), time.Now())
	cursorChatAt(t, home, "old", "/c", t0.Add(-48*time.Hour), t0.Add(-48*time.Hour))
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{
		{PID: 1}, {PID: 40, PPID: 1, Name: "zsh"}, {PID: 41, PPID: 1, Name: "zsh"}, {PID: 42, PPID: 1, Name: "zsh"},
		{PID: 50, PPID: 40, Name: "MainThread", Start: t0},
	}}, argv: map[int][]string{
		50: {"/u/.local/bin/cursor-agent", "index.js"},
		60: {"/u/.local/bin/cursor-agent", "index.js"},
		70: {"/u/.local/bin/cursor-agent", "index.js", "--resume", "old"},
	}}
	cwds := map[int]string{40: "/a", 41: "/a", 42: "/c"}
	src := &CursorSource{Dirs: func() []CursorDir { return []CursorDir{{Dir: home}} }, Procs: procs, ProcTTL: -1,
		OpenFiles: func(int) []string { return nil }, Cwd: func(pid int) string { return cwds[pid] },
		Gone: func(int) bool { return false }}
	since := time.Now().Add(-time.Hour)
	discover := func() map[string]int {
		got, _ := src.Discover(context.Background(), since)
		return cursorAliveByID(got)
	}
	if a := discover(); a["a"] != 50 {
		t.Fatalf("a: %v", a)
	}
	// A second cursor-agent starts in the same dir and hasn't made its chat yet (the
	// trust prompt): it doesn't take a, though a was written since it started.
	procs.procs = append(procs.procs, shells.Proc{PID: 60, PPID: 41, Name: "MainThread", Start: time.Now().Add(-time.Minute)})
	if a := discover(); a["a"] != 50 {
		t.Fatalf("a while b starts: %v", a)
	}
	cursorChatAt(t, home, "b", "/a", time.Now().Add(-50*time.Second), time.Now())
	if a := discover(); a["a"] != 50 || a["b"] != 60 {
		t.Fatalf("a and b: %v", a)
	}
	// One resumes an old chat by id.
	procs.procs = append(procs.procs, shells.Proc{PID: 70, PPID: 42, Name: "MainThread", Start: time.Now().Add(-time.Second)})
	if a := discover(); a["a"] != 50 || a["b"] != 60 || a["old"] != 70 {
		t.Fatalf("resumed: %v", a)
	}
	// b's process starts a new chat: b is left, done; the new one is alive.
	cursorChatAt(t, home, "b2", "/a", time.Now(), time.Now())
	if a := discover(); a["a"] != 50 || a["b"] != 0 || a["b2"] != 60 || a["old"] != 70 {
		t.Fatalf("new chat: %v", a)
	}
}
