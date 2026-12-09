package observe

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// testdata/opencode/tool-turn.json and testdata/interrupt/opencode.json are rows of a real
// opencode 1.19.6 database (session, message and part; paths replaced, long text cut):
// a turn running one shell command, and a session interrupted three times.

// opencodeFixture is a recorded session: its session row, messages and parts.
type opencodeFixture struct {
	Session struct {
		ID          string         `json:"id"`
		Directory   string         `json:"directory"`
		Title       string         `json:"title"`
		Model       jsontext.Value `json:"model"`
		TimeCreated int64          `json:"time_created"`
		TimeUpdated int64          `json:"time_updated"`
	} `json:"session"`
	Messages []struct {
		ID          string         `json:"id"`
		TimeCreated int64          `json:"time_created"`
		TimeUpdated int64          `json:"time_updated"`
		Data        jsontext.Value `json:"data"`
	} `json:"messages"`
	Parts []struct {
		ID          string         `json:"id"`
		MessageID   string         `json:"message_id"`
		TimeCreated int64          `json:"time_created"`
		TimeUpdated int64          `json:"time_updated"`
		Data        jsontext.Value `json:"data"`
	} `json:"parts"`
}

// opencodeDDL is the part of opencode 1.19.6's schema the source reads.
const opencodeDDL = "CREATE TABLE `session` (`id` text PRIMARY KEY, `project_id` text NOT NULL, `parent_id` text, `slug` text NOT NULL, `directory` text NOT NULL, `title` text NOT NULL, `version` text NOT NULL, `model` text, `time_created` integer NOT NULL, `time_updated` integer NOT NULL, `time_archived` integer);" +
	"CREATE TABLE `message` (`id` text PRIMARY KEY, `session_id` text NOT NULL, `time_created` integer NOT NULL, `time_updated` integer NOT NULL, `data` text NOT NULL);" +
	"CREATE TABLE `part` (`id` text PRIMARY KEY, `message_id` text NOT NULL, `session_id` text NOT NULL, `time_created` integer NOT NULL, `time_updated` integer NOT NULL, `data` text NOT NULL);"

// writeOpencodeDB writes the recorded rows as an opencode data folder's database.
func writeOpencodeDB(t *testing.T, dir string, raw []byte) opencodeFixture {
	t.Helper()
	var fix opencodeFixture
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(opencodeDDL)
	s := fix.Session
	exec("INSERT INTO session(id, project_id, slug, directory, title, version, model, time_created, time_updated) VALUES (?, 'global', 'x', ?, ?, '1.19.6', ?, ?, ?)",
		s.ID, s.Directory, s.Title, string(s.Model), s.TimeCreated, s.TimeUpdated)
	for _, m := range fix.Messages {
		exec("INSERT INTO message VALUES (?, ?, ?, ?, ?)", m.ID, s.ID, m.TimeCreated, m.TimeUpdated, string(m.Data))
	}
	for _, p := range fix.Parts {
		exec("INSERT INTO part VALUES (?, ?, ?, ?, ?, ?)", p.ID, p.MessageID, s.ID, p.TimeCreated, p.TimeUpdated, string(p.Data))
	}
	return fix
}

// opencodeNow is a recorded session moved to cwd and to now: its last write a second ago.
func opencodeNow(t *testing.T, raw []byte, cwd string) []byte {
	t.Helper()
	var fix opencodeFixture
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(raw), `"/work/proj"`, strconvQuote(cwd))), &fix); err != nil {
		t.Fatal(err)
	}
	shift := time.Now().Add(-time.Second).UnixMilli() - fix.Session.TimeUpdated
	fix.Session.TimeCreated += shift
	fix.Session.TimeUpdated += shift
	for i := range fix.Messages {
		fix.Messages[i].TimeCreated += shift
		fix.Messages[i].TimeUpdated += shift
	}
	for i := range fix.Parts {
		fix.Parts[i].TimeCreated += shift
		fix.Parts[i].TimeUpdated += shift
	}
	out, err := json.Marshal(fix)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// strconvQuote is s as a JSON string.
func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// opencodeLive is an OpencodeSource over dir with one interactive opencode running in cwd.
func opencodeLive(dir, cwd string) *OpencodeSource {
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 9, PPID: 1, Name: "opencode"}}}}
	return &OpencodeSource{Dirs: func() []OpencodeDir { return []OpencodeDir{{Dir: dir}} }, Procs: procs,
		Cwd: func(int) string { return cwd }, ProcTTL: -1}
}

// readOpencodeAll discovers the one session and reads it to its end.
func readOpencodeAll(t *testing.T, src *OpencodeSource) (Session, []protocol.AgentChatEvent) {
	t.Helper()
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("discover: %+v %v", got, err)
	}
	var evs []protocol.AgentChatEvent
	for offset := int64(0); ; {
		more, next, err := src.Read(context.Background(), got[0], offset)
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, more...)
		if next == offset {
			break
		}
		offset = next
	}
	return got[0], evs
}

// readOpencodeRecording writes a recorded session as the database of a running opencode
// and reads it through OpencodeSource.
func readOpencodeRecording(t *testing.T, raw []byte) ([]protocol.AgentChatEvent, protocol.ChatStatus) {
	t.Helper()
	dir := t.TempDir()
	fix := writeOpencodeDB(t, dir, raw)
	s, evs := readOpencodeAll(t, opencodeLive(dir, fix.Session.Directory))
	if !s.Alive {
		t.Fatalf("the session opencode runs in its cwd is not alive: %+v", s)
	}
	return evs, s.Status
}

