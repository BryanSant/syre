// Package sessionmove moves a session from one machine to another: a task migration (the
// work carries on on the target as a new task, or a new chat of its issue, with a
// handoff note) and an idle chat's machine switch in place (the same chat carries on on
// the target between two turns). Both carry the repos through the hub's shadow repos
// (internal/snapshot), never a remote and never machine to machine.
//
// It is a core package (docs/design/modules.md, "Core packages"): the controller builds
// its Service with New and hands it the hub through the interfaces below
// (internal/controller/wire_sessionmove.go), which also holds its REST handlers.
package sessionmove

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
)

// Audit actions of session moves.
const (
	AuditTaskMigrate       = "task.migrate"
	AuditTaskMigrateFailed = "task.migrate.failed"
	// AuditChatSwitchMachine is the audit action of a machine switch.
	AuditChatSwitchMachine = "chat.switch_machine"
)

// ErrMigrateRefused marks a migration refused before anything happened.
var ErrMigrateRefused = errors.New("migration refused")

// ErrSwitchRefused marks a switch refused before anything happened; ErrSwitchConflict
// one the chat's state does not allow now.
var (
	ErrSwitchRefused  = errors.New("switch refused")
	ErrSwitchConflict = errors.New("switch not possible now")
)

// Store is what session moves read and write: tasks, their events and start specs,
// issues and their leases, repos, attempts, chats and machines.
type Store interface {
	ids.Resolver
	NewSID(ctx context.Context, kind ids.Kind) (string, error)
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	GetTask(ctx context.Context, id string) (store.Task, error)
	CreateTask(ctx context.Context, t store.Task) error
	UpdateTaskCheckouts(ctx context.Context, id string, checkouts []store.TaskCheckout) error
	UpdateTaskAssignment(ctx context.Context, id, workerID, effectiveDir string) error
	GetTaskStartSpec(ctx context.Context, taskID string) (store.TaskStartSpec, error)
	AppendEvent(ctx context.Context, e store.TaskEvent) (int64, error)
	ListLatestEvents(ctx context.Context, taskID string, limit int) ([]store.TaskEvent, error)
	GetIssue(ctx context.Context, id string) (store.Issue, error)
	MoveIssueLease(ctx context.Context, issueID, fromTaskID, workerID, taskID, status string, now time.Time, ttl time.Duration) (store.Issue, bool, error)
	RenewLeases(ctx context.Context, workerID string, issueIDs []string, now time.Time, ttl time.Duration) (int, error)
	ReleaseIssue(ctx context.Context, issueID, nextStatus string) (store.Issue, bool, error)
	ListIssueRepoBindings(ctx context.Context, issueID string) ([]store.IssueRepoBinding, error)
	GetRepo(ctx context.Context, id string) (store.Repo, error)
	ListRepos(ctx context.Context, projectID string) ([]store.Repo, error)
	ListAttempts(ctx context.Context, issueID, taskID string) ([]store.Attempt, error)
	UpsertAttempt(ctx context.Context, a store.Attempt) (store.Attempt, error)
	GetChatSession(ctx context.Context, id string) (store.ChatSession, error)
	GetChatSessionByTaskID(ctx context.Context, taskID string) (store.ChatSession, error)
	CreateChatSession(ctx context.Context, s store.ChatSession) error
	UpdateChatSession(ctx context.Context, s store.ChatSession) error
	ListChatEventsBefore(ctx context.Context, chatID string, beforeSeq int64, limit int) ([]store.ChatEvent, error)
}

