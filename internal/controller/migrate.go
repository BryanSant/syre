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

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// sessionMovePart is the Hub state of session moves: migrations (migrate.go) and
// machine switches (chat_switch.go).
type sessionMovePart struct {
	// migrating marks tasks a migration is moving; placed remembers the source
	// repositories of the checkouts migrations and machine switches restored.
	migrating migrations
	placed    placedSources
	// switches marks chats a machine switch is moving; sessionMoves are the agent session
	// files in transit (chat_switch.go).
	switches     chatSwitches
	sessionMoves sessionMoves
}

// Task migration (SYR-M7HZ5, SYR-RWCFE; docs/design/transfer-channel.md "Task
// migration"): move a task from the machine it ran on (A) to another (B) and carry on
// there. Its repos travel through the hub's shadow repos (docs/design/snapshots.md), never
// a remote and never machine to machine. MigrateTask
//
//  1. stops the session on A (a cancel with its grace period) unless it already ended;
//     an issue chat (SYR-RWCFE) is closed, after its issue's lease went to the new
//     task, so the stop does not end the issue's run;
//  2. brings each repo's state into its shadow repo: a capture of A's checkout now
//     (snapshot.Capture: the commits and the uncommitted work, one incremental bundle
//     over A's link), or, when A is not linked, the chat's latest turn the hub stored;
//  3. restores it on B (snapshot.Place): a checkout of B's repository of each repo on the
//     task's branch at exactly that HEAD with the uncommitted work uncommitted again,
//     prepared like any new checkout; an issue chat and a multi-repo task get
//     <workdir root>/.syre/checkouts/<issue>/<repo>, where an issue chat finds them, a
//     single-repo session <workdir root>/.syre/checkouts/<task>-m<n>/<repo>;
//  4. starts the agent on B in that checkout with a handoff note: what the task was doing,
//     why it moved, the files changed and the last updates; B starts a new session (a new
//     task, or a new chat of the issue);
//  5. records a new attempt (cause migration) linked to the task's previous one.
//
// A failure at any step leaves A's checkouts as they were (nothing there is touched),
// removes the checkouts made on B, records the attempt as failed with the reason, and
// leaves the old task stopped, where the user can migrate it again or requeue it; an
// issue chat's issue gets its lease back (the old chat did not stop) or is released. Each
// migration is audited (task.migrate or task.migrate.failed) and noted on the tasks'
// timelines.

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
	// last run's). Given for a task that is still running, it is recorded on the
	// attempt the stop closes (as failed with that category), so a migration that then
	// succeeds teaches a placement rule (learned_rules.go).
	Reason          string             `json:"reason,omitempty"`
	FailureCategory protocol.ErrorKind `json:"failure_category,omitempty"`
	// GraceS is the stop grace period on A (default protocol.DefaultStopGraceS).
	GraceS int `json:"grace_s,omitzero"`
}

// MovedFile is a file the moved work changed.
type MovedFile struct {
	Path   string             `json:"path"`
	Status gitutil.FileStatus `json:"status"`
}

// MigrateResult says what moved where.
type MigrateResult struct {
	OK      bool   `json:"ok"`
	TaskID  string `json:"task_id"`
	TaskSID string `json:"task_sid,omitempty"`
	From    string `json:"from"`
	To      string `json:"to"`
	// NewTaskID is the task that carries on on To; NewChatID its chat, for an issue chat.
	NewTaskID  string `json:"new_task_id,omitempty"`
	NewTaskSID string `json:"new_task_sid,omitempty"`
	NewChatID  string `json:"new_chat_id,omitempty"`
	NewChatSID string `json:"new_chat_sid,omitempty"`
	Status     string `json:"status,omitempty"` // the new task's
	// Attempt is the attempt this migration recorded (on the new task, or on the old
	// one when it failed), PrevAttemptID the one it continues.
	Attempt       int    `json:"attempt"`
	AttemptID     string `json:"attempt_id,omitempty"`
	PrevAttemptID string `json:"prev_attempt_id,omitempty"`
	// FromOffline: From was not linked, so the work carried on from the latest turn the
	// hub had stored (a newer one it never received stayed on From: Note says so).
	FromOffline bool   `json:"from_offline,omitzero"`
	Note        string `json:"note,omitempty"`
	// Branch, Head, Checkout, Committed and Uncommitted describe the first repo (the only
	// one, for most tasks); Repos has every repo.
	Branch   string `json:"branch,omitempty"`
	Head     string `json:"head,omitempty"`
	Checkout string `json:"checkout,omitempty"`
	// Workdir is where the session runs on To: the checkout, or the issue directory that
	// holds every repo's checkout.
	Workdir     string              `json:"workdir,omitempty"`
	Repos       []MigrateRepoResult `json:"repos,omitempty"`
	Committed   []MovedFile         `json:"committed,omitempty"`
	Uncommitted []MovedFile         `json:"uncommitted,omitempty"`
	// ResumeNote says why a new session started on To with the handoff note.
	ResumeNote  string `json:"resume_note,omitempty"`
	HandoffNote string `json:"handoff_note,omitempty"`
	// Stage and Error say where and why a failed migration stopped; Repo which repo.
	Stage string `json:"stage,omitempty"`
	Repo  string `json:"repo,omitempty"`
	Error string `json:"error,omitempty"`
}

// MigrateRepoResult is one repo of a migration: the state that moved (Commit: the
// snapshot of its uncommitted work, Head when there was none; Source: a capture, or the
// stored turn Seq) and its checkout on To.
type MigrateRepoResult struct {
	Repo        string                  `json:"repo"`
	Branch      string                  `json:"branch,omitempty"`
	Head        string                  `json:"head,omitempty"`
	Commit      string                  `json:"commit,omitempty"`
	Source      snapshot.StateSource    `json:"source"`
	Seq         int                     `json:"seq,omitzero"`
	Checkout    string                  `json:"checkout,omitempty"`
	Reused      bool                    `json:"reused,omitzero"`
	Stashed     string                  `json:"stashed,omitempty"`
	Committed   []MovedFile             `json:"committed,omitempty"`
	Uncommitted []MovedFile             `json:"uncommitted,omitempty"`
	Skipped     []protocol.SnapshotSkip `json:"skipped,omitempty"`
}

// MigrateStage is where a migration stopped.
type MigrateStage string

