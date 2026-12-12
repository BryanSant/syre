// Package subscription is the fleet's agent subscriptions: the sealed credential
// bundles, the sign-ins browsers start on a machine, the sign-ins machines report
// (credential harvests), the run leases, the machine that keeps (probes) each
// subscription, Grok accounts' prepaid balances, API-key accounts' spend, and the
// agent profiles and setup bindings sessions run with.
//
// It is a core package (docs/design/modules.md, "Core packages"): the controller builds
// one Service from Deps and bridges it to the rest of the hub in
// internal/controller/wire_subscription.go.
//
// Locking: the Service's mutex guards its own maps only and is a leaf. Nothing is
// called out (Deps, a Browser) while it is held, so the hub may call the Service while
// holding its own lock.
package subscription

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

// Store is the part of the hub's store subscriptions use; store.Store satisfies it.
type Store interface {
	ids.Resolver

	ResetAllSubscriptionActiveSlots(ctx context.Context) error
	ListSubscriptions(ctx context.Context, f store.SubscriptionFilter) ([]store.Subscription, error)
	GetSubscription(ctx context.Context, idOrName string) (store.Subscription, error)
	CreateSubscription(ctx context.Context, p store.Subscription) (store.Subscription, error)
	UpdateSubscription(ctx context.Context, p store.Subscription) error
	DeleteSubscription(ctx context.Context, id string) error
	ReorderSubscriptions(ctx context.Context, ids []string) error
	RecoverExpiredSubscriptionCooldowns(ctx context.Context, now time.Time) (int64, error)
	AcquireSubscriptionSlot(ctx context.Context, id string) (bool, error)
	ReleaseSubscriptionSlot(ctx context.Context, id string) error

	ListAgentAccounts(ctx context.Context) ([]store.AgentAccountRecord, error)

	ListWorkers(ctx context.Context) ([]store.Worker, error)
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	GetTask(ctx context.Context, id string) (store.Task, error)
	GetChatSession(ctx context.Context, id string) (store.ChatSession, error)
	ListChatSessionsByWorker(ctx context.Context, workerID string) ([]store.ChatSession, error)
	ListChatEvents(ctx context.Context, chatID string, afterSeq int64, limit int) ([]store.ChatEvent, error)
	GetProject(ctx context.Context, id string) (store.Project, error)
	GetIssue(ctx context.Context, id string) (store.Issue, error)

	GetSetting(ctx context.Context, key string) (string, bool, error)
	SetSettings(ctx context.Context, kv map[string]string) error

	ListAgentProfiles(ctx context.Context) ([]store.AgentProfileRecord, error)
	GetAgentProfile(ctx context.Context, idOrName string) (store.AgentProfileRecord, error)
	CreateAgentProfile(ctx context.Context, p store.AgentProfileRecord) (store.AgentProfileRecord, error)
	UpdateAgentProfile(ctx context.Context, p store.AgentProfileRecord) error
	DeleteAgentProfile(ctx context.Context, idOrName string) error
	ListAgentSetupBindings(ctx context.Context) ([]store.AgentSetupBinding, error)
	GetAgentSetupBinding(ctx context.Context, scope store.SetupScope, id string) (store.AgentSetupBinding, error)
	UpsertAgentSetupBinding(ctx context.Context, b store.AgentSetupBinding) error
	DeleteAgentSetupBinding(ctx context.Context, scope store.SetupScope, id string) error
}

// Links is the machines' links: whether one is up, and a message to its current link.
type Links interface {
	Linked(machine string) bool
	Send(machine, msgType string, payload any) error
}

// Machines is what the hub knows of the connected machines beyond their links.
type Machines interface {
	// AnyLinked is some connected machine ("" when none is).
	AnyLinked() string
	// ChatAgents is the agents machine runs as agent chats (its worker.hello
	// chat_agents; nil when it is not connected).
	ChatAgents(machine string) map[string]bool
	// OpenChats is each connected machine's open chats, from its last heartbeat.
	OpenChats() map[string][]string
	// HubMachine returns a test of whether a machine record is the hub's own machine.
	HubMachine() func(store.Worker) bool
	// Resolve is the machine id a ref (id, sid or name) names.
	Resolve(ctx context.Context, ref string) string
}

// Browser is the one browser connection a sign-in belongs to: its events, which carry
// the sign-in URL and code, go to it alone. Browser values are compared with ==, so the
// same connection must always give equal values.
type Browser interface {
	Send(msgType string, payload any)
}

// Updates tells the web app about records (fleet.update).
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Audit is the hub's audit log.
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Timeline is the fleet timeline.
type Timeline interface {
	Record(ctx context.Context, e store.FleetEvent) store.FleetEvent
}

// Background runs work on the hub's lifetime.
type Background interface {
	Go(fn func(ctx context.Context)) bool
}

// Policy is the orchestrator policy set_policy(agent.setup) honours.
type Policy interface {
	// WritesConfirm reports orchestrator_policy_writes=confirm: policy is the user's to change.
	WritesConfirm(ctx context.Context) bool
	// OrchestratorCause is the cause of a policy change the orchestrator makes.
	OrchestratorCause(ctx context.Context) store.Cause
}

// Push sends the people's devices a notification about a subscription's sign-in.
type Push interface {
	CredentialExpired(subscriptionID, provider, name, reason string)
}

