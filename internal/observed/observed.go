// Package observed is the hub's side of sessions started outside Syre (observed
// sessions): their transcripts while a browser views them (memory only), adopting one
// into a managed Agent Chat (now, on interrupt, or once it is idle), releasing a managed
// chat to another client and taking it back, and the machines' listening ports.
//
// It is a core package (docs/design/modules.md, "Core packages"): the controller builds
// its Service with New, hands it the hub through the interfaces below
// (internal/controller/wire_observed.go), and registers its machine message handlers
// and disconnect hook. Its REST routes are observedhttp.
package observed

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Store is what the package reads and writes: tasks, chats and one setting.
type Store interface {
	GetTask(ctx context.Context, id string) (store.Task, error)
	GetExternalTask(ctx context.Context, workerID, externalID string) (store.Task, error)
	GetChatSession(ctx context.Context, id string) (store.ChatSession, error)
	CreateChatSession(ctx context.Context, s store.ChatSession) error
	GetSetting(ctx context.Context, key string) (value string, ok bool, err error)
	NewSID(ctx context.Context, kind ids.Kind) (string, error)
}

// Links are the machines' links: whether one is up, a request and its reply, a message,
// and a machine's name for people.
type Links interface {
	fleet.Links
	Send(machine, msgType string, payload any) error
}

// Chats is the agent chat runtime as adoption and release use it.
type Chats interface {
	// Emit emits ev into chatID (persisted, applied, fanned out).
	Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool)
	// BuildOpen builds the agent.chat.open that starts cs's engine on its machine.
	BuildOpen(ctx context.Context, cs store.ChatSession) (protocol.AgentChatOpen, error)
	// ResolveTarget fills a new chat's machine, agent, account and model defaults.
	ResolveTarget(ctx context.Context, cs *store.ChatSession)
	// ResolveAsks ends the chat's pending asks for reason.
	ResolveAsks(chatID, reason string, cancel bool)
	// ProjectOf is the project of a chat adopted from the observed task t.
	ProjectOf(ctx context.Context, t store.Task, cs store.ChatSession) (string, error)
	// InitNotesCursor starts a new chat's fleet-notes cursor at now.
	InitNotesCursor(ctx context.Context, cs *store.ChatSession)
}

// Tasks changes a task's status (with its timeline and broadcasts).
type Tasks interface {
	SetStatus(ctx context.Context, id string, status protocol.TaskStatus, summary string, causedBy store.Cause) (store.Task, error)
}

// Accounts looks up a machine's agent account by id or name.
type Accounts interface {
	Lookup(ctx context.Context, workerID, agent, accountID string) (protocol.AgentAccount, bool)
}

// Audit is the hub's audit log.
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Browsers tells the web app: a fleet.update of a kind, or a message of its own type.
type Browsers interface {
	Broadcast(kind protocol.FleetKind, item any)
	BroadcastJSON(msgType string, payload any)
}

// Background runs work on the hub's lifetime.
type Background interface {
	Go(fn func(ctx context.Context)) bool
}

// Deps is what New needs.
type Deps struct {
	Store      Store
	Links      Links
	Chats      Chats
	Tasks      Tasks
	Accounts   Accounts
	Audit      Audit
	Browsers   Browsers
	Background Background
	// Lifetime is the hub's lifetime: an armed "Adopt when idle" watch ends with it.
	Lifetime context.Context
	// AdoptSettle is how long an armed "Adopt when idle" session must stay idle with no
	// active background jobs before it is stopped and adopted (nil: 1.5s).
	AdoptSettle func() time.Duration
	// OnAdopted is called after a standard Adopt transfers an observed task into cs (not
	// called for AdoptForReply, which handles the answered question directly).
	OnAdopted func(ctx context.Context, taskID string, cs store.ChatSession)
}

// Service is the observed sessions' state: transcripts being viewed, pending "Adopt when
// idle" watches, and the machines' latest listening ports.
type Service struct {
	d             Deps
	transcripts   transcriptCache
	pendingAdopts pendingAdoptState
	ports         portsCache
}

// New returns the observed sessions' service.
func New(d Deps) *Service {
	return &Service{d: d}
}

// adoptSettle is the settle window of an armed "Adopt when idle".
func (s *Service) adoptSettle() time.Duration {
	if s.d.AdoptSettle == nil {
		return DefaultAdoptSettle
	}
	return s.d.AdoptSettle()
}
