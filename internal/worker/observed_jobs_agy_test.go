package worker

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
)

// agyFixtureStep is one step of observe/testdata/agy-jobs.json, its payload encoded.
type agyFixtureStep struct {
	idx, typ, status int
	payload          []byte
}

// agyFixtureSteps reads observe/testdata/agy-jobs.json (protobuf as JSON: keys are field
// numbers, arrays repeat a field) for conversation conv with brain as the brain dir.
func agyFixtureSteps(t *testing.T, conv, brain string) []agyFixtureStep {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("observe", "testdata", "agy-jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	uri := filepath.ToSlash(brain)
	if runtime.GOOS == "windows" {
		uri = "/" + uri
	}
	r := strings.NewReplacer("$CONV", conv, "$CHILD", "c41d0000-0000-4000-8000-000000000002", "$BRAIN", uri)
	var fx struct {
		Steps []struct {
			Idx     int            `json:"idx"`
			Type    int            `json:"type"`
			Status  int            `json:"status"`
			Payload map[string]any `json:"payload"`
		} `json:"steps"`
	}
	if err := json.Unmarshal([]byte(r.Replace(string(b))), &fx); err != nil {
		t.Fatal(err)
	}
	var out []agyFixtureStep
	for _, s := range fx.Steps {
		out = append(out, agyFixtureStep{s.Idx, s.Type, s.Status, encodePBJSON(s.Payload)})
	}
	return out
}

func encodePBJSON(v map[string]any) []byte {
	var out []byte
	varint := func(x uint64) {
		for x >= 0x80 {
			out = append(out, byte(x)|0x80)
			x >>= 7
		}
		out = append(out, byte(x))
	}
	bytes := func(n uint64, b []byte) {
		varint(n<<3 | 2)
		varint(uint64(len(b)))
		out = append(out, b...)
	}
	var field func(n uint64, x any)
	field = func(n uint64, x any) {
		switch x := x.(type) {
		case float64:
			varint(n << 3)
			varint(uint64(x))
		case string:
			bytes(n, []byte(x))
		case map[string]any:
			bytes(n, encodePBJSON(x))
		case []any:
			for _, e := range x {
				field(n, e)
			}
		}
	}
	var keys []int
	for k := range v {
		n, _ := strconv.Atoi(k)
		keys = append(keys, n)
	}
	slices.Sort(keys)
	for _, n := range keys {
		field(uint64(n), v[strconv.Itoa(n)])
	}
	return out
}

// An agy conversation's async commands and sub-agent become the session's jobs, and a
// shell's detail is its task log (SYR-1157K).
func TestObservedAgyJobs(t *testing.T) {
	dir := t.TempDir()
	const conv = "5e55a1d0-0000-4000-8000-000000000001"
	brain := filepath.Join(dir, "brain")
	logPath := filepath.Join(brain, conv, ".system_generated", "tasks", "task-2.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("ok\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "conversations", conv+".db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("CREATE TABLE steps (idx integer PRIMARY KEY, step_type integer, status integer, step_payload blob, error_details blob)"); err != nil {
		t.Fatal(err)
	}
	steps := agyFixtureSteps(t, conv, brain)

	jf := newJobsFixture(t)
	jf.now = time.Unix(1795914145, 0) // the fixture's first command (no process runs it here)
	jf.s = observe.Session{Agent: "agy", ID: conv, Path: path, Status: protocol.ChatStatusWorking}
	jf.o.st = map[string]*observedState{jf.s.Key(): {conv: conv, p: protocol.ExternalSessionPayload{ExternalID: conv}, live: true}}
	src := &observe.AgySource{}
	var offset int64
	// readTo adds the fixture's steps up to idx and reads them as syred would.
	readTo := func(idx int) []protocol.ActivityNode {
		t.Helper()
		for _, s := range steps {
			if s.idx <= idx {
				if _, err := db.Exec("INSERT OR REPLACE INTO steps VALUES (?, ?, ?, ?, NULL)", s.idx, s.typ, s.status, s.payload); err != nil {
					t.Fatal(err)
				}
			}
		}
		jf.s.ModTime, jf.s.Size = jf.s.ModTime.Add(time.Second), int64(idx) // a change
		evs, next, err := src.Read(context.Background(), jf.s, offset)
		if err != nil {
			t.Fatal(err)
		}
		offset = next
		jf.o.mu.Lock()
		jf.o.applyJobEvents(jf.s, evs)
		jf.o.mu.Unlock()
		jf.now = jf.now.Add(time.Second)
		return jf.tick()
	}

	if got := jobLines(readTo(2)); got != "call_1 shell running" {
		t.Fatalf("async command: %q", got)
	}
	d := jf.o.NodeDetail(context.Background(), protocol.NodeDetailRequest{ExternalID: conv, NodeID: "call_1"})
	if !d.Available || d.Output != "ok\r\n" {
		t.Fatalf("shell detail: %+v", d)
	}
	if got := jobLines(readTo(4)); got != "call_1 shell done exit" {
		t.Fatalf("after its notification: %q", got)
	}
	if got := jobLines(readTo(9)); got != "call_1 shell done exit\ncall_7 shell running\ncall_8 shell running" {
		t.Fatalf("two more: %q", got)
	}
	if got := jobLines(readTo(11)); got != "call_1 shell done exit\ncall_7 shell killed\ncall_8 shell running" {
		t.Fatalf("after manage_task kill: %q", got)
	}
	got := readTo(16)
	if jobLines(got) != "call_1 shell done exit\ncall_7 shell killed\ncall_8 shell failed exit\ncall_15 subagent running" {
		t.Fatalf("after the build failed and a sub-agent started: %q", jobLines(got))
	}
	if j := got[3]; j.AgentType != "research" || j.Title != "Code Reviewer" || j.AgentTaskID != "c41d0000-0000-4000-8000-000000000002" {
		t.Fatalf("sub-agent: %+v", j)
	}
	if got := jobLines(readTo(18)); !strings.HasSuffix(got, "\ncall_15 subagent done") {
		t.Fatalf("after the sub-agent reported back: %q", got)
	}
}

// An idle agy session's transcript must stay populated across repeated Transcript()
// fetches (and after an observer catch-up read from 0), and an open watch must see
// subsequent writes that live only in SQLite's -wal file.
func TestObservedTranscriptAgyRereadAndWALWatch(t *testing.T) {
	dir := t.TempDir()
	const conv = "5e55a1d0-0000-4000-8000-000000000099"
	path := filepath.Join(dir, "conversations", conv+".db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`
		PRAGMA journal_mode=WAL;
		CREATE TABLE steps (idx integer PRIMARY KEY, step_type integer, status integer, step_payload blob, error_details blob);
		CREATE TABLE gen_metadata (idx integer PRIMARY KEY, data blob);
	`); err != nil {
		t.Fatal(err)
	}
	userPayload := func(ts float64, text string) []byte {
		return encodePBJSON(map[string]any{
			"5":  map[string]any{"1": map[string]any{"1": ts}},
			"19": map[string]any{"2": text},
		})
	}
	modelPayload := func(ts float64, text string) []byte {
		return encodePBJSON(map[string]any{
			"5":  map[string]any{"1": map[string]any{"1": ts}},
			"20": map[string]any{"1": text},
		})
	}
	insert := func(idx, typ int, payload []byte) {
		t.Helper()
		if _, err := db.Exec("INSERT INTO steps VALUES (?, ?, 3, ?, NULL)", idx, typ, payload); err != nil {
			t.Fatal(err)
		}
	}
	insert(0, 14, userPayload(1795914200, "Why is login broken?"))
	insert(1, 15, modelPayload(1795914205, "Because refresh_token was deleted."))
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}

	src := &observe.AgySource{Dirs: func() []observe.AgyDir { return []observe.AgyDir{{Dir: dir}} }}
	found, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(found) != 1 {
		t.Fatalf("discover: %+v %v", found, err)
	}
	// Simulate the observer registry's initial catch-up read from 0.
	if evs, next, err := src.Read(context.Background(), found[0], 0); err != nil || next != 2 || len(evs) == 0 {
		t.Fatalf("initial observer read: %d events, next %d, %v", len(evs), next, err)
	}

	now := time.Unix(1795914210, 0)
	o := &observedSessions{
		sources: []observe.Source{src},
		now:     func() time.Time { return now },
	}
	o.remember(found[0])

	// First and second Transcript() calls on the unchanged DB must both return the full transcript.
	res1 := o.Transcript(context.Background(), protocol.ObservedTranscriptRequest{ExternalID: conv, Watch: true})
	if !res1.Available || len(res1.Events) == 0 {
		t.Fatalf("first transcript: %+v", res1)
	}
	res2 := o.Transcript(context.Background(), protocol.ObservedTranscriptRequest{ExternalID: conv, Watch: true})
	if !res2.Available || len(res2.Events) != len(res1.Events) {
		t.Fatalf("second transcript: %d events (want %d), %+v", len(res2.Events), len(res1.Events), res2)
	}

	// A new turn written only to the WAL (no checkpoint) must be seen by pollWatches.
	insert(2, 14, userPayload(1795914300, "Fix it in a worktree"))
	insert(3, 15, modelPayload(1795914305, "Done."))
	var pushed []protocol.ObservedEvents
	o.pollWatches(context.Background(), func(e protocol.ObservedEvents) { pushed = append(pushed, e) })
	if len(pushed) != 1 || len(pushed[0].Events) == 0 {
		t.Fatalf("pollWatches after WAL write: %+v", pushed)
	}
}