// Deps is what the Service needs from the hub.
type Deps struct {
	Store Store
	// Box is the box that seals per-record secrets (nil until the hub has one).
	Box        func() *secrets.Box
	Links      Links
	Machines   Machines
	Updates    Updates
	Audit      Audit
	Timeline   Timeline
	Background Background
	Policy     Policy
	Push       Push
	// OnAccountsChanged pushes the fleet's account list to browsers.
	OnAccountsChanged func(ctx context.Context)
	// OnSubscriptionAdded runs after a subscription is created (the fleet's agent CLIs
	// follow the subscriptions).
	OnSubscriptionAdded func(ctx context.Context)
	// OnOrchestratorChanged runs after the subscription the Orchestrator runs on, or
	// that subscription's default model or effort, changed.
	OnOrchestratorChanged func(ctx context.Context)
	// XAIBase and XAIHTTP override the xAI Management API's base URL and client (tests;
	// "" and nil: the real ones).
	XAIBase func() string
	XAIHTTP func() *http.Client
	Logger  *slog.Logger
}

// Service is the fleet's subscriptions.
type Service struct {
	st         Store
	box        func() *secrets.Box
	links      Links
	machines   Machines
	updates    Updates
	audit      Audit
	timeline   Timeline
	background Background
	policy     Policy
	push       Push
	onAccounts func(ctx context.Context)
	onAdded    func(ctx context.Context)
	onCrown    func(ctx context.Context)
	xaiBase    func() string
	xaiHTTP    func() *http.Client
	logger     *slog.Logger

	// keepers is which machine keeps (probes) each subscription (keepers.go).
	keepers keepers
	// xai holds Grok accounts' prepaid balances (xai.go).
	xai xaiBalances
	// spend caches API-key accounts' cost (spend.go).
	spend spendCache

	mu sync.Mutex
	// logins are the active sign-ins by login id, loginPtys the same by handover PTY id.
	logins    map[string]*login
	loginPtys map[string]*login
	// harvestWait is how long a sign-in's done event waits for its harvest
	// (loginHarvestWait; tests shorten it).
	harvestWait time.Duration
	// harvestWaiters wait for the harvest of an import from a machine, by request id.
	harvestWaiters map[string]chan protocol.CredentialHarvestResult
	// autoHarvests are the sign-in detections asked of machines, by request id (detect.go).
	autoHarvests map[string]autoHarvest
	// leases is the subscription each run holds a slot of, by owner key ("task:<id>").
	leases map[string]string
}

// New builds the Service.
func New(d Deps) *Service {
	return &Service{
		st:             d.Store,
		box:            d.Box,
		links:          d.Links,
		machines:       d.Machines,
		updates:        d.Updates,
		audit:          d.Audit,
		timeline:       d.Timeline,
		background:     d.Background,
		policy:         d.Policy,
		push:           d.Push,
		onAccounts:     d.OnAccountsChanged,
		onAdded:        d.OnSubscriptionAdded,
		onCrown:        d.OnOrchestratorChanged,
		xaiBase:        d.XAIBase,
		xaiHTTP:        d.XAIHTTP,
		logger:         d.Logger,
		logins:         map[string]*login{},
		loginPtys:      map[string]*login{},
		harvestWait:    loginHarvestWait,
		harvestWaiters: map[string]chan protocol.CredentialHarvestResult{},
		autoHarvests:   map[string]autoHarvest{},
		leases:         map[string]string{},
	}
}

// secretBox is the hub's secret box (nil until it has one).
func (s *Service) secretBox() *secrets.Box {
	if s.box == nil {
		return nil
	}
	return s.box()
}

// ResetActiveSlots clears the subscriptions' active slots: slots left marked active by
// a hub that stopped would keep subscriptions busy.
func (s *Service) ResetActiveSlots(ctx context.Context) {
	if s.st == nil {
		return
	}
	if err := s.st.ResetAllSubscriptionActiveSlots(ctx); err != nil {
		s.logger.Warn("could not reset the subscriptions' active slots", "err", err)
	}
}

// Register routes the sign-in and harvest messages machines send to the Service.
func (s *Service) Register(d fleet.Dispatcher) {
	d.Handle(protocol.MsgAgentLoginEvent, func(_ context.Context, from fleet.Link, env protocol.Envelope) {
		s.onLoginEvent(from.Machine, env)
	})
	d.Handle(protocol.MsgCredentialHarvestResult, func(ctx context.Context, from fleet.Link, env protocol.Envelope) {
		s.onHarvestResult(ctx, from.Machine, env)
	})
}

// Linked starts over the subscriptions a (re)connected machine keeps (a new connection
// is a new syred state), creates the mock subscriptions and detects its sign-ins.
func (s *Service) Linked(ctx context.Context, m fleet.Machine, agents []string) {
	s.keepers.forget(m.ID)
	s.EnsureMockSubscriptions(ctx, agents)
	s.Detect(m, agents)
	s.AssignKeepersSoon()
}

// Disconnected ends a machine's sign-ins; what it kept moves to another machine with
// the CLI.
func (s *Service) Disconnected(_ context.Context, machine string) {
	s.cleanupMachineLogins(machine)
	s.keepers.forget(machine)
	s.AssignKeepersSoon()
}
