package controller

import (
	"context"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The kernel adapters: what the hub core gives the packages split out of the controller
// (docs/design/modules.md, "Core packages") and the factory domains. A package declares
// the narrow interface it needs; its wire_<name>.go file hands it one of these. None of
// them adds behaviour: each method is one hub call.

// The contracts the core packages declare for these adapters; the assertions keep each
// adapter whole while no package uses it yet.
var (
	_ interface {
		fleet.Links
		Send(machine, msgType string, payload any) error
		Disconnect(machine string)
	} = hubLinks{}
	_ interface {
		Send(ctx context.Context, req hubchat.SendRequest) error
		Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool)
	} = hubChats{}
	_ interface {
		Record(ctx context.Context, e store.FleetEvent) store.FleetEvent
	} = hubTimeline{}
	_ interface {
		Go(fn func(ctx context.Context)) bool
	} = hubBackground{}
)

// hubLinks is the machines' links as a core package asks for them: fleet.Links and Send
// (the dispatcher's), and Disconnect.
type hubLinks struct{ *fleetDispatcher }

// Disconnect closes machine's link for good: the machine left the fleet.
func (l hubLinks) Disconnect(machine string) { l.h.DisconnectWorker(machine) }

// hubChats is the agent chat runtime: send a chat a turn, emit an event into it.
type hubChats struct{ h *Hub }

// Send sends the chat req.SessionID a turn.
func (c hubChats) Send(ctx context.Context, req hubchat.SendRequest) error {
	cs, err := c.h.store.GetChatSession(ctx, req.SessionID)
	if err != nil {
		return err
	}
	return c.h.sendAgentChat(ctx, cs, req)
}

// Emit emits ev into chatID: it is persisted, applied and fanned out. It reports false
// when ev was a duplicate or the chat does not exist.
func (c hubChats) Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	return c.h.emitChatEvent(ctx, chatID, ev, o)
}

// hubTimeline is the fleet timeline.
type hubTimeline struct{ h *Hub }

// Record persists e (its cause derived from ctx when unset) and tells browsers and the
// orchestrators' delivery about it.
func (t hubTimeline) Record(ctx context.Context, e store.FleetEvent) store.FleetEvent {
	return t.h.recordFleetEvent(ctx, e)
}

// hubBackground runs work on the hub's lifetime.
type hubBackground struct{ h *Hub }

// Go runs fn on a goroutine tracked by the hub, passing the hub's lifetime context; it
// reports false (and does not run fn) once the hub is shutting down.
func (b hubBackground) Go(fn func(ctx context.Context)) bool { return b.h.goBackground(fn) }

// browserUpdates tells the web app about a domain's records (fleet.update).
type browserUpdates struct{ h *Hub }

// Broadcast sends item to every browser as a fleet.update of kind.
func (b browserUpdates) Broadcast(kind protocol.FleetKind, item any) {
	b.h.broadcastFleetUpdate(kind, item)
}

// hubAudit is the hub's audit log for a domain or core package (deploy.Audit and the
// like; the person comes from the request's context).
type hubAudit struct{ h *Hub }

// Record appends an audit row attributed to the actor in ctx.
func (a hubAudit) Record(ctx context.Context, action, message string, meta map[string]any) {
	a.h.recordAudit(ctx, store.AuditEvent{Action: action, Message: message, MetaJSON: audit.Meta(meta)})
}
