// Package question is the hub's question queue (PRD §5.8b): every question an agent asks
// (Syre's ask_user tool, the agents' own question and permission prompts, and questions
// detected in their closing prose) is a persistent record in one fleet-wide queue, with
// its side conversation, its delegation to the Orchestrator, the autopilot rules that
// answer it, and the delivery of its answer back to the agent.
//
// It is a core package (docs/design/modules.md, "Core packages"): the controller builds
// one Service from Deps and bridges every other cluster through the adapters in
// internal/controller/wire_question.go. The REST surface is questionhttp.
package question

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Store is what the queue reads and writes; store.Store is one.
type Store interface {
	ids.Resolver
	NewSID(ctx context.Context, kind ids.Kind) (string, error)

	CreateQuestion(ctx context.Context, q store.Question) (store.Question, error)
	GetQuestion(ctx context.Context, id string) (store.Question, error)
	UpdateQuestion(ctx context.Context, q store.Question) error
	ListQuestions(ctx context.Context, f store.QuestionFilter) ([]store.Question, error)
	AppendQuestionMessage(ctx context.Context, m store.QuestionMessage) (store.QuestionMessage, error)
	ListQuestionMessages(ctx context.Context, questionID string) ([]store.QuestionMessage, error)
	AddQuestionReject(ctx context.Context, r store.QuestionReject) error
	ListQuestionRejects(ctx context.Context, since time.Time) ([]store.QuestionReject, error)

	CreateChatSession(ctx context.Context, s store.ChatSession) error
	GetChatSession(ctx context.Context, id string) (store.ChatSession, error)
	UpdateChatSession(ctx context.Context, s store.ChatSession) error
	DeleteChatSession(ctx context.Context, id string) error
	ListChatEvents(ctx context.Context, chatID string, afterSeq int64, limit int) ([]store.ChatEvent, error)
	ListChatEventsBefore(ctx context.Context, chatID string, beforeSeq int64, limit int) ([]store.ChatEvent, error)

	GetIssue(ctx context.Context, id string) (store.Issue, error)
	ListIssueEdgesByProject(ctx context.Context, projectID string) ([]store.IssueEdge, error)
	GetTask(ctx context.Context, id string) (store.Task, error)
	ListTasks(ctx context.Context, status protocol.TaskStatus, workerID string, limit int) ([]store.Task, error)
	GetProject(ctx context.Context, id string) (store.Project, error)
	GetRepo(ctx context.Context, id string) (store.Repo, error)
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	ListWorkers(ctx context.Context) ([]store.Worker, error)

	GetAllSettings(ctx context.Context) (map[string]string, error)
	SetSettings(ctx context.Context, kv map[string]string) error
}

// Links is the machines' links: an answer to an agent's own prompt and a checkpoint go
// to the machine running the chat.
type Links interface {
	fleet.Links
	Send(machine, msgType string, payload any) error
}

// RuntimeState is a chat's in-memory runtime as the queue uses it, under the chat's lock.
type RuntimeState struct {
	// Asks are the chat's pending ask_user and request_user_action calls, by the
	// elicitation id their card shows. The map is the chat's own: changes stick.
	Asks map[string]*PendingAsk
	// Busy: the chat's engine runs a turn.
	Busy bool
}

// Runtime is one chat's in-memory runtime.
type Runtime interface {
	// Locked runs fn holding the chat's lock (the queue's own lock may be taken inside,
	// never the reverse).
	Locked(fn func(rt RuntimeState))
}

// Chats is the agent chat runtime.
type Chats interface {
	// Send sends cs a turn.
	Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error
	// Emit emits ev into chatID (persisted, applied, fanned out); false when it was a
	// duplicate or the chat does not exist.
	Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool)
	// TurnIdle reports whether cs's engine turn is idle and can take a turn now.
	TurnIdle(cs store.ChatSession) bool
	// ResolveTarget fills the machine, agent and account a new chat runs on.
	ResolveTarget(ctx context.Context, cs *store.ChatSession)
	// RecordTransition records cs's status change from `from` in the timeline.
	RecordTransition(ctx context.Context, cs store.ChatSession, from protocol.ChatStatus, causedBy store.Cause)
	// Runtime is chatID's in-memory runtime (created on first use).
	Runtime(chatID string) Runtime
	// Forget drops a deleted chat's runtime and closes its MCP server's sessions.
	Forget(chatID string)
}

