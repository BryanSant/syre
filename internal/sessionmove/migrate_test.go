package sessionmove

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// newTestService is a Service over a fresh SQLite store and nothing else: what the
// handoff note reads.
func newTestService(t *testing.T) (*Service, store.Store) {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return New(Deps{Store: st}), st
}

func TestHandoffNoteListsFilesAndUpdates(t *testing.T) {
	t.Parallel()
	svc, st := newTestService(t)
	ctx := context.Background()
	tk := store.Task{ID: ids.UUID(), SID: "tabc", Agent: "mock", Prompt: "fix the parser", Summary: "half way", Status: protocol.TaskStatusFailed,
		Workdir: "/x", Mode: "oneshot", Origin: "orchestrator", PermissionMode: protocol.PermissionFullAccess, OrphanPolicy: "fail", CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	for _, e := range []store.TaskEvent{{Kind: "milestone", Message: "Read the parser"}, {Kind: "output", Message: "noise"},
		{Kind: "file_edit", Message: "Edited parse.go"}} {
		e.TaskID = tk.ID
		_, _ = st.AppendEvent(ctx, e)
	}
	m := &migration{svc: svc, fromName: "a", toName: "b", reason: "the run on a failed with oom", category: protocol.ErrKindOOM, res: &MigrateResult{}}
	files := make([]MovedFile, 45)
	for i := range files {
		files[i] = MovedFile{Path: "f" + string(rune('a'+i%26)), Status: gitutil.FileModified}
	}
	head := strings.Repeat("ab", 20)
	note := m.handoffNote(ctx, tk, []*migrateRepo{{branch: "fix/p", state: snapshot.RepoState{Head: head, Commit: strings.Repeat("cd", 20),
		Skipped: []protocol.SnapshotSkip{{Path: "data.bin", Size: 1 << 30, Reason: protocol.SnapshotSkipFileTooLarge}}},
		committed: files, uncommitted: []MovedFile{{Path: "x.go", Status: gitutil.FileAdded}}}})
	for _, want := range []string{"task tabc, which moved from machine a to b", "Why it moved: the run on a failed with oom.",
		"Failure category of the last run: oom.", "fix the parser", "branch fix/p at abababababab, with the uncommitted",
		"and 5 more", "uncommitted: x.go (added)", "too large to move, left behind on the old machine: data.bin",
		"- milestone: Read the parser", "- file edit: Edited parse.go", "Its last summary: half way"} {
		if !strings.Contains(note, want) {
			t.Fatalf("note lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "noise") {
		t.Fatalf("note has output noise:\n%s", note)
	}
}

// The migration handoff note describes where the session ended, not where it began.
func TestMigrationNoteUsesTheNewestEvents(t *testing.T) {
	t.Parallel()
	svc, st := newTestService(t)
	ctx := context.Background()
	task := store.Task{ID: "t-mig", SID: "tmig001", Agent: "claude", Status: protocol.TaskStatusRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for i := range 1100 {
		if _, err := st.AppendEvent(ctx, store.TaskEvent{TaskID: task.ID, Kind: "milestone", Message: "m" + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	m := &migration{svc: svc}
	lines := m.lastUpdates(ctx, task)
	if len(lines) == 0 || lines[len(lines)-1] != "milestone: m1099" {
		t.Fatalf("note ends %q, want milestone: m1099", lines)
	}
}

// TestMigrateWhyUsesTheFailedAttemptBeforeTheTaskCatchesUp: the attempt records an oom
// as the run ends; the task's own status trails it. A move in that window still tells
// the agent on the new machine why the run failed.
func TestMigrateWhyUsesTheFailedAttemptBeforeTheTaskCatchesUp(t *testing.T) {
	t.Parallel()
	m := &migration{fromName: "small", prev: store.Attempt{Status: store.AttemptFailed, FailureCategory: protocol.ErrKindOOM}}
	reason, category := m.why(store.Task{Status: protocol.TaskStatusRunning})
	if category != protocol.ErrKindOOM || reason != "the run on small failed with oom" {
		t.Fatalf("reason %q, category %q", reason, category)
	}
	// A run that did not fail says nothing about failure.
	m.prev = store.Attempt{} // still open
	if _, category := m.why(store.Task{Status: protocol.TaskStatusRunning}); category != "" {
		t.Fatalf("category %q for a running attempt", category)
	}
}