const (
	migrateStageStop    MigrateStage = "stop"
	migrateStageCapture MigrateStage = "capture"
	migrateStageRestore MigrateStage = "restore"
	migrateStageStart   MigrateStage = "start"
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

// placedSources remembers the repository on a machine each checkout a migration or a
// machine switch restored was cloned from, for the work's bindings there until the
// machine reports a checkout of the repo (a repo without a remote has no other source).
type placedSources struct {
	mu      sync.Mutex
	sources map[string]string
}

func placedKey(workerID, workID, repo string) string {
	return workerID + "\x00" + workID + "\x00" + repo
}

func (p *placedSources) set(workerID, workID, repo, path string) {
	if path == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sources == nil {
		p.sources = map[string]string{}
	}
	p.sources[placedKey(workerID, workID, repo)] = path
}

// get is the source of the checkout restored for work's repo on workerID ("" none).
func (p *placedSources) get(workerID, workID, repo string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sources[placedKey(workerID, workID, repo)]
}

// handleMigrateTask is POST /api/tasks/{id}/migrate.
func (s *Server) handleMigrateTask(w http.ResponseWriter, r *http.Request) {
	var req MigrateRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := s.service.MigrateTask(r.Context(), r.PathValue("id"), req)
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
	case errors.Is(err, errMigrateRefused):
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "result": res})
	default:
		hubapi.WriteJSON(w, http.StatusOK, res)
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
	res := MigrateResult{TaskID: t.ID, TaskSID: t.SID, From: from, To: to}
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
	case h.mods.snapshots == nil:
		return res, refuse("this hub keeps no shadow repos, which a migration moves the work through")
	}
	var chat *store.ChatSession
	var issue *store.Issue
	if cs, err := s.store.GetChatSessionByTaskID(ctx, t.ID); err == nil {
		tk, terr := s.store.GetIssue(ctx, cs.IssueID)
		switch {
		case cs.QuestionID != "" || cs.ForkOf != "":
			return res, refuse("task %s is a side conversation; it does not migrate", t.SID)
		case cs.IssueID == "" || terr != nil:
			return res, refuse("task %s runs as an agent chat without an issue; switch the chat to another machine instead", t.SID)
		case tk.Status == store.IssueStatusDone:
			return res, refuse("issue %s is done", tk.SID)
		case tk.Lease != nil && tk.Lease.TaskID != "" && tk.Lease.TaskID != t.ID:
			return res, refuse("issue %s is now run by another task (%s); migrate that one", tk.SID, tk.Lease.TaskID)
		}
		chat, issue = &cs, &tk
	}
	if _, err := s.store.GetWorker(ctx, to); err != nil {
		return res, refuse("no machine %s", req.To)
	}
	if !h.IsWorkerConnected(to) {
		return res, refuse("machine %s is not connected", h.workerLabel(ctx, to))
	}
	fromOnline := h.IsWorkerConnected(from)
	if !fromOnline && chat == nil {
		return res, refuse("machine %s is not connected, and only an issue chat's work moves from an offline machine (the hub keeps its turns)", h.workerLabel(ctx, from))
	}
	if err := h.migrationHold(ctx, t, to); err != nil {
		return res, err
	}
	if chat != nil {
		a, ok := h.lookupAccount(ctx, to, chat.Agent, "")
		if !ok || !a.ChatSupported {
			return res, refuse("machine %s has no %s account that can chat", h.workerLabel(ctx, to), chat.Agent)
		}
	}
	if !h.migrating.begin(t.ID) {
		return res, refuse("task %s is already being migrated", t.SID)
	}
	defer h.migrating.end(t.ID)

	// From here a migration runs to its end (each step has its own deadline): a caller
	// that goes away (a closed tab cancels the request) must not leave the session
	// stopped on A and not started on B. Only the hub's shutdown cancels it.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()
	ctx = audit.WithDefaultActor(ctx, "system", audit.SourceWS)
	m := &migration{s: s, h: h, req: req, task: t, from: from, to: to, res: &res, chat: chat, issue: issue, fromOnline: fromOnline,
		fromName: h.workerLabel(ctx, from), toName: h.workerLabel(ctx, to), cause: cause.From(ctx)}
	if !fromOnline {
		// Nothing is stopped there: what moves is what the hub has.
		if _, err := m.repoStates(ctx, false); err != nil {
			return res, refuse("machine %s is not connected and %v", m.fromName, err)
		}
	}
	if chat != nil {
		if err := m.takeLease(ctx); err != nil {
			return res, err
		}
	}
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
	fromOnline       bool
	cause            store.Cause
	prev             store.Attempt // the attempt this one continues (zero: none)
	n                int           // this attempt's number
	res              *MigrateResult
	reason           string
	category         protocol.ErrorKind
	repos            []*migrateRepo
	capture          snapshot.Capture
	placed           []snapshot.RestoredRepo
	// stopped: this migration stopped a live session on A.
	stopped bool

	// An issue chat: its chat and issue, the issue's state before the migration took
	// its lease, and the ids of the task and chat that carry on on B.
	chat         *store.ChatSession
	issue        *store.Issue
	priorStatus  string
	priorLeased  bool // the lease was the old task's
	leaseTaken   bool
	newTaskID    string
	newTaskSID   string
	newChatID    string
	newChatSID   string
	chatStopSeen bool // the old chat stopped (or was not running)
}

// migrateRepo is one repo of the task: where it was on A and the state that moves.
type migrateRepo struct {
	name   string // the repo's name (the binding's, else A's checkout directory's)
	repoID string
	dir    string // A's checkout
	source string // the repository on A it was cloned from ("" unknown)
	base   string // the commit the task started from
	branch string // the checkout's branch as the hub recorded it
	state  snapshot.RepoState
	committed,
	uncommitted []MovedFile
}

func (m *migration) numberAttempt(ctx context.Context) {
	m.prev, m.n = m.h.migrationAttemptNumber(ctx, m.task)
	m.res.Attempt, m.res.PrevAttemptID = m.n, m.prev.ID
}