// Timeline is the fleet timeline.
type Timeline interface {
	Record(ctx context.Context, e store.FleetEvent) store.FleetEvent
}

// Updates tells browsers about a question (a fleet.update of kind "question").
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Activity is what the web shows a chat doing.
type Activity interface {
	Set(a protocol.SessionActivity)
}

// Accounts are the fleet's agent accounts.
type Accounts interface {
	// Lookup is the account of agent on workerID (accountID "" for its default).
	Lookup(ctx context.Context, workerID, agent, accountID string) (protocol.AgentAccount, bool)
	// Fleet lists every account the fleet keeps.
	Fleet(ctx context.Context) []protocol.AgentAccount
}

// Work is what the queue needs of the work core and the Orchestrator's delivery.
type Work interface {
	// ChatIssueID is the issue cs works ("" for none).
	ChatIssueID(ctx context.Context, cs store.ChatSession) string
	// InitNotesCursor starts a new chat's event notes at now.
	InitNotesCursor(ctx context.Context, cs *store.ChatSession)
	// FlushDecompositionChecks runs the decomposition checks deferred while chatID was
	// busy.
	FlushDecompositionChecks(ctx context.Context, chatID string)
}

// ErrNoOrchestratorStarter is what Orchestrators.Start returns when the hub cannot start
// an Orchestrator chat (no Server attached).
var ErrNoOrchestratorStarter = errors.New("the hub cannot start an orchestrator chat")

