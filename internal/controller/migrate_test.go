package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// migrateRig is a transfer rig with a mock task running on A in a checkout of A's
// repo, on branch feature/move, with one commit of its own and uncommitted work.
type migrateRig struct {
	*transferRig
	rootB  string // B's checkout root
	task   store.Task
	wtA    string // the task's checkout on A
	headA  string
	remote string // the shared bare remote ("" none)
}

func newMigrateRig(t *testing.T, sharedRemote, onIssue bool) *migrateRig {
	t.Helper()
	rootB, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &migrateRig{transferRig: newTransferRig(t, []string{rootB}), rootB: rootB}
	if sharedRemote {
		r.remote = filepath.Join(t.TempDir(), "shared.git")
		gitT(t, filepath.Dir(r.remote), "init", "-q", "--bare", r.remote)
		gitT(t, r.repoA, "remote", "add", "origin", r.remote)
		gitT(t, r.repoA, "push", "-q", "origin", "main")
	}
	// The main checkout's own WIP is not the task's: commit it away.
	gitT(t, r.repoA, "stash", "-u", "-q")

	ctx := withAuditActor(context.Background(), "tester", auditSourceREST)
	issueID := ""
	if onIssue {
		tk, err := r.th.st.CreateIssue(ctx, store.Issue{Title: "Move me", ProjectID: store.DefaultProjectID, Status: store.IssueStatusReady})
		if err != nil {
			t.Fatal(err)
		}
		issueID = tk.ID
	}
	useWT := true
	res, err := r.th.svc.DispatchTask(ctx, DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: r.a}, Agent: "mock", RepoPath: r.repoA, Branch: "feature/move",
		UseWorktree: &useWT, Prompt: "WAIT_INPUT", Mode: protocol.TaskModeInteractive, Origin: protocol.TaskOriginDirect,
		Title: "move me", IssueID: issueID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if issueID != "" { // as DispatchSession does for a direct session on an issue
		if _, err := r.th.h.startDirectIssue(ctx, res.TaskID, issueID); err != nil {
			t.Fatal(err)
		}
	}
	waitForState(t, 20*time.Second, "the task running in its checkout on A", func() bool {
		tk, err := r.th.st.GetTask(context.Background(), res.TaskID)
		r.task = tk
		return err == nil && (tk.Status == protocol.TaskStatusRunning || tk.Status == protocol.TaskStatusWaitingInput) && strings.Contains(tk.EffectiveDir, filepath.Join(gitutil.MetaDir, gitutil.CheckoutsDir))
	}, func() string { return r.task.Status + ": " + r.task.Summary })
	r.wtA = r.task.EffectiveDir
	// The agent's work: a commit, an edit, a deleted file and an untracked file.
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(r.wtA, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("feature.go", "package feature\n")
	write("gone.txt", "to be deleted\n")
	gitT(t, r.wtA, "add", ".")
	gitT(t, r.wtA, "commit", "-q", "-m", "feature work")
	write("feature.go", "package feature\n\n// wip\n")
	write("notes.txt", "untracked notes\n")
	if err := os.Remove(filepath.Join(r.wtA, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(r.wtA, "build"), 0o755)
	write("build/out.bin", "ignored")
	r.headA = gitT(t, r.wtA, "rev-parse", "HEAD")
	return r
}

func (r *migrateRig) migrate(t *testing.T, req MigrateRequest) (MigrateResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(withAuditActor(context.Background(), "tester", auditSourceREST), 2*time.Minute)
	defer cancel()
	if req.To == "" {
		req.To = r.b
	}
	if req.DirectTarget == "" {
		req.DirectTarget = "receiver.test"
	}
	return r.th.svc.MigrateTask(ctx, r.task.ID, req)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// checkMovedWork checks B's checkout: the branch at A's head, the edit and the
// untracked file restored, the deleted file gone, ignored output left behind.
func (r *migrateRig) checkMovedWork(t *testing.T, res MigrateResult) {
	t.Helper()
	wt := res.Worktree
	if l, ok := gitutil.SplitCheckoutPath(wt); !ok || l.Root != r.rootB || l.Kind != gitutil.CheckoutsDir || !gitutil.IsManagedCheckout(context.Background(), wt) {
		t.Fatalf("checkout on B at %q, not a checkout under %s", wt, r.rootB)
	}
	if got := gitT(t, wt, "rev-parse", "HEAD"); got != r.headA {
		t.Fatalf("B's worktree at %s, A's at %s", got, r.headA)
	}
	if got := gitT(t, wt, "symbolic-ref", "--short", "HEAD"); got != "feature/move" {
		t.Fatalf("B's worktree on %q", got)
	}
	if got := readFile(t, filepath.Join(wt, "feature.go")); !strings.Contains(got, "// wip") {
		t.Fatalf("feature.go on B: %q", got)
	}
	if got := readFile(t, filepath.Join(wt, "notes.txt")); got != "untracked notes\n" {
		t.Fatalf("notes.txt on B: %q", got)
	}
	if _, err := os.Stat(filepath.Join(wt, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("gone.txt is back on B: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "build", "out.bin")); !os.IsNotExist(err) {
		t.Fatalf("ignored build output moved: %v", err)
	}
	status := gitT(t, wt, "status", "--porcelain")
	for _, want := range []string{"M feature.go", " D gone.txt", "?? notes.txt"} {
		if !strings.Contains(status, want) {
			t.Fatalf("git status on B lacks %q:\n%s", want, status)
		}
	}
	// A's worktree is as it was.
	if got := readFile(t, filepath.Join(r.wtA, "notes.txt")); got != "untracked notes\n" {
		t.Fatalf("A's worktree changed: %q", got)
	}
}

// checkNewTask checks the task carrying on on B and the attempt linked to A's.
func (r *migrateRig) checkNewTask(t *testing.T, res MigrateResult) store.Task {
	t.Helper()
	ctx := context.Background()
	var nt store.Task
	waitForState(t, 20*time.Second, "the new task live on B", func() bool {
		var err error
		nt, err = r.th.st.GetTask(ctx, res.NewTaskID)
		return err == nil && (nt.Status == protocol.TaskStatusRunning || nt.Status == protocol.TaskStatusWaitingInput)
	}, func() string { return nt.Status + ": " + nt.Summary })
	if nt.WorkerID != r.b || nt.EffectiveDir != res.Worktree || nt.Branch != "feature/move" || nt.Agent != "mock" {
		t.Fatalf("new task %+v", nt)
	}
	for _, want := range []string{"moved from machine sender to receiver", "Why it moved: the disk is full",
		"WAIT_INPUT", "branch feature/move", "committed: ", "feature.go (A)", "gone.txt", "notes.txt (untracked)",
		"uncommitted: ", "milestone: Analyzing workspace"} {
		if !strings.Contains(nt.Prompt, want) {
			t.Fatalf("handoff note lacks %q:\n%s", want, nt.Prompt)
		}
	}
	old, _ := r.th.st.GetTask(ctx, r.task.ID)
	if old.Status != protocol.TaskStatusCanceled {
		t.Fatalf("old task %s", old.Status)
	}
	prev, _ := r.th.st.ListAttempts(ctx, "", r.task.ID)
	if len(prev) != 1 || prev[0].Status != store.AttemptCanceled {
		t.Fatalf("old task's attempts %+v", prev)
	}
	rows, _ := r.th.st.ListAttempts(ctx, "", nt.ID)
	if len(rows) != 1 || rows[0].Attempt != 2 || rows[0].Cause != store.AttemptCauseMigration ||
		rows[0].PrevAttemptID != prev[0].ID || rows[0].WorkerID != r.b || rows[0].Status != "" ||
		!strings.Contains(rows[0].Detail, "Migrated from sender") {
		t.Fatalf("new task's attempts %+v (prev %s)", rows, prev[0].ID)
	}
	if res.Attempt != 2 || res.AttemptID != rows[0].ID || res.PrevAttemptID != prev[0].ID || !strings.Contains(res.ResumeNote, "new session") {
		t.Fatalf("result attempt %d %s prev %s resume note %q", res.Attempt, res.AttemptID, res.PrevAttemptID, res.ResumeNote)
	}
	return nt
}

// waitForState is waitFor with what the task looked like when it timed out.
func waitForState(t *testing.T, timeout time.Duration, what string, cond func() bool, state func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s (%s)", what, state())
}

func eventsOf(t *testing.T, st store.Store, taskID, kind string) []string {
	t.Helper()
	evs, _ := st.ListEvents(context.Background(), taskID, 0, 1000)
	var out []string
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e.Message)
		}
	}
	return out
}

func migrateAudits(t *testing.T, st store.Store, action string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range transferAudits(t, st, action) {
		var meta map[string]any
		if json.Unmarshal([]byte(ev.MetaJSON), &meta) == nil {
			out = append(out, meta)
		}
	}
	return out
}

// Without a shared remote: B has no checkout, so it gets a new repository; the bundle
// and the tarball go directly over ssh, and the task carries on on B.
func TestMigrateTaskWithoutASharedRemote(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, false, false)
	res, err := r.migrate(t, MigrateRequest{Reason: "the disk is full"})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if !res.OK || !res.CheckoutCreated || res.CheckoutCloned {
		t.Fatalf("result %+v", res)
	}
	if len(res.Moves) != 2 || res.Moves[0].Kind != protocol.TransferKindBundle || res.Moves[0].Path != protocol.TransferPathDirect ||
		res.Moves[1].Kind != protocol.TransferKindWorktree || res.Moves[1].Path != protocol.TransferPathDirect {
		t.Fatalf("moves %+v", res.Moves)
	}
	r.checkMovedWork(t, res)
	nt := r.checkNewTask(t, res)
	// Staged data on B is gone once applied.
	if m, _ := filepath.Glob(filepath.Join(r.stateB, "transfer-staging", "*")); len(m) != 0 {
		t.Fatalf("staging left on B: %v", m)
	}
	// The timeline, the task events and the audit log.
	if ev := eventsOf(t, r.th.st, r.task.ID, "migration"); len(ev) != 1 || !strings.Contains(ev[0], "Migrated to receiver as task "+nt.SID) {
		t.Fatalf("old task's migration events %v", ev)
	}
	if ev := eventsOf(t, r.th.st, nt.ID, "migration"); len(ev) != 1 || !strings.Contains(ev[0], "Migrated from sender") {
		t.Fatalf("new task's migration events %v", ev)
	}
	fe, _ := r.th.st.ListFleetEvents(context.Background(), store.FleetEventFilter{TaskID: nt.ID, Kind: store.EventKindAction, Limit: 10})
	if len(fe) != 1 || fe[0].Action != "migrate" || !strings.Contains(fe[0].Summary, "migrated task "+r.task.SID) {
		t.Fatalf("fleet events %+v", fe)
	}
	audits := migrateAudits(t, r.th.st, AuditTaskMigrate)
	if len(audits) != 1 || audits[0]["new_task_id"] != nt.ID || audits[0]["reason"] != "the disk is full" {
		t.Fatalf("audits %v", audits)
	}

	// The new task's end closes its attempt.
	if _, err := r.th.svc.CancelTask(context.Background(), nt.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "the migrated attempt closed", func() bool {
		rows, _ := r.th.st.ListAttempts(context.Background(), "", nt.ID)
		return len(rows) == 1 && rows[0].Status == store.AttemptCanceled && rows[0].Cause == store.AttemptCauseMigration
	})
}

// With a shared remote: B clones it (no checkout yet), and the commits go through the
// remote, which the request opts in to (a move never uses one by default); only the
// uncommitted files take the transfer channel, on its default paths.
func TestMigrateTaskOverASharedRemote(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, true, false)
	res, err := r.migrate(t, MigrateRequest{Reason: "the disk is full", Paths: []string{protocol.TransferPathRemote}})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if !res.CheckoutCloned || res.CheckoutCreated {
		t.Fatalf("checkout %+v", res)
	}
	if len(res.Moves) != 2 || res.Moves[0].Path != protocol.TransferPathRemote || res.Moves[1].Path != protocol.TransferPathDirect {
		t.Fatalf("moves %+v", res.Moves)
	}
	r.checkMovedWork(t, res)
	r.checkNewTask(t, res)
	// The transfer refs are gone from the remote and from B's checkout.
	if out := gitT(t, r.remote, "for-each-ref", "refs/syre/"); out != "" {
		t.Fatalf("remote keeps %s", out)
	}
	if out := gitT(t, res.Checkout, "for-each-ref", "refs/syre/"); out != "" {
		t.Fatalf("B's checkout keeps %s", out)
	}
}

