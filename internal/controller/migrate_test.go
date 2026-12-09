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

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
)

// migrateRig is a hub with shadow repos and two real syreds with the mock driver,
// "sender" (A) and "receiver" (B), a project repo whose origin is a local repository, and
// a mock task running on A in its checkout of the repo, on branch feature/move, with one
// commit of its own and uncommitted work.
type migrateRig struct {
	*chatServer
	a, b         string
	rootA, rootB string
	repo         store.Repo
	task         store.Task
	wtA          string // the task's checkout on A
	headA        string
}

func newMigrateRig(t *testing.T, onIssue bool) *migrateRig {
	t.Helper()
	cs := newChatServer(t)
	r := &migrateRig{chatServer: cs, a: "sender", b: "receiver", rootA: evalTempDir(t), rootB: evalTempDir(t)}
	startSnapshotDaemon(t, cs, r.a, r.rootA, t.TempDir())
	startSnapshotDaemon(t, cs, r.b, r.rootB, t.TempDir())
	ctx := audit.WithActor(context.Background(), "tester", audit.SourceREST)
	// Before the syreds stop: the sessions still running end, so their folders can go
	// (Windows keeps a running process's folder).
	t.Cleanup(func() {
		tasks, _ := cs.st.ListTasks(context.Background(), "", "", 200)
		for _, tk := range tasks {
			if !protocol.IsTerminalTaskStatus(tk.Status) && tk.WorkerID != "" {
				_, _ = cs.svc.CancelTask(context.Background(), tk.ID) //nolint:errcheck // best effort before the folders go
			}
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			live := 0
			tasks, _ = cs.st.ListTasks(context.Background(), "", "", 200)
			for _, tk := range tasks {
				if !protocol.IsTerminalTaskStatus(tk.Status) && tk.WorkerID != "" {
					live++
				}
			}
			if live == 0 {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})

	origin := filepath.Join(t.TempDir(), "app")
	initTestGitRepo(t, origin, "main")
	if err := os.WriteFile(filepath.Join(origin, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, origin, "add", ".gitignore")
	gittest.Run(t, origin, "commit", "-q", "-m", "ignore build output")
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Moves"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "app", RemoteURL: origin, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	r.repo = repos[0]

	issueID := ""
	if onIssue {
		tk, err := cs.st.CreateIssue(ctx, store.Issue{Title: "Move me", ProjectID: proj.ID, Status: store.IssueStatusReady})
		if err != nil {
			t.Fatal(err)
		}
		issueID = tk.ID
	}
	// A's own checkout of the repo, which the task's checkout is cloned from.
	checkoutA := filepath.Join(r.rootA, "app")
	gittest.Run(t, r.rootA, "clone", "-q", origin, checkoutA)
	useWT := true
	res, err := cs.svc.DispatchTask(ctx, fleetapi.DispatchRequest{
		WorkerSelector: fleetapi.WorkerSelector{WorkerID: r.a}, Agent: "mock", ProjectID: proj.ID, RepoID: r.repo.ID, RepoPath: checkoutA,
		Branch: "feature/move", UseCheckout: &useWT, Prompt: "WAIT_INPUT", Mode: protocol.TaskModeInteractive,
		Origin: protocol.TaskOriginDirect, Title: "move me", IssueID: issueID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if issueID != "" { // as DispatchSession does for a direct session on an issue
		if _, err := cs.h.startDirectIssue(ctx, res.TaskID, issueID); err != nil {
			t.Fatal(err)
		}
	}
	waitForState(t, 30*time.Second, "the task running in its checkout on A", func() bool {
		tk, err := cs.st.GetTask(context.Background(), res.TaskID)
		r.task = tk
		return err == nil && (tk.Status == protocol.TaskStatusRunning || tk.Status == protocol.TaskStatusWaitingInput) &&
			strings.Contains(tk.EffectiveDir, filepath.Join(gitutil.MetaDir, gitutil.CheckoutsDir)) && len(tk.Checkouts) == 1
	}, func() string { return r.task.Status + ": " + r.task.EffectiveDir })
	r.wtA = r.task.EffectiveDir
	// The agent's work: a commit, an edit, a deleted file and an untracked file.
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(r.wtA, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("feature.go", "package feature\n")
	write("gone.txt", "to be deleted\n")
	gittest.Run(t, r.wtA, "add", ".")
	gittest.Run(t, r.wtA, "commit", "-q", "-m", "feature work")
	write("feature.go", "package feature\n\n// wip\n")
	write("notes.txt", "untracked notes\n")
	if err := os.Remove(filepath.Join(r.wtA, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(r.wtA, "build"), 0o755)
	write("build/out.bin", "ignored")
	r.headA = gittest.Run(t, r.wtA, "rev-parse", "HEAD")
	return r
}

// evalTempDir is a temporary folder with its symlinks resolved (macOS's /var).
func evalTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (r *migrateRig) migrate(t *testing.T, req MigrateRequest) (MigrateResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(audit.WithActor(context.Background(), "tester", audit.SourceREST), 2*time.Minute)
	defer cancel()
	if req.To == "" {
		req.To = r.b
	}
	return r.svc.MigrateTask(ctx, r.task.ID, req)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// checkMovedWork checks B's checkout: a checkout Syre made in B's layout on the branch at
// A's head, the edit and the untracked file restored, the deleted file gone, ignored
// output left behind; A's checkout as it was.
func (r *migrateRig) checkMovedWork(t *testing.T, res MigrateResult) {
	t.Helper()
	wt := res.Checkout
	if l, ok := gitutil.SplitCheckoutPath(wt); !ok || l.Root != r.rootB || l.Kind != gitutil.CheckoutsDir || !gitutil.IsManagedCheckout(context.Background(), wt) {
		t.Fatalf("checkout on B at %q, not a checkout under %s", wt, r.rootB)
	}
	if got := gittest.Run(t, wt, "rev-parse", "HEAD"); got != r.headA {
		t.Fatalf("B's checkout at %s, A's at %s", got, r.headA)
	}
	if got := gittest.Run(t, wt, "symbolic-ref", "--short", "HEAD"); got != "feature/move" {
		t.Fatalf("B's checkout on %q", got)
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
	status := gittest.Run(t, wt, "status", "--porcelain")
	for _, want := range []string{"M feature.go", " D gone.txt", "?? notes.txt"} {
		if !strings.Contains(status, want) {
			t.Fatalf("git status on B lacks %q:\n%s", want, status)
		}
	}
	// A's checkout is as it was, and keeps no capture ref.
	if got := readFile(t, filepath.Join(r.wtA, "notes.txt")); got != "untracked notes\n" {
		t.Fatalf("A's checkout changed: %q", got)
	}
	if out := gittest.Run(t, r.wtA, "for-each-ref", gitutil.CaptureRefPrefix); out != "" {
		t.Fatalf("A keeps capture refs: %s", out)
	}
	// The hub's shadow repo keeps no capture or restore refs once the move is done.
	shadow, err := r.h.mods.githost.ShadowPath(r.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out := gittest.Run(t, shadow, "for-each-ref", "refs/syre/capture/", "refs/syre/place/"); out != "" {
		t.Fatalf("the shadow repo keeps %s", out)
	}
}

// checkNewTask checks the task carrying on on B and the attempt linked to A's.
func (r *migrateRig) checkNewTask(t *testing.T, res MigrateResult) store.Task {
	t.Helper()
	ctx := context.Background()
	var nt store.Task
	waitForState(t, 20*time.Second, "the new task live on B", func() bool {
		var err error
		nt, err = r.st.GetTask(ctx, res.NewTaskID)
		return err == nil && (nt.Status == protocol.TaskStatusRunning || nt.Status == protocol.TaskStatusWaitingInput)
	}, func() string { return nt.Status + ": " + nt.Summary })
	if nt.WorkerID != r.b || nt.EffectiveDir != res.Checkout || nt.Branch != "feature/move" || nt.Agent != "mock" {
		t.Fatalf("new task %+v", nt)
	}
	for _, want := range []string{"moved from machine sender to receiver", "Why it moved: the disk is full",
		"WAIT_INPUT", "branch feature/move", "committed: ", "feature.go (added)", "gone.txt (deleted)", "notes.txt (added)",
		"uncommitted: "} {
		if !strings.Contains(nt.Prompt, want) {
			t.Fatalf("handoff note lacks %q:\n%s", want, nt.Prompt)
		}
	}
	old, _ := r.st.GetTask(ctx, r.task.ID)
	if old.Status != protocol.TaskStatusCanceled {
		t.Fatalf("old task %s", old.Status)
	}
	prev, _ := r.st.ListAttempts(ctx, "", r.task.ID)
	if len(prev) != 1 || prev[0].Status != store.AttemptCanceled {
		t.Fatalf("old task's attempts %+v", prev)
	}
	rows, _ := r.st.ListAttempts(ctx, "", nt.ID)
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

// checkNewTaskLive waits for the task to run on B (a stop before it started is a failed
// start, not a cancelled run).
func (r *migrateRig) checkNewTaskLive(t *testing.T, id string) {
	t.Helper()
	var nt store.Task
	waitForState(t, 20*time.Second, "the new task live on B", func() bool {
		nt, _ = r.st.GetTask(context.Background(), id)
		return nt.Status == protocol.TaskStatusRunning || nt.Status == protocol.TaskStatusWaitingInput
	}, func() string { return nt.Status })
}

// waitForState is waitFor with what the task looked like when it timed out.
func waitForState(t *testing.T, timeout time.Duration, what string, cond func() bool, state func() string) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout(timeout))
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

// A task moves through the hub's shadow repo: A's checkout is captured (its commit and
// its uncommitted work in one bundle over A's link), B restores it in its layout, and the
// task carries on there with a handoff note; B never talked to A.
func TestMigrateTaskThroughTheShadowRepo(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, false)
	res, err := r.migrate(t, MigrateRequest{Reason: "the disk is full"})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if !res.OK || res.FromOffline || len(res.Repos) != 1 || res.Repos[0].Source != snapshot.SourceCapture || res.Repos[0].Head != r.headA ||
		res.Repos[0].Commit == r.headA {
		t.Fatalf("result %+v", res)
	}
	r.checkMovedWork(t, res)
	nt := r.checkNewTask(t, res)
	// The timeline, the task events and the audit log.
	if ev := eventsOf(t, r.st, r.task.ID, "migration"); len(ev) != 1 || !strings.Contains(ev[0], "Migrated to receiver as task "+nt.SID) {
		t.Fatalf("old task's migration events %v", ev)
	}
	if ev := eventsOf(t, r.st, nt.ID, "migration"); len(ev) != 1 || !strings.Contains(ev[0], "Migrated from sender") {
		t.Fatalf("new task's migration events %v", ev)
	}
	fe, _ := r.st.ListFleetEvents(context.Background(), store.FleetEventFilter{TaskID: nt.ID, Kind: store.EventKindAction, Limit: 10})
	if len(fe) != 1 || fe[0].Action != "migrate" || !strings.Contains(fe[0].Summary, "migrated task "+r.task.SID) ||
		!strings.Contains(fe[0].Summary, "a capture through the hub") {
		t.Fatalf("fleet events %+v", fe)
	}
	audits := migrateAudits(t, r.st, AuditTaskMigrate)
	if len(audits) != 1 || audits[0]["new_task_id"] != nt.ID || audits[0]["reason"] != "the disk is full" {
		t.Fatalf("audits %v", audits)
	}

	// The new task's end closes its attempt.
	if _, err := r.svc.CancelTask(context.Background(), nt.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "the migrated attempt closed", func() bool {
		rows, _ := r.st.ListAttempts(context.Background(), "", nt.ID)
		return len(rows) == 1 && rows[0].Status == store.AttemptCanceled && rows[0].Cause == store.AttemptCauseMigration
	})
}

// A move that fails on B leaves A's checkout as it was, leaves what was in the way on B
// alone, records the attempt as failed with the reason, and a later migration works.
func TestMigrateTaskFailureLeavesTheTaskRetryable(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, false)
	ctx := context.Background()
	// Something that is not Syre's checkout where the moved work would go: the restore
	// fails, and leaves it alone.
	blocker := gitutil.CheckoutPath(r.rootB, migrationCheckoutName(r.task, 2), "app")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocker, "mine.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := r.migrate(t, MigrateRequest{})
	if err == nil || res.Stage != string(migrateStageRestore) || !strings.Contains(res.Error, "is not a checkout") || res.NewTaskID != "" {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	if got := readFile(t, filepath.Join(blocker, "mine.txt")); got != "mine\n" {
		t.Fatalf("the folder in the way changed: %q", got)
	}
	if got := gittest.Run(t, r.wtA, "rev-parse", "HEAD"); got != r.headA {
		t.Fatalf("A's checkout moved to %s", got)
	}
	if got := readFile(t, filepath.Join(r.wtA, "notes.txt")); got != "untracked notes\n" {
		t.Fatalf("A's checkout changed: %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(r.rootB, gitutil.MetaDir, gitutil.CheckoutsDir, "*")); len(m) != 1 || m[0] != filepath.Dir(blocker) {
		t.Fatalf("B keeps %v", m)
	}
	rows, _ := r.st.ListAttempts(ctx, "", r.task.ID)
	if len(rows) != 2 || rows[1].Status != store.AttemptFailed || rows[1].FailureCategory != protocol.ErrKindMigration ||
		rows[1].Cause != store.AttemptCauseMigration || rows[1].PrevAttemptID != rows[0].ID || !strings.Contains(rows[1].Detail, "failed at restore") {
		t.Fatalf("attempts %+v", rows)
	}
	if ev := eventsOf(t, r.st, r.task.ID, "migration"); len(ev) != 1 || !strings.Contains(ev[0], "the work is still on sender") {
		t.Fatalf("events %v", ev)
	}
	if a := migrateAudits(t, r.st, AuditTaskMigrateFailed); len(a) != 1 || a[0]["stage"] != string(migrateStageRestore) {
		t.Fatalf("audits %v", a)
	}
	if old, _ := r.st.GetTask(ctx, r.task.ID); old.Status != protocol.TaskStatusCanceled {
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
	if res.Attempt != 3 || res.PrevAttemptID != rows[1].ID {
		t.Fatalf("retry result %+v", res)
	}
	r.checkMovedWork(t, res)
}

// A task on a Syre issue records the migration as the issue's next attempt, which
// its end on B closes.
func TestMigrateIssueTaskUsesTheIssuesAttempts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newMigrateRig(t, true)
	tk, _ := r.st.GetIssue(ctx, r.task.IssueID)
	if tk.Status != store.IssueStatusRunning {
		t.Fatalf("issue %s before", tk.Status)
	}
	res, err := r.migrate(t, MigrateRequest{Reason: "the disk is full"})
	if err != nil {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	rows, _ := r.st.ListAttempts(ctx, r.task.IssueID, "")
	if len(rows) != 1 || rows[0].TaskID != res.NewTaskID || rows[0].Cause != store.AttemptCauseMigration || rows[0].Status != "" || res.AttemptID != rows[0].ID {
		t.Fatalf("issue attempts %+v", rows)
	}
	waitForState(t, 20*time.Second, "the issue running again", func() bool {
		tk, _ = r.st.GetIssue(ctx, r.task.IssueID)
		return tk.Status == store.IssueStatusRunning
	}, func() string { return tk.Status })
	r.checkNewTaskLive(t, res.NewTaskID)
	if _, err := r.svc.CancelTask(ctx, res.NewTaskID); err != nil {
		t.Fatal(err)
	}
	waitForState(t, 20*time.Second, "the issue's migrated attempt closed", func() bool {
		rows, _ = r.st.ListAttempts(ctx, r.task.IssueID, "")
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
	th.dialWorker(t, testWorkerInfo(w2, "w2"), nil)
	waitFor(t, 3*time.Second, "w2 connected", func() bool { return th.h.IsWorkerConnected(w2) })
	w3 := mkWorker("w3")
	mk := func(mut func(*store.Task)) string {
		tk := store.Task{ID: ids.UUID(), SID: "t" + ids.UUID()[30:], WorkerID: w1, Agent: "mock", Status: protocol.TaskStatusRunning,
			Workdir: "/x", EffectiveDir: "/x", Mode: "oneshot", Origin: "orchestrator", PermissionMode: store.PermissionFullAccess,
			OrphanPolicy: "fail", CreatedAt: time.Now().UTC()}
		mut(&tk)
		if err := th.st.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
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
		{"target not connected", mk(func(*store.Task) {}), w3, "machine w3 is not connected"},
		{"source offline without a chat", mk(func(*store.Task) {}), w2, "only an issue chat's work moves from an offline machine"},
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
	m := &migration{h: th.h, fromName: "a", toName: "b", reason: "the run on a failed with oom", category: protocol.ErrKindOOM, res: &MigrateResult{}}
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
	res, err := th.svc.MigrateTask(audit.WithActor(ctx, "tester", audit.SourceREST), taskID, MigrateRequest{To: "w-b", GraceS: 1})
	if err == nil || res.Stage != string(migrateStageStop) || !strings.Contains(res.Error, "did not stop") {
		t.Fatalf("migrate: %v (%+v)", err, res)
	}
	a.expect(protocol.MsgTaskCancel, time.Second)
	rows, _ := th.st.ListAttempts(ctx, "", taskID)
	if len(rows) != 1 || rows[0].Attempt != 2 || rows[0].Status != store.AttemptFailed || rows[0].FailureCategory != protocol.ErrKindMigration ||
		!strings.Contains(rows[0].Detail, "failed at stop") {
		t.Fatalf("attempts %+v", rows)
	}
	if len(res.Repos) != 0 {
		t.Fatalf("moved %+v", res.Repos)
	}
	if tk, _ := th.st.GetTask(ctx, taskID); tk.WorkerID != "w-a" || tk.Status != protocol.TaskStatusRunning {
		t.Fatalf("task %+v", tk)
	}
}

// A caller that goes away once A has stopped (a closed tab) does not strand the task:
// the migration still starts it on B.
func TestMigrateTaskOutlivesItsCaller(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, false)
	ctx, cancel := context.WithCancel(audit.WithActor(context.Background(), "tester", audit.SourceREST))
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if tk, err := r.st.GetTask(context.Background(), r.task.ID); err == nil && protocol.IsTerminalTaskStatus(tk.Status) {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	res, err := r.svc.MigrateTask(ctx, r.task.ID, MigrateRequest{To: r.b, Reason: "the disk is full"})
	if err != nil || !res.OK {
		t.Fatalf("migrate after the caller left: %v (%+v)", err, res)
	}
	if ctx.Err() == nil {
		t.Fatal("the caller never went away; the test proves nothing")
	}
	r.checkNewTask(t, res)
}
