package observe

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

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
		"c-null-status": {title: "A title"},
		"c-unknown":     {status: "CASCADE_RUN_STATUS_SOMETHING"},
		"c-background":  {status: agyRunIdle},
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
