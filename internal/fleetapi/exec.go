package fleetapi

import (
	"context"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ExecBackend is implemented by MCP backends that support Tier 1 deterministic remote
// command execution across fleet machines via syred.
type ExecBackend interface {
	FleetExec(ctx context.Context, in FleetExecInput) (FleetExecResult, error)
}

// ExecAction is the action for the fleet_exec tool.
type ExecAction string

const (
	ExecActionRun       ExecAction = "run"
	ExecActionStatus    ExecAction = "status"
	ExecActionKeepalive ExecAction = "keepalive"
	ExecActionCancel    ExecAction = "cancel"
)

// ExecActions lists every valid ExecAction.
var ExecActions = []ExecAction{
	ExecActionRun, ExecActionStatus, ExecActionKeepalive, ExecActionCancel,
}

// FleetExecInput is the input to the fleet_exec MCP tool.
type FleetExecInput struct {
	Action ExecAction `json:"action,omitempty"`
	// Command is the shell command to run (required for action=run).
	Command string   `json:"command,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	Shell   string   `json:"shell,omitempty"`
	Env     []string `json:"env,omitempty"`
	// ReadOnly marks read-only inspection commands (audit metadata).
	ReadOnly bool `json:"read_only,omitzero"`

	// Target selectors (for action=run): specify Machines, All=true, or fact filters.
	Machines       []string `json:"machines,omitempty"`
	All            bool     `json:"all,omitzero"`
	OS             string   `json:"os,omitempty"`
	Arch           string   `json:"arch,omitempty"`
	Virtualization string   `json:"virtualization,omitempty"`
	Tools          []string `json:"tools,omitempty"`
	GPU            bool     `json:"gpu,omitzero"`

	// Strict timeout / supervision guard (action=run MUST set TimeoutSeconds or CheckIntervalSeconds).
	TimeoutSeconds       int                    `json:"timeout_seconds,omitzero"`
	CheckIntervalSeconds int                    `json:"check_interval_seconds,omitzero"`
	MaxSilentIntervals   int                    `json:"max_silent_intervals,omitzero"`
	CheckMode            protocol.ExecCheckMode `json:"check_mode,omitempty"`
	CheckinGraceSeconds  int                    `json:"checkin_grace_seconds,omitzero"`

	// For action=status|keepalive|cancel: the exec IDs to inspect, extend, or kill.
	ExecIDs       []string `json:"exec_ids,omitempty"`
	ExtendSeconds int      `json:"extend_seconds,omitzero"`
}

// FleetExecMachineResult is one machine's outcome from fleet_exec.
type FleetExecMachineResult struct {
	Machine              string              `json:"machine"`
	MachineSID           string              `json:"machine_sid,omitempty"`
	ExecID               string              `json:"exec_id"`
	Status               protocol.ExecStatus `json:"status"`
	ExitCode             *int                `json:"exit_code,omitzero"`
	DurationMS           int64               `json:"duration_ms,omitzero"`
	LastOutputAgeSeconds int64               `json:"last_output_age_seconds,omitzero"`
	StdoutTail           string              `json:"stdout_tail,omitempty"`
	StderrTail           string              `json:"stderr_tail,omitempty"`
	Truncated            bool                `json:"truncated,omitzero"`
	Error                string              `json:"error,omitempty"`
}

// FleetExecResult is the response of fleet_exec.
type FleetExecResult struct {
	Action  ExecAction               `json:"action"`
	Results []FleetExecMachineResult `json:"results"`
}

const FleetExecDesc = "Run shell commands on fleet machines via syred (0 remote LLM tokens). " +
	"action=run requires timeout_seconds (1-3600) or check_interval_seconds (30-86400; check_mode: local|orchestrator)."

var FleetExecSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"action":                 map[string]any{"type": "string", "enum": anySlice(ExecActions)},
		"command":                map[string]any{"type": "string"},
		"dir":                    map[string]any{"type": "string"},
		"shell":                  map[string]any{"type": "string"},
		"machines":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"all":                    map[string]any{"type": "boolean"},
		"os":                     map[string]any{"type": "string"},
		"arch":                   map[string]any{"type": "string"},
		"virtualization":         map[string]any{"type": "string"},
		"tools":                  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"gpu":                    map[string]any{"type": "boolean"},
		"timeout_seconds":        map[string]any{"type": "integer"},
		"check_interval_seconds": map[string]any{"type": "integer"},
		"max_silent_intervals":   map[string]any{"type": "integer"},
		"check_mode":             map[string]any{"type": "string", "enum": anySlice(protocol.ExecCheckModes)},
		"checkin_grace_seconds":  map[string]any{"type": "integer"},
		"exec_ids":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	},
}

func registerExecTool(srv *mcp.Server, b ExecBackend) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "fleet_exec",
		Description: FleetExecDesc,
		InputSchema: FleetExecSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in FleetExecInput) (*mcp.CallToolResult, any, error) {
		res, err := b.FleetExec(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})
}
