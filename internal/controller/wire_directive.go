package controller

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/directive/directivehttp"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// directivePart is the Hub state of policy directives and proposals (internal/directive)
// and the directive clock the hub's other policy code reads too.
type directivePart struct {
	directives *directive.Service
	// directiveNow is the policy-directive clock. The expiry loop reads it from
	// another goroutine, so tests publish a replacement with setDirectiveClock.
	directiveNow atomic.Pointer[func() time.Time]
}

// init sets the clock and builds the directive Service.
func (p *directivePart) init(h *Hub) {
	h.setDirectiveClock(time.Now)
	p.directives = directive.New(directive.Deps{
		Store:     h.store,
		Links:     directiveLinks{hubLinks{h.dispatch}},
		Timeline:  hubTimeline{h},
		Audit:     directiveAudit{h},
		Updates:   browserUpdates{h},
		Machines:  directiveMachines{h},
		Sessions:  directiveSessions{h},
		Providers: directiveProviders{h},
		Hub:       directiveHub{h},
		// Read at call time: the parts are built in no fixed order.
		AgentSetup: func(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error) {
			return h.subscriptions.SetPolicyAgentSetup(ctx, in)
		},
		Now:    h.directiveClock,
		Logger: h.logger,
	})
}

// start runs the expiry loop: directives end at until (one timer, plus a reaper).
func (p *directivePart) start(h *Hub) { h.goBackground(p.directives.Run) }

// directiveClock is the directive clock's now (time.Now until init sets it).
func (h *Hub) directiveClock() time.Time {
	if h != nil {
		if p := h.directiveNow.Load(); p != nil && *p != nil {
			return (*p)()
		}
	}
	return time.Now()
}

// setDirectiveClock publishes the clock the expiry loop reads. The swap is atomic
// because that loop is already running when tests install a fake clock.
func (h *Hub) setDirectiveClock(now func() time.Time) {
	if h == nil {
		return
	}
	if now == nil {
		h.directiveNow.Store(nil)
		return
	}
	h.directiveNow.Store(&now)
}

// registerDirectiveRoutes mounts the policy directive and proposal routes.
func (s *Server) registerDirectiveRoutes() {
	s.mountModule(directivehttp.New(s.hub.directives, s.store))
}

// SetPolicy is set_policy: a directive applied, held for approval, or refused as
// loosening.
func (s *FleetService) SetPolicy(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error) {
	return s.hub.directives.SetPolicy(ctx, in)
}

// directiveLinks are the machines' links as directives push to them: hubLinks, and a
// send on one given link.
type directiveLinks struct{ hubLinks }

// SendOn queues a message on link without waiting for room.
func (l directiveLinks) SendOn(link fleet.Link, msgType string, payload any) error {
	wc := l.conn(link)
	if wc == nil {
		return fleet.ErrNoLink
	}
	if !l.h.sendWorkerJSON(wc, msgType, payload) {
		return fleet.ErrBusy
	}
	return nil
}

// directiveAudit is the hub's audit log, taking the whole event.
type directiveAudit struct{ h *Hub }

// Record appends e.
func (a directiveAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }

// directiveMachines is the hub's view of its machines as directives use it.
type directiveMachines struct{ h *Hub }

// Resolve maps a machine id, sid or name to its id.
func (m directiveMachines) Resolve(ctx context.Context, ref string) string {
	return m.h.resolveMachine(ctx, ref)
}

// Policy is w's machine policy.
func (directiveMachines) Policy(w store.Worker) *protocol.MachinePolicy { return workerPolicy(w) }

// Lifts are the policy rules approved break-glass overrides suspend on machine.
func (m directiveMachines) Lifts(ctx context.Context, machine string) []protocol.PolicyLift {
	return m.h.workerPolicyLifts(ctx, machine)
}

// Pins are the agent CLI pins in force on w (internal/agentupdate).
func (m directiveMachines) Pins(ctx context.Context, w store.Worker) protocol.AgentPins {
	if m.h.agentUpdates == nil {
		return nil
	}
	return m.h.agentUpdates.MachinePins(ctx, w)
}

// Facts decodes a machine's facts JSON.
func (directiveMachines) Facts(raw string) *protocol.MachineFacts {
	return protocol.DecodeMachineFacts(raw)
}

// OSName is the canonical name of an OS.
func (directiveMachines) OSName(os string) string { return protocol.NormalizeOS(os) }

// NoteBlock records that rule kept work off machine.
func (m directiveMachines) NoteBlock(machine, rule, subject, msg string) {
	m.h.noteBlock(machine, rule, subject, msg)
}

// directiveSessions suspend and resume a machine's sessions for a directive.
type directiveSessions struct{ h *Hub }

// OnMachine lists machine's tasks and chats.
func (s directiveSessions) OnMachine(ctx context.Context, machine string) ([]store.Task, []store.ChatSession) {
	return s.h.machineSessions(ctx, machine)
}

// Suspendable reports whether t can be suspended.
func (directiveSessions) Suspendable(t store.Task) bool { return suspendable(t) }

// SuspendTask suspends t.
func (s directiveSessions) SuspendTask(ctx context.Context, t store.Task, by string) error {
	_, err := s.h.suspendTask(ctx, t, by)
	return err
}

// SuspendChat suspends cs.
func (s directiveSessions) SuspendChat(ctx context.Context, cs store.ChatSession, by string) error {
	_, err := s.h.suspendChat(ctx, cs, by)
	return err
}

// ResumeTask resumes t.
func (s directiveSessions) ResumeTask(ctx context.Context, t store.Task) error {
	_, err := s.h.resumeTask(ctx, t)
	return err
}

// ResumeChat resumes cs.
func (s directiveSessions) ResumeChat(ctx context.Context, cs store.ChatSession) error {
	_, err := s.h.resumeChat(ctx, cs)
	return err
}

// directiveProviders are the agents and accounts a provider.disable names.
type directiveProviders struct{ h *Hub }

// ResolveTarget resolves a provider.disable target and its scope.
func (p directiveProviders) ResolveTarget(ctx context.Context, target, scope string) (string, string, error) {
	return p.h.resolveProviderTarget(ctx, target, scope)
}

// Label names an agent for people.
func (directiveProviders) Label(agent string) string { return providerAgentLabel(agent) }

// Canonical is an agent name's canonical form.
func (directiveProviders) Canonical(name string) (string, bool) { return protocol.CanonicalAgent(name) }

// Apply follows a provider.disable that began or ended.
func (p directiveProviders) Apply(ctx context.Context, d store.Directive, ended bool) {
	p.h.subscriptions.ApplyCredentialDirective(ctx, d, ended)
}

// directiveHub is the scheduler, the autopilot view and the board pulse.
type directiveHub struct{ h *Hub }

// KickScheduler asks for a scheduler pass soon.
func (d directiveHub) KickScheduler() { d.h.kickScheduler() }

// AutopilotChanged tells browsers the autopilot state changed.
func (d directiveHub) AutopilotChanged(ctx context.Context) { d.h.broadcastAutopilotUpdate(ctx) }

// NotifyExpiring wakes the board pulse about a directive's clock.
func (d directiveHub) NotifyExpiring(ctx context.Context, projectID, chatID, summary string) {
	d.h.NotifyDirectiveExpiring(ctx, projectID, chatID, summary)
}
