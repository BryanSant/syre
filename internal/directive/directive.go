// Package directive is the hub's policy directives (machine pause, drain, throttle and
// guardrails, provider disable, autopilot pause) and the Orchestrator's set_policy with
// its confirm-mode proposals. A directive is stored, enforced and ended here: the expiry
// loop warns five minutes before a directive's until and ends it at until, a machine
// directive is pushed to its machine's daemon (and again on every new link), and a
// suspend_running pause suspends and resumes the machine's sessions.
//
// It is a core package (docs/design/modules.md, "Core packages"): it reaches the hub only
// through the interfaces in Deps, which internal/controller/wire_directive.go fills. Its
// REST routes are internal/directive/directivehttp.
package directive

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

const (
	// warnBefore is how early a directive's expiry wakes the board pulse.
	warnBefore = 5 * time.Minute
	// reapEvery is the safety pass that expires anything the single timer missed.
	reapEvery = 30 * time.Second
	// idleDelay is how long the timer sleeps when nothing is scheduled to expire.
	idleDelay = 24 * time.Hour
	reasonMax = 500

	AuditCreate = "directive.create"
	AuditEnd    = "directive.end"
	AuditExpire = "directive.expire"

	actionCreated = "created"
	actionEnded   = "ended"
	actionExpired = "expired"
)

// Cause attributes suspend/resume and expiry to the directive engine, not to a user hold.
var Cause = store.Cause{Actor: store.ActorSystem, Source: "directive", Confidence: store.ConfidenceCertain}

// Input is a request to create a policy directive.
type Input struct {
	Kind   string
	Target string
	Until  *time.Time
	Reason string
	Params store.DirectiveParams
}

// Store is what directives read and write in the hub's store; store.Store satisfies it.
type Store interface {
	ListDirectives(ctx context.Context, f store.DirectiveFilter) ([]store.Directive, error)
	GetDirective(ctx context.Context, id string) (store.Directive, error)
	CreateDirective(ctx context.Context, d store.Directive) (store.Directive, error)
	EndDirective(ctx context.Context, id, endedBy string, at time.Time) (bool, error)
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	GetProject(ctx context.Context, id string) (store.Project, error)
	ListProjects(ctx context.Context) ([]store.Project, error)
	ResolveID(ctx context.Context, kind ids.Kind, ref string) (string, error)
	GetSetting(ctx context.Context, key string) (string, bool, error)
	ListDevices(ctx context.Context) ([]store.Device, error)
	CreatePolicyProposal(ctx context.Context, p store.PolicyProposal) (store.PolicyProposal, error)
	GetPolicyProposal(ctx context.Context, id string) (store.PolicyProposal, error)
	DecidePolicyProposal(ctx context.Context, id, status, decidedBy, directiveID string, at time.Time) (bool, error)
	ListPolicyProposals(ctx context.Context, f store.PolicyProposalFilter) ([]store.PolicyProposal, error)
}

// Links are the machines' links: whether one is up, its label, and a message to it that
// does not wait for room.
type Links interface {
	// Linked reports whether machine has a live link.
	Linked(machine string) bool
	// Label names machine for people: its name, else its id.
	Label(ctx context.Context, machine string) string
	// Send queues a message for machine's current link.
	Send(machine, msgType string, payload any) error
	// SendOn queues a message on link (fleet.ErrNoLink once it is gone).
	SendOn(link fleet.Link, msgType string, payload any) error
}

// Timeline is the fleet timeline.
type Timeline interface {
	Record(ctx context.Context, e store.FleetEvent) store.FleetEvent
}

// Audit is the hub's audit log.
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Updates tells browsers about a record (fleet.update).
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Machines are the hub's view of its machines beyond the store.
type Machines interface {
	// Resolve maps a machine id, sid or name to its id (ref itself when unknown).
	Resolve(ctx context.Context, ref string) string
	// Policy is w's machine policy as the daemon gets it.
	Policy(w store.Worker) *protocol.MachinePolicy
	// Lifts are the policy rules approved break-glass overrides suspend on machine.
	Lifts(ctx context.Context, machine string) []protocol.PolicyLift
	// Pins are the agent CLI pins in force on w.
	Pins(ctx context.Context, w store.Worker) protocol.AgentPins
	// Facts decodes a machine's facts JSON (nil when there are none).
	Facts(raw string) *protocol.MachineFacts
	// OSName is the canonical name of an OS (darwin, windows, linux, …).
	OSName(os string) string
	// NoteBlock records that rule kept work off machine (the placement log).
	NoteBlock(machine, rule, subject, msg string)
}

