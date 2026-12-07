package observe

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// agySummariesDDL is the part of agy 1.5.25's conversation_summaries table Syre reads,
// declared as agy declares it (not_fully_idle too: read by nothing, it must not matter).
const agySummariesDDL = "CREATE TABLE `conversation_summaries` (`conversation_id` text,`title` text NOT NULL DEFAULT \"\",`step_count` integer NOT NULL DEFAULT 0,`status` text NOT NULL DEFAULT \"\",`not_fully_idle` numeric NOT NULL DEFAULT false,PRIMARY KEY (`conversation_id`))"

// newAgySummaries creates dir's conversation_summaries.db with ddl and returns its path.
func newAgySummaries(t *testing.T, dir, ddl string) string {
	t.Helper()
	path := filepath.Join(dir, "conversation_summaries.db")
	execAgySummaries(t, path, ddl)
	return path
}

// execAgySummaries runs statements on a conversation_summaries.db, closing it after.
func execAgySummaries(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// Every status agy 1.5.25 knows (strings in its binary) maps to a live status; the rest
// tell nothing, and the steps decide.
func TestAgyRunStatusChatStatus(t *testing.T) {
	for in, want := range map[agyRunStatus]protocol.ChatStatus{
		agyRunIdle:                     protocol.ChatStatusIdle,
		agyRunRunning:                  protocol.ChatStatusWorking,
		agyRunCanceling:                protocol.ChatStatusWorking,
		agyRunBusy:                     protocol.ChatStatusWorking,
		agyRunUnspecified:              "",
		"":                             "", // rows an older agy wrote
		"CASCADE_RUN_STATUS_SOMETHING": "",
		"running":                      "",
	} {
		if got := in.chatStatus(); got != want {
			t.Errorf("%q.chatStatus() = %q, want %q", in, got, want)
		}
	}
}

// A NULL anywhere reads as empty instead of failing the whole read (and every title with
// it); not_fully_idle (background work still running while the run is idle) doesn't make
// an idle conversation working.
func TestAgySummariesReadNullsAndUnknowns(t *testing.T) {
	dir := t.TempDir()
	path := newAgySummaries(t, dir, `CREATE TABLE conversation_summaries (conversation_id text, title text, step_count integer, status text, not_fully_idle numeric, PRIMARY KEY (conversation_id))`)
	execAgySummaries(t, path, `INSERT INTO conversation_summaries VALUES
		(NULL, 'No id', 3, 'CASCADE_RUN_STATUS_IDLE', 0),
		('c-null-title', NULL, NULL, 'CASCADE_RUN_STATUS_RUNNING', NULL),
		('c-null-status', ' A title ', 2, NULL, 1),
		('c-unknown', '', 4, 'CASCADE_RUN_STATUS_SOMETHING', 0),
		('c-background', '', 5, 'CASCADE_RUN_STATUS_IDLE', 1),
		('c-empty', '', 0, '', 0)`)
	got, err := readAgySummaries(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]agySummary{
		"c-null-title":  {status: agyRunRunning},
		"c-null-status": {title: "A title", steps: 2},
		"c-unknown":     {status: "CASCADE_RUN_STATUS_SOMETHING", steps: 4},
		"c-background":  {status: agyRunIdle, steps: 5},
	}
	if len(got) != len(want) {
		t.Fatalf("summaries = %+v, want %+v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s = %+v, want %+v", id, got[id], w)
		}
	}
	if s := got["c-background"].status.chatStatus(); s != protocol.ChatStatusIdle {
		t.Errorf("idle with background work = %q, want idle", s)
	}
	if s := got["c-unknown"].status.chatStatus(); s != "" {
		t.Errorf("an unknown status = %q, want none", s)
	}
}

