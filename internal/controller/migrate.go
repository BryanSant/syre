package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Task migration (SYR-M7HZ5): move a task from the machine it ran on (A) to another
// (B) and carry on there. MigrateTask
//
//  1. stops the session on A (a cancel with its grace period) unless it already ended;
//  2. captures its state: the commits of the task's branch as a bundle (or through a
//     remote both machines share) and, when the work tree has uncommitted or untracked
//     files, a worktree tarball, both through the transfer channel (Hub.MoveRepoState:
//     shared remote, then direct ssh, then the hub relay);
//  3. provisions a checkout on B (the one it has, else a clone of A's remote, else a
//     new repository) and a worktree on the task's branch, and restores the files;
//  4. starts the agent on B in that worktree with a handoff note: what the task was
//     doing, why it moved, the files changed and the last updates. Agents keep their
//     sessions on the machine that ran them, so none resumes across machines yet: B
//     starts a new session with the note;
//  5. records a new attempt (cause migration) linked to the task's previous one.
//
// A failure at any step leaves A's worktree as it was (nothing there is touched), drops
// what was set up on B, records the attempt as failed with the reason, and leaves the
// old task stopped, where the user can migrate it again or requeue it. Each migration
// is audited (task.migrate or task.migrate.failed) and noted on the tasks' timelines.

// Audit actions of task migration.
const (
	AuditTaskMigrate       = "task.migrate"
	AuditTaskMigrateFailed = "task.migrate.failed"
)

// migrateStopSlack is how long past its grace period a stopping task may take to
// report that it ended (a variable for tests).
var migrateStopSlack = 60 * time.Second

// MigrateRequest asks to move a task to another machine.
type MigrateRequest struct {
	To string `json:"to"` // machine id or sid
	// Reason says why (it goes into the handoff note and the audit log);
	// FailureCategory the failure that prompted it, when there was one (default: the
	// last run's).
	Reason          string `json:"reason,omitempty"`
	FailureCategory string `json:"failure_category,omitempty"`
	// Paths and DirectTarget are passed to the transfer channel (MoveRequest).
	Paths        []string `json:"paths,omitempty"`
	DirectTarget string   `json:"direct_target,omitempty"`
	// GraceS is the stop grace period on A (default protocol.DefaultStopGraceS).
	GraceS int `json:"grace_s,omitzero"`
}

// MigrateResult says what moved where.
type MigrateResult struct {
	OK      bool   `json:"ok"`
	TaskID  string `json:"task_id"`
	TaskSID string `json:"task_sid,omitempty"`
	From    string `json:"from"`
	To      string `json:"to"`
	// NewTaskID is the task that carries on on To.
	NewTaskID  string `json:"new_task_id,omitempty"`
	NewTaskSID string `json:"new_task_sid,omitempty"`
	Status     string `json:"status,omitempty"` // the new task's
	// Attempt is the attempt this migration recorded (on the new task, or on the old
	// one when it failed), PrevAttemptID the one it continues.
	Attempt       int    `json:"attempt"`
	AttemptID     string `json:"attempt_id,omitempty"`
	PrevAttemptID string `json:"prev_attempt_id,omitempty"`
	Branch        string `json:"branch,omitempty"`
	Head          string `json:"head,omitempty"`
	// Checkout and Worktree are on To; CheckoutCloned / CheckoutCreated say how the
	// checkout came to be (neither: it was there).
	Checkout        string `json:"checkout,omitempty"`
	CheckoutCloned  bool   `json:"checkout_cloned,omitzero"`
	CheckoutCreated bool   `json:"checkout_created,omitzero"`
	Worktree        string `json:"worktree,omitempty"`
	// Moves are the transfers: the bundle, then the worktree tarball (when there were
	// uncommitted files).
	Moves       []MoveResult           `json:"moves"`
	Committed   []protocol.MigrateFile `json:"committed,omitempty"`
	Uncommitted []protocol.MigrateFile `json:"uncommitted,omitempty"`
	Restored    int                    `json:"restored,omitzero"`
	Removed     int                    `json:"removed,omitzero"`
	// Resumed: the agent resumed its own session on To; otherwise ResumeNote says why
	// a new session started with the handoff note.
	Resumed     bool   `json:"resumed"`
	ResumeNote  string `json:"resume_note,omitempty"`
	HandoffNote string `json:"handoff_note,omitempty"`
	// Stage and Error say where and why a failed migration stopped.
	Stage string `json:"stage,omitempty"`
	Error string `json:"error,omitempty"`
}

