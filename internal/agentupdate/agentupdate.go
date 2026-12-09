// Package agentupdate keeps the fleet's coding-agent CLIs current and installed
// (docs/design/agent-cli-updates.md): it schedules per-(machine, agent) upgrades one
// machine at a time, holds pinned agents at their pins, pins an agent a machine rolled
// back, and installs the agents the fleet's subscriptions need on every machine that
// lacks them.
//
// It is a hub core package (docs/design/modules.md, "Core packages"): the controller
// builds it with New and bridges it to the hub's other clusters through Deps
// (internal/controller/wire_agentupdate.go).
package agentupdate

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Store is what the service reads and writes in the hub's store; store.Store satisfies
// it.
type Store interface {
	GetAllSettings(ctx context.Context) (map[string]string, error)
	SetSettings(ctx context.Context, kv map[string]string) error
	ListWorkers(ctx context.Context) ([]store.Worker, error)
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	SetWorkerPolicy(ctx context.Context, id, policyJSON string) error
	SetWorkerAgents(ctx context.Context, id string, agents []string) error
	ListChatSessionsByWorker(ctx context.Context, workerID string) ([]store.ChatSession, error)
	ListTasks(ctx context.Context, status protocol.TaskStatus, workerID string, limit int) ([]store.Task, error)
	ListSubscriptions(ctx context.Context, f store.SubscriptionFilter) ([]store.Subscription, error)
}

// Links is the machines' links: whether one is linked, and a message to its current link.
type Links interface {
	Linked(machine string) bool
	Send(machine, msgType string, payload any) error
}

// Browsers is the web app's live connections.
type Browsers interface {
	// BroadcastJSON sends every browser a message of msgType.
	BroadcastJSON(msgType string, payload any)
}

// Audit is the hub's audit log.
type Audit interface {
	// Record appends e, attributed to the actor in ctx when e names none.
	Record(ctx context.Context, e store.AuditEvent)
}

// Handlers routes machine messages to their handlers (fleet.Dispatcher's Handle).
type Handlers interface {
	Handle(msgType string, h fleet.Handler)
}

// Deps is what the service needs from the hub.
type Deps struct {
	Store    Store
	Links    Links
	Browsers Browsers
	Audit    Audit
	Logger   *slog.Logger
	// OnAgentsChanged runs after a linked machine reported new agents (one was installed)
	// and its row was stored: w is the row, added the agents it did not list before
	// (empty when it only lost some).
	OnAgentsChanged func(ctx context.Context, from fleet.Link, w store.Worker, added []string)
	// OnPinsChanged runs after the service changed machine w's policy from prev to next
	// to pin an agent the machine rolled back; the parent audits and pushes it as any
	// policy change.
	OnPinsChanged func(ctx context.Context, w store.Worker, prev, next protocol.MachinePolicy)
}

// Service schedules per-(worker, agent) coding-agent CLI upgrades across the fleet and
// provisions the agents the fleet's subscriptions need. Updates are automatic: the only
// way to keep a version is to pin it. An upgrade never stops a session: it waits until
// nothing on the machine runs the agent (the machine itself checks, and answers busy
// otherwise). While one runs, new dispatches of that agent avoid that machine; other
// agents there carry on.
type Service struct {
	store           Store
	links           Links
	browsers        Browsers
	audit           Audit
	logger          *slog.Logger
	onAgentsChanged func(ctx context.Context, from fleet.Link, w store.Worker, added []string)
	onPinsChanged   func(ctx context.Context, w store.Worker, prev, next protocol.MachinePolicy)

	mu      sync.Mutex
	entries map[workerAgentKey]*agentUpdateRecord
	// pins are the pins last seen per pair, so a pin change queues just the pairs it
	// changed (PinsChanged).
	pins map[workerAgentKey]agentPin
	now  func() time.Time
	kick chan struct{}

	installs installState
}

// New returns the service; Register routes the machines' messages to it.
func New(d Deps) *Service {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:           d.Store,
		links:           d.Links,
		browsers:        d.Browsers,
		audit:           d.Audit,
		logger:          logger,
		onAgentsChanged: d.OnAgentsChanged,
		onPinsChanged:   d.OnPinsChanged,
		entries:         map[workerAgentKey]*agentUpdateRecord{},
		pins:            map[workerAgentKey]agentPin{},
		now:             time.Now,
		kick:            make(chan struct{}, 1),
	}
}

// Register routes the machine messages the service handles to it: update progress,
// install progress and a machine's new agents.
func (s *Service) Register(h Handlers) {
	h.Handle(protocol.MsgWorkerAgentUpdateStatus, s.onStatus)
	h.Handle(protocol.MsgWorkerAgentInstallStatus, s.onInstallStatus)
	h.Handle(protocol.MsgWorkerAgents, s.onAgents)
}