// Snapshots is the hub's shadow repos (snapshot.Service): captures of a machine's
// checkouts, a chat's stored turns, and restores onto another machine.
type Snapshots interface {
	Capture(ctx context.Context, req snapshot.CaptureRequest) (snapshot.Capture, error)
	Release(ctx context.Context, c snapshot.Capture)
	Latest(ctx context.Context, chats []string) (states []snapshot.RepoState, pending bool, err error)
	Rows(ctx context.Context, chatID string) ([]snapshot.Snapshot, error)
	Changes(ctx context.Context, repoID, from, to string) ([]gitutil.FileChange, error)
	History(ctx context.Context, info snapshot.ChatInfo, rows []snapshot.Snapshot, upTo, budget int) (snapshot.History, error)
	PutPreamble(ctx context.Context, chatID, preamble string) error
	DropPreamble(ctx context.Context, chatID string) error
	Place(ctx context.Context, req snapshot.PlaceRequest) ([]snapshot.RestoredRepo, error)
	Unplace(ctx context.Context, machine string, placed []snapshot.RestoredRepo) error
	Moved(ctx context.Context, c snapshot.Chat, repos []snapshot.RestoredRepo) error
}

// Machines resolves a machine named by its id, sid or name.
type Machines interface {
	// Resolve is the id of the machine ref names ("" none).
	Resolve(ctx context.Context, ref string) string
}

// Accounts looks up a machine's agent accounts.
type Accounts interface {
	// Lookup finds the machine's account of agent by id or name ("" its default).
	Lookup(ctx context.Context, workerID, agent, accountID string) (protocol.AgentAccount, bool)
}

// Subscriptions is the fleet's subscriptions as a switch picks the chat's account and
// asks how an agent is set up on a machine.
type Subscriptions interface {
	ChatLease(ctx context.Context, provider, requested string) (*protocol.CredentialLease, error)
	ResolveAgentSetup(ctx context.Context, issueID, projectID, workerID string, issueTags []string) (*protocol.AgentSetupSpec, error)
}

// Chats is the agent chat runtime as session moves use it.
type Chats interface {
	// Send sends cs a turn.
	Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error
	// Emit emits ev into chatID (persisted, applied, fanned out).
	Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool)
	// Close closes the chat's engine on its machine (when linked).
	Close(ctx context.Context, chatID string)
	// TurnIdle reports whether the chat's turn has ended.
	TurnIdle(cs store.ChatSession) bool
	// Stop cancels the chat's turn with a grace period and closes its engine.
	Stop(ctx context.Context, cs store.ChatSession, graceS int, recordEvent bool) (store.ChatSession, error)
	// ResolveTarget fills a new chat's machine, agent, account and model defaults.
	ResolveTarget(ctx context.Context, cs *store.ChatSession)
	// InitNotesCursor starts a new chat's fleet-notes cursor at now.
	InitNotesCursor(ctx context.Context, cs *store.ChatSession)
}

// Tasks is the task lifecycle: status changes, stops, and a new dispatch.
type Tasks interface {
	// SetStatus sets task id's status with summary (no git result, no exit code).
	SetStatus(ctx context.Context, id, status, summary string, causedBy store.Cause) (store.Task, error)
	// SetPendingCause records the cause of the status the task's machine reports next.
	SetPendingCause(taskID, status string, c store.Cause)
	// CancelWithGrace asks the task's machine to stop it within graceS seconds.
	CancelWithGrace(taskID string, graceS int) bool
	// Wait delivers the task once it ends; the func stops waiting.
	Wait(taskID string) (<-chan store.Task, func())
	// RecordTransition notes a task's status change on its timeline.
	RecordTransition(ctx context.Context, t store.Task, from string, causedBy store.Cause, detail string)
	// Dispatch dispatches req, running onCreated as soon as the task row exists.
	Dispatch(ctx context.Context, req fleetapi.DispatchRequest, onCreated func(context.Context, store.Task)) (fleetapi.DispatchResult, error)
}

