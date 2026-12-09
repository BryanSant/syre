// Package stall is stall handling (docs/design/stall-handling.md). syred reports, in
// every heartbeat, when it last saw each kind of progress of each hosted chat
// (protocol.SessionProgress). The Service keeps one record per agent chat and, on its
// sweep, classifies the session on a wall clock (active, waiting for the user, in a
// declared wait, quiet) and deals with a quiet one by a fixed ladder: a note with the
// facts, an interrupt of an inert command (automatic work), widening notes, one
// Orchestrator wake, and a stalled ending of the attempt (automatic work). Everything is
// decided here, by code: no model is asked whether a session is stuck, and no agent prose
// is read.
//
// This is the only quiet-turn detector: the chat engines' own watchdogs are gone.
//
// It is a core package (docs/design/modules.md, "Core packages"): it reaches the hub only
// through the interfaces in Deps, which internal/controller/wire_stall.go fills.
package stall

import (
	"cmp"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Store is what stall handling reads and writes in the hub's store; store.Store
// satisfies it.
type Store interface {
	GetChatSession(ctx context.Context, id string) (store.ChatSession, error)
	GetTask(ctx context.Context, id string) (store.Task, error)
	GetIssue(ctx context.Context, id string) (store.Issue, error)
	GetProject(ctx context.Context, id string) (store.Project, error)
	ListRepos(ctx context.Context, projectID string) ([]store.Repo, error)
	ResolveID(ctx context.Context, kind ids.Kind, ref string) (string, error)
	GetAllSettings(ctx context.Context) (map[string]string, error)
	ListSessionStalls(ctx context.Context) (map[string]string, error)
	PutSessionStall(ctx context.Context, chatID, stallJSON string, at time.Time) error
	DeleteSessionStall(ctx context.Context, chatID string) error
}

// Links are the machines' links: whether one is up, a message to it, a request and its
// reply.
type Links interface {
	fleet.Links
	Send(machine, msgType string, payload any) error
}

// Chats is the hub's agent chat runtime.
type Chats interface {
	// Send sends cs a turn.
	Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error
	// Emit emits ev into chatID (persisted, applied, fanned out).
	Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool)
	// Error ends chatID's turn with a hub-side error.
	Error(ctx context.Context, chatID string, e protocol.AgentChatError)
	// Close closes chatID's engine.
	Close(ctx context.Context, chatID string)
	// Runtime is chatID's live turn state.
	Runtime(chatID string) Runtime
}

// Runtime is one chat's live turn state, read under its own lock.
type Runtime interface {
	// Turn is the running turn (turnID "" between turns or before the engine named it),
	// whether the engine runs one, and how many asks wait on the user.
	Turn() (turnID string, active bool, asks int)
	// FollowUp queues text for the end of the running turn when one runs ("" queues
	// nothing) and reports whether one runs.
	FollowUp(text string) (midTurn bool)
}

// Audit is the hub's audit log.
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Updates tells browsers about a record (fleet.update).
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Background runs work on the hub's lifetime.
type Background interface {
	Go(fn func(ctx context.Context)) bool
}

// Questions are the questions chats ask the user.
type Questions interface {
	// Pending reports a question of chatID that waits for the user's answer.
	Pending(ctx context.Context, chatID string) bool
}

// Wake is a stalled_session pulse trigger: the Orchestrator is asked about a session.
type Wake struct {
	ProjectID, ProjectName string
	IssueID, IssueSID      string
	Summary                string
	WorkerID, TaskID       string
	// TargetChat is the Orchestrator chat that dispatched the session ("" for none).
	TargetChat string
}

// Pulse raises the Orchestrator's pulse triggers.
type Pulse interface {
	StalledSession(ctx context.Context, w Wake)
}

// Forge finds the forge client of a git remote.
type Forge interface {
	ClientFor(ctx context.Context, remoteURL string) (forge.Repo, forge.Client, error)
}

// Deps is what the Service needs from the hub.
type Deps struct {
	Store      Store
	Links      Links
	Chats      Chats
	Audit      Audit
	Updates    Updates
	Background Background
	Questions  Questions
	Pulse      Pulse
	Forge      Forge
	// Now is the stall clock (nil: time.Now). Minute, when it returns a positive length,
	// is one minute of the stall settings (MinuteEnv); CIPoll, when positive, how often a
	// CI-checks condition reads the forge. Both are read on every use.
	Now    func() time.Time
	Minute func() time.Duration
	CIPoll func() time.Duration
	Logger *slog.Logger
}

// Service holds the stall record of every agent chat Syre watches.
type Service struct {
	store      Store
	links      Links
	chats      Chats
	auditLog   Audit
	updates    Updates
	background Background
	questions  Questions
	pulse      Pulse
	forge      Forge
	clock      func() time.Time
	minute     func() time.Duration
	ciPoll     func() time.Duration
	logger     *slog.Logger

	mu     sync.Mutex
	recs   map[string]*record // chat id → record
	loaded bool
	// timings overrides the ladder (tests: seconds; zero fields use the settings). A
	// test changes it while sweeps run, so it is read under mu.
	timings Timings
}

// New returns the stall Service.
func New(d Deps) *Service {
	return &Service{
		store: d.Store, links: d.Links, chats: d.Chats, auditLog: d.Audit, updates: d.Updates,
		background: d.Background, questions: d.Questions, pulse: d.Pulse, forge: d.Forge,
		clock: d.Now, minute: d.Minute, ciPoll: d.CIPoll, logger: cmp.Or(d.Logger, slog.Default()),
		recs: map[string]*record{},
	}
}

// Now is the stall clock.
func (s *Service) Now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// minuteLen is one minute of the stall settings when the e2e suites shorten it, else 0.
func (s *Service) minuteLen() time.Duration {
	if s.minute == nil {
		return 0
	}
	return s.minute()
}

// SetTimings overrides the stall settings (tests: a ladder of seconds), also while sweeps
// run.
func (s *Service) SetTimings(t Timings) {
	s.mu.Lock()
	s.timings = t
	s.mu.Unlock()
}
