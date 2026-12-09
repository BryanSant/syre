package sessionmove

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Task migration (SYR-M7HZ5, SYR-RWCFE; docs/design/transfer-channel.md "Task
// migration"): move a task from the machine it ran on (A) to another (B) and carry on
// there. Its repos travel through the hub's shadow repos (docs/design/snapshots.md), never
// a remote and never machine to machine. Migrate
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

// MigrateRequest asks to move a task to another machine.
type MigrateRequest struct {
	To string `json:"to"` // machine id or sid
	// Reason says why (it goes into the handoff note and the audit log);
	// FailureCategory the failure that prompted it, when there was one (default: the
	// last run's). Given for a task that is still running, it is recorded on the
	// attempt the stop closes (as failed with that category), so a migration that then
	// succeeds teaches a placement rule (the controller's learned_rules.go).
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
	NewTaskID  string              `json:"new_task_id,omitempty"`
	NewTaskSID string              `json:"new_task_sid,omitempty"`
	NewChatID  string              `json:"new_chat_id,omitempty"`
	NewChatSID string              `json:"new_chat_sid,omitempty"`
	Status     protocol.TaskStatus `json:"status,omitempty"` // the new task's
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
	MigrateStageStop    MigrateStage = "stop"
	MigrateStageCapture MigrateStage = "capture"
	MigrateStageRestore MigrateStage = "restore"
	MigrateStageStart   MigrateStage = "start"
)

// refuse is an error wrapping ErrMigrateRefused.
func refuse(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrMigrateRefused, fmt.Sprintf(format, a...))
}