// Work is the work core as session moves use it: issues, their branches, leases,
// attempts and approval, repos on machines, and holds.
type Work interface {
	// TaskIsIssue reports whether issueID is a Syre issue (not an external tracker's).
	TaskIsIssue(ctx context.Context, issueID string) bool
	// IssueBranch is the branch an issue's work goes on.
	IssueBranch(ctx context.Context, tk store.Issue) string
	// LeaseTTL is how long an issue lease lasts without a renewal.
	LeaseTTL(ctx context.Context) time.Duration
	// AttemptEnded runs what follows an attempt's end (learned rules and the like).
	AttemptEnded(ctx context.Context, issueID, taskID string, n int)
	// ApprovalPolicy is the issue's approval policy.
	ApprovalPolicy(ctx context.Context, issueID string) string
	// ApprovalMode is the approval mode an issue chat of agent runs with.
	ApprovalMode(agent string, sandboxed bool, acct *protocol.AgentAccount) protocol.ApprovalMode
	// DirectIssueSession reports whether t is a session started directly on its issue.
	DirectIssueSession(t store.Task) bool
	// StartDirectIssue moves the issue of a direct session to running.
	StartDirectIssue(ctx context.Context, taskID, issueID string) error
	// RepoForPath is the repo whose checkout holds path on workerID.
	RepoForPath(ctx context.Context, workerID, path string) (store.Repo, bool)
	// CheckoutPath is workerID's checkout of repo.
	CheckoutPath(ctx context.Context, workerID string, repo store.Repo) (string, bool)
	// Hold refuses an automatic migration of t to to that a hold blocks (an error
	// wrapping ErrMigrateRefused).
	Hold(ctx context.Context, t store.Task, to string) error
}

// Updates tells the web app about records (fleet.update).
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Timeline is the fleet timeline.
type Timeline interface {
	Record(ctx context.Context, e store.FleetEvent) store.FleetEvent
}

// Audit is the hub's audit log, with whole rows.
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Deps is what New needs.
type Deps struct {
	Store Store
	// Snapshots is the hub's shadow repos (nil: the hub keeps none, and nothing moves).
	Snapshots func() Snapshots
	// Links are the machines' links: whether one is up, a request and its reply, and a
	// machine's name for people.
	Links         fleet.Links
	Machines      Machines
	Accounts      Accounts
	Subscriptions Subscriptions
	Chats         Chats
	Tasks         Tasks
	Work          Work
	Updates       Updates
	Timeline      Timeline
	Audit         Audit
	// Lifetime is the hub's lifetime: only its end cancels a migration under way.
	Lifetime context.Context
	// StopSlack is how long past its grace period a stopping task may take to report
	// that it ended.
	StopSlack func() time.Duration
	Logger    *slog.Logger
}

// Service is the state of session moves: the tasks being migrated, the chats being
// switched, the sources of the checkouts they restored, and the agent session files in
// transit.
type Service struct {
	d         Deps
	migrating migrations
	switches  chatSwitches
	placed    placedSources
	files     SessionFiles
}

// New returns the session moves' service.
func New(d Deps) *Service {
	return &Service{d: d}
}

// snapshots is the hub's shadow repos (nil: none).
func (s *Service) snapshots() Snapshots {
	if s.d.Snapshots == nil {
		return nil
	}
	return s.d.Snapshots()
}

// Placed is the repository on workerID that the checkout a migration or a machine switch
// restored for work's repo was cloned from ("" none).
func (s *Service) Placed(workerID, workID, repo string) string {
	return s.placed.get(workerID, workID, repo)
}

// Switching reports whether the chat is being switched (its prompts wait).
func (s *Service) Switching(chatID string) bool {
	return s.switches.switching(chatID)
}

// BeginSwitch marks the chat as being switched until end runs: its prompts wait
// meanwhile, and a second switch is refused. ok is false (and nothing is marked) when
// the chat is being switched already.
func (s *Service) BeginSwitch(chatID string) (end func(), ok bool) {
	if !s.switches.begin(chatID) {
		return nil, false
	}
	return func() { s.switches.end(chatID) }, true
}

// SessionFiles are the agent session files in transit, as the blob store scopes and
// keeps them.
func (s *Service) SessionFiles() *SessionFiles {
	return &s.files
}

// migrations guards against two migrations of one task at once.
type migrations struct {
	mu     sync.Mutex
	active map[string]bool
}

// begin marks taskID as being migrated; false when it already is.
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

// end clears the mark begin set.
func (m *migrations) end(taskID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.active, taskID)
}