// Migration stages, for MigrateResult.Stage.
const (
	migrateStageStop     = "stop"
	migrateStageInspect  = "inspect"
	migrateStageCheckout = "checkout"
	migrateStageBundle   = "bundle"
	migrateStageWorktree = "worktree"
	migrateStageApply    = "apply"
	migrateStageStart    = "start"
)

// migrations guards against two migrations of one task at once.
type migrations struct {
	mu     sync.Mutex
	active map[string]bool
}

func (m *migrations) begin(taskID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		m.active = map[string]bool{}
	}
	if m.active[taskID] {
		return false
	}
	m.active[taskID] = true
	return true
}

func (m *migrations) end(taskID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.active, taskID)
}

// resumesAcrossMachines reports whether agent can resume its own session on another
// machine. None can yet: every driver's sessions live in the machine's own files
// (~/.claude/projects, ~/.codex/sessions, ...), which Syre doesn't move.
func resumesAcrossMachines(agent string) (bool, string) {
	return false, agent + " keeps its sessions on the machine that ran them, so a new session started with the handoff note"
}

// handleMigrateTask is POST /api/tasks/{id}/migrate.
func (s *Server) handleMigrateTask(w http.ResponseWriter, r *http.Request) {
	var req MigrateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.service.MigrateTask(r.Context(), r.PathValue("id"), req)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
	case errors.Is(err, errMigrateRefused):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "result": res})
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// errMigrateRefused marks a migration refused before anything happened.
var errMigrateRefused = errors.New("migration refused")

func refuse(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errMigrateRefused, fmt.Sprintf(format, a...))
}

