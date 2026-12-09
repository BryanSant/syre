// Package cause is the cause model (PRD §5.8a): every task and chat status transition,
// intervention and audit row records who caused it (actor), through which path, how
// sure Syre is, and what it correlates with. Causes travel in the request context;
// code paths without a caller (worker reports, the reaper, the scheduler) pass an
// explicit cause.
package cause

import (
	"context"
	"strings"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/store"
)

type causeKey struct{}

// With attaches an explicit cause to ctx; it wins over the audit actor.
func With(ctx context.Context, c store.Cause) context.Context {
	return context.WithValue(ctx, causeKey{}, c)
}

type chatOriginKey struct{}

// WithChatOrigin records that the request came from an agent chat's MCP endpoint, so
// dispatched tasks remember their parent chat and actions are attributed to it.
func WithChatOrigin(ctx context.Context, chatID string, orchestrator bool) context.Context {
	return context.WithValue(ctx, chatOriginKey{}, ChatOrigin{ID: chatID, Orchestrator: orchestrator})
}

// ChatOrigin is the agent chat a request came from, and whether it is an Orchestrator.
type ChatOrigin struct {
	ID           string
	Orchestrator bool
}

// ChatOriginFrom returns the agent chat ctx's request came from (ok false: none).
func ChatOriginFrom(ctx context.Context) (ChatOrigin, bool) {
	o, ok := ctx.Value(chatOriginKey{}).(ChatOrigin)
	return o, ok && o.ID != ""
}

// From derives the cause of an action from ctx: an explicit cause, else the agent chat
// the request came from, else the authenticated audit actor and its path.
func From(ctx context.Context) store.Cause {
	if c, ok := ctx.Value(causeKey{}).(store.Cause); ok && !c.IsZero() {
		return c
	}
	if o, ok := ChatOriginFrom(ctx); ok {
		if o.Orchestrator {
			return store.Cause{Actor: store.ActorOrchestrator, Source: "mcp", ActorID: o.ID, Confidence: store.ConfidenceCertain}
		}
		return store.Cause{Actor: store.ActorAgent, Source: "mcp", ActorID: o.ID, Confidence: store.ConfidenceCertain}
	}
	a, ok := audit.AttachedActor(ctx)
	if !ok || a.User == "" {
		return store.Cause{Actor: store.ActorSystem, Confidence: store.ConfidenceCertain}
	}
	switch a.Source {
	case audit.SourceREST, audit.SourceWS:
		return store.Cause{Actor: store.ActorUser, Source: store.SourceUI, ActorID: a.User, Confidence: store.ConfidenceCertain}
	case audit.SourceCLI:
		return store.Cause{Actor: store.ActorUser, Source: store.SourceCLI, ActorID: a.User, Confidence: store.ConfidenceCertain}
	case audit.SourceOrchestrator:
		return store.Cause{Actor: store.ActorOrchestrator, Source: "orchestrator", Confidence: store.ConfidenceCertain}
	case audit.SourceMCP:
		if id, ok := strings.CutPrefix(a.User, "agent-chat:"); ok {
			return store.Cause{Actor: store.ActorAgent, Source: "mcp", ActorID: id, Confidence: store.ConfidenceCertain}
		}
		// An external MCP client (syre mcp, the /mcp endpoint) is almost always an agent.
		return store.Cause{Actor: store.ActorAgent, Source: "mcp", ActorID: a.User, Confidence: store.ConfidenceLikely}
	case audit.SourceAutopilot, audit.SourceIncident:
	}
	return store.Cause{Actor: store.ActorUnknown, Source: string(a.Source), ActorID: a.User, Confidence: store.ConfidenceUnknown}
}

// Causes of transitions nobody requested through the API.
var (
	Scheduler = store.Cause{Actor: store.ActorScheduler, Source: "scheduler", Confidence: store.ConfidenceCertain}
	Reaper    = store.Cause{Actor: store.ActorSystem, Source: "reaper", Confidence: store.ConfidenceCertain}
	Worker    = store.Cause{Actor: store.ActorSystem, Source: "worker", Confidence: store.ConfidenceCertain}
)

// IsUser reports whether c is a user action.
func IsUser(c store.Cause) bool { return c.Actor == store.ActorUser }

// IsAutomatic reports whether an action with this cause is automatic (not the user's
// own): holds refuse automatic actions on their scope.
func IsAutomatic(c store.Cause) bool { return c.Actor != store.ActorUser }

// DescribeActor renders a cause as a short phrase: "the user (UI)", "the orchestrator".
func DescribeActor(c store.Cause) string {
	switch c.Actor {
	case store.ActorUser:
		switch c.Source {
		case store.SourceUI:
			return "the user via the Syre UI"
		case store.SourceCLI:
			return "the user via the syre CLI"
		case store.SourceTerminal:
			return "the user via a Syre terminal"
		case store.SourceSSH:
			return "the user over SSH"
		case store.SourceOrchestrator:
			return "the user via Orchestrator"
		}
		return "the user"
	case store.ActorOrchestrator:
		return "the orchestrator"
	case store.ActorAgent:
		if c.ActorID != "" {
			return "agent " + c.ActorID
		}
		return "an agent"
	case store.ActorScheduler:
		return "the scheduler"
	case store.ActorSystem:
		return "Syre"
	}
	return "an unknown actor"
}
