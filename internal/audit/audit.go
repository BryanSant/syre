// Package audit is the vocabulary of the hub's audit log (SYR-WP2A5): the actions it
// records, the path an action arrived through, and the acting identity a request
// context carries. The hub records audit rows (its recordAudit); a core package only
// names them.
package audit

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// Audit action names recorded in the fleet-wide audit log.
const (
	TakeControl    = "task.take_control"
	ReleaseControl = "task.release_control"
	Steer          = "task.steer"
	Cancel         = "task.cancel"
	GitCommit      = "git.commit"
	WorkerRemove   = "worker.remove"
	SettingsUpdate = "settings.update"
	WakeLockFleet  = "wakelock.fleet"
	WakeLockHost   = "wakelock.host"
	// Agent chat (SYR-TY1XP): settings changes and answers to agent requests.
	ChatModel        = "chat.model"
	ChatApprovalMode = "chat.approval_mode"
	ChatAccount      = "chat.account"
	ChatRespond      = "chat.respond"
	// Forge credentials (SYR-QHGWZ): tokens set/deleted and device-flow sign-ins.
	ForgeTokenSet    = "forge.token.set"
	ForgeTokenDelete = "forge.token.delete"
	ForgeDeviceAuth  = "forge.device.auth"
	// xAI management keys for Grok balances (SYR-WKC7A).
	XAIKeySet    = "agent.xai_key.set"
	XAIKeyDelete = "agent.xai_key.delete"
	// Review & delivery (SYR-H50YW).
	TaskReview  = "task.review"
	TaskDeliver = "task.deliver"
	// Issue lease interventions (SYR-DXMYY).
	IssueRequeue = "issue.requeue"
	IssueCancel  = "issue.cancel"
	// Autopilot Play/Pause (SYR-08DMH).
	AutopilotPlay   = "autopilot.play"
	AutopilotPause  = "autopilot.pause"
	AutopilotFinish = "autopilot.finished"
)

// Source is the path an action arrived through ("" when the hub acted on its own).
type Source string

const (
	SourceREST         Source = "rest"
	SourceCLI          Source = "cli"
	SourceWS           Source = "ws"
	SourceMCP          Source = "mcp"
	SourceOrchestrator Source = "orchestrator"
	// SourceAutopilot and SourceIncident are the hub's own loops acting as "system".
	SourceAutopilot Source = "autopilot"
	SourceIncident  Source = "incident"
)

// ClientKindHeader optionally labels first-party API clients ("cli", "mcp") so the
// audit log can show the path an action took. It is informational only: the
// recorded user always comes from authentication, never from this header.
const ClientKindHeader = "X-Syre-Client"

// Actor identifies who performed an action and through which path.
type Actor struct {
	User   string
	Source Source
}

type actorKey struct{}

// WithActor attaches the acting identity to ctx for audit recording.
func WithActor(ctx context.Context, user string, source Source) context.Context {
	return context.WithValue(ctx, actorKey{}, Actor{User: user, Source: source})
}

// WithDefaultActor attaches the identity only when ctx carries none yet.
func WithDefaultActor(ctx context.Context, user string, source Source) context.Context {
	if _, ok := AttachedActor(ctx); ok {
		return ctx
	}
	return WithActor(ctx, user, source)
}

// AttachedActor returns the identity attached to ctx as it is (ok false: none).
func AttachedActor(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(actorKey{}).(Actor)
	return a, ok
}

// ActorFrom returns the identity attached to ctx, or "system" when the action was not
// initiated by an authenticated caller.
func ActorFrom(ctx context.Context) Actor {
	if a, ok := AttachedActor(ctx); ok && a.User != "" {
		return a
	}
	return Actor{User: "system"}
}

// RESTSource maps a REST request's optional client-kind header to a known source.
func RESTSource(r *http.Request) Source {
	switch Source(strings.ToLower(strings.TrimSpace(r.Header.Get(ClientKindHeader)))) {
	case SourceCLI:
		return SourceCLI
	case SourceMCP:
		return SourceMCP
	case SourceREST, SourceWS, SourceOrchestrator, SourceAutopilot, SourceIncident:
		return SourceREST
	default:
		return SourceREST
	}
}

// Meta renders a small metadata object as JSON ("" on failure or when empty).
func Meta(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m, protocol.JSONOptions, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return string(b)
}