// MigrateTask moves a task to req.To and starts it there (see the top of this file).
// The error is errMigrateRefused (wrapped) when nothing was done.
func (s *FleetService) MigrateTask(ctx context.Context, taskRef string, req MigrateRequest) (MigrateResult, error) {
	h := s.hub
	t, err := s.migrationTask(ctx, strings.TrimSpace(taskRef))
	if err != nil {
		return MigrateResult{}, fmt.Errorf("task %s: %w", taskRef, err)
	}
	from := t.WorkerID
	to := ""
	if ref := strings.TrimSpace(req.To); ref != "" {
		to = h.resolveMachine(ctx, ref)
	}
	res := MigrateResult{TaskID: t.ID, TaskSID: t.SID, From: from, To: to, Moves: []MoveResult{}}
	switch {
	case to == "":
		return res, refuse("name the machine to move it to")
	case from == "":
		return res, refuse("task %s has not run on a machine yet; requeue it pinned to the machine instead", t.SID)
	case from == to:
		return res, refuse("task %s is already on that machine", t.SID)
	case t.Status == protocol.TaskStatusQueued:
		return res, refuse("task %s has not started; requeue it pinned to the machine instead", t.SID)
	case t.Agent == "shell" || t.SessionKind == "terminal":
		return res, refuse("a terminal does not migrate")
	case t.Origin == protocol.TaskOriginExternal:
		return res, refuse("task %s was started outside Syre", t.SID)
	case len(t.Worktrees) > 1:
		return res, refuse("task %s works in %d repos; only single-repo tasks migrate so far", t.SID, len(t.Worktrees))
	}
	if _, err := s.store.GetChatSessionByTaskID(ctx, t.ID); err == nil {
		return res, refuse("task %s runs as an agent chat; chat sessions don't migrate yet", t.SID)
	}
	if _, err := s.store.GetWorker(ctx, to); err != nil {
		return res, refuse("no machine %s", req.To)
	}
	for _, id := range []string{from, to} {
		if !h.IsWorkerConnected(id) {
			return res, refuse("machine %s is not connected", h.workerLabel(ctx, id))
		}
	}
	if err := h.migrationHold(ctx, t, to); err != nil {
		return res, err
	}
	if !h.migrating.begin(t.ID) {
		return res, refuse("task %s is already being migrated", t.SID)
	}
	defer h.migrating.end(t.ID)

	ctx = withDefaultAuditActor(ctx, "system", auditSourceWS)
	m := &migration{s: s, h: h, req: req, task: t, from: from, to: to, res: &res,
		fromName: h.workerLabel(ctx, from), toName: h.workerLabel(ctx, to), cause: causeFrom(ctx)}
	if err := m.run(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// migration is one MigrateTask run.
type migration struct {
	s                *FleetService
	h                *Hub
	req              MigrateRequest
	task             store.Task
	from, to         string
	fromName, toName string
	cause            store.Cause
	prev             store.Attempt // the attempt this one continues (zero: none)
	n                int           // this attempt's number
	res              *MigrateResult
	reason           string
	category         string
	// cleanup undoes what was set up on B, newest first.
	cleanup []func()
}

func (m *migration) numberAttempt(ctx context.Context) {
	m.prev, m.n = m.h.migrationAttemptNumber(ctx, m.task)
	m.res.Attempt, m.res.PrevAttemptID = m.n, m.prev.ID
}

// migrationAttemptNumber is the task's latest attempt (its ticket's, for a ticket
// task) and the number the migration's attempt gets.
func (h *Hub) migrationAttemptNumber(ctx context.Context, t store.Task) (store.Attempt, int) {
	var rows []store.Attempt
	if h.taskIsSyreTicket(ctx, t.TicketID) {
		rows, _ = h.store.ListAttempts(ctx, t.TicketID, "")
	} else {
		rows, _ = h.store.ListAttempts(ctx, "", t.ID)
	}
	var prev store.Attempt
	for _, a := range rows {
		if a.Attempt >= prev.Attempt {
			prev = a
		}
	}
	return prev, max(prev.Attempt, 1) + 1
}

func (m *migration) run(ctx context.Context) error {
	h, t := m.h, m.task

	// 1. Stop the session on A.
	if !protocol.IsTerminalTaskStatus(t.Status) {
		stopped, err := m.stop(ctx)
		if err != nil {
			return m.fail(ctx, migrateStageStop, err)
		}
		t = stopped
	} else if fresh, err := m.s.store.GetTask(ctx, t.ID); err == nil {
		t = fresh
	}
	m.task = t
	// The attempt it continues: read after the stop, which recorded the run's outcome.
	m.numberAttempt(ctx)
	m.reason, m.category = m.why(ctx, t)

	// 2. What A's work tree holds.
	dir, base := migrationSource(t)
	if dir == "" {
		return m.fail(ctx, migrateStageInspect, errors.New("the task has no work tree on "+m.fromName))
	}
	insp, err := requestAs[protocol.MigrateInspectResult](ctx, h, m.from, protocol.MsgMigrateInspect,
		protocol.MigrateInspectPayload{Dir: dir, BaseSHA: base}, 3*time.Minute)
	if err == nil && !insp.OK {
		err = errors.New(insp.Error)
	}
	if err != nil {
		return m.fail(ctx, migrateStageInspect, err)
	}
	if insp.Branch == "" {
		return m.fail(ctx, migrateStageInspect, fmt.Errorf("%s has a detached HEAD; check out a branch to migrate it", insp.Worktree))
	}
	m.res.Branch, m.res.Head = insp.Branch, insp.Head
	m.res.Committed, m.res.Uncommitted = insp.Committed, insp.Uncommitted

	// 3a. A checkout on B, before the bundle: a fresh clone lets it take the remote.
	known := ""
	if insp.RemoteURL != "" {
		known, _ = h.WorkerCheckoutPath(ctx, m.to, insp.RemoteURL)
	}
	co, err := requestAs[protocol.MigrateCheckoutResult](ctx, h, m.to, protocol.MsgMigrateCheckout,
		protocol.MigrateCheckoutPayload{Path: known, RepoName: insp.RepoName, RemoteURL: insp.RemoteURL}, 15*time.Minute)
	if err == nil && !co.OK {
		err = errors.New(co.Error)
	}
	if err != nil {
		return m.fail(ctx, migrateStageCheckout, err)
	}
	m.res.Checkout, m.res.CheckoutCloned, m.res.CheckoutCreated = co.Path, co.Cloned, co.Created

	// 2b. The commits, then the uncommitted files.
	moveCtx := withCause(ctx, m.cause)
	bundleReq := MoveRequest{From: m.from, To: m.to, Kind: protocol.TransferKindBundle, Repo: insp.Worktree,
		Refs: []string{"refs/heads/" + insp.Branch}, Paths: m.req.Paths, DirectTarget: m.req.DirectTarget}
	if !co.Created {
		bundleReq.ReceiverRepo = co.Path
	}
	bundle, err := h.MoveRepoState(moveCtx, bundleReq)
	m.res.Moves = append(m.res.Moves, bundle)
	if err != nil {
		return m.fail(ctx, migrateStageBundle, err)
	}
	apply := protocol.MigrateApplyPayload{
		MoveID: bundle.MoveID, Checkout: co.Path, Branch: insp.Branch, Commit: insp.Head,
		WorktreeName: migrationWorktreeName(t, m.n),
	}
	if bundle.Path == protocol.TransferPathRemote {
		for ref := range bundle.Refs {
			if strings.HasSuffix(ref, "/heads/"+insp.Branch) {
				apply.FetchedRef = ref
			}
		}
	} else {
		apply.BundlePath, apply.BundleRef = bundle.StagedPath, "refs/heads/"+insp.Branch
	}
	if len(insp.Uncommitted) > 0 {
		wt, err := h.MoveRepoState(moveCtx, MoveRequest{From: m.from, To: m.to, Kind: protocol.TransferKindWorktree,
			Dir: insp.Worktree, Paths: m.req.Paths, DirectTarget: m.req.DirectTarget})
		m.res.Moves = append(m.res.Moves, wt)
		if err != nil {
			m.discardStaged(ctx, bundle.StagedPath)
			return m.fail(ctx, migrateStageWorktree, err)
		}
		apply.TarballPath = wt.StagedPath
	}

	// 3b. The worktree on B.
	applied, err := requestAs[protocol.MigrateApplyResult](ctx, h, m.to, protocol.MsgMigrateApply, apply, 15*time.Minute)
	if err == nil && !applied.OK {
		err = errors.New(applied.Error)
	}
	if err != nil {
		return m.fail(ctx, migrateStageApply, err)
	}
	m.res.Worktree, m.res.Restored, m.res.Removed = applied.WorktreePath, applied.Restored, applied.Removed
	m.cleanup = append(m.cleanup, func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = h.RequestWorker(rctx, m.to, protocol.MsgGitWorktreeCleanup, protocol.GitWorktreeCleanupRequest{
			Workdir: applied.WorktreePath, RepoRoot: co.Path})
	})

	// 4. Start on B.
	m.res.Resumed, m.res.ResumeNote = resumesAcrossMachines(t.Agent)
	note := m.handoffNote(ctx, t, insp)
	m.res.HandoffNote = note
	if err := m.start(ctx, t, applied, note); err != nil {
		return m.fail(ctx, migrateStageStart, err)
	}
	m.succeeded(ctx)
	return nil
}

// stop cancels the task on A and waits for it to report that it ended.
func (m *migration) stop(ctx context.Context) (store.Task, error) {
	h, t := m.h, m.task
	grace := protocol.NormalizeStopGraceS(cmp.Or(m.req.GraceS, protocol.DefaultStopGraceS))
	done, cancelWait := h.WaitForTask(t.ID)
	defer cancelWait()
	h.setPendingCause(t.ID, protocol.TaskStatusCanceled, m.cause)
	if !h.SendCancelWithGrace(t.ID, grace) {
		return t, fmt.Errorf("%s did not take the stop request", m.fromName)
	}
	ev := store.TaskEvent{TaskID: t.ID, Kind: "control", Message: "Stopping to migrate to " + m.toName, CreatedAt: time.Now().UTC()}
	if id, err := h.store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	h.broadcastFleetUpdate("event", ev)
	if cur, err := h.store.GetTask(ctx, t.ID); err == nil && protocol.IsTerminalTaskStatus(cur.Status) {
		return cur, nil
	}
	timer := time.NewTimer(time.Duration(grace)*time.Second + migrateStopSlack)
	defer timer.Stop()
	select {
	case stopped := <-done:
		return stopped, nil
	case <-timer.C:
		return t, fmt.Errorf("the session on %s did not stop within %ds", m.fromName, grace+int(migrateStopSlack.Seconds()))
	case <-ctx.Done():
		return t, ctx.Err()
	}
}

// why is the reason and the failure category the migration records.
func (m *migration) why(ctx context.Context, t store.Task) (string, string) {
	category := strings.TrimSpace(m.req.FailureCategory)
	if category == "" && t.Status == protocol.TaskStatusFailed {
		if d := taskDigest(t); d != nil && d.Failure != nil {
			category = d.Failure.Category
		}
		if category == "" && m.prev.Status == store.AttemptFailed {
			category = m.prev.FailureCategory
		}
	}
	reason := strings.TrimSpace(m.req.Reason)
	if reason == "" {
		if category != "" {
			reason = "the run on " + m.fromName + " failed with " + category
		} else {
			reason = describeActor(m.cause) + " moved it"
		}
	}
	return oneLine(reason, 300), category
}

func taskDigest(t store.Task) *protocol.RunDigest {
	if strings.TrimSpace(t.DigestJSON) == "" {
		return nil
	}
	var d protocol.RunDigest
	if json.Unmarshal([]byte(t.DigestJSON), &d, protocol.JSONOptions) != nil {
		return nil
	}
	return &d
}

// migrationSource is the task's work tree on A and the commit it started from.
func migrationSource(t store.Task) (dir, base string) {
	if len(t.Worktrees) == 1 {
		dir, base = t.Worktrees[0].WorktreePath, t.Worktrees[0].BaseSHA
	}
	if dir == "" {
		dir = t.EffectiveDir
	}
	if base == "" && t.GitSummaryJSON != "" {
		var gs protocol.GitSummary
		if json.Unmarshal([]byte(t.GitSummaryJSON), &gs, protocol.JSONOptions) == nil {
			base = gs.BaseSHA
		}
	}
	return dir, base
}

// migrationWorktreeName names the worktree on B after the task and the attempt.
func migrationWorktreeName(t store.Task, n int) string {
	return fmt.Sprintf("%s-m%d", cmp.Or(t.SID, t.ID), n)
}

// discardStaged drops a staged file on B that will not be applied.
func (m *migration) discardStaged(ctx context.Context, path string) {
	if path == "" {
		return
	}
	// migrate.apply removes what it is given; with nothing else to do it fails fast on
	// the missing checkout fields after removing the staged data.
	_, _ = requestAs[protocol.MigrateApplyResult](ctx, m.h, m.to, protocol.MsgMigrateApply,
		protocol.MigrateApplyPayload{BundlePath: path}, time.Minute)
}

// handoffNote is the prompt the agent on B starts with.
func (m *migration) handoffNote(ctx context.Context, t store.Task, insp protocol.MigrateInspectResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are continuing task %s, which moved from machine %s to %s.\n", cmp.Or(t.SID, t.ID), m.fromName, m.toName)
	fmt.Fprintf(&b, "Why it moved: %s.\n", m.reason)
	if m.category != "" {
		fmt.Fprintf(&b, "Failure category of the last run: %s.\n", m.category)
	}
	if p := strings.TrimSpace(t.Prompt); p != "" {
		fmt.Fprintf(&b, "\nThe task was:\n%s\n", truncateRunes(p, 4000))
	}
	fmt.Fprintf(&b, "\nYour work tree is on branch %s at %s", insp.Branch, shortSHA(insp.Head))
	if len(insp.Uncommitted) > 0 {
		b.WriteString(", with the uncommitted changes restored (none are staged)")
	}
	b.WriteString(".\n")
	if len(insp.Committed) > 0 || len(insp.Uncommitted) > 0 {
		b.WriteString("\nFiles changed so far:\n")
		writeFiles(&b, "committed", insp.Committed)
		writeFiles(&b, "uncommitted", insp.Uncommitted)
	}
	if lines := m.lastUpdates(ctx, t); len(lines) > 0 {
		b.WriteString("\nThe last updates from the previous session:\n")
		for _, l := range lines {
			b.WriteString("- " + l + "\n")
		}
	}
	if s := strings.TrimSpace(t.Summary); s != "" {
		fmt.Fprintf(&b, "\nIts last summary: %s\n", oneLine(s, 600))
	}
	b.WriteString("\nPick up where it left off: check the work tree, don't redo finished work, and carry on with the task.\n")
	return b.String()
}

// migrateNoteFiles caps the files listed per kind in a handoff note.
const migrateNoteFiles = 40

func writeFiles(b *strings.Builder, kind string, files []protocol.MigrateFile) {
	if len(files) == 0 {
		return
	}
	parts := make([]string, 0, min(len(files), migrateNoteFiles))
	for i, f := range files {
		if i == migrateNoteFiles {
			break
		}
		st := f.Status
		if st == "??" {
			st = "untracked"
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", f.Path, st))
	}
	more := ""
	if len(files) > migrateNoteFiles {
		more = fmt.Sprintf(" and %d more", len(files)-migrateNoteFiles)
	}
	fmt.Fprintf(b, "- %s: %s%s\n", kind, strings.Join(parts, ", "), more)
}

// migrateNoteUpdates is how many of the session's last updates the note lists.
const migrateNoteUpdates = 12

// lastUpdates summarises the previous session's last turns: its milestones, tool
// calls, file edits and summaries, oldest first.
func (m *migration) lastUpdates(ctx context.Context, t store.Task) []string {
	evs, err := m.h.store.ListEvents(ctx, t.ID, 0, 1000)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range evs {
		switch e.Kind {
		case "milestone", "tool_call", "file_edit", "summary", "waiting_input", "error":
		default:
			continue
		}
		msg := oneLine(strings.TrimSpace(e.Message), 200)
		if msg == "" || (len(out) > 0 && strings.HasSuffix(out[len(out)-1], msg)) {
			continue
		}
		out = append(out, strings.ReplaceAll(e.Kind, "_", " ")+": "+msg)
	}
	if len(out) > migrateNoteUpdates {
		out = out[len(out)-migrateNoteUpdates:]
	}
	return out
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// start dispatches the task again on B in the new worktree, recording the attempt as
// soon as the task row exists.
func (m *migration) start(ctx context.Context, old store.Task, applied protocol.MigrateApplyResult, note string) error {
	var orig protocol.TaskStartPayload
	if spec, err := m.s.store.GetTaskStartSpec(ctx, old.ID); err == nil && spec.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(spec.PayloadJSON), &orig, protocol.JSONOptions)
	}
	useWorktree := false
	req := DispatchRequest{
		WorkerSelector: WorkerSelector{WorkerID: m.to},
		ProjectID:      old.ProjectID,
		RepoID:         old.RepoID,
		TicketID:       old.TicketID,
		SessionKind:    old.SessionKind,
		Title:          cmp.Or(old.Title, oneLine(old.Prompt, 80)),
		Agent:          old.Agent,
		Model:          old.Model,
		RepoPath:       applied.WorktreePath,
		Branch:         m.res.Branch,
		UseWorktree:    &useWorktree,
		Prompt:         note,
		Mode:           old.Mode,
		Origin:         old.Origin,
		PermissionMode: string(old.PermissionMode),
		OrphanPolicy:   old.OrphanPolicy,
		ApprovalMode:   orig.ApprovalMode,
		Effort:         orig.Effort,
		WorkKey:        old.WorkKey,
		Kind:           old.WorkKind,
		// The account is the old machine's; B uses its own default.
	}
	if orig.TimeoutSeconds > 0 {
		ts := orig.TimeoutSeconds
		req.TimeoutSeconds = &ts
	}
	req.onCreated = func(ctx context.Context, nt store.Task) {
		m.res.NewTaskID, m.res.NewTaskSID = nt.ID, nt.SID
		now := time.Now().UTC()
		a := store.Attempt{
			TaskID: nt.ID, Attempt: m.n, WorkerID: m.to, Agent: nt.Agent, Model: nt.Model,
			QueuedAt: &now, StartedAt: &now,
			Cause: store.AttemptCauseMigration, PrevAttemptID: m.prev.ID,
			Detail: oneLine(fmt.Sprintf("Migrated from %s (%s): %s", m.fromName, cmp.Or(old.SID, old.ID), m.reason), 500),
		}
		if m.h.taskIsSyreTicket(ctx, old.TicketID) {
			a.TicketID, a.Attempt = old.TicketID, 0 // the ticket's next number
		}
		if row, err := m.s.store.UpsertAttempt(ctx, a); err == nil {
			m.res.Attempt, m.res.AttemptID = row.Attempt, row.ID
		} else {
			m.h.logger.Warn("migration: recording the attempt failed", "task_id", nt.ID, "err", err)
		}
		m.taskEvent(ctx, nt.ID, fmt.Sprintf("Migrated from %s (task %s): %s", m.fromName, cmp.Or(old.SID, old.ID), m.reason))
	}
	res, err := m.s.DispatchTask(withCause(ctx, m.cause), req)
	if err != nil {
		if res.TaskID != "" || m.res.NewTaskID != "" {
			// The row exists but the start failed: it must not run later.
			id := cmp.Or(res.TaskID, m.res.NewTaskID)
			_, _ = m.h.setTaskStatus(ctx, id, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), "", nil, m.cause)
			m.closeAttempt(ctx, id, err)
		}
		return err
	}
	m.res.NewTaskID, m.res.NewTaskSID, m.res.Status = res.TaskID, res.TaskSID, res.Status
	if res.WorkerID != m.to {
		// Pinned to B but not placed: it waits in B's queue; the worktree is ready.
		m.res.Status = cmp.Or(res.Status, protocol.TaskStatusQueued)
	}
	if old.TicketID != "" && isDirectTicketSession(old) {
		if _, err := m.h.startDirectTicket(ctx, res.TaskID, old.TicketID); err != nil {
			m.h.logger.Warn("migration: moving the ticket to running", "ticket_id", old.TicketID, "err", err)
		}
	}
	return nil
}

