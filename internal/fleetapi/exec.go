package fleetapi

import (
	"context"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ExecBackend runs fleet commands: shell commands syred runs itself on the machines
// that match, with no agent and no model tokens on the machine.
type ExecBackend interface {
	FleetExec(ctx context.Context, in FleetExecInput) (FleetExecResult, error)
}

// ExecAction is what a fleet_exec call does.
type ExecAction string

const (
	ExecActionRun    ExecAction = "run"
	ExecActionStatus ExecAction = "status"
	ExecActionCancel ExecAction = "cancel"
)

// ExecActions lists every valid ExecAction.
var ExecActions = []ExecAction{ExecActionRun, ExecActionStatus, ExecActionCancel}

// FleetExecInput is the fleet_exec tool's input.
type FleetExecInput struct {
	Action ExecAction `json:"action,omitempty"`

	// action=run: the command, where and how it runs.
	Command string   `json:"command,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	Shell   string   `json:"shell,omitempty"`
	Env     []string `json:"env,omitempty"`

	// action=run: the machines. Machines names them; All takes every machine; the rest
	// narrow either (or select on their own).
	Machines       []string `json:"machines,omitempty"`
	All            bool     `json:"all,omitzero"`
	Group          string   `json:"group,omitempty"`
	OS             string   `json:"os,omitempty"`
	Arch           string   `json:"arch,omitempty"`
	Virtualization string   `json:"virtualization,omitempty"`
	Tools          []string `json:"tools,omitempty"`
	GPU            bool     `json:"gpu,omitzero"`

	// action=run: the limits. TimeoutSeconds is required unless CheckIntervalSeconds is set.
	TimeoutSeconds     int `json:"timeout_seconds,omitzero"`
	IdleTimeoutSeconds int `json:"idle_timeout_seconds,omitzero"`
	// CheckIntervalSeconds, for a job that may rightly outlast any limit: Syre pulses the
	// Orchestrator a check-in at that interval, and TimeoutSeconds becomes optional.
	CheckIntervalSeconds int `json:"check_interval_seconds,omitzero"`

	// MaxOutputBytes bounds the tail of stdout and of stderr returned per machine.
	MaxOutputBytes int `json:"max_output_bytes,omitzero"`

	// action=status|cancel: the commands.
	ExecIDs []string `json:"exec_ids,omitempty"`
}

// FleetExecMachineResult is a command's outcome on one machine.
type FleetExecMachineResult struct {
	Machine     string              `json:"machine"`
	ExecID      string              `json:"exec_id,omitempty"`
	Status      protocol.ExecStatus `json:"status"`
	ExitCode    *int                `json:"exit_code,omitzero"`
	DurationMS  int64               `json:"duration_ms,omitzero"`
	IdleSeconds int64               `json:"idle_seconds,omitzero"`
	Stdout      string              `json:"stdout,omitempty"`
	Stderr      string              `json:"stderr,omitempty"`
	Truncated   bool                `json:"truncated,omitzero"`
	Error       string              `json:"error,omitempty"`
}

// FleetExecResult is the fleet_exec tool's result.
type FleetExecResult struct {
	Action  ExecAction               `json:"action"`
	Results []FleetExecMachineResult `json:"results"`
	// Note says what happens next when a command is still running.
	Note string `json:"note,omitempty"`
}

const FleetExecDesc = "Run a shell command on fleet machines through syred: no agent, no model tokens there. " +
	"run: command, machines (or all=true, or filters) and timeout_seconds; the process tree is killed at that limit. " +
	"Ends within ~45s: the result is returned. Longer: status=running with an exec_id, and Syre pulses you when it ends (do not poll). " +
	"Output is the tail of stdout and stderr; send long output to a file on the machine. " +
	"status reads a command so far, cancel kills it (exec_ids)."

var FleetExecSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"action":                 map[string]any{"type": "string", "enum": anySlice(ExecActions)},
		"command":                map[string]any{"type": "string"},
		"dir":                    map[string]any{"type": "string"},
		"shell":                  map[string]any{"type": "string", "description": "sh, bash, zsh, fish; Windows: bash, pwsh, cmd"},
		"env":                    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "KEY=VALUE"},
		"machines":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"all":                    map[string]any{"type": "boolean"},
		"group":                  map[string]any{"type": "string"},
		"os":                     map[string]any{"type": "string"},
		"arch":                   map[string]any{"type": "string"},
		"virtualization":         map[string]any{"type": "string", "enum": anySlice(protocol.Virtualizations)},
		"tools":                  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"gpu":                    map[string]any{"type": "boolean"},
		"timeout_seconds":        map[string]any{"type": "integer", "description": "1-86400, required for run"},
		"check_interval_seconds": map[string]any{"type": "integer", "description": "300-86400. Rare: only for a job that may rightly run longer than any limit (days). Syre wakes you at this interval to judge it; timeout_seconds is then optional"},
		"idle_timeout_seconds":   map[string]any{"type": "integer", "description": "kill when silent this long"},
		"max_output_bytes":       map[string]any{"type": "integer", "description": "default 4096, max 32768"},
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