func TestOpencodeToolTurn(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "opencode", "tool-turn.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fix := writeOpencodeDB(t, dir, raw)
	s, evs := readOpencodeAll(t, opencodeLive(dir, fix.Session.Directory))
	if !s.Alive || s.PID != 9 || s.Cwd != "/work/proj" || s.Model != "claude-haiku-4-5" || s.Title != "Running echo hi command" {
		t.Fatalf("session: %+v", s)
	}
	got := grokSummary(evs)
	want := []string{
		"user_message:Use the bash tool to run",
		"status:working",
		"tool_call:running:execute:Run: echo hi",
		"tool_call:completed:execute:Run: echo hi",
		"usage",
		"message:done",
		"usage",
		"turn_end:end_turn",
		"status:idle",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, ev := range evs {
		if ev.Kind == protocol.EventToolCall && ev.ToolCall.Status == protocol.ToolCompleted && ev.ToolCall.Output != "hi\n" {
			t.Fatalf("output: %+v", ev.ToolCall)
		}
	}
}

// A turn read while it runs reports its call once, running, then once completed.
func TestOpencodeTurnInProgress(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "opencode", "tool-turn.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fix opencodeFixture
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatal(err)
	}
	// The command still running: the first assistant message incomplete, its call running.
	for i := range fix.Messages {
		_ = fix.Messages[i].Data.Compact()
	}
	for i := range fix.Parts {
		_ = fix.Parts[i].Data.Compact()
	}
	running := fix
	// Rows as they stood then: opencode bumps the session and its prompt again at the
	// turn's end.
	running.Session.TimeUpdated = fix.Messages[0].TimeCreated
	running.Messages = append(running.Messages[:0:0], fix.Messages[:2]...)
	running.Messages[0].TimeUpdated = running.Messages[0].TimeCreated
	running.Messages[1].Data = jsontext.Value(strings.Replace(string(fix.Messages[1].Data), `"completed":`, `"x":`, 1))
	running.Messages[1].TimeUpdated = running.Messages[1].TimeCreated
	running.Parts = nil
	for _, p := range fix.Parts {
		if p.MessageID == fix.Messages[0].ID || p.MessageID == fix.Messages[1].ID && !strings.Contains(string(p.Data), "step-finish") {
			if strings.Contains(string(p.Data), `"type":"tool"`) {
				p.Data = jsontext.Value(strings.Replace(string(p.Data), `"status":"completed"`, `"status":"running"`, 1))
			}
			p.TimeUpdated = p.TimeCreated
			running.Parts = append(running.Parts, p)
		}
	}
	runRaw, err := json.Marshal(running)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeOpencodeDB(t, dir, runRaw)
	src := opencodeLive(dir, "/work/proj")
	s, evs := readOpencodeAll(t, src)
	got := strings.Join(grokSummary(evs), "\n")
	if got != "user_message:Use the bash tool to run\nstatus:working\ntool_call:running:execute:Run: echo hi" {
		t.Fatalf("in progress:\n%s", got)
	}
	// Read again unchanged: nothing new.
	if more, _, err := src.Read(context.Background(), s, 1); err != nil || len(more) != 0 {
		t.Fatalf("unchanged read: %v %v", grokSummary(more), err)
	}
	// The whole turn written: the call completes once, the turn ends.
	if err := os.Remove(filepath.Join(dir, "opencode.db")); err != nil {
		t.Fatal(err)
	}
	writeOpencodeDB(t, dir, raw)
	got2, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got2) != 1 {
		t.Fatal(got2, err)
	}
	more, _, err := src.Read(context.Background(), got2[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	want := "tool_call:completed:execute:Run: echo hi\nusage\nmessage:done\nusage\nturn_end:end_turn\nstatus:idle"
	if g := strings.Join(grokSummary(more), "\n"); g != want {
		t.Fatalf("finished:\n%s\nwant:\n%s", g, want)
	}
}

// A session last written before its cwd's opencode started is history: a fresh opencode
// runs no session until its first prompt.
func TestOpencodeOldSessionIsNotHeld(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "opencode", "tool-turn.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeOpencodeDB(t, dir, raw)
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 9, PPID: 1, Name: "opencode", Start: time.Now()}}}}
	src := &OpencodeSource{Dirs: func() []OpencodeDir { return []OpencodeDir{{Dir: dir}} }, Procs: procs,
		Cwd: func(int) string { return "/work/proj" }, ProcTTL: -1}
	got, err := src.Discover(context.Background(), time.Now())
	if err != nil || len(got) != 0 {
		t.Fatalf("an old session with a newer opencode in its cwd: %+v %v", got, err)
	}
}

// Re-reading an unchanged session from offset 0 (as Transcript/ToolDetail do) returns
// its events every time; only a read continuing from next short-circuits.
func TestOpencodeReadFromZeroRepeatsOnUnchangedDB(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "opencode", "tool-turn.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeOpencodeDB(t, dir, raw)
	src := opencodeLive(dir, "/work/proj")
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("discover: %+v %v", got, err)
	}
	s := got[0]

	evs1, next1, err := src.Read(context.Background(), s, 0)
	if err != nil || next1 == 0 || len(evs1) == 0 {
		t.Fatalf("first read: %d events, next %d, %v", len(evs1), next1, err)
	}
	if evs, n, err := src.Read(context.Background(), s, next1); err != nil || len(evs) != 0 || n != next1 {
		t.Fatalf("poll at next: %d events, next %d, %v", len(evs), n, err)
	}
	evs2, next2, err := src.Read(context.Background(), s, 0)
	if err != nil || next2 != next1 || len(evs2) != len(evs1) {
		t.Fatalf("second read from 0: %d events (want %d), next %d, %v", len(evs2), len(evs1), next2, err)
	}
}