// A move that fails on B leaves A's checkout as it was, drops B's partial setup,
// records the attempt as failed with the reason, and a later migration still works.
func TestMigrateTaskFailureLeavesTheTaskRetryable(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, false, false)
	ctx := context.Background()
	// B already has a checkout of the repo where the new one would be cloned, and
	// something that is not Syre's checkout where the moved work would go: the apply
	// fails, and leaves it alone.
	co := filepath.Join(r.rootB, filepath.Base(r.repoA))
	if err := os.MkdirAll(co, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, co, "init", "-q", "-b", "main")
	gitT(t, co, "commit", "-q", "--allow-empty", "-m", "unrelated")
	blocker := gitutil.CheckoutPath(r.rootB, migrationWorktreeName(r.task, 2), filepath.Base(r.repoA))
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocker, "mine.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := r.migrate(t, MigrateRequest{})
	if err == nil || res.Stage != migrateStageApply || !strings.Contains(res.Error, "not a checkout") || res.NewTaskID != "" {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if got := readFile(t, filepath.Join(blocker, "mine.txt")); got != "mine\n" {
		t.Fatalf("the folder in the way changed: %q", got)
	}
	if got := gitT(t, r.wtA, "rev-parse", "HEAD"); got != r.headA {
		t.Fatalf("A's worktree moved to %s", got)
	}
	if got := readFile(t, filepath.Join(r.wtA, "notes.txt")); got != "untracked notes\n" {
		t.Fatalf("A's worktree changed: %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(r.rootB, gitutil.MetaDir, gitutil.CheckoutsDir, "*")); len(m) != 1 || m[0] != filepath.Dir(blocker) {
		t.Fatalf("B keeps %v", m)
	}
	if m, _ := filepath.Glob(filepath.Join(r.stateB, "transfer-staging", "*")); len(m) != 0 {
		t.Fatalf("staging left on B: %v", m)
	}
	rows, _ := r.th.st.ListAttempts(ctx, "", r.task.ID)
	if len(rows) != 2 || rows[1].Status != store.AttemptFailed || rows[1].FailureCategory != protocol.ErrKindMigration ||
		rows[1].Cause != store.AttemptCauseMigration || rows[1].PrevAttemptID != rows[0].ID || !strings.Contains(rows[1].Detail, "failed at apply") {
		t.Fatalf("attempts %+v", rows)
	}
	if ev := eventsOf(t, r.th.st, r.task.ID, "migration"); len(ev) != 1 || !strings.Contains(ev[0], "the work is still on sender") {
		t.Fatalf("events %v", ev)
	}
	if a := migrateAudits(t, r.th.st, AuditTaskMigrateFailed); len(a) != 1 || a[0]["stage"] != migrateStageApply {
		t.Fatalf("audits %v", a)
	}
	if old, _ := r.th.st.GetTask(ctx, r.task.ID); old.Status != protocol.TaskStatusCanceled {
		t.Fatalf("old task %s", old.Status)
	}

	// The user clears it and migrates again: attempt 3, from 2.
	if err := os.RemoveAll(filepath.Dir(blocker)); err != nil {
		t.Fatal(err)
	}
	res, err = r.migrate(t, MigrateRequest{Reason: "the disk is full"})
	if err != nil {
		t.Fatalf("retry: %v (%+v)", err, res)
	}
	if res.CheckoutCreated || res.Checkout != co || res.Attempt != 3 || res.PrevAttemptID != rows[1].ID {
		t.Fatalf("retry result %+v", res)
	}
	r.checkMovedWork(t, res)
}

// A task on a Syre issue records the migration as the issue's next attempt, which
// its end on B closes.
func TestMigrateIssueTaskUsesTheIssuesAttempts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newMigrateRig(t, false, true)
	tk, _ := r.th.st.GetIssue(ctx, r.task.IssueID)
	if tk.Status != store.IssueStatusRunning {
		t.Fatalf("issue %s before", tk.Status)
	}
	res, err := r.migrate(t, MigrateRequest{Reason: "the disk is full"})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	rows, _ := r.th.st.ListAttempts(ctx, r.task.IssueID, "")
	if len(rows) != 1 || rows[0].TaskID != res.NewTaskID || rows[0].Cause != store.AttemptCauseMigration || rows[0].Status != "" || res.AttemptID != rows[0].ID {
		t.Fatalf("issue attempts %+v", rows)
	}
	waitForState(t, 20*time.Second, "the issue running again", func() bool {
		tk, _ = r.th.st.GetIssue(ctx, r.task.IssueID)
		return tk.Status == store.IssueStatusRunning
	}, func() string { return tk.Status })
	if _, err := r.th.svc.CancelTask(ctx, res.NewTaskID); err != nil {
		t.Fatal(err)
	}
	waitForState(t, 20*time.Second, "the issue's migrated attempt closed", func() bool {
		rows, _ = r.th.st.ListAttempts(ctx, r.task.IssueID, "")
		return len(rows) == 1 && rows[0].Status == store.AttemptCanceled
	}, func() string { return rows[0].Status })
}

