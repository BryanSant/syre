package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Task migration (SYR-M7HZ5, SYR-RWCFE): move a task from the machine it ran on (A) to
// another (B) and carry on there. MigrateTask
//
//  1. stops the session on A (a cancel with its grace period) unless it already ended;
//     a ticket chat (SYR-RWCFE) is closed, after its ticket's lease went to the new
//     task, so the stop does not end the ticket's run;
//  2. captures the state of each of its repos: the commits of the task's branch as a
//     bundle (or through a remote both machines share) and, when the work tree has
//     uncommitted or untracked files, a worktree tarball, both through the transfer
//     channel (Hub.MoveRepoState: direct ssh, then the hub relay; the commits through
//     the shared remote when the request opts in);
//  3. provisions a checkout of each repo on B (the one it has, else a clone of A's
//     remote, else a new repository) and a worktree on the task's branch, and restores
//     the files. A single-repo session gets <checkout>/.syre-worktrees/<task>-m<n>; a
//     ticket chat and a multi-repo task get the ticket layout,
//     <workdir root>/.syre/tickets/<ticket>/<repo>, where a ticket chat finds them;
//  4. starts the agent on B in that worktree with a handoff note: what the task was
//     doing, why it moved, the files changed and the last updates. Agents keep their
//     sessions on the machine that ran them, so none resumes across machines yet: B
//     starts a new session (a new task, or a new chat of the ticket) with the note;
//  5. records a new attempt (cause migration) linked to the task's previous one.
//
// A failure at any step leaves A's worktrees as they were (nothing there is touched),
// drops what was set up on B (every repo's worktree, a branch it created, a checkout it
// created), records the attempt as failed with the reason, and leaves the old task
// stopped, where the user can migrate it again or requeue it; a ticket chat's ticket
// gets its lease back (the old chat did not stop) or is released. Each migration is
// audited (task.migrate or task.migrate.failed) and noted on the tasks' timelines.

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
	Reason          string `json:"reason,omitempty"`
	FailureCategory string `json:"failure_category,omitempty"`
	// Paths and DirectTarget are passed to the transfer channel (MoveRequest).
	Paths        []string `json:"paths,omitempty"`
	DirectTarget string   `json:"direct_target,omitempty"`
	// GraceS is the stop grace period on A (default protocol.DefaultStopGraceS).
	GraceS int `json:"grace_s,omitzero"`
}

// worktreePaths are the transfer paths of a migration's worktree tarball: a tarball
// never goes through a remote, so a request that limits the move to the shared remote
// (for the commits) leaves the tarball on the default paths.
func worktreePaths(paths []string) []string {
	out := slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return p == protocol.TransferPathRemote })
	if len(out) == 0 {
		return nil
	}
	return out
}

// MigrateResult says what moved where.
type MigrateResult struct {
	OK      bool   `json:"ok"`
	TaskID  string `json:"task_id"`
	TaskSID string `json:"task_sid,omitempty"`
	From    string `json:"from"`
	To      string `json:"to"`
	// NewTaskID is the task that carries on on To; NewChatID its chat, for a ticket chat.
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
	// Branch, Head, Checkout, Worktree, Committed and Uncommitted describe the first
	// repo (the only one, for most tasks); Repos has every repo.
	Branch string `json:"branch,omitempty"`
	Head   string `json:"head,omitempty"`
	// Checkout and Worktree are on To; CheckoutCloned / CheckoutCreated say how the
	// checkout came to be (neither: it was there).
	Checkout        string `json:"checkout,omitempty"`
	CheckoutCloned  bool   `json:"checkout_cloned,omitzero"`
	CheckoutCreated bool   `json:"checkout_created,omitzero"`
	Worktree        string `json:"worktree,omitempty"`
	// Workdir is where the session runs on To: the worktree, or the ticket directory
	// that holds every repo's worktree.
	Workdir string              `json:"workdir,omitempty"`
	Repos   []MigrateRepoResult `json:"repos,omitempty"`
	// Moves are the transfers: per repo the bundle, then the worktree tarball (when
	// there were uncommitted files).
	Moves       []MoveResult           `json:"moves"`
	Committed   []protocol.MigrateFile `json:"committed,omitempty"`
	Uncommitted []protocol.MigrateFile `json:"uncommitted,omitempty"`
	Restored    int                    `json:"restored,omitzero"`
	Removed     int                    `json:"removed,omitzero"`
	// ResumeNote says why a new session started on To with the handoff note.
	ResumeNote  string `json:"resume_note,omitempty"`
	HandoffNote string `json:"handoff_note,omitempty"`
	// Stage and Error say where and why a failed migration stopped; Repo which repo.
	Stage string `json:"stage,omitempty"`
	Repo  string `json:"repo,omitempty"`
	Error string `json:"error,omitempty"`
}