// closeAttempt marks the new task's attempt failed (its start failed).
func (m *migration) closeAttempt(ctx context.Context, taskID string, cause error) {
	if m.res.AttemptID == "" {
		return
	}
	now := time.Now().UTC()
	a := store.Attempt{TaskID: taskID, Attempt: m.res.Attempt, Status: store.AttemptFailed,
		FailureCategory: protocol.ErrKindMigration, EndedAt: &now,
		Detail: oneLine("Migration to "+m.toName+" failed to start: "+cause.Error(), 500)}
	if m.h.taskIsSyreTicket(ctx, m.task.TicketID) {
		a.TicketID = m.task.TicketID
	}
	_, _ = m.s.store.UpsertAttempt(ctx, a)
}

func (m *migration) taskEvent(ctx context.Context, taskID, msg string) {
	ev := store.TaskEvent{TaskID: taskID, Kind: "migration", Message: msg, CreatedAt: time.Now().UTC()}
	if id, err := m.h.store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	m.h.broadcastFleetUpdate("event", ev)
}

// meta is the audit and timeline detail of the migration.
func (m *migration) meta() map[string]any {
	moves := make([]map[string]any, 0, len(m.res.Moves))
	for _, mv := range m.res.Moves {
		moves = append(moves, map[string]any{"move_id": mv.MoveID, "kind": mv.Kind, "path": mv.Path,
			"encoding": mv.Encoding, "encoded_bytes": mv.EncodedBytes, "decoded_bytes": mv.DecodedBytes,
			"relayed_bytes": mv.RelayedBytes, "duration_ms": mv.DurationMS})
	}
	meta := map[string]any{
		"task_id": m.res.TaskID, "from": m.from, "to": m.to, "new_task_id": m.res.NewTaskID,
		"attempt": m.res.Attempt, "attempt_id": m.res.AttemptID, "prev_attempt_id": m.res.PrevAttemptID,
		"reason": m.reason, "failure_category": m.category, "branch": m.res.Branch, "head": m.res.Head,
		"checkout": m.res.Checkout, "checkout_cloned": m.res.CheckoutCloned, "checkout_created": m.res.CheckoutCreated,
		"worktree": m.res.Worktree, "moves": moves, "committed_files": len(m.res.Committed),
		"uncommitted_files": len(m.res.Uncommitted), "restored": m.res.Restored, "removed": m.res.Removed,
		"resumed": m.res.Resumed,
	}
	if m.res.Error != "" {
		meta["stage"], meta["error"] = m.res.Stage, m.res.Error
	}
	return meta
}