// A summary counts only when it covers every step the conversation's database holds:
// agy writes the row lazily, and one that lags says IDLE through a running turn.
func TestAgySummaryLiveStatus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sum   agySummary
		steps int64
		want  protocol.ChatStatus
	}{
		{"idle, written after the last step (a Ctrl-C)", agySummary{status: agyRunIdle, steps: 7}, 7, protocol.ChatStatusIdle},
		{"running, written after the last step", agySummary{status: agyRunRunning, steps: 7}, 7, protocol.ChatStatusWorking},
		{"idle, steps written since (a new turn)", agySummary{status: agyRunIdle, steps: 6}, 7, ""},
		{"running, steps written since", agySummary{status: agyRunRunning, steps: 6}, 7, ""},
		{"ahead of the steps read", agySummary{status: agyRunIdle, steps: 8}, 7, protocol.ChatStatusIdle},
		{"steps unknown", agySummary{status: agyRunIdle, steps: 7}, -1, ""},
		{"a new, empty conversation", agySummary{status: agyRunIdle}, 0, protocol.ChatStatusIdle},
		{"no status", agySummary{title: "T", steps: 7}, 7, ""},
		{"unknown status", agySummary{status: "CASCADE_RUN_STATUS_SOMETHING", steps: 7}, 7, ""},
	} {
		if got := tc.sum.liveStatus(tc.steps); got != tc.want {
			t.Errorf("%s: liveStatus = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A summary agy hasn't written since the turn began (IDLE at the previous turn's step
// count) doesn't make a running conversation idle; once agy writes it again, covering
// the steps, its status counts.
func TestAgyStaleSummaryLosesToTheSteps(t *testing.T) {
	dir := t.TempDir()
	fix := newAgyFixture(t, dir, "conv-stale-1", t.TempDir())
	fix.step(0, 14, agyDone, agyUserStep(1795800000, "First"), nil)
	fix.step(1, 15, agyDone, agyModelStep(1795800001, "Done."), nil)
	sumPath := newAgySummaries(t, dir, agySummariesDDL)
	execAgySummaries(t, sumPath, `INSERT INTO conversation_summaries(conversation_id, title, step_count, status) VALUES ('conv-stale-1', 'Stale', 2, 'CASCADE_RUN_STATUS_IDLE')`)

	src := &AgySource{
		Dirs:      func() []AgyDir { return []AgyDir{{Dir: dir}} },
		LockProbe: func(string) agyLock { return agyLockHeld },
	}
	var updates []Update
	reg := New(Config{Sources: []Source{src}, Grace: -1, Emit: func(u Update) { updates = append(updates, u) }})
	reg.Poll(context.Background())
	if len(updates) != 1 || updates[0].Session.Status != protocol.ChatStatusIdle {
		t.Fatalf("after the first turn: %+v", updates)
	}

	// A second turn runs; agy leaves the summary as it was.
	call := pb(1, "tc-1", 2, "read_file", 3, `{"Path":"a.go"}`)
	fix.step(2, 14, agyDone, agyUserStep(1795800010, "Second"), nil)
	fix.step(3, 132, agyDone, agyToolStep(1795800011, call, "ok"), nil)
	bumpMod(t, fix.path)
	reg.Poll(context.Background())
	last := updates[len(updates)-1]
	if len(updates) < 2 || last.Session.Status != "" || agyKinds(last.Events) == "" {
		t.Fatalf("a running turn behind a stale summary: %+v", updates[1:])
	}
	if !strings.Contains(agyKinds(last.Events), "status:working") {
		t.Fatalf("the steps' events = %s, want the turn working", agyKinds(last.Events))
	}

	// Ctrl-C: agy writes the summary, IDLE, covering every step; no step is written.
	n := len(updates)
	execAgySummaries(t, sumPath, `UPDATE conversation_summaries SET step_count = 4 WHERE conversation_id = 'conv-stale-1'`)
	bumpMod(t, sumPath)
	reg.Poll(context.Background())
	if len(updates) != n+1 || updates[n].Session.Status != protocol.ChatStatusIdle {
		t.Fatalf("after Ctrl-C: %+v", updates[n:])
	}
}

// bumpMod moves a file's mtime past the filesystem's timestamp granularity.
func bumpMod(t *testing.T, path string) {
	t.Helper()
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
}