// Migrate moves the task t to req.To and starts it there (see the top of this file).
// The error is ErrMigrateRefused (wrapped) when nothing was done.
func (s *Service) Migrate(ctx context.Context, t store.Task, req MigrateRequest) (MigrateResult, error) {
	res := MigrateResult{TaskID: t.ID, TaskSID: t.SID, From: t.WorkerID}
	m := &migration{svc: s, req: req, task: t, from: t.WorkerID, res: &res}
	if err := m.admit(ctx); err != nil {
		return res, err
	}
	if !s.migrating.begin(t.ID) {
		return res, refuse("task %s is already being migrated", t.SID)
	}
	defer s.migrating.end(t.ID)

	// From here a migration runs to its end (each step has its own deadline): a caller
	// that goes away (a closed tab cancels the request) must not leave the session
	// stopped on A and not started on B. Only the hub's shutdown cancels it.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(s.d.Lifetime, cancel)()
	ctx = audit.WithDefaultActor(ctx, "system", audit.SourceWS)
	m.fromName, m.toName, m.cause = s.d.Links.Label(ctx, m.from), s.d.Links.Label(ctx, m.to), cause.From(ctx)
	if !m.fromOnline {
		// Nothing is stopped there: what moves is what the hub has.
		if _, err := m.repoStates(ctx, false); err != nil {
			return res, refuse("machine %s is not connected and %v", m.fromName, err)
		}
	}
	if m.chat != nil {
		if err := m.takeLease(ctx); err != nil {
			return res, err
		}
	}
	if err := m.run(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// admit resolves the target machine and refuses a migration that cannot run: a task
// that never ran or is a terminal, the wrong kind of chat, a machine that is not there,
// a hold, or no account on B that can chat.
func (m *migration) admit(ctx context.Context) error {
	s, t, from := m.svc, m.task, m.from
	to := ""
	if ref := strings.TrimSpace(m.req.To); ref != "" {
		to = s.d.Machines.Resolve(ctx, ref)
	}
	m.to, m.res.To = to, to
	m.snaps = s.snapshots()
	switch {
	case to == "":
		return refuse("name the machine to move it to")
	case from == "":
		return refuse("task %s has not run on a machine yet; requeue it pinned to the machine instead", t.SID)
	case from == to:
		return refuse("task %s is already on that machine", t.SID)
	case t.Status == protocol.TaskStatusQueued:
		return refuse("task %s has not started; requeue it pinned to the machine instead", t.SID)
	case t.Agent == "shell" || t.SessionKind == "terminal":
		return refuse("a terminal does not migrate")
	case t.Origin == protocol.TaskOriginExternal:
		return refuse("task %s was started outside Syre", t.SID)
	case m.snaps == nil:
		return refuse("this hub keeps no shadow repos, which a migration moves the work through")
	}
	if err := m.admitChat(ctx); err != nil {
		return err
	}
	if _, err := s.d.Store.GetWorker(ctx, to); err != nil {
		return refuse("no machine %s", m.req.To)
	}
	if !s.d.Links.Linked(to) {
		return refuse("machine %s is not connected", s.d.Links.Label(ctx, to))
	}
	m.fromOnline = s.d.Links.Linked(from)
	if !m.fromOnline && m.chat == nil {
		return refuse("machine %s is not connected, and only an issue chat's work moves from an offline machine (the hub keeps its turns)", s.d.Links.Label(ctx, from))
	}
	if err := s.d.Work.Hold(ctx, t, to); err != nil {
		return err
	}
	if m.chat != nil {
		a, ok := s.d.Accounts.Lookup(ctx, to, m.chat.Agent, "")
		if !ok || !a.ChatSupported {
			return refuse("machine %s has no %s account that can chat", s.d.Links.Label(ctx, to), m.chat.Agent)
		}
	}
	return nil
}

// admitChat finds the issue chat the task runs as, if any (a task with no chat to be
// found runs as a PTY session), and admits it.
func (m *migration) admitChat(ctx context.Context) error {
	if cs, err := m.svc.d.Store.GetChatSessionByTaskID(ctx, m.task.ID); err == nil {
		return m.admitIssueChat(ctx, cs)
	}
	return nil
}

// admitIssueChat refuses a chat that does not migrate: a side conversation, a chat
// without an issue, a done issue, or an issue another task now runs.
func (m *migration) admitIssueChat(ctx context.Context, cs store.ChatSession) error {
	t := m.task
	tk, terr := m.svc.d.Store.GetIssue(ctx, cs.IssueID)
	switch {
	case cs.QuestionID != "" || cs.ForkOf != "":
		return refuse("task %s is a side conversation; it does not migrate", t.SID)
	case cs.IssueID == "" || terr != nil:
		return refuse("task %s runs as an agent chat without an issue; switch the chat to another machine instead", t.SID)
	case tk.Status == store.IssueStatusDone:
		return refuse("issue %s is done", tk.SID)
	case tk.Lease != nil && tk.Lease.TaskID != "" && tk.Lease.TaskID != t.ID:
		return refuse("issue %s is now run by another task (%s); migrate that one", tk.SID, tk.Lease.TaskID)
	}
	m.chat, m.issue = &cs, &tk
	return nil
}

// migration is one Migrate run.
type migration struct {
	svc              *Service
	snaps            Snapshots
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
	priorStatus  store.IssueStatus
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

// numberAttempt reads the attempt this migration continues and numbers its own.
func (m *migration) numberAttempt(ctx context.Context) {
	m.prev, m.n = m.svc.attemptNumber(ctx, m.task)
	m.res.Attempt, m.res.PrevAttemptID = m.n, m.prev.ID
}

// takeLease hands the issue's lease to the task that will carry the chat on on B
// before anything else happens: the old chat's stop then no longer drives the issue
// (its events only count for the lease's task), and the scheduler cannot start the
// issue again meanwhile.
func (m *migration) takeLease(ctx context.Context) error {
	d, tk := m.svc.d, m.issue
	var err error
	if m.newTaskSID, err = d.Store.NewSID(ctx, ids.Task); err != nil {
		return err
	}
	if m.newChatSID, err = d.Store.NewSID(ctx, ids.Chat); err != nil {
		return err
	}
	m.newTaskID, m.newChatID = ids.UUID(), ids.UUID()
	m.priorStatus = tk.Status
	m.priorLeased = tk.Lease != nil && tk.Lease.TaskID == m.task.ID
	updated, ok, err := d.Store.MoveIssueLease(ctx, tk.ID, m.task.ID, m.to, m.newTaskID, store.IssueStatusRunning, time.Now(), d.Work.LeaseTTL(ctx))
	if err != nil {
		return err
	}
	if !ok {
		return refuse("issue %s was taken by another run meanwhile", tk.SID)
	}
	m.leaseTaken = true
	*m.issue = updated
	d.Updates.Broadcast(protocol.FleetKindIssue, updated)
	return nil
}

// renewLease keeps the moved lease alive while the repos move (B's heartbeat renews it
// once the new chat runs there).
func (m *migration) renewLease(ctx context.Context) {
	if !m.leaseTaken {
		return
	}
	d := m.svc.d
	_, _ = d.Store.RenewLeases(ctx, m.to, []string{m.issue.ID}, time.Now(), d.Work.LeaseTTL(ctx)) //nolint:errcheck // a lapsed renewal is retried on the next step
}

// giveBackLease undoes takeLease after a failure: the lease goes back to the old task
// when its chat never stopped, else the issue is released (to failed when it was
// running: its run was stopped and did not carry on).
func (m *migration) giveBackLease(ctx context.Context) {
	if !m.leaseTaken {
		return
	}
	d, tk := m.svc.d, m.issue
	var (
		updated store.Issue
		err     error
	)
	switch {
	case m.priorLeased && !m.chatStopSeen:
		updated, _, err = d.Store.MoveIssueLease(ctx, tk.ID, m.newTaskID, m.from, m.task.ID, m.priorStatus, time.Now(), d.Work.LeaseTTL(ctx))
	default:
		next := m.priorStatus
		if next == store.IssueStatusRunning || next == store.IssueStatusAwaitingDecision {
			next = store.IssueStatusFailed
		}
		updated, _, err = d.Store.ReleaseIssue(ctx, tk.ID, next)
	}
	if err != nil {
		d.Logger.Warn("migration: giving the issue back", "issue_id", tk.ID, "err", err)
		return
	}
	m.leaseTaken = false
	d.Updates.Broadcast(protocol.FleetKindIssue, updated)
}

// run carries the migration through its steps: stop on A, the repos' states into the
// shadow repos, the checkouts on B, and the start there. A failed step ends in fail.
func (m *migration) run(ctx context.Context) error {
	defer func() { m.snaps.Release(context.WithoutCancel(ctx), m.capture) }()

	// 1. Stop the session on A.
	if err := m.stopOnSource(ctx); err != nil {
		return m.fail(ctx, MigrateStageStop, "", err)
	}
	t := m.task
	// The attempt it continues: read after the stop, which recorded the run's outcome.
	m.numberAttempt(ctx)
	m.recordStopCategory(ctx)
	m.reason, m.category = m.why(t)

	// 2. Each repo's state, in the hub's shadow repo.
	repo, err := m.repoStates(ctx, m.fromOnline && m.svc.d.Links.Linked(m.from))
	if err != nil {
		return m.fail(ctx, MigrateStageCapture, repo, err)
	}
	first := m.repos[0]
	m.res.Branch, m.res.Head = first.branch, first.state.Head
	m.res.Committed, m.res.Uncommitted = first.committed, first.uncommitted
	m.renewLease(ctx)

	// 3. The checkouts on B, every repo or none.
	if err := m.place(ctx); err != nil {
		return m.fail(ctx, MigrateStageRestore, "", err)
	}
	m.renewLease(ctx)

	// 4. Start on B.
	// The session starts anew with the handoff note: a migration moves a run (a new task,
	// a new chat of the issue); a chat moved in place is a machine switch (switch.go),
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
		return m.fail(ctx, MigrateStageStart, "", err)
	}
	m.succeeded(ctx)
	return nil
}

// stopOnSource ends the session on A: an issue chat is stopped, a live task cancelled;
// a task that already ended is read again. m.task is the task as it now is.
func (m *migration) stopOnSource(ctx context.Context) error {
	t := m.task
	if m.chat != nil {
		stopped, err := m.stopChat(ctx)
		if err != nil {
			return err
		}
		t = stopped
	} else if !protocol.IsTerminalTaskStatus(t.Status) {
		stopped, err := m.stop(ctx)
		if err != nil {
			return err
		}
		t, m.stopped = stopped, true
	} else if fresh, err := m.svc.d.Store.GetTask(ctx, t.ID); err == nil {
		t = fresh
	}
	m.task = t
	return nil
}

// place restores every repo's moved state on B (all or none) and fills the result's
// repos, checkout and workdir.
func (m *migration) place(ctx context.Context) error {
	req := snapshot.PlaceRequest{Machine: m.to, Dir: m.checkoutDir()}
	for _, r := range m.repos {
		req.Repos = append(req.Repos, snapshot.PlaceRepo{RepoID: r.repoID, Repo: r.name, Target: r.state.Commit,
			Base: cmp.Or(r.base, r.state.Base), Branch: r.branch})
	}
	placed, err := m.snaps.Place(ctx, req)
	if err != nil {
		return err
	}
	m.placed = placed
	for i, p := range placed {
		r := m.repos[i]
		if m.chat != nil {
			m.svc.placed.set(m.to, m.issue.ID, r.name, p.Source)
		}
		m.res.Repos = append(m.res.Repos, MigrateRepoResult{Repo: r.name, Branch: r.branch, Head: r.state.Head, Commit: r.state.Commit,
			Source: r.state.Source, Seq: r.state.Seq, Checkout: p.Path, Reused: p.Reused, Stashed: p.Stashed,
			Committed: r.committed, Uncommitted: r.uncommitted, Skipped: r.state.Skipped})
	}
	m.res.Checkout = placed[0].Path
	m.res.Workdir = m.res.Checkout
	if m.chat != nil || len(m.repos) > 1 {
		m.res.Workdir = pathutil.ParentOf(placed[0].Path) // the issue's (or task's) folder of checkouts
	}
	return nil
}

// repoStates resolves the task's repos and brings each one's state into its shadow repo:
// a capture of A's checkouts when capture is set, else the latest turn of the chat the
// hub stored. On failure it names the repo ("" for all).
func (m *migration) repoStates(ctx context.Context, capture bool) (string, error) {
	sources := migrationSources(m.task)
	if len(sources) == 0 {
		return "", errors.New("the task has no checkout on " + m.fromName)
	}
	m.repos = m.repos[:0]
	for _, r := range sources {
		repo, ok := m.svc.workRepo(ctx, m.task, r.name, r.source, r.dir)
		if !ok {
			return r.name, fmt.Errorf("the hub knows no repo for %s; add it to a project to migrate it", r.dir)
		}
		r.repoID, r.name = repo.ID, cmp.Or(r.name, repo.Name)
		m.repos = append(m.repos, r)
	}
	var (
		states map[string]snapshot.RepoState
		err    error
	)
	if capture {
		states, err = m.captureStates(ctx)
	} else {
		states, err = m.storedStates(ctx)
	}
	if err != nil {
		return "", err
	}
	for _, r := range m.repos {
		st, ok := states[r.repoID]
		if !ok {
			return r.name, fmt.Errorf("the hub has no snapshot of %s's work", r.name)
		}
		if err := m.fillRepo(ctx, r, st); err != nil {
			return r.name, err
		}
	}
	return "", nil
}

// captureStates captures A's checkouts of the task's repos into the shadow repos.
func (m *migration) captureStates(ctx context.Context) (map[string]snapshot.RepoState, error) {
	req := snapshot.CaptureRequest{Machine: m.from}
	for _, r := range m.repos {
		req.Repos = append(req.Repos, snapshot.CaptureRepo{RepoID: r.repoID, Repo: r.name, Dir: r.dir})
		if r.base != "" {
			req.Have = append(req.Have, r.base)
		}
	}
	c, err := m.snaps.Capture(ctx, req)
	if err != nil {
		return nil, err
	}
	m.capture = c
	return statesByRepo(c.Repos), nil
}

// storedStates are the repos' states at the chat's latest turn the hub stored (a task
// outside a chat has none).
func (m *migration) storedStates(ctx context.Context) (map[string]snapshot.RepoState, error) {
	if m.chat == nil {
		return nil, errors.New("the hub keeps no snapshots of a task's work outside a chat")
	}
	got, pending, err := m.snaps.Latest(ctx, []string{m.chat.ID})
	if err != nil {
		return nil, err
	}
	m.res.FromOffline = true
	if pending {
		m.res.Note = "the newest turn of the chat had not reached the hub; its changes stayed on " + m.fromName
	}
	return statesByRepo(got), nil
}

// fillRepo sets r's moved state st, its branch, and the files committed and left
// uncommitted since the task's base.
func (m *migration) fillRepo(ctx context.Context, r *migrateRepo, st snapshot.RepoState) error {
	r.state = st
	r.branch = cmp.Or(st.Branch, r.branch)
	if r.branch == "" && m.issue != nil {
		r.branch = m.svc.d.Work.IssueBranch(ctx, *m.issue)
	}
	if r.branch == "" {
		return fmt.Errorf("%s has a detached HEAD; check out a branch to migrate it", r.dir)
	}
	base := cmp.Or(r.base, st.Base)
	committed, err := m.snaps.Changes(ctx, r.repoID, base, st.Head)
	if err != nil {
		return err
	}
	uncommitted, err := m.snaps.Changes(ctx, r.repoID, st.Head, st.Commit)
	if err != nil {
		return err
	}
	r.committed, r.uncommitted = movedFiles(committed), movedFiles(uncommitted)
	return nil
}

// statesByRepo indexes states by repo id.
func statesByRepo(states []snapshot.RepoState) map[string]snapshot.RepoState {
	out := make(map[string]snapshot.RepoState, len(states))
	for _, s := range states {
		out[s.RepoID] = s
	}
	return out
}

// movedFiles are changes as the result lists them.
func movedFiles(changes []gitutil.FileChange) []MovedFile {
	out := make([]MovedFile, 0, len(changes))
	for _, c := range changes {
		out = append(out, MovedFile{Path: c.Path, Status: c.Status})
	}
	return out
}

// checkoutDir names the folder the checkouts go into on B: an issue chat's issue, the
// issue (else the task) of a multi-repo task, else <task sid>-m<n>.
func (m *migration) checkoutDir() string {
	switch {
	case m.chat != nil:
		return m.issue.SID
	case len(m.repos) > 1:
		if tk, err := m.svc.d.Store.GetIssue(context.Background(), m.task.IssueID); err == nil && tk.SID != "" {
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

// stopSlack is how long past its grace period a stopping task may take to report that
// it ended.
func (s *Service) stopSlack() time.Duration {
	if s.d.StopSlack == nil {
		return DefaultStopSlack
	}
	return s.d.StopSlack()
}

// DefaultStopSlack is the stop slack when Deps.StopSlack is nil.
const DefaultStopSlack = 60 * time.Second

// stop cancels the task on A and waits for it to report that it ended.
func (m *migration) stop(ctx context.Context) (store.Task, error) {
	d, t := m.svc.d, m.task
	slack := m.svc.stopSlack()
	grace := protocol.NormalizeStopGraceS(cmp.Or(m.req.GraceS, protocol.DefaultStopGraceS))
	done, cancelWait := d.Tasks.Wait(t.ID)
	defer cancelWait()
	d.Tasks.SetPendingCause(t.ID, protocol.TaskStatusCanceled, m.cause)
	if !d.Tasks.CancelWithGrace(t.ID, grace) {
		return t, fmt.Errorf("%s did not take the stop request", m.fromName)
	}
	m.stoppingEvent(ctx)
	if cur, err := d.Store.GetTask(ctx, t.ID); err == nil && protocol.IsTerminalTaskStatus(cur.Status) {
		return cur, nil
	}
	timer := time.NewTimer(time.Duration(grace)*time.Second + slack)
	defer timer.Stop()
	select {
	case stopped := <-done:
		return stopped, nil
	case <-timer.C:
		return t, fmt.Errorf("the session on %s did not stop within %ds", m.fromName, grace+int(slack.Seconds()))
	case <-ctx.Done():
		return t, ctx.Err()
	}
}

// stoppingEvent notes on the task's timeline that it is stopping to migrate.
func (m *migration) stoppingEvent(ctx context.Context) {
	ev := store.TaskEvent{TaskID: m.task.ID, Kind: "control", Message: "Stopping to migrate to " + m.toName, CreatedAt: time.Now().UTC()}
	if id, err := m.svc.d.Store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	m.svc.d.Updates.Broadcast(protocol.FleetKindEvent, ev)
}

// stopChat stops an issue chat on A: its turn is cancelled (with the grace period) and
// its engine closed (an offline A's chat is marked stopped). The issue's lease is the new
// task's already, so the chat's own events no longer move the issue: the old task is
// ended here, and its open attempt closed (as canceled, or failed with the request's
// failure category).
func (m *migration) stopChat(ctx context.Context) (store.Task, error) {
	d, t := m.svc.d, m.task
	cs := *m.chat
	if cur, err := d.Store.GetChatSession(ctx, cs.ID); err == nil {
		cs = cur
	}
	grace := protocol.NormalizeStopGraceS(cmp.Or(m.req.GraceS, protocol.DefaultStopGraceS))
	live := !protocol.IsTerminalTaskStatus(t.Status)
	busy := cs.Status.Busy() || cs.Status == protocol.ChatStatusSuspended
	if live || busy {
		m.stoppingEvent(ctx)
		if _, err := d.Chats.Stop(cause.With(ctx, m.cause), cs, grace, false); err != nil {
			return t, err
		}
	}
	if busy {
		if err := m.waitChatStopped(ctx, cs.ID, grace); err != nil {
			return t, err
		}
	}
	m.chatStopSeen = true
	if live {
		m.stopped = true
		d.Tasks.SetPendingCause(t.ID, protocol.TaskStatusCanceled, m.cause)
		if _, err := d.Tasks.SetStatus(ctx, t.ID, protocol.TaskStatusCanceled, "Stopped to migrate to "+m.toName, m.cause); err != nil {
			d.Logger.Warn("migration: ending the old chat task", "task_id", t.ID, "err", err)
		}
	}
	m.closeChatAttempt(ctx)
	if cur, err := d.Store.GetTask(ctx, t.ID); err == nil {
		return cur, nil
	}
	return t, nil
}

// waitChatStopped polls the chat until it is neither busy nor suspended, for the grace
// period and the stop slack.
func (m *migration) waitChatStopped(ctx context.Context, chatID string, grace int) error {
	slack := m.svc.stopSlack()
	deadline := time.Now().Add(time.Duration(grace)*time.Second + slack)
	for {
		cur, err := m.svc.d.Store.GetChatSession(ctx, chatID)
		if err == nil && !cur.Status.Busy() && cur.Status != protocol.ChatStatusSuspended {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the chat on %s did not stop within %ds", m.fromName, grace+int(slack.Seconds()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// closeChatAttempt closes the old chat's open attempt on the issue.
func (m *migration) closeChatAttempt(ctx context.Context) {
	d := m.svc.d
	rows, err := d.Store.ListAttempts(ctx, m.issue.ID, "")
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
		if _, err := d.Store.UpsertAttempt(ctx, a); err != nil {
			d.Logger.Warn("migration: closing the chat's attempt", "issue_id", m.issue.ID, "attempt", r.Attempt, "err", err)
			continue
		}
		d.Work.AttemptEnded(ctx, m.issue.ID, m.task.ID, r.Attempt)
	}
}

// recordStopCategory stores the request's failure category on the attempt the stop of
// a still-running PTY session closed (it closed as canceled), so the learned-rule check
// (the controller's learned_rules.go) sees the failure the migration moved away from.
// An issue chat's attempt is closed with it already (closeChatAttempt).
func (m *migration) recordStopCategory(ctx context.Context) {
	d := m.svc.d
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
	row, err := d.Store.UpsertAttempt(ctx, a)
	if err != nil {
		d.Logger.Warn("migration: recording the failure category", "attempt_id", m.prev.ID, "err", err)
		return
	}
	m.prev = row
	d.Work.AttemptEnded(ctx, row.IssueID, row.TaskID, row.Attempt)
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

// taskDigest is the task's run digest (nil: none, or one that does not parse).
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