func (m *migration) succeeded(ctx context.Context) {
	h := m.h
	m.res.OK = true
	label := cmp.Or(m.task.SID, m.task.ID)
	paths := make([]string, 0, len(m.res.Moves))
	for _, mv := range m.res.Moves {
		paths = append(paths, mv.Kind+" over "+mv.Path)
	}
	summary := fmt.Sprintf("%s migrated task %s from %s to %s as %s (%s)", capitalize(describeActor(m.cause)), label,
		m.fromName, m.toName, cmp.Or(m.res.NewTaskSID, m.res.NewTaskID), strings.Join(paths, ", "))
	m.taskEvent(ctx, m.task.ID, fmt.Sprintf("Migrated to %s as task %s: %s", m.toName, cmp.Or(m.res.NewTaskSID, m.res.NewTaskID), m.reason))
	meta := auditMeta(m.meta())
	for _, id := range []string{m.task.ID, m.res.NewTaskID} {
		h.recordFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "migrate", Cause: m.cause,
			WorkerID: m.to, TaskID: id, Summary: summary, MetaJSON: meta})
	}
	h.recordAudit(ctx, store.AuditEvent{Action: AuditTaskMigrate, WorkerID: m.from, WorkerSID: h.workerSID(ctx, m.from),
		TaskID: m.task.ID, TaskSID: m.task.SID, Message: summary, MetaJSON: meta, Cause: &m.cause})
}