// Orchestrators are the Orchestrator chats that decide delegated questions.
type Orchestrators interface {
	// Current is the current Orchestrator chat, if one is live.
	Current(ctx context.Context) (store.ChatSession, bool)
	// All lists the Orchestrator chats, most recently active first.
	All(ctx context.Context) []store.ChatSession
	// Start creates an Orchestrator chat; ErrNoOrchestratorStarter when it cannot.
	Start(ctx context.Context) (store.ChatSession, error)
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a tracked goroutine with the hub's lifetime context; false (fn not
	// run) once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// ObservedAdoptState is how the adoption "Adopt and reply" asked for stands
// (ObservedAdoptResult.State): the states of observed.AdoptState an immediate adoption
// ends in, with the same wire values.
type ObservedAdoptState string

const (
	// ObservedAdopted: the session is now a managed chat.
	ObservedAdopted ObservedAdoptState = "adopted"
	// ObservedAdoptConflict: the session is live; stopping its CLI would let it be adopted.
	ObservedAdoptConflict ObservedAdoptState = "conflict"
	// ObservedAdoptCannotStop: the session is live in a host Syre cannot stop.
	ObservedAdoptCannotStop ObservedAdoptState = "cannot_stop"
)

// ObservedAdoptResult is the adoption outcome (or live conflict) of an observed session
// when "Adopt and reply" runs from a Decisions card: observed.AdoptObservedResult as this
// package's contract (a core package imports no other; the controller adapts).
type ObservedAdoptResult struct {
	OK         bool                `json:"ok"`
	State      ObservedAdoptState  `json:"state"`
	TaskID     string              `json:"task_id,omitempty"`
	ChatID     string              `json:"chat_id,omitempty"`
	ChatSID    string              `json:"chat_sid,omitempty"`
	Live       bool                `json:"live,omitzero"`
	PID        int                 `json:"pid,omitzero"`
	Status     protocol.ChatStatus `json:"status,omitempty"`
	ActiveJobs int                 `json:"active_jobs,omitzero"`
	LockHeld   bool                `json:"lock_held,omitzero"`
	CanStop    bool                `json:"can_stop,omitzero"`
	StoppedPID int                 `json:"stopped_pid,omitzero"`
	Reason     string              `json:"reason,omitempty"`
}

// ObservedTasks manages observed external tasks for questions attached to them:
// settling a task's status when an observed question opens or closes, adopting an
// observed session for "Adopt and reply", and reading its transcript on demand.
// Optional (nil in chat-only tests).
type ObservedTasks interface {
	SetStatus(ctx context.Context, taskID string, status protocol.TaskStatus, summary string, causedBy store.Cause) (store.Task, error)
	AdoptForReply(ctx context.Context, taskID string, forceStop bool) (ObservedAdoptResult, int, error)
	Transcript(ctx context.Context, taskID string) (protocol.ObservedTranscript, error)
}

// Deps is what a Service is built from.
type Deps struct {
	Store         Store
	Links         Links
	Chats         Chats
	Timeline      Timeline
	Updates       Updates
	Activity      Activity
	Accounts      Accounts
	Work          Work
	Orchestrators Orchestrators
	Background    Background
	// Observed is optional: nil when observed external task integration is unavailable.
	Observed ObservedTasks
	// OneShot runs the prose-question classifier's model call; optional: nil leaves
	// every prose question as the detector read it.
	OneShot OneShot
	// Lifetime ends when the hub shuts down: a waiting ask_user call then returns.
	Lifetime context.Context
	// AskTimeout is how long ask_user waits for the user before the agent's own call
	// limits (read on each call).
	AskTimeout func() time.Duration
	// KaShow runs `ka show <id> --json` (issue references); GHPRView runs `gh pr view`
	// for a repository (PR references).
	KaShow   func(ctx context.Context, id string) ([]byte, error)
	GHPRView func(ctx context.Context, repo, number string) ([]byte, error)
	Logger   *slog.Logger
}

// Service is the question queue. Its exported methods are what the controller, the MCP
// tools and questionhttp call.
type Service struct {
	store         Store
	links         Links
	chats         Chats
	timeline      Timeline
	updates       Updates
	activity      Activity
	accounts      Accounts
	work          Work
	orchestrators Orchestrators
	bg            Background
	observed      ObservedTasks
	oneShot       OneShot
	life          context.Context
	askTimeout    func() time.Duration
	kaShow        func(ctx context.Context, id string) ([]byte, error)
	ghPRView      func(ctx context.Context, repo, number string) ([]byte, error)
	logger        *slog.Logger

	// delegationTargetMu serializes delegationTarget, so concurrent delegations with no
	// chat to take them share the one it starts.
	delegationTargetMu sync.Mutex

	// mu serializes read-modify-write of question rows and guards the maps below. Lock
	// order: a chat's lock may be held when taking mu (hooks inside the chat runtime's
	// emit), never the reverse.
	mu sync.Mutex
	// threadText: hidden side-conversation chat id -> the answerer's messages of the
	// running turn.
	threadText map[string][]threadMsg
	// summaryWaiters: hidden chat id -> waiter for the summary turn's text.
	summaryWaiters map[string]chan string
	// timers for decided delegations (question id -> timer).
	timers map[string]*time.Timer
	// reverting: question id -> a checkpoint revert is in flight (one at a time).
	reverting map[string]bool
	// adopting: observed task id -> an "Adopt and reply" of its session is in flight (one
	// at a time: two would make two chats of one session).
	adopting map[string]bool
	// preapproved: adopted chat id -> the one tool call the user allowed on the observed
	// session's own prompt, until it is used or expires (observed_allow.go). In memory
	// only: a hub restart forgets it and the call is asked about again.
	preapproved map[string]observedPreapproval
	// observedAllowWindowOverride replaces observedAllowWindow in tests.
	observedAllowWindowOverride time.Duration
	// closed is set by Close so no new delegation timers are armed.
	closed bool
	// autoPermTimeoutOverride overrides the Auto-mode permission countdown duration in tests
	// (only when AutoPermissionTimeoutSeconds > 0).
	autoPermTimeoutOverride time.Duration
	// refCache caches resolved references briefly.
	refCache map[string]refCacheEntry
	// proseClassified: the tails sent to the prose classifier ("<scope>|<prose key>"), so
	// each is sent once; proseAwait: session scope -> the prose key of the tail it still
	// stands at (dropped when a turn begins or the session ends), so an answer for a
	// session that moved on is dropped.
	proseClassified map[string]time.Time
	proseAwait      map[string]string
	// proseDeciding: question id -> the prose classifier may still give it another shape;
	// autopilot decides who answers it once the classification ended (routeNew).
	proseDeciding map[string]bool
	// notReversibleDelayOverride replaces the wait of the not-reversible timeout in tests
	// (only while a timeout is set).
	notReversibleDelayOverride time.Duration
	// proseSlots bounds the classifications that run at once; classifyTimeout overrides
	// oneshot.DefaultTimeout in tests.
	proseSlots      chan struct{}
	classifyTimeout time.Duration
}

// New builds the Service.
func New(d Deps) *Service {
	return &Service{
		store: d.Store, links: d.Links, chats: d.Chats, timeline: d.Timeline, updates: d.Updates,
		activity: d.Activity, accounts: d.Accounts, work: d.Work, orchestrators: d.Orchestrators,
		bg: d.Background, observed: d.Observed, oneShot: d.OneShot, life: d.Lifetime, askTimeout: d.AskTimeout, kaShow: d.KaShow, ghPRView: d.GHPRView,
		logger:         cmp.Or(d.Logger, slog.Default()),
		threadText:     map[string][]threadMsg{},
		summaryWaiters: map[string]chan string{},
		timers:         map[string]*time.Timer{},
		reverting:      map[string]bool{},
		adopting:       map[string]bool{},
		preapproved:    map[string]observedPreapproval{},
		refCache:       map[string]refCacheEntry{},

		proseClassified: map[string]time.Time{},
		proseAwait:      map[string]string{},
		proseDeciding:   map[string]bool{},
		proseSlots:      make(chan struct{}, proseClassifyParallel),
	}
}

// Close stops any pending delegation timers so they cannot fire after the hub shuts
// down, and arms no new ones.
func (s *Service) Close() { s.stopAllDelegationTimers() }

// AskEnd is how a pending ask_user or request_user_action call ended without an answer.
type AskEnd string

const (
	// AskAnswered: the call got its answer (OptionID and Text, or Final text).
	AskAnswered AskEnd = ""
	// AskSuperseded: a newer identical call took the card over.
	AskSuperseded AskEnd = "superseded"
	// AskTimeout: the wait ran out.
	AskTimeout AskEnd = "timeout"
	// AskAbandoned: the caller stopped waiting (its MCP client gave up, the engine
	// restarted).
	AskAbandoned AskEnd = "abandoned"
	// AskShutdown: the hub is shutting down.
	AskShutdown AskEnd = "shutdown"
	// AskCanceled: the user stopped the turn, the chat was deleted, or the question was
	// answered elsewhere.
	AskCanceled AskEnd = "canceled"
)

// AskAnswer ends a pending ask_user or request_user_action call.
type AskAnswer struct {
	OptionID string
	Text     string
	// Reason is set when the call ended without an answer.
	Reason AskEnd
	// Final: Text is the complete tool result (an answered question).
	Final bool
}

// PendingAsk is a waiting ask_user or request_user_action call.
type PendingAsk struct {
	Answer chan AskAnswer // buffered (1)
	// QuestionID is set for ask_user calls (the question they wait on).
	QuestionID string
}

// NewPendingAsk is a waiting call for questionID ("" for a request_user_action call).
func NewPendingAsk(questionID string) *PendingAsk {
	return &PendingAsk{Answer: make(chan AskAnswer, 1), QuestionID: questionID}
}