// What is refused before anything happens.
func TestMigrateTaskRefusals(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	mkWorker := func(name string) string {
		id := ids.UUID()
		if err := th.st.UpsertWorker(ctx, store.Worker{ID: id, Name: name, OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	w1, w2 := mkWorker("w1"), mkWorker("w2")
	mk := func(mut func(*store.Task)) string {
		tk := store.Task{ID: ids.UUID(), SID: "t" + ids.UUID()[30:], WorkerID: w1, Agent: "mock", Status: protocol.TaskStatusRunning,
			Workdir: "/x", EffectiveDir: "/x", Mode: "oneshot", Origin: "orchestrator", PermissionMode: store.PermissionFullAccess,
			OrphanPolicy: "fail", CreatedAt: time.Now().UTC()}
		mut(&tk)
		if err := th.st.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
		if len(tk.Worktrees) > 0 {
			_ = th.st.UpdateTaskWorktrees(ctx, tk.ID, tk.Worktrees)
		}
		return tk.ID
	}
	cases := []struct {
		name string
		id   string
		to   string
		want string
	}{
		{"same machine", mk(func(*store.Task) {}), w1, "already on that machine"},
		{"queued", mk(func(t *store.Task) { t.Status = protocol.TaskStatusQueued }), w2, "has not started"},
		{"never placed", mk(func(t *store.Task) { t.WorkerID = "" }), w2, "has not run on a machine"},
		{"terminal", mk(func(t *store.Task) { t.Agent = "shell" }), w2, "a terminal does not migrate"},
		{"not connected", mk(func(*store.Task) {}), w2, "not connected"},
		{"no target", mk(func(*store.Task) {}), "", "name the machine"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := th.svc.MigrateTask(ctx, c.id, MigrateRequest{To: c.to})
			if !errors.Is(err, errMigrateRefused) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
	if _, err := th.svc.MigrateTask(ctx, "t-nope", MigrateRequest{To: w2}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing task: %v", err)
	}
	// Nothing was recorded for a refusal.
	if a := migrateAudits(t, th.st, AuditTaskMigrateFailed); len(a) != 0 {
		t.Fatalf("audits %v", a)
	}
}

func TestHandoffNoteListsFilesAndUpdates(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	tk := store.Task{ID: ids.UUID(), SID: "tabc", Agent: "mock", Prompt: "fix the parser", Summary: "half way", Status: protocol.TaskStatusFailed,
		Workdir: "/x", Mode: "oneshot", Origin: "orchestrator", PermissionMode: store.PermissionFullAccess, OrphanPolicy: "fail", CreatedAt: time.Now().UTC()}
	if err := th.st.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	for _, e := range []store.TaskEvent{{Kind: "milestone", Message: "Read the parser"}, {Kind: "output", Message: "noise"},
		{Kind: "file_edit", Message: "Edited parse.go"}} {
		e.TaskID = tk.ID
		_, _ = th.st.AppendEvent(ctx, e)
	}
	m := &migration{h: th.h, fromName: "a", toName: "b", reason: "the run on a failed with oom", category: protocol.ErrKindOOM}
	files := make([]protocol.MigrateFile, 45)
	for i := range files {
		files[i] = protocol.MigrateFile{Path: "f" + string(rune('a'+i%26)), Status: "M"}
	}
	note := m.handoffNote(ctx, tk, []*migrateRepo{{insp: protocol.MigrateInspectResult{Branch: "fix/p", Head: strings.Repeat("ab", 20), Committed: files,
		Uncommitted: []protocol.MigrateFile{{Path: "x.go", Status: "??"}}}}})
	for _, want := range []string{"task tabc, which moved from machine a to b", "Why it moved: the run on a failed with oom.",
		"Failure category of the last run: oom.", "fix the parser", "branch fix/p at abababababab, with the uncommitted",
		"and 5 more", "uncommitted: x.go (untracked)", "- milestone: Read the parser", "- file edit: Edited parse.go",
		"Its last summary: half way"} {
		if !strings.Contains(note, want) {
			t.Fatalf("note lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "noise") {
		t.Fatalf("note has output noise:\n%s", note)
	}
}

// A session that does not stop fails the migration at the first step: nothing moved,
// the attempt is failed with the reason, and the task stays on A.
func TestMigrateTaskFailsWhenTheSessionDoesNotStop(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	old := migrateStopSlack
	migrateStopSlack = 200 * time.Millisecond
	t.Cleanup(func() { migrateStopSlack = old })
	taskID := ids.UUID()
	for _, w := range []string{"w-a", "w-b"} {
		if err := th.st.UpsertWorker(ctx, store.Worker{ID: w, Name: w, OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := th.st.CreateTask(ctx, store.Task{ID: taskID, SID: "tstuck", WorkerID: "w-a", Agent: "mock", Status: protocol.TaskStatusRunning,
		Workdir: "/x", EffectiveDir: "/x", Mode: "oneshot", Origin: "orchestrator", PermissionMode: store.PermissionFullAccess,
		OrphanPolicy: "fail", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	a := th.dialWorker(t, testWorkerInfo("w-a", "alpha"), []protocol.ActiveTaskInfo{{TaskID: taskID, Status: protocol.TaskStatusRunning, StartedAt: time.Now()}})
	th.dialWorker(t, testWorkerInfo("w-b", "beta"), nil)
	waitFor(t, 3*time.Second, "both connected", func() bool { return th.h.IsWorkerConnected("w-a") && th.h.IsWorkerConnected("w-b") })
	res, err := th.svc.MigrateTask(withAuditActor(ctx, "tester", auditSourceREST), taskID, MigrateRequest{To: "w-b", GraceS: 1})
	if err == nil || res.Stage != migrateStageStop || !strings.Contains(res.Error, "did not stop") {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	a.expect(protocol.MsgTaskCancel, time.Second)
	rows, _ := th.st.ListAttempts(ctx, "", taskID)
	if len(rows) != 1 || rows[0].Attempt != 2 || rows[0].Status != store.AttemptFailed || rows[0].FailureCategory != protocol.ErrKindMigration ||
		!strings.Contains(rows[0].Detail, "failed at stop") {
		t.Fatalf("attempts %+v", rows)
	}
	if len(res.Moves) != 0 {
		t.Fatalf("moved %+v", res.Moves)
	}
	if tk, _ := th.st.GetTask(ctx, taskID); tk.WorkerID != "w-a" || tk.Status != protocol.TaskStatusRunning {
		t.Fatalf("task %+v", tk)
	}
}