// Sessions suspend and resume a machine's managed sessions.
type Sessions interface {
	// OnMachine lists machine's tasks and chats.
	OnMachine(ctx context.Context, machine string) ([]store.Task, []store.ChatSession)
	// Suspendable reports whether t can be suspended at all.
	Suspendable(t store.Task) bool
	SuspendTask(ctx context.Context, t store.Task, by string) error
	SuspendChat(ctx context.Context, cs store.ChatSession, by string) error
	ResumeTask(ctx context.Context, t store.Task) error
	ResumeChat(ctx context.Context, cs store.ChatSession) error
}

// Providers are the agents and accounts a provider.disable names.
type Providers interface {
	// ResolveTarget resolves a provider.disable target and its scope (agent or account).
	ResolveTarget(ctx context.Context, target, scope string) (string, string, error)
	// Label names an agent for people.
	Label(agent string) string
	// Canonical is an agent name's canonical form (ok false: not a known agent).
	Canonical(name string) (string, bool)
	// Apply follows a provider.disable that began or ended (credentials, fallbacks).
	Apply(ctx context.Context, d store.Directive, ended bool)
}

// Hub is what a directive's effects reach beyond the machines: the scheduler, the
// autopilot view and the board pulse.
type Hub interface {
	// KickScheduler asks for a scheduler pass soon.
	KickScheduler()
	// AutopilotChanged tells browsers the autopilot state changed.
	AutopilotChanged(ctx context.Context)
	// NotifyExpiring wakes the board pulse about a directive expiring or expired.
	NotifyExpiring(ctx context.Context, projectID, chatID, summary string)
}

// Deps is what the Service needs from the hub.
type Deps struct {
	Store     Store
	Links     Links
	Timeline  Timeline
	Audit     Audit
	Updates   Updates
	Machines  Machines
	Sessions  Sessions
	Providers Providers
	Hub       Hub
	// AgentSetup applies set_policy(directive="agent.setup").
	AgentSetup func(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error)
	// Now is the directive clock (nil: time.Now); read on every use, from the expiry
	// loop's goroutine too.
	Now    func() time.Time
	Logger *slog.Logger
}

// Service holds the expiry loop's state and serializes proposal decisions.
type Service struct {
	store      Store
	links      Links
	timeline   Timeline
	auditLog   Audit
	updates    Updates
	machines   Machines
	sessions   Sessions
	providers  Providers
	hub        Hub
	agentSetup func(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error)
	now        func() time.Time
	logger     *slog.Logger

	// kick wakes the expiry loop so it re-arms after a create or an end.
	kick chan struct{}
	// mu guards warned: which directives already got the 5-minute warning (in memory;
	// a restart inside the window may warn again).
	mu     sync.Mutex
	warned map[string]struct{}
	// proposalMu serializes deciding policy proposals: one decision, one directive.
	proposalMu sync.Mutex
}

// New returns the directive Service; Run starts its expiry loop.
func New(d Deps) *Service {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:      d.Store,
		links:      d.Links,
		timeline:   d.Timeline,
		auditLog:   d.Audit,
		updates:    d.Updates,
		machines:   d.Machines,
		sessions:   d.Sessions,
		providers:  d.Providers,
		hub:        d.Hub,
		agentSetup: d.AgentSetup,
		now:        d.Now,
		logger:     logger,
		kick:       make(chan struct{}, 1),
		warned:     map[string]struct{}{},
	}
}

// Clock is the directive clock's now.
func (s *Service) Clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// List lists the directives f selects.
func (s *Service) List(ctx context.Context, f store.DirectiveFilter) ([]store.Directive, error) {
	return s.store.ListDirectives(ctx, f)
}

// Proposals lists the policy proposals f selects.
func (s *Service) Proposals(ctx context.Context, f store.PolicyProposalFilter) ([]store.PolicyProposal, error) {
	return s.store.ListPolicyProposals(ctx, f)
}