// MigrateRepoResult is one repo of a migration.
type MigrateRepoResult struct {
	Repo            string                 `json:"repo"`
	Branch          string                 `json:"branch,omitempty"`
	Head            string                 `json:"head,omitempty"`
	Checkout        string                 `json:"checkout,omitempty"`
	CheckoutCloned  bool                   `json:"checkout_cloned,omitzero"`
	CheckoutCreated bool                   `json:"checkout_created,omitzero"`
	Worktree        string                 `json:"worktree,omitempty"`
	Reused          bool                   `json:"reused,omitzero"`
	Stashed         string                 `json:"stashed,omitempty"`
	Committed       []protocol.MigrateFile `json:"committed,omitempty"`
	Uncommitted     []protocol.MigrateFile `json:"uncommitted,omitempty"`
	Restored        int                    `json:"restored,omitzero"`
	Removed         int                    `json:"removed,omitzero"`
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

// migrations guards against two migrations of one task at once, and remembers the
// checkouts migrated ticket chats use on their new machine.
type migrations struct {
	mu     sync.Mutex
	active map[string]bool
	// checkouts: worker id + ticket id + repo name -> the checkout a migration put
	// there, for the chat's bindings until the machine reports it.
	checkouts map[string]string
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

func migratedCheckoutKey(workerID, ticketID, repo string) string {
	return workerID + "\x00" + ticketID + "\x00" + repo
}

func (m *migrations) setCheckout(workerID, ticketID, repo, path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checkouts == nil {
		m.checkouts = map[string]string{}
	}
	m.checkouts[migratedCheckoutKey(workerID, ticketID, repo)] = path
}

// checkout is the checkout a migration set up for the ticket's repo on workerID.
func (m *migrations) checkout(workerID, ticketID, repo string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checkouts[migratedCheckoutKey(workerID, ticketID, repo)]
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
	}
	var chat *store.ChatSession
	var ticket *store.Ticket
	if cs, err := s.store.GetChatSessionByTaskID(ctx, t.ID); err == nil {
		tk, terr := s.store.GetTicket(ctx, cs.TicketID)
		switch {
		case cs.QuestionID != "" || cs.ForkOf != "":
			return res, refuse("task %s is a side conversation; it does not migrate", t.SID)
		case cs.TicketID == "" || terr != nil:
			return res, refuse("task %s runs as an agent chat without a ticket; only ticket chats migrate", t.SID)
		case tk.Status == store.TicketStatusDone:
			return res, refuse("ticket %s is done", tk.SID)
		case tk.Lease != nil && tk.Lease.TaskID != "" && tk.Lease.TaskID != t.ID:
			return res, refuse("ticket %s is now run by another task (%s); migrate that one", tk.SID, tk.Lease.TaskID)
		}
		chat, ticket = &cs, &tk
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

	ctx = withDefaultAuditActor(ctx, "system", auditSourceWS)
	m := &migration{s: s, h: h, req: req, task: t, from: from, to: to, res: &res, chat: chat, ticket: ticket,
		fromName: h.workerLabel(ctx, from), toName: h.workerLabel(ctx, to), cause: causeFrom(ctx)}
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
	cause            store.Cause
	prev             store.Attempt // the attempt this one continues (zero: none)
	n                int           // this attempt's number
	res              *MigrateResult
	reason           string
	category         string
	repos            []*migrateRepo
	// stopped: this migration stopped a live session on A.
	stopped bool

	// A ticket chat: its chat and ticket, the ticket's state before the migration took
	// its lease, and the ids of the task and chat that carry on on B.
	chat         *store.ChatSession
	ticket       *store.Ticket
	priorStatus  string
	priorLeased  bool // the lease was the old task's
	leaseTaken   bool
	newTaskID    string
	newTaskSID   string
	newChatID    string
	newChatSID   string
	chatStopSeen bool // the old chat stopped (or was not running)
}

// migrateRepo is one repo of the task: where it is on A and what it became on B.
type migrateRepo struct {
	name      string // the repo's name (the binding's, else A's checkout directory's)
	dir, base string // A's work tree and the commit the task started from
	insp      protocol.MigrateInspectResult
	co        protocol.MigrateCheckoutResult
	applied   protocol.MigrateApplyResult
	isApplied bool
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

// takeLease hands the ticket's lease to the task that will carry the chat on on B
// before anything else happens: the old chat's stop then no longer drives the ticket
// (its events only count for the lease's task), and the scheduler cannot start the
// ticket again meanwhile.
func (m *migration) takeLease(ctx context.Context) error {
	h, tk := m.h, m.ticket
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
	updated, ok, err := h.store.MoveTicketLease(ctx, tk.ID, m.task.ID, m.to, m.newTaskID, store.TicketStatusRunning, time.Now(), h.ticketLeaseTTL(ctx))
	if err != nil {
		return err
	}
	if !ok {
		return refuse("ticket %s was taken by another run meanwhile", tk.SID)
	}
	m.leaseTaken = true
	*m.ticket = updated
	h.broadcastFleetUpdate("ticket", updated)
	return nil
}

// renewLease keeps the moved lease alive while the repos move (B's heartbeat renews it
// once the new chat runs there).
func (m *migration) renewLease(ctx context.Context) {
	if !m.leaseTaken {
		return
	}
	_, _ = m.h.store.RenewLeases(ctx, m.to, []string{m.ticket.ID}, time.Now(), m.h.ticketLeaseTTL(ctx))
}

// giveBackLease undoes takeLease after a failure: the lease goes back to the old task
// when its chat never stopped, else the ticket is released (to failed when it was
// running: its run was stopped and did not carry on).
func (m *migration) giveBackLease(ctx context.Context) {
	if !m.leaseTaken {
		return
	}
	h, tk := m.h, m.ticket
	var (
		updated store.Ticket
		err     error
	)
	switch {
	case m.priorLeased && !m.chatStopSeen:
		updated, _, err = h.store.MoveTicketLease(ctx, tk.ID, m.newTaskID, m.from, m.task.ID, m.priorStatus, time.Now(), h.ticketLeaseTTL(ctx))
	default:
		next := m.priorStatus
		if next == store.TicketStatusRunning || next == store.TicketStatusAwaitingDecision {
			next = store.TicketStatusFailed
		}
		updated, _, err = h.store.ReleaseTicket(ctx, tk.ID, next)
	}
	if err != nil {
		h.logger.Warn("migration: giving the ticket back", "ticket_id", tk.ID, "err", err)
		return
	}
	m.leaseTaken = false
	h.broadcastFleetUpdate("ticket", updated)
}

func (m *migration) run(ctx context.Context) error {
	h, t := m.h, m.task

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
	m.reason, m.category = m.why(ctx, t)

	// 2. What A's work trees hold.
	sources := migrationSources(t)
	if len(sources) == 0 {
		return m.fail(ctx, migrateStageInspect, "", errors.New("the task has no work tree on "+m.fromName))
	}
	for _, r := range sources {
		insp, err := requestAs[protocol.MigrateInspectResult](ctx, h, m.from, protocol.MsgMigrateInspect,
			protocol.MigrateInspectPayload{Dir: r.dir, BaseSHA: r.base}, 3*time.Minute)
		if err == nil && !insp.OK {
			err = errors.New(insp.Error)
		}
		if err != nil {
			return m.fail(ctx, migrateStageInspect, r.name, err)
		}
		if insp.Branch == "" {
			return m.fail(ctx, migrateStageInspect, r.name, fmt.Errorf("%s has a detached HEAD; check out a branch to migrate it", insp.Worktree))
		}
		r.insp = insp
		r.name = cmp.Or(r.name, insp.RepoName)
		m.repos = append(m.repos, r)
	}
	first := m.repos[0].insp
	m.res.Branch, m.res.Head = first.Branch, first.Head
	m.res.Committed, m.res.Uncommitted = first.Committed, first.Uncommitted

	// 3. Each repo on B, one after the other; a failure rolls back every repo.
	ticketDir := m.ticketDir()
	for i, r := range m.repos {
		if err := m.moveRepo(ctx, r, i, ticketDir); err != nil {
			return err
		}
		m.renewLease(ctx)
	}
	m.res.Workdir = m.res.Worktree
	if ticketDir != "" && (m.chat != nil || len(m.repos) > 1) {
		m.res.Workdir = filepath.Dir(m.res.Worktree)
	}

	// 4. Start on B.
	// No agent resumes its own session on another machine: every driver keeps its sessions
	// in the machine's own files (~/.claude/projects, ~/.codex/sessions, ...).
	m.res.ResumeNote = t.Agent + " keeps its sessions on the machine that ran them, so a new session started with the handoff note"
	note := m.handoffNote(ctx, t, m.repos)
	m.res.HandoffNote = note
	var err error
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

// ticketDir names the ticket directory the worktrees go into on B ("" for the
// single-repo layout under the checkout): a ticket chat's ticket, or the ticket (else
// the task) of a multi-repo task.
func (m *migration) ticketDir() string {
	switch {
	case m.chat != nil:
		return m.ticket.SID
	case len(m.repos) > 1:
		if tk, err := m.s.store.GetTicket(context.Background(), m.task.TicketID); err == nil && tk.SID != "" {
			return tk.SID
		}
		return cmp.Or(m.task.SID, m.task.ID)
	}
	return ""
}

// moveRepo provisions B's checkout of one repo, moves its commits and uncommitted
// files and sets up its worktree there.
func (m *migration) moveRepo(ctx context.Context, r *migrateRepo, i int, ticketDir string) error {
	h, insp := m.h, r.insp
	// a. A checkout on B, before the bundle: a fresh clone lets it take the remote.
	known := ""
	if insp.RemoteURL != "" {
		known, _ = h.WorkerCheckoutPath(ctx, m.to, insp.RemoteURL)
	}
	if known == "" && m.chat != nil {
		known = h.migrating.checkout(m.to, m.ticket.ID, r.name)
	}
	co, err := requestAs[protocol.MigrateCheckoutResult](ctx, h, m.to, protocol.MsgMigrateCheckout,
		protocol.MigrateCheckoutPayload{Path: known, RepoName: insp.RepoName, RemoteURL: insp.RemoteURL}, 15*time.Minute)
	if err == nil && !co.OK {
		err = errors.New(co.Error)
	}
	if err != nil {
		return m.fail(ctx, migrateStageCheckout, r.name, err)
	}
	r.co = co
	if i == 0 {
		m.res.Checkout, m.res.CheckoutCloned, m.res.CheckoutCreated = co.Path, co.Cloned, co.Created
	}

	// b. The commits, then the uncommitted files.
	moveCtx := withCause(ctx, m.cause)
	bundleReq := MoveRequest{From: m.from, To: m.to, Kind: protocol.TransferKindBundle, Repo: insp.Worktree,
		Refs: []string{"refs/heads/" + insp.Branch}, Paths: m.req.Paths, DirectTarget: m.req.DirectTarget}
	if !co.Created {
		bundleReq.ReceiverRepo = co.Path
	}
	bundle, err := h.MoveRepoState(moveCtx, bundleReq)
	m.res.Moves = append(m.res.Moves, bundle)
	if err != nil {
		return m.fail(ctx, migrateStageBundle, r.name, err)
	}
	name := migrationWorktreeName(m.task, m.n)
	if len(m.repos) > 1 {
		name += "-" + r.name
	}
	apply := protocol.MigrateApplyPayload{
		MoveID: bundle.MoveID, Checkout: co.Path, Branch: insp.Branch, Commit: insp.Head, WorktreeName: name,
	}
	if ticketDir != "" {
		apply.TicketDir, apply.RepoName = ticketDir, r.name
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
	m.renewLease(ctx)
	if len(insp.Uncommitted) > 0 {
		wt, err := h.MoveRepoState(moveCtx, MoveRequest{From: m.from, To: m.to, Kind: protocol.TransferKindWorktree,
			Dir: insp.Worktree, Paths: worktreePaths(m.req.Paths), DirectTarget: m.req.DirectTarget})
		m.res.Moves = append(m.res.Moves, wt)
		if err != nil {
			m.discardStaged(ctx, bundle.StagedPath)
			return m.fail(ctx, migrateStageWorktree, r.name, err)
		}
		apply.TarballPath = wt.StagedPath
	}

	// c. The worktree on B.
	applied, err := requestAs[protocol.MigrateApplyResult](ctx, h, m.to, protocol.MsgMigrateApply, apply, 15*time.Minute)
	if err == nil && !applied.OK {
		err = errors.New(applied.Error)
	}
	if err != nil {
		return m.fail(ctx, migrateStageApply, r.name, err)
	}
	r.applied, r.isApplied = applied, true
	if m.chat != nil {
		h.migrating.setCheckout(m.to, m.ticket.ID, r.name, co.Path)
	}
	if i == 0 {
		m.res.Worktree = applied.WorktreePath
	}
	m.res.Restored += applied.Restored
	m.res.Removed += applied.Removed
	m.res.Repos = append(m.res.Repos, MigrateRepoResult{
		Repo: r.name, Branch: insp.Branch, Head: insp.Head, Checkout: co.Path, CheckoutCloned: co.Cloned,
		CheckoutCreated: co.Created, Worktree: applied.WorktreePath, Reused: applied.Reused, Stashed: applied.Stashed,
		Committed: insp.Committed, Uncommitted: insp.Uncommitted, Restored: applied.Restored, Removed: applied.Removed,
	})
	return nil
}

// rollBack removes what was set up on B, newest repo first: each worktree the
// migration added (not one it reused), a branch it created, a checkout it created.
func (m *migration) rollBack(ctx context.Context) {
	for i := len(m.repos) - 1; i >= 0; i-- {
		r := m.repos[i]
		p := protocol.MigrateUndoPayload{Checkout: r.co.Path, RemoveCheckout: r.co.Created}
		if r.isApplied && !r.applied.Reused {
			p.WorktreePath, p.Branch, p.DeleteBranch = r.applied.WorktreePath, r.insp.Branch, r.applied.CreatedBranch
		}
		if p.Checkout == "" || (p.WorktreePath == "" && !p.RemoveCheckout) {
			continue
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		res, err := requestAs[protocol.MigrateUndoResult](rctx, m.h, m.to, protocol.MsgMigrateUndo, p, time.Minute)
		cancel()
		if err == nil && !res.OK {
			err = errors.New(res.Error)
		}
		if err != nil {
			m.h.logger.Warn("migration: rolling back on the target", "repo", r.name, "worktree", p.WorktreePath, "err", err)
		}
	}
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
	m.h.broadcastFleetUpdate("event", ev)
}

// stopChat stops a ticket chat on A: its turn is cancelled (with the grace period) and
// its engine closed. The ticket's lease is the new task's already, so the chat's own
// events no longer move the ticket: the old task is ended here, and its open attempt
// closed (as canceled, or failed with the request's failure category).
func (m *migration) stopChat(ctx context.Context) (store.Task, error) {
	h, t := m.h, m.task
	cs := *m.chat
	if cur, err := h.store.GetChatSession(ctx, cs.ID); err == nil {
		cs = cur
	}
	grace := protocol.NormalizeStopGraceS(cmp.Or(m.req.GraceS, protocol.DefaultStopGraceS))
	live := !protocol.IsTerminalTaskStatus(t.Status)
	busy := chatBusy(cs.Status) || cs.Status == protocol.ChatStatusSuspended
	if live || busy {
		m.stoppingEvent(ctx)
		if _, err := h.stopChatWithGrace(withCause(ctx, m.cause), cs, grace, false); err != nil {
			return t, err
		}
	}
	if busy {
		deadline := time.Now().Add(time.Duration(grace)*time.Second + migrateStopSlack)
		for {
			cur, err := h.store.GetChatSession(ctx, cs.ID)
			if err == nil && !chatBusy(cur.Status) && cur.Status != protocol.ChatStatusSuspended {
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

// closeChatAttempt closes the old chat's open attempt on the ticket.
func (m *migration) closeChatAttempt(ctx context.Context) {
	h := m.h
	rows, err := h.store.ListAttempts(ctx, m.ticket.ID, "")
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.TaskID != m.task.ID || (r.Status != "" && r.Status != store.AttemptAwaitingDecision) {
			continue
		}
		now := time.Now().UTC()
		a := store.Attempt{TicketID: m.ticket.ID, TaskID: m.task.ID, Attempt: r.Attempt, EndedAt: &now,
			Status: store.AttemptCanceled, FailureCategory: protocol.ErrKindCanceled,
			Detail: oneLine("Stopped to migrate to "+m.toName, 500)}
		if cat := strings.TrimSpace(m.req.FailureCategory); cat != "" {
			a.Status, a.FailureCategory = store.AttemptFailed, cat
		}
		if _, err := h.store.UpsertAttempt(ctx, a); err != nil {
			h.logger.Warn("migration: closing the chat's attempt", "ticket_id", m.ticket.ID, "attempt", r.Attempt, "err", err)
			continue
		}
		h.attemptEnded(ctx, m.ticket.ID, m.task.ID, r.Attempt)
	}
}

// recordStopCategory stores the request's failure category on the attempt the stop of
// a still-running PTY session closed (it closed as canceled), so the learned-rule check
// (learned_rules.go) sees the failure the migration moved away from. A ticket chat's
// attempt is closed with it already (closeChatAttempt).
func (m *migration) recordStopCategory(ctx context.Context) {
	cat := strings.TrimSpace(m.req.FailureCategory)
	if cat == "" || !m.stopped || m.chat != nil || m.prev.ID == "" || m.prev.TaskID != m.task.ID {
		return
	}
	if m.prev.Status != store.AttemptCanceled && m.prev.Status != "" {
		return // the run ended on its own, with its own outcome
	}
	now := time.Now().UTC()
	a := store.Attempt{TicketID: m.prev.TicketID, TaskID: m.prev.TaskID, Attempt: m.prev.Attempt,
		Status: store.AttemptFailed, FailureCategory: cat, Detail: oneLine("Stopped to migrate to "+m.toName+" after "+cat, 500)}
	if m.prev.EndedAt == nil {
		a.EndedAt = &now
	}
	row, err := m.h.store.UpsertAttempt(ctx, a)
	if err != nil {
		m.h.logger.Warn("migration: recording the failure category", "attempt_id", m.prev.ID, "err", err)
		return
	}
	m.prev = row
	m.h.attemptEnded(ctx, row.TicketID, row.TaskID, row.Attempt)
}

// why is the reason and the failure category the migration records.
func (m *migration) why(ctx context.Context, t store.Task) (string, string) {
	category := strings.TrimSpace(m.req.FailureCategory)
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

// migrationSources are the task's work trees on A (one per repo) and the commits they
// started from.
func migrationSources(t store.Task) []*migrateRepo {
	var out []*migrateRepo
	for _, wt := range t.Worktrees {
		if wt.WorktreePath != "" {
			out = append(out, &migrateRepo{name: wt.RepoName, dir: wt.WorktreePath, base: wt.BaseSHA})
		}
	}
	if len(out) == 0 && t.EffectiveDir != "" {
		out = append(out, &migrateRepo{dir: t.EffectiveDir})
	}
	if len(out) == 1 && out[0].base == "" && t.GitSummaryJSON != "" {
		var gs protocol.GitSummary
		if json.Unmarshal([]byte(t.GitSummaryJSON), &gs, protocol.JSONOptions) == nil {
			out[0].base = gs.BaseSHA
		}
	}
	return out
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
func (m *migration) handoffNote(ctx context.Context, t store.Task, repos []*migrateRepo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are continuing task %s, which moved from machine %s to %s.\n", cmp.Or(t.SID, t.ID), m.fromName, m.toName)
	fmt.Fprintf(&b, "Why it moved: %s.\n", m.reason)
	if m.category != "" {
		fmt.Fprintf(&b, "Failure category of the last run: %s.\n", m.category)
	}
	if p := strings.TrimSpace(t.Prompt); p != "" {
		fmt.Fprintf(&b, "\nThe task was:\n%s\n", truncateRunes(p, 4000))
	}
	restored := func(insp protocol.MigrateInspectResult) string {
		if len(insp.Uncommitted) > 0 {
			return ", with the uncommitted changes restored (none are staged)"
		}
		return ""
	}
	if len(repos) == 1 {
		insp := repos[0].insp
		fmt.Fprintf(&b, "\nYour work tree is on branch %s at %s%s.\n", insp.Branch, shortSHA(insp.Head), restored(insp))
		if len(insp.Committed) > 0 || len(insp.Uncommitted) > 0 {
			b.WriteString("\nFiles changed so far:\n")
			writeFiles(&b, "committed", insp.Committed)
			writeFiles(&b, "uncommitted", insp.Uncommitted)
		}
	} else {
		fmt.Fprintf(&b, "\nYour work is in %d repos, each a worktree in its own directory:\n", len(repos))
		for _, r := range repos {
			fmt.Fprintf(&b, "- %s: branch %s at %s%s\n", r.name, r.insp.Branch, shortSHA(r.insp.Head), restored(r.insp))
		}
		for _, r := range repos {
			if len(r.insp.Committed) > 0 || len(r.insp.Uncommitted) > 0 {
				fmt.Fprintf(&b, "\nFiles changed so far in %s:\n", r.name)
				writeFiles(&b, "committed", r.insp.Committed)
				writeFiles(&b, "uncommitted", r.insp.Uncommitted)
			}
		}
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
// calls, file edits and summaries (a ticket chat's: its messages and tool calls),
// oldest first.
func (m *migration) lastUpdates(ctx context.Context, t store.Task) []string {
	var out []string
	add := func(kind, msg string) {
		msg = oneLine(strings.TrimSpace(msg), 200)
		if msg == "" || (len(out) > 0 && strings.HasSuffix(out[len(out)-1], msg)) {
			return
		}
		out = append(out, kind+": "+msg)
	}
	if evs, err := m.h.store.ListEvents(ctx, t.ID, 0, 1000); err == nil {
		for _, e := range evs {
			switch e.Kind {
			case "milestone", "tool_call", "file_edit", "summary", "waiting_input", "error":
				add(strings.ReplaceAll(e.Kind, "_", " "), e.Message)
			}
		}
	}
	if m.chat != nil {
		if evs, err := m.h.store.ListChatEvents(ctx, m.chat.ID, 0, 5000); err == nil {
			for _, e := range evs {
				var ev protocol.AgentChatEvent
				if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) != nil {
					continue
				}
				switch {
				case ev.Kind == protocol.EventMessage:
					add("message", ev.Text)
				case ev.Kind == protocol.EventToolCall && ev.ToolCall != nil && ev.ToolCall.Status == "completed":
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

// worktreesOnTarget are the new task's worktrees on B.
func (m *migration) worktreesOnTarget() []store.TaskWorktree {
	out := make([]store.TaskWorktree, 0, len(m.repos))
	for _, r := range m.repos {
		out = append(out, store.TaskWorktree{RepoName: r.name, CheckoutPath: r.co.Path, WorktreePath: r.applied.WorktreePath,
			Branch: r.insp.Branch, BaseSHA: r.base})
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

// start dispatches the task again on B in the new worktree (or, for several repos, the
// directory that holds them), recording the attempt as soon as the task row exists.
func (m *migration) start(ctx context.Context, old store.Task, note string) error {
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
		RepoPath:       m.res.Workdir,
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
		if len(m.repos) > 1 {
			_ = m.s.store.UpdateTaskWorktrees(ctx, nt.ID, m.worktreesOnTarget())
		}
		m.newAttempt(ctx, old, nt, "", "")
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

// startChat opens the ticket's chat again on B, in the moved worktrees, with the
// handoff note as its first message: a new task (the lease's, taken by takeLease) and
// a new chat of the ticket, and the ticket's next attempt (cause migration).
func (m *migration) startChat(ctx context.Context, old store.Task, note string) error {
	h, tk, oldCS := m.h, m.ticket, m.chat
	now := time.Now().UTC()
	cs := store.ChatSession{
		ID: m.newChatID, SID: m.newChatSID, Title: oldCS.Title, Backend: store.ChatBackendAgent, WorkerID: m.to,
		Agent: oldCS.Agent, Model: oldCS.Model, Effort: oldCS.Effort, FleetTools: oldCS.FleetTools,
		ProjectID: tk.ProjectID, TaskID: m.newTaskID, TicketID: tk.ID, Status: protocol.ChatStatusStarting, CreatedAt: now, UpdatedAt: now,
		// The account is the old machine's; B uses its own for the agent. The agent's
		// session stays on A: B starts a new one.
	}
	h.resolveChatTarget(ctx, &cs)
	if h.ticketApprovalPolicy(ctx, tk.ID) != store.AutonomyApprovalAsk {
		var acct *protocol.AgentAccount
		if a, ok := h.lookupAccount(ctx, m.to, cs.Agent, cs.AccountID); ok {
			acct = &a
		}
		sandboxed := false
		if w, err := h.store.GetWorker(ctx, m.to); err == nil {
			sandboxed = w.PermissionMode == store.PermissionSandboxed
		}
		if mode := ticketApprovalMode(cs.Agent, sandboxed, acct); mode != "" {
			cs.ApprovalMode = mode
		}
	}
	h.initNotesCursor(ctx, &cs)
	startedAt := now
	task := store.Task{
		ID: m.newTaskID, SID: m.newTaskSID, WorkerID: m.to, ProjectID: old.ProjectID, RepoID: old.RepoID,
		Agent: cs.Agent, Model: cs.Model, SessionKind: "chat", Branch: m.res.Branch, Mode: "chat", Origin: old.Origin,
		PermissionMode: old.PermissionMode, OrphanPolicy: old.OrphanPolicy, Prompt: note, Status: protocol.TaskStatusRunning,
		ParentChatID: cs.ID, Title: old.Title, TicketID: tk.ID, TicketTitle: old.TicketTitle, Cause: &m.cause,
		Workdir: m.res.Workdir, EffectiveDir: m.res.Workdir, WorkKey: old.WorkKey, WorkKind: old.WorkKind,
		CreatedAt: now, StartedAt: &startedAt,
	}
	if err := h.store.CreateTask(ctx, task); err != nil {
		return fmt.Errorf("create the task on %s: %w", m.toName, err)
	}
	m.res.NewTaskID, m.res.NewTaskSID = task.ID, task.SID
	_ = h.store.UpdateTaskWorktrees(ctx, task.ID, m.worktreesOnTarget())
	if err := h.store.CreateChatSession(ctx, cs); err != nil {
		_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), "", nil, m.cause)
		return fmt.Errorf("create the chat on %s: %w", m.toName, err)
	}
	m.res.NewChatID, m.res.NewChatSID = cs.ID, cs.SID
	h.broadcastFleetUpdate("chat_session", cs)
	m.newAttempt(ctx, old, task, cs.ID, cs.AccountID)
	if err := h.sendAgentChat(withCause(ctx, m.cause), cs, chatSendRequest{SessionID: cs.ID, Content: note}); err != nil {
		_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), "", nil, m.cause)
		m.closeAttempt(ctx, task.ID, err)
		h.closeChat(ctx, cs.ID)
		return err
	}
	m.res.Status = protocol.TaskStatusRunning
	if nt, err := h.store.GetTask(ctx, task.ID); err == nil {
		h.recordTaskTransition(ctx, nt, "", m.cause, "migrated ticket "+tk.SID+" to "+m.toName)
		h.broadcastFleetUpdate("task", nt)
	}
	if cur, err := h.store.GetTicket(ctx, tk.ID); err == nil {
		h.broadcastFleetUpdate("ticket", cur)
	}
	h.markProjectActive(tk.ProjectID)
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
	repos := make([]map[string]any, 0, len(m.res.Repos))
	committed, uncommitted := 0, 0
	for _, r := range m.repos {
		committed += len(r.insp.Committed)
		uncommitted += len(r.insp.Uncommitted)
	}
	for _, r := range m.res.Repos {
		repos = append(repos, map[string]any{"repo": r.Repo, "branch": r.Branch, "head": r.Head, "checkout": r.Checkout,
			"worktree": r.Worktree, "reused": r.Reused, "stashed": r.Stashed})
	}
	meta := map[string]any{
		"task_id": m.res.TaskID, "from": m.from, "to": m.to, "new_task_id": m.res.NewTaskID,
		"attempt": m.res.Attempt, "attempt_id": m.res.AttemptID, "prev_attempt_id": m.res.PrevAttemptID,
		"reason": m.reason, "failure_category": m.category, "branch": m.res.Branch, "head": m.res.Head,
		"checkout": m.res.Checkout, "checkout_cloned": m.res.CheckoutCloned, "checkout_created": m.res.CheckoutCreated,
		"worktree": m.res.Worktree, "workdir": m.res.Workdir, "moves": moves, "committed_files": committed,
		"uncommitted_files": uncommitted, "restored": m.res.Restored, "removed": m.res.Removed,
		"repos": repos,
	}
	if m.chat != nil {
		meta["chat_id"], meta["new_chat_id"], meta["ticket_id"] = m.chat.ID, m.res.NewChatID, m.ticket.ID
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
	paths := make([]string, 0, len(m.res.Moves))
	for _, mv := range m.res.Moves {
		paths = append(paths, mv.Kind+" over "+mv.Path)
	}
	what := "task " + label
	if m.chat != nil {
		what = "ticket " + m.ticket.SID + "'s chat (task " + label + ")"
	}
	summary := fmt.Sprintf("%s migrated %s from %s to %s as %s (%s)", capitalize(describeActor(m.cause)), what,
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
// notes it on the task, the timeline and the audit log. A's worktrees are untouched.
func (m *migration) fail(ctx context.Context, stage, repo string, cause error) error {
	h := m.h
	ctx = context.WithoutCancel(ctx)
	m.rollBack(ctx)
	m.giveBackLease(ctx)
	m.res.OK, m.res.Stage, m.res.Repo, m.res.Error = false, stage, repo, cause.Error()
	if m.n == 0 {
		m.numberAttempt(ctx)
	}
	if m.reason == "" {
		m.reason, m.category = m.why(ctx, m.task)
	}
	label := cmp.Or(m.task.SID, m.task.ID)
	at := stage
	if repo != "" && len(m.repos) > 1 {
		at += " (" + repo + ")"
	}
	detail := oneLine(fmt.Sprintf("Migration to %s failed at %s: %v", m.toName, at, cause), 500)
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
	summary := fmt.Sprintf("Migrating task %s from %s to %s failed at %s: %v", label, m.fromName, m.toName, at, cause)
	meta := auditMeta(m.meta())
	h.recordFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "migrate", Cause: m.cause,
		WorkerID: m.from, TaskID: m.task.ID, Summary: oneLine(summary, 500), MetaJSON: meta})
	h.recordAudit(ctx, store.AuditEvent{Action: AuditTaskMigrateFailed, WorkerID: m.from, WorkerSID: h.workerSID(ctx, m.from),
		TaskID: m.task.ID, TaskSID: m.task.SID, Message: oneLine(summary, 500), MetaJSON: meta, Cause: &m.cause})
	return fmt.Errorf("migrating task %s failed at %s: %w", label, at, cause)
}