// fail undoes what was set up on B, records the attempt as failed with the reason, and
// notes it on the task, the timeline and the audit log. A's worktree is untouched.
func (m *migration) fail(ctx context.Context, stage string, cause error) error {
	h := m.h
	ctx = context.WithoutCancel(ctx)
	for i := len(m.cleanup) - 1; i >= 0; i-- {
		m.cleanup[i]()
	}
	m.res.OK, m.res.Stage, m.res.Error = false, stage, cause.Error()
	if m.n == 0 {
		m.numberAttempt(ctx)
	}
	if m.reason == "" {
		m.reason, m.category = m.why(ctx, m.task)
	}
	label := cmp.Or(m.task.SID, m.task.ID)
	detail := oneLine(fmt.Sprintf("Migration to %s failed at %s: %v", m.toName, stage, cause), 500)
	if m.res.AttemptID == "" {
		now := time.Now().UTC()
		a := store.Attempt{TaskID: m.task.ID, Attempt: m.n, WorkerID: m.to, Agent: m.task.Agent, Model: m.task.Model,
			QueuedAt: &now, StartedAt: &now, EndedAt: &now, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindMigration,
			Cause: store.AttemptCauseMigration, PrevAttemptID: m.prev.ID, Detail: detail}
		if h.taskIsSyreTicket(ctx, m.task.TicketID) {
			a.TicketID, a.Attempt = m.task.TicketID, 0
		}
		if row, err := m.s.store.UpsertAttempt(ctx, a); err == nil {
			m.res.Attempt, m.res.AttemptID = row.Attempt, row.ID
		} else {
			h.logger.Warn("migration: recording the failed attempt", "task_id", m.task.ID, "err", err)
		}
	}
	m.taskEvent(ctx, m.task.ID, detail+"; the work is still on "+m.fromName)
	summary := fmt.Sprintf("Migrating task %s from %s to %s failed at %s: %v", label, m.fromName, m.toName, stage, cause)
	meta := auditMeta(m.meta())
	h.recordFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "migrate", Cause: m.cause,
		WorkerID: m.from, TaskID: m.task.ID, Summary: oneLine(summary, 500), MetaJSON: meta})
	h.recordAudit(ctx, store.AuditEvent{Action: AuditTaskMigrateFailed, WorkerID: m.from, WorkerSID: h.workerSID(ctx, m.from),
		TaskID: m.task.ID, TaskSID: m.task.SID, Message: oneLine(summary, 500), MetaJSON: meta, Cause: &m.cause})
	return fmt.Errorf("migrating task %s failed at %s: %w", label, stage, cause)
}