// migrationAttemptNumber is the task's latest attempt (its issue's, for an issue
// task) and the number the migration's attempt gets.
func (h *Hub) migrationAttemptNumber(ctx context.Context, t store.Task) (store.Attempt, int) {
	var rows []store.Attempt
	if h.taskIsSyreIssue(ctx, t.IssueID) {
		rows, _ = h.store.ListAttempts(ctx, t.IssueID, "")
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

// takeLease hands the issue's lease to the task that will carry the chat on on B
// before anything else happens: the old chat's stop then no longer drives the issue
// (its events only count for the lease's task), and the scheduler cannot start the
// issue again meanwhile.
func (m *migration) takeLease(ctx context.Context) error {
	h, tk := m.h, m.issue
	var err error
	if m.newTaskSID, err = h.store.NewSID(ctx, ids.Task); err != nil {
		return err
	}
	if m.newChatSID, err = h.store.NewSID(ctx, ids.Chat); err != nil {
		return err
	}
	m.newTaskID, m.newChatID = ids.UUID(), ids.UUID()
	m.priorStatus = tk.Status
	m.priorLeased = tk.Lease != nil && tk.Lease.TaskID == m.task.ID
	updated, ok, err := h.store.MoveIssueLease(ctx, tk.ID, m.task.ID, m.to, m.newTaskID, store.IssueStatusRunning, time.Now(), h.issueLeaseTTL(ctx))
	if err != nil {
		return err
	}
	if !ok {
		return refuse("issue %s was taken by another run meanwhile", tk.SID)
	}
	m.leaseTaken = true
	*m.issue = updated
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	return nil
}

// renewLease keeps the moved lease alive while the repos move (B's heartbeat renews it
// once the new chat runs there).
func (m *migration) renewLease(ctx context.Context) {
	if !m.leaseTaken {
		return
	}
	_, _ = m.h.store.RenewLeases(ctx, m.to, []string{m.issue.ID}, time.Now(), m.h.issueLeaseTTL(ctx)) //nolint:errcheck // a lapsed renewal is retried on the next step
}

// giveBackLease undoes takeLease after a failure: the lease goes back to the old task
// when its chat never stopped, else the issue is released (to failed when it was
// running: its run was stopped and did not carry on).
func (m *migration) giveBackLease(ctx context.Context) {
	if !m.leaseTaken {
		return
	}
	h, tk := m.h, m.issue
	var (
		updated store.Issue
		err     error
	)
	switch {
	case m.priorLeased && !m.chatStopSeen:
		updated, _, err = h.store.MoveIssueLease(ctx, tk.ID, m.newTaskID, m.from, m.task.ID, m.priorStatus, time.Now(), h.issueLeaseTTL(ctx))
	default:
		next := m.priorStatus
		if next == store.IssueStatusRunning || next == store.IssueStatusAwaitingDecision {
			next = store.IssueStatusFailed
		}
		updated, _, err = h.store.ReleaseIssue(ctx, tk.ID, next)
	}
	if err != nil {
		h.logger.Warn("migration: giving the issue back", "issue_id", tk.ID, "err", err)
		return
	}
	m.leaseTaken = false
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
}

func (m *migration) run(ctx context.Context) error {
	h, t := m.h, m.task
	defer func() { h.mods.snapshots.Release(context.WithoutCancel(ctx), m.capture) }()

	// 1. Stop the session on A.
	if m.chat != nil {
		stopped, err := m.stopChat(ctx)
		if err != nil {
			return m.fail(ctx, migrateStageStop, "", err)
		}
		t = stopped
	} else if !protocol.IsTerminalTaskStatus(t.Status) {
		stopped, err := m.stop(ctx)
		if err != nil {
			return m.fail(ctx, migrateStageStop, "", err)
		}
		t, m.stopped = stopped, true
	} else if fresh, err := m.s.store.GetTask(ctx, t.ID); err == nil {
		t = fresh
	}
	m.task = t
	// The attempt it continues: read after the stop, which recorded the run's outcome.
	m.numberAttempt(ctx)
	m.recordStopCategory(ctx)
	m.reason, m.category = m.why(t)

	// 2. Each repo's state, in the hub's shadow repo.
	repo, err := m.repoStates(ctx, m.fromOnline && h.IsWorkerConnected(m.from))
	if err != nil {
		return m.fail(ctx, migrateStageCapture, repo, err)
	}
	first := m.repos[0]
	m.res.Branch, m.res.Head = first.branch, first.state.Head
	m.res.Committed, m.res.Uncommitted = first.committed, first.uncommitted
	m.renewLease(ctx)

	// 3. The checkouts on B, every repo or none.
	place := snapshot.PlaceRequest{Machine: m.to, Dir: m.checkoutDir()}
	for _, r := range m.repos {
		place.Repos = append(place.Repos, snapshot.PlaceRepo{RepoID: r.repoID, Repo: r.name, Target: r.state.Commit,
			Base: cmp.Or(r.base, r.state.Base), Branch: r.branch})
	}
	placed, err := h.mods.snapshots.Place(ctx, place)
	if err != nil {
		return m.fail(ctx, migrateStageRestore, "", err)
	}
	m.placed = placed
	for i, p := range placed {
		r := m.repos[i]
		if m.chat != nil {
			h.placed.set(m.to, m.issue.ID, r.name, p.Source)
		}
		m.res.Repos = append(m.res.Repos, MigrateRepoResult{Repo: r.name, Branch: r.branch, Head: r.state.Head, Commit: r.state.Commit,
			Source: r.state.Source, Seq: r.state.Seq, Checkout: p.Path, Reused: p.Reused, Stashed: p.Stashed,
			Committed: r.committed, Uncommitted: r.uncommitted, Skipped: r.state.Skipped})
	}
	m.res.Checkout = placed[0].Path
	m.res.Workdir = m.res.Checkout
	if m.chat != nil || len(m.repos) > 1 {
		m.res.Workdir = parentDirOf(placed[0].Path) // the issue's (or task's) folder of checkouts
	}
	m.renewLease(ctx)

	// 4. Start on B.
	// The session starts anew with the handoff note: a migration moves a run (a new task,
	// a new chat of the issue); a chat moved in place is a machine switch (chat_switch.go),
	// which takes the agent's own session along where it can.
	m.res.ResumeNote = t.Agent + " starts a new session on " + m.toName + " with the handoff note"
	note := m.handoffNote(ctx, t, m.repos)
	m.res.HandoffNote = note
	if m.chat != nil {
		err = m.startChat(ctx, t, note)
	} else {
		err = m.start(ctx, t, note)
	}
	if err != nil {
		return m.fail(ctx, migrateStageStart, "", err)
	}
	m.succeeded(ctx)
	return nil
}

// repoStates resolves the task's repos and brings each one's state into its shadow repo:
// a capture of A's checkouts when capture is set, else the latest turn of the chat the
// hub stored. On failure it names the repo ("" for all).
func (m *migration) repoStates(ctx context.Context, capture bool) (string, error) {
	h := m.h
	sources := migrationSources(m.task)
	if len(sources) == 0 {
		return "", errors.New("the task has no checkout on " + m.fromName)
	}
	m.repos = m.repos[:0]
	for _, r := range sources {
		repo, ok := h.workRepo(ctx, m.task, r.name, r.source, r.dir)
		if !ok {
			return r.name, fmt.Errorf("the hub knows no repo for %s; add it to a project to migrate it", r.dir)
		}
		r.repoID, r.name = repo.ID, cmp.Or(r.name, repo.Name)
		m.repos = append(m.repos, r)
	}
	var states map[string]snapshot.RepoState
	if capture {
		req := snapshot.CaptureRequest{Machine: m.from}
		for _, r := range m.repos {
			req.Repos = append(req.Repos, snapshot.CaptureRepo{RepoID: r.repoID, Repo: r.name, Dir: r.dir})
			if r.base != "" {
				req.Have = append(req.Have, r.base)
			}
		}
		c, err := h.mods.snapshots.Capture(ctx, req)
		if err != nil {
			return "", err
		}
		m.capture = c
		states = statesByRepo(c.Repos)
	} else {
		if m.chat == nil {
			return "", errors.New("the hub keeps no snapshots of a task's work outside a chat")
		}
		got, pending, err := h.mods.snapshots.Latest(ctx, []string{m.chat.ID})
		if err != nil {
			return "", err
		}
		states = statesByRepo(got)
		m.res.FromOffline = true
		if pending {
			m.res.Note = "the newest turn of the chat had not reached the hub; its changes stayed on " + m.fromName
		}
	}
	for _, r := range m.repos {
		st, ok := states[r.repoID]
		if !ok {
			return r.name, fmt.Errorf("the hub has no snapshot of %s's work", r.name)
		}
		r.state = st
		r.branch = cmp.Or(st.Branch, r.branch)
		if r.branch == "" && m.issue != nil {
			r.branch = h.issueBranch(ctx, *m.issue)
		}
		if r.branch == "" {
			return r.name, fmt.Errorf("%s has a detached HEAD; check out a branch to migrate it", r.dir)
		}
		base := cmp.Or(r.base, st.Base)
		committed, err := h.mods.snapshots.Changes(ctx, r.repoID, base, st.Head)
		if err != nil {
			return r.name, err
		}
		uncommitted, err := h.mods.snapshots.Changes(ctx, r.repoID, st.Head, st.Commit)
		if err != nil {
			return r.name, err
		}
		r.committed, r.uncommitted = movedFiles(committed), movedFiles(uncommitted)
	}
	return "", nil
}

func statesByRepo(states []snapshot.RepoState) map[string]snapshot.RepoState {
	out := make(map[string]snapshot.RepoState, len(states))
	for _, s := range states {
		out[s.RepoID] = s
	}
	return out
}

func movedFiles(changes []gitutil.FileChange) []MovedFile {
	out := make([]MovedFile, 0, len(changes))
	for _, c := range changes {
		out = append(out, MovedFile{Path: c.Path, Status: c.Status})
	}
	return out
}

// workRepo is the repo of a task's checkout (named name, at dir on the task's machine,
// cloned from source there): its issue's bound repo of that name, the task's repo, the
// repo whose checkout source (or dir) is on the machine, or the project's repo of that
// name.
func (h *Hub) workRepo(ctx context.Context, t store.Task, name, source, dir string) (store.Repo, bool) {
	if t.IssueID != "" {
		if bindings, err := h.store.ListIssueRepoBindings(ctx, t.IssueID); err == nil {
			for _, b := range bindings {
				if repo, err := h.store.GetRepo(ctx, b.RepoID); err == nil && (name == "" || repo.Name == name || len(bindings) == 1) {
					return repo, true
				}
			}
		}
	}
	if t.RepoID != "" {
		if repo, err := h.store.GetRepo(ctx, t.RepoID); err == nil {
			return repo, true
		}
	}
	for _, d := range []string{source, dir} {
		if repo, ok := h.repoForPath(ctx, t.WorkerID, d); ok {
			return repo, true
		}
	}
	if name != "" && t.ProjectID != "" {
		if repos, err := h.store.ListRepos(ctx, t.ProjectID); err == nil {
			for _, repo := range repos {
				if repo.Name == name {
					return repo, true
				}
			}
		}
	}
	return store.Repo{}, false
}

// checkoutDir names the folder the checkouts go into on B: an issue chat's issue, the
// issue (else the task) of a multi-repo task, else <task sid>-m<n>.
func (m *migration) checkoutDir() string {
	switch {
	case m.chat != nil:
		return m.issue.SID
	case len(m.repos) > 1:
		if tk, err := m.s.store.GetIssue(context.Background(), m.task.IssueID); err == nil && tk.SID != "" {
			return tk.SID
		}
		return cmp.Or(m.task.SID, m.task.ID)
	}
	return migrationCheckoutName(m.task, m.n)
}

// migrationCheckoutName names a single-repo session's checkout directory on B after the
// task and the attempt.
func migrationCheckoutName(t store.Task, n int) string {
	return fmt.Sprintf("%s-m%d", cmp.Or(t.SID, t.ID), n)
}

// parentDirOf is a machine's path's folder (a machine's paths use its own separators).
func parentDirOf(p string) string {
	i := strings.LastIndexAny(p, `/\`)
	if i <= 0 {
		return p
	}
	return p[:i]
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
	m.stoppingEvent(ctx)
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

func (m *migration) stoppingEvent(ctx context.Context) {
	ev := store.TaskEvent{TaskID: m.task.ID, Kind: "control", Message: "Stopping to migrate to " + m.toName, CreatedAt: time.Now().UTC()}
	if id, err := m.h.store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	m.h.broadcastFleetUpdate(protocol.FleetKindEvent, ev)
}

// stopChat stops an issue chat on A: its turn is cancelled (with the grace period) and
// its engine closed (an offline A's chat is marked stopped). The issue's lease is the new
// task's already, so the chat's own events no longer move the issue: the old task is
// ended here, and its open attempt closed (as canceled, or failed with the request's
// failure category).
func (m *migration) stopChat(ctx context.Context) (store.Task, error) {
	h, t := m.h, m.task
	cs := *m.chat
	if cur, err := h.store.GetChatSession(ctx, cs.ID); err == nil {
		cs = cur
	}
	grace := protocol.NormalizeStopGraceS(cmp.Or(m.req.GraceS, protocol.DefaultStopGraceS))
	live := !protocol.IsTerminalTaskStatus(t.Status)
	busy := cs.Status.Busy() || cs.Status == protocol.ChatStatusSuspended
	if live || busy {
		m.stoppingEvent(ctx)
		if _, err := h.stopChatWithGrace(cause.With(ctx, m.cause), cs, grace, false); err != nil {
			return t, err
		}
	}
	if busy {
		deadline := time.Now().Add(time.Duration(grace)*time.Second + migrateStopSlack)
		for {
			cur, err := h.store.GetChatSession(ctx, cs.ID)
			if err == nil && !cur.Status.Busy() && cur.Status != protocol.ChatStatusSuspended {
				break
			}
			if time.Now().After(deadline) {
				return t, fmt.Errorf("the chat on %s did not stop within %ds", m.fromName, grace+int(migrateStopSlack.Seconds()))
			}
			select {
			case <-ctx.Done():
				return t, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	m.chatStopSeen = true
	if live {
		m.stopped = true
		h.setPendingCause(t.ID, protocol.TaskStatusCanceled, m.cause)
		if _, err := h.setTaskStatus(ctx, t.ID, protocol.TaskStatusCanceled, "Stopped to migrate to "+m.toName, "", nil, m.cause); err != nil {
			h.logger.Warn("migration: ending the old chat task", "task_id", t.ID, "err", err)
		}
	}
	m.closeChatAttempt(ctx)
	if cur, err := h.store.GetTask(ctx, t.ID); err == nil {
		return cur, nil
	}
	return t, nil
}

// closeChatAttempt closes the old chat's open attempt on the issue.
func (m *migration) closeChatAttempt(ctx context.Context) {
	h := m.h
	rows, err := h.store.ListAttempts(ctx, m.issue.ID, "")
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.TaskID != m.task.ID || (r.Status != "" && r.Status != store.AttemptAwaitingDecision) {
			continue
		}
		now := time.Now().UTC()
		a := store.Attempt{IssueID: m.issue.ID, TaskID: m.task.ID, Attempt: r.Attempt, EndedAt: &now,
			Status: store.AttemptCanceled, FailureCategory: protocol.ErrKindCanceled,
			Detail: textutil.Clip("Stopped to migrate to "+m.toName, 500)}
		if cat := m.req.FailureCategory; cat != "" {
			a.Status, a.FailureCategory = store.AttemptFailed, cat
		}
		if _, err := h.store.UpsertAttempt(ctx, a); err != nil {
			h.logger.Warn("migration: closing the chat's attempt", "issue_id", m.issue.ID, "attempt", r.Attempt, "err", err)
			continue
		}
		h.attemptEnded(ctx, m.issue.ID, m.task.ID, r.Attempt)
	}
}

// recordStopCategory stores the request's failure category on the attempt the stop of
// a still-running PTY session closed (it closed as canceled), so the learned-rule check
// (learned_rules.go) sees the failure the migration moved away from. An issue chat's
// attempt is closed with it already (closeChatAttempt).
func (m *migration) recordStopCategory(ctx context.Context) {
	cat := m.req.FailureCategory
	if cat == "" || !m.stopped || m.chat != nil || m.prev.ID == "" || m.prev.TaskID != m.task.ID {
		return
	}
	if m.prev.Status != store.AttemptCanceled && m.prev.Status != "" {
		return // the run ended on its own, with its own outcome
	}
	now := time.Now().UTC()
	a := store.Attempt{IssueID: m.prev.IssueID, TaskID: m.prev.TaskID, Attempt: m.prev.Attempt,
		Status: store.AttemptFailed, FailureCategory: cat, Detail: textutil.Clip("Stopped to migrate to "+m.toName+" after "+string(cat), 500)}
	if m.prev.EndedAt == nil {
		a.EndedAt = &now
	}
	row, err := m.h.store.UpsertAttempt(ctx, a)
	if err != nil {
		m.h.logger.Warn("migration: recording the failure category", "attempt_id", m.prev.ID, "err", err)
		return
	}
	m.prev = row
	m.h.attemptEnded(ctx, row.IssueID, row.TaskID, row.Attempt)
}

// why is the reason and the failure category the migration records.
func (m *migration) why(t store.Task) (string, protocol.ErrorKind) {
	category := m.req.FailureCategory
	if category == "" && t.Status == protocol.TaskStatusFailed {
		if d := taskDigest(t); d != nil && d.Failure != nil {
			category = d.Failure.Category
		}
	}
	// The attempt records the failure as soon as the run ends; the task's own status can
	// trail it by a moment. A move in between still says why the run failed.
	if category == "" && m.prev.Status == store.AttemptFailed {
		category = m.prev.FailureCategory
	}
	reason := strings.TrimSpace(m.req.Reason)
	if reason == "" {
		switch {
		case category != "":
			reason = "the run on " + m.fromName + " failed with " + string(category)
		case !m.fromOnline:
			reason = m.fromName + " is offline"
		default:
			reason = cause.DescribeActor(m.cause) + " moved it"
		}
	}
	return textutil.Clip(reason, 300), category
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

// migrationSources are the task's checkouts on A (one per repo), the commits they
// started from and their branches.
func migrationSources(t store.Task) []*migrateRepo {
	var out []*migrateRepo
	for _, wt := range t.Checkouts {
		if wt.Path != "" {
			out = append(out, &migrateRepo{name: wt.RepoName, dir: wt.Path, source: wt.SourcePath, base: wt.BaseSHA, branch: wt.Branch})
		}
	}
	if len(out) == 0 && t.EffectiveDir != "" {
		out = append(out, &migrateRepo{dir: t.EffectiveDir, branch: t.Branch})
	}
	if len(out) == 1 && out[0].base == "" && t.GitSummaryJSON != "" {
		var gs protocol.GitSummary
		if json.Unmarshal([]byte(t.GitSummaryJSON), &gs, protocol.JSONOptions) == nil {
			out[0].base = gs.BaseSHA
		}
	}
	return out
}

// handoffNote is the prompt the agent on B starts with.
func (m *migration) handoffNote(ctx context.Context, t store.Task, repos []*migrateRepo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are continuing task %s, which moved from machine %s to %s.\n", cmp.Or(t.SID, t.ID), m.fromName, m.toName)
	fmt.Fprintf(&b, "Why it moved: %s.\n", m.reason)
	if m.category != "" {
		fmt.Fprintf(&b, "Failure category of the last run: %s.\n", m.category)
	}
	if m.res.FromOffline {
		b.WriteString("The work is as the hub last had it, at the end of the chat's latest turn it stored")
		if m.res.Note != "" {
			b.WriteString(" (" + m.res.Note + ")")
		}
		b.WriteString(".\n")
	}
	if p := strings.TrimSpace(t.Prompt); p != "" {
		fmt.Fprintf(&b, "\nThe task was:\n%s\n", textutil.EllipsizeRunes(p, 4000))
	}
	restored := func(r *migrateRepo) string {
		if len(r.uncommitted) > 0 {
			return ", with the uncommitted changes restored (none are staged)"
		}
		return ""
	}
	if len(repos) == 1 {
		r := repos[0]
		fmt.Fprintf(&b, "\nYour work tree is on branch %s at %s%s.\n", r.branch, gitutil.ShortSHA(r.state.Head), restored(r))
		if len(r.committed) > 0 || len(r.uncommitted) > 0 {
			b.WriteString("\nFiles changed so far:\n")
			writeFiles(&b, "committed", r.committed)
			writeFiles(&b, "uncommitted", r.uncommitted)
		}
		writeSkipped(&b, r)
	} else {
		fmt.Fprintf(&b, "\nYour work is in %d repos, each a checkout in its own directory:\n", len(repos))
		for _, r := range repos {
			fmt.Fprintf(&b, "- %s: branch %s at %s%s\n", r.name, r.branch, gitutil.ShortSHA(r.state.Head), restored(r))
		}
		for _, r := range repos {
			if len(r.committed) > 0 || len(r.uncommitted) > 0 {
				fmt.Fprintf(&b, "\nFiles changed so far in %s:\n", r.name)
				writeFiles(&b, "committed", r.committed)
				writeFiles(&b, "uncommitted", r.uncommitted)
			}
			writeSkipped(&b, r)
		}
	}
	if lines := m.lastUpdates(ctx, t); len(lines) > 0 {
		b.WriteString("\nThe last updates from the previous session:\n")
		for _, l := range lines {
			b.WriteString("- " + l + "\n")
		}
	}
	if s := strings.TrimSpace(t.Summary); s != "" {
		fmt.Fprintf(&b, "\nIts last summary: %s\n", textutil.Clip(s, 600))
	}
	b.WriteString("\nPick up where it left off: check the work tree, don't redo finished work, and carry on with the task.\n")
	return b.String()
}

// writeSkipped names the files too large to move.
func writeSkipped(b *strings.Builder, r *migrateRepo) {
	if len(r.state.Skipped) == 0 {
		return
	}
	names := make([]string, 0, len(r.state.Skipped))
	for _, sk := range r.state.Skipped {
		names = append(names, sk.Path)
	}
	fmt.Fprintf(b, "- too large to move, left behind on the old machine: %s\n", strings.Join(names, ", "))
}

// migrateNoteFiles caps the files listed per kind in a handoff note.
const migrateNoteFiles = 40

func writeFiles(b *strings.Builder, kind string, files []MovedFile) {
	if len(files) == 0 {
		return
	}
	parts := make([]string, 0, min(len(files), migrateNoteFiles))
	for i, f := range files {
		if i == migrateNoteFiles {
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", f.Path, f.Status))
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
// calls, file edits and summaries (an issue chat's: its messages and tool calls),
// oldest first.
func (m *migration) lastUpdates(ctx context.Context, t store.Task) []string {
	var out []string
	add := func(kind, msg string) {
		msg = textutil.Clip(strings.TrimSpace(msg), 200)
		if msg == "" || (len(out) > 0 && strings.HasSuffix(out[len(out)-1], msg)) {
			return
		}
		out = append(out, kind+": "+msg)
	}
	if evs, err := m.h.store.ListLatestEvents(ctx, t.ID, 1000); err == nil {
		for _, e := range evs {
			switch e.Kind {
			case "milestone", "tool_call", "file_edit", "summary", "waiting_input", "error":
				add(strings.ReplaceAll(e.Kind, "_", " "), e.Message)
			}
		}
	}
	if m.chat != nil {
		if evs, err := m.h.store.ListChatEventsBefore(ctx, m.chat.ID, 0, 5000); err == nil {
			for _, e := range evs {
				var ev protocol.AgentChatEvent
				if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) != nil {
					continue
				}
				switch {
				case ev.Kind == protocol.EventMessage:
					add("message", ev.Text)
				case ev.Kind == protocol.EventToolCall && ev.ToolCall != nil && ev.ToolCall.Status == protocol.ToolCompleted:
					add("tool call", ev.ToolCall.Title)
				case ev.Kind == protocol.EventError && ev.Error != nil:
					add("error", ev.Error.Message)
				}
			}
		}
	}
	if len(out) > migrateNoteUpdates {
		out = out[len(out)-migrateNoteUpdates:]
	}
	return out
}

// checkoutsOnTarget are the new task's checkouts on B.
func (m *migration) checkoutsOnTarget() []store.TaskCheckout {
	out := make([]store.TaskCheckout, 0, len(m.repos))
	for i, r := range m.repos {
		wt := store.TaskCheckout{RepoName: r.name, Branch: r.branch, BaseSHA: cmp.Or(r.base, r.state.Base)}
		if i < len(m.placed) {
			wt.SourcePath, wt.Path = m.placed[i].Source, m.placed[i].Path
		}
		out = append(out, wt)
	}
	return out
}

// newAttempt is the attempt row the migration opens for the new task.
func (m *migration) newAttempt(ctx context.Context, old store.Task, nt store.Task, chatID, accountID string) {
	now := time.Now().UTC()
	a := store.Attempt{
		TaskID: nt.ID, ChatID: chatID, Attempt: m.n, WorkerID: m.to, AccountID: accountID, Agent: nt.Agent, Model: nt.Model,
		QueuedAt: &now, StartedAt: &now,
		Cause: store.AttemptCauseMigration, PrevAttemptID: m.prev.ID,
		Detail: textutil.Clip(fmt.Sprintf("Migrated from %s (%s): %s", m.fromName, cmp.Or(old.SID, old.ID), m.reason), 500),
	}
	if m.h.taskIsSyreIssue(ctx, old.IssueID) {
		a.IssueID, a.Attempt = old.IssueID, 0 // the issue's next number
	}
	if row, err := m.s.store.UpsertAttempt(ctx, a); err == nil {
		m.res.Attempt, m.res.AttemptID = row.Attempt, row.ID
	} else {
		m.h.logger.Warn("migration: recording the attempt failed", "task_id", nt.ID, "err", err)
	}
	m.taskEvent(ctx, nt.ID, fmt.Sprintf("Migrated from %s (task %s): %s", m.fromName, cmp.Or(old.SID, old.ID), m.reason))
}

// start dispatches the task again on B in the new checkout (or, for several repos, the
// directory that holds them), recording the attempt as soon as the task row exists.
func (m *migration) start(ctx context.Context, old store.Task, note string) error {
	var orig protocol.TaskStartPayload
	if spec, err := m.s.store.GetTaskStartSpec(ctx, old.ID); err == nil && spec.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(spec.PayloadJSON), &orig, protocol.JSONOptions) //nolint:errcheck // a spec that does not parse keeps the defaults
	}
	useCheckout := false
	req := fleetapi.DispatchRequest{
		WorkerSelector: fleetapi.WorkerSelector{WorkerID: m.to},
		ProjectID:      old.ProjectID,
		RepoID:         old.RepoID,
		IssueID:        old.IssueID,
		SessionKind:    old.SessionKind,
		Title:          cmp.Or(old.Title, textutil.Clip(old.Prompt, 80)),
		Agent:          old.Agent,
		Model:          old.Model,
		RepoPath:       m.res.Workdir,
		Branch:         m.res.Branch,
		UseCheckout:    &useCheckout,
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
	onCreated := func(ctx context.Context, nt store.Task) {
		m.res.NewTaskID, m.res.NewTaskSID = nt.ID, nt.SID
		if len(m.repos) > 1 {
			if err := m.s.store.UpdateTaskCheckouts(ctx, nt.ID, m.checkoutsOnTarget()); err != nil {
				m.h.logger.Warn("migration: recording the new task's checkouts", "task_id", nt.ID, "err", err)
			}
		}
		m.newAttempt(ctx, old, nt, "", "")
	}
	res, err := m.s.dispatchTask(cause.With(ctx, m.cause), req, onCreated)
	if err != nil {
		if res.TaskID != "" || m.res.NewTaskID != "" {
			// The row exists but the start failed: it must not run later.
			id := cmp.Or(res.TaskID, m.res.NewTaskID)
			_, _ = m.h.setTaskStatus(ctx, id, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), "", nil, m.cause) //nolint:errcheck // the start's error is the one reported
			m.closeAttempt(ctx, id, err)
		}
		return err
	}
	m.res.NewTaskID, m.res.NewTaskSID, m.res.Status = res.TaskID, res.TaskSID, res.Status
	if res.WorkerID != m.to {
		// Pinned to B but not placed: it waits in B's queue; the checkout is ready.
		m.res.Status = cmp.Or(res.Status, protocol.TaskStatusQueued)
	}
	if old.IssueID != "" && isDirectIssueSession(old) {
		if _, err := m.h.startDirectIssue(ctx, res.TaskID, old.IssueID); err != nil {
			m.h.logger.Warn("migration: moving the issue to running", "issue_id", old.IssueID, "err", err)
		}
	}
	return nil
}

// startChat opens the issue's chat again on B, in the moved checkouts, with the handoff
// note as its first message: a new task (the lease's, taken by takeLease) and a new chat
// of the issue, and the issue's next attempt (cause migration).
func (m *migration) startChat(ctx context.Context, old store.Task, note string) error {
	h, tk, oldCS := m.h, m.issue, m.chat
	now := time.Now().UTC()
	cs := store.ChatSession{
		ID: m.newChatID, SID: m.newChatSID, Title: oldCS.Title, Backend: store.ChatBackendAgent, WorkerID: m.to,
		Agent: oldCS.Agent, Model: oldCS.Model, Effort: oldCS.Effort, FleetTools: oldCS.FleetTools,
		ProjectID: tk.ProjectID, TaskID: m.newTaskID, IssueID: tk.ID, Status: protocol.ChatStatusStarting, CreatedAt: now, UpdatedAt: now,
		// The account is the old machine's; B uses its own for the agent, in a new session.
	}
	h.resolveChatTarget(ctx, &cs)
	if h.issueApprovalPolicy(ctx, tk.ID) != store.AutonomyApprovalAsk {
		var acct *protocol.AgentAccount
		if a, ok := h.lookupAccount(ctx, m.to, cs.Agent, cs.AccountID); ok {
			acct = &a
		}
		sandboxed := false
		if w, err := h.store.GetWorker(ctx, m.to); err == nil {
			sandboxed = w.PermissionMode == store.PermissionSandboxed
		}
		if mode := issueApprovalMode(cs.Agent, sandboxed, acct); mode != "" {
			cs.ApprovalMode = mode
		}
	}
	h.initNotesCursor(ctx, &cs)
	startedAt := now
	task := store.Task{
		ID: m.newTaskID, SID: m.newTaskSID, WorkerID: m.to, ProjectID: old.ProjectID, RepoID: old.RepoID,
		Agent: cs.Agent, Model: cs.Model, SessionKind: "chat", Branch: m.res.Branch, Mode: "chat", Origin: old.Origin,
		PermissionMode: old.PermissionMode, OrphanPolicy: old.OrphanPolicy, Prompt: note, Status: protocol.TaskStatusRunning,
		ParentChatID: cs.ID, Title: old.Title, IssueID: tk.ID, IssueTitle: old.IssueTitle, Cause: &m.cause,
		Workdir: m.res.Workdir, EffectiveDir: m.res.Workdir, WorkKey: old.WorkKey, WorkKind: old.WorkKind,
		CreatedAt: now, StartedAt: &startedAt,
	}
	if err := h.store.CreateTask(ctx, task); err != nil {
		return fmt.Errorf("create the task on %s: %w", m.toName, err)
	}
	m.res.NewTaskID, m.res.NewTaskSID = task.ID, task.SID
	if err := h.store.UpdateTaskCheckouts(ctx, task.ID, m.checkoutsOnTarget()); err != nil {
		h.logger.Warn("migration: recording the new task's checkouts", "task_id", task.ID, "err", err)
	}
	if err := h.store.CreateChatSession(ctx, cs); err != nil {
		_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), "", nil, m.cause) //nolint:errcheck // the create's error is the one reported
		return fmt.Errorf("create the chat on %s: %w", m.toName, err)
	}
	m.res.NewChatID, m.res.NewChatSID = cs.ID, cs.SID
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
	m.newAttempt(ctx, old, task, cs.ID, cs.AccountID)
	if err := h.sendAgentChat(cause.With(ctx, m.cause), cs, hubchat.SendRequest{SessionID: cs.ID, Content: note}); err != nil {
		_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), "", nil, m.cause) //nolint:errcheck // the send's error is the one reported
		m.closeAttempt(ctx, task.ID, err)
		h.closeChat(ctx, cs.ID)
		return err
	}
	m.res.Status = protocol.TaskStatusRunning
	if nt, err := h.store.GetTask(ctx, task.ID); err == nil {
		h.recordTaskTransition(ctx, nt, "", m.cause, "migrated issue "+tk.SID+" to "+m.toName)
		h.broadcastFleetUpdate(protocol.FleetKindTask, nt)
	}
	if cur, err := h.store.GetIssue(ctx, tk.ID); err == nil {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, cur)
	}
	return nil
}

// closeAttempt marks the new task's attempt failed (its start failed).
func (m *migration) closeAttempt(ctx context.Context, taskID string, causedBy error) {
	if m.res.AttemptID == "" {
		return
	}
	now := time.Now().UTC()
	a := store.Attempt{TaskID: taskID, Attempt: m.res.Attempt, Status: store.AttemptFailed,
		FailureCategory: protocol.ErrKindMigration, EndedAt: &now,
		Detail: textutil.Clip("Migration to "+m.toName+" failed to start: "+causedBy.Error(), 500)}
	if m.h.taskIsSyreIssue(ctx, m.task.IssueID) {
		a.IssueID = m.task.IssueID
	}
	if _, err := m.s.store.UpsertAttempt(ctx, a); err != nil {
		m.h.logger.Warn("migration: closing the failed start's attempt", "task_id", taskID, "err", err)
	}
}

func (m *migration) taskEvent(ctx context.Context, taskID, msg string) {
	ev := store.TaskEvent{TaskID: taskID, Kind: "migration", Message: msg, CreatedAt: time.Now().UTC()}
	if id, err := m.h.store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	m.h.broadcastFleetUpdate(protocol.FleetKindEvent, ev)
}

// meta is the audit and timeline detail of the migration.
func (m *migration) meta() map[string]any {
	repos := make([]map[string]any, 0, len(m.res.Repos))
	committed, uncommitted := 0, 0
	for _, r := range m.repos {
		committed += len(r.committed)
		uncommitted += len(r.uncommitted)
	}
	for _, r := range m.res.Repos {
		repos = append(repos, map[string]any{"repo": r.Repo, "branch": r.Branch, "head": r.Head, "commit": r.Commit,
			"source": r.Source, "seq": r.Seq, "checkout": r.Checkout, "reused": r.Reused, "stashed": r.Stashed})
	}
	meta := map[string]any{
		"task_id": m.res.TaskID, "from": m.from, "to": m.to, "new_task_id": m.res.NewTaskID,
		"attempt": m.res.Attempt, "attempt_id": m.res.AttemptID, "prev_attempt_id": m.res.PrevAttemptID,
		"reason": m.reason, "failure_category": m.category, "branch": m.res.Branch, "head": m.res.Head,
		"checkout": m.res.Checkout, "workdir": m.res.Workdir, "committed_files": committed,
		"uncommitted_files": uncommitted, "from_offline": m.res.FromOffline, "repos": repos,
	}
	if m.res.Note != "" {
		meta["note"] = m.res.Note
	}
	if m.chat != nil {
		meta["chat_id"], meta["new_chat_id"], meta["issue_id"] = m.chat.ID, m.res.NewChatID, m.issue.ID
	}
	if m.res.Error != "" {
		meta["stage"], meta["error"] = m.res.Stage, m.res.Error
		if m.res.Repo != "" {
			meta["repo"] = m.res.Repo
		}
	}
	return meta
}

func (m *migration) succeeded(ctx context.Context) {
	h := m.h
	m.res.OK = true
	label := cmp.Or(m.task.SID, m.task.ID)
	what := "task " + label
	if m.chat != nil {
		what = "issue " + m.issue.SID + "'s chat (task " + label + ")"
	}
	via := "a capture through the hub"
	if m.res.FromOffline {
		via = "the hub's latest stored turn"
	}
	summary := fmt.Sprintf("%s migrated %s from %s to %s as %s (%s)", textutil.Capitalize(cause.DescribeActor(m.cause)), what,
		m.fromName, m.toName, cmp.Or(m.res.NewTaskSID, m.res.NewTaskID), via)
	m.taskEvent(ctx, m.task.ID, fmt.Sprintf("Migrated to %s as task %s: %s", m.toName, cmp.Or(m.res.NewTaskSID, m.res.NewTaskID), m.reason))
	meta := audit.Meta(m.meta())
	for _, id := range []string{m.task.ID, m.res.NewTaskID} {
		h.recordFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "migrate", Cause: m.cause,
			WorkerID: m.to, TaskID: id, Summary: summary, MetaJSON: meta})
	}
	h.recordAudit(ctx, store.AuditEvent{Action: AuditTaskMigrate, WorkerID: m.from, WorkerSID: h.workerSID(ctx, m.from),
		TaskID: m.task.ID, TaskSID: m.task.SID, Message: summary, MetaJSON: meta, Cause: &m.cause})
}

// fail undoes what was set up on B, records the attempt as failed with the reason, and
// notes it on the task, the timeline and the audit log. A's checkouts are untouched.
func (m *migration) fail(ctx context.Context, stage MigrateStage, repo string, causedBy error) error {
	h := m.h
	ctx = context.WithoutCancel(ctx)
	if err := h.mods.snapshots.Unplace(ctx, m.to, m.placed); err != nil {
		h.logger.Warn("migration: removing the checkouts on the target", "to", m.to, "err", err)
	}
	m.giveBackLease(ctx)
	m.res.OK, m.res.Stage, m.res.Repo, m.res.Error = false, string(stage), repo, causedBy.Error()
	if m.n == 0 {
		m.numberAttempt(ctx)
	}
	if m.reason == "" {
		m.reason, m.category = m.why(m.task)
	}
	label := cmp.Or(m.task.SID, m.task.ID)
	at := string(stage)
	if repo != "" && len(m.repos) > 1 {
		at += " (" + repo + ")"
	}
	detail := textutil.Clip(fmt.Sprintf("Migration to %s failed at %s: %v", m.toName, at, causedBy), 500)
	if m.res.AttemptID == "" {
		now := time.Now().UTC()
		a := store.Attempt{TaskID: m.task.ID, Attempt: m.n, WorkerID: m.to, Agent: m.task.Agent, Model: m.task.Model,
			QueuedAt: &now, StartedAt: &now, EndedAt: &now, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindMigration,
			Cause: store.AttemptCauseMigration, PrevAttemptID: m.prev.ID, Detail: detail}
		if h.taskIsSyreIssue(ctx, m.task.IssueID) {
			a.IssueID, a.Attempt = m.task.IssueID, 0
		}
		if row, err := m.s.store.UpsertAttempt(ctx, a); err == nil {
			m.res.Attempt, m.res.AttemptID = row.Attempt, row.ID
		} else {
			h.logger.Warn("migration: recording the failed attempt", "task_id", m.task.ID, "err", err)
		}
	}
	m.taskEvent(ctx, m.task.ID, detail+"; the work is still on "+m.fromName)
	summary := fmt.Sprintf("Migrating task %s from %s to %s failed at %s: %v", label, m.fromName, m.toName, at, causedBy)
	meta := audit.Meta(m.meta())
	h.recordFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "migrate", Cause: m.cause,
		WorkerID: m.from, TaskID: m.task.ID, Summary: textutil.Clip(summary, 500), MetaJSON: meta})
	h.recordAudit(ctx, store.AuditEvent{Action: AuditTaskMigrateFailed, WorkerID: m.from, WorkerSID: h.workerSID(ctx, m.from),
		TaskID: m.task.ID, TaskSID: m.task.SID, Message: textutil.Clip(summary, 500), MetaJSON: meta, Cause: &m.cause})
	return fmt.Errorf("migrating task %s failed at %s: %w", label, at, causedBy)
}

// registerSessionMoveRoutes registers the session move routes: task migration and chat machine switches.
func (s *Server) registerSessionMoveRoutes() {
	s.mux.Handle("POST /api/tasks/{id}/migrate", s.requireBrowserAuth(s.byRef(ids.Task, s.handleMigrateTask)))
	s.mux.Handle("POST /api/chats/{id}/switch-machine", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleSwitchChatMachine)))
}
