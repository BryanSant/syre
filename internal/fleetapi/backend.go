package fleetapi

import (
	"context"
	"fmt"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// FleetBackend abstracts local FleetService or a remote HTTP client for `syre mcp` & `syred mcp`.
type FleetBackend interface {
	FleetStatus(ctx context.Context) (FleetStatusResult, error)
	DispatchTask(ctx context.Context, req DispatchRequest) (DispatchResult, error)
	ListTasks(ctx context.Context, statusFilter protocol.TaskStatus, workerID string, limit int) ([]TaskListItem, error)
	GetTaskResult(ctx context.Context, taskID string, wait bool, timeoutSeconds int) (TaskResult, error)
	SteerTask(ctx context.Context, taskID, inputText string, appendNewline bool) (ActionResult, error)
	CancelTask(ctx context.Context, taskID string) (ActionResult, error)
}

// PulseBackend exposes the latest board pulse as an MCP resource ("pulse") and registers
// external MCP servers for push notifications (notifications/message and resources/updated).
type PulseBackend interface {
	LatestPulse(ctx context.Context) (string, error)
	RegisterPulseMCPServer(srv *mcp.Server)
}

// SurfaceBackend is the consolidated Orchestrator + /mcp tool backend.
type SurfaceBackend interface {
	FleetStatusView(ctx context.Context, in FleetStatusInput) (any, error)
	Backlog(ctx context.Context, in BacklogInput) (BacklogResult, error)
	ManageWork(ctx context.Context, in ManageWorkInput) (ManageWorkResult, error)
	Control(ctx context.Context, in ControlInput, confirm ConfirmFunc) (any, error)
	Reply(ctx context.Context, in ReplyInput, confirm ConfirmFunc) (any, error)
	Memory(ctx context.Context, in MemoryInput) (any, error)
}

// AuditBackend is implemented by MCP backends that can read the audit log.
type AuditBackend interface {
	ListAudit(ctx context.Context, in ListAuditInput) (AuditListResponse, error)
}

// InspectBackend is the control-plane surface MCP registers inspect against.
type InspectBackend interface {
	Inspect(ctx context.Context, req InspectRequest) (InspectResult, error)
}

// PolicyBackend is the set_policy surface on the Orchestrator and external /mcp.
type PolicyBackend interface {
	SetPolicy(ctx context.Context, in SetPolicyInput) (SetPolicyResult, error)
}

// OverrideBackend files break-glass requests from the external /mcp (and `syre mcp`).
// Orchestrator chats register their own request_override, tied to the chat.
type OverrideBackend interface {
	RequestOverride(ctx context.Context, in RequestOverrideInput) (store.Override, error)
}

// ConfirmFunc asks the user to confirm an action that undoes one of theirs; it returns
// nil when confirmed. A nil ConfirmFunc refuses (no way to ask).
type ConfirmFunc func(ctx context.Context, question string) error

// SurfaceProfile shapes which MCP tools a fleet/Orchestrator server exposes. The zero
// value allows all tools.
type SurfaceProfile struct {
	// DisableSetPolicy leaves out set_policy (the Orchestrator may not write policy).
	DisableSetPolicy bool
}

// Key returns a deterministic cache key for p so per-chat MCP handlers rebuild when
// the active profile changes.
func (p SurfaceProfile) Key() string {
	return fmt.Sprintf("sp=%t", p.DisableSetPolicy)
}

const (
	// PulseResourceURI is the MCP resource URI returning the latest board pulse.
	PulseResourceURI = "syre://pulse"
)