// chatSwitches guards against two switches of one chat at once.
type chatSwitches struct {
	mu     sync.Mutex
	active map[string]bool
}

// begin marks chatID as being switched; false when it already is.
func (c *chatSwitches) begin(chatID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		c.active = map[string]bool{}
	}
	if c.active[chatID] {
		return false
	}
	c.active[chatID] = true
	return true
}

// end clears the mark begin set.
func (c *chatSwitches) end(chatID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.active, chatID)
}

// switching reports whether the chat is being switched (its prompts wait).
func (c *chatSwitches) switching(chatID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active[chatID]
}

// placedSources remembers the repository on a machine each checkout a migration or a
// machine switch restored was cloned from, for the work's bindings there until the
// machine reports a checkout of the repo (a repo without a remote has no other source).
type placedSources struct {
	mu      sync.Mutex
	sources map[string]string
}

// placedKey is the key of work's repo on workerID.
func placedKey(workerID, workID, repo string) string {
	return workerID + "\x00" + workID + "\x00" + repo
}

// set remembers path as the source of the checkout restored for work's repo on
// workerID ("" is not remembered).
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

// attemptNumber is the task's latest attempt (its issue's, for an issue task) and the
// number a migration's attempt gets.
func (s *Service) attemptNumber(ctx context.Context, t store.Task) (store.Attempt, int) {
	var rows []store.Attempt
	if s.d.Work.TaskIsIssue(ctx, t.IssueID) {
		rows, _ = s.d.Store.ListAttempts(ctx, t.IssueID, "")
	} else {
		rows, _ = s.d.Store.ListAttempts(ctx, "", t.ID)
	}
	var prev store.Attempt
	for _, a := range rows {
		if a.Attempt >= prev.Attempt {
			prev = a
		}
	}
	return prev, max(prev.Attempt, 1) + 1
}

// workRepo is the repo of a task's checkout (named name, at dir on the task's machine,
// cloned from source there): its issue's bound repo of that name, the task's repo, the
// repo whose checkout source (or dir) is on the machine, or the project's repo of that
// name.
func (s *Service) workRepo(ctx context.Context, t store.Task, name, source, dir string) (store.Repo, bool) {
	st := s.d.Store
	if t.IssueID != "" {
		if bindings, err := st.ListIssueRepoBindings(ctx, t.IssueID); err == nil {
			for _, b := range bindings {
				if repo, err := st.GetRepo(ctx, b.RepoID); err == nil && (name == "" || repo.Name == name || len(bindings) == 1) {
					return repo, true
				}
			}
		}
	}
	if t.RepoID != "" {
		if repo, err := st.GetRepo(ctx, t.RepoID); err == nil {
			return repo, true
		}
	}
	for _, d := range []string{source, dir} {
		if repo, ok := s.d.Work.RepoForPath(ctx, t.WorkerID, d); ok {
			return repo, true
		}
	}
	if name != "" && t.ProjectID != "" {
		if repos, err := st.ListRepos(ctx, t.ProjectID); err == nil {
			for _, repo := range repos {
				if repo.Name == name {
					return repo, true
				}
			}
		}
	}
	return store.Repo{}, false
}

// machineSID is the sid of machine id ("" when it has no record).
func (s *Service) machineSID(ctx context.Context, id string) string {
	if w, err := s.d.Store.GetWorker(ctx, id); err == nil {
		return w.SID
	}
	return ""
}

// parentDir is a machine's path's folder (a machine's paths use its own separators).
func parentDir(p string) string {
	i := strings.LastIndexAny(p, `/\`)
	if i <= 0 {
		return p
	}
	return p[:i]
}

// request sends msgType to machine and decodes its answer as T, waiting up to timeout.
func request[T any](ctx context.Context, l fleet.Links, machine, msgType string, payload any, timeout time.Duration) (T, error) {
	var zero T
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env, err := l.Request(rctx, machine, msgType, payload)
	if err != nil {
		return zero, err
	}
	return protocol.DecodePayload[T](env)
}
