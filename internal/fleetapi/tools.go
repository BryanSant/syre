package fleetapi

import (
	"context"

	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// registerSurfaceTools adds the consolidated fleet tools of b to srv; confirm asks the
// user before an action that undoes one of theirs (nil refuses).
func registerSurfaceTools(srv *mcp.Server, b SurfaceBackend, confirm ConfirmFunc) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "fleet_status",
		Description: FleetStatusDesc,
		InputSchema: FleetStatusSchema,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in FleetStatusInput) (*mcp.CallToolResult, any, error) {
		res, err := b.FleetStatusView(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog",
		Description: BacklogDesc,
		InputSchema: BacklogSchema,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in BacklogInput) (*mcp.CallToolResult, any, error) {
		res, err := b.Backlog(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "manage_work",
		Description: ManageWorkDesc,
		InputSchema: ManageWorkSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ManageWorkInput) (*mcp.CallToolResult, any, error) {
		res, err := b.ManageWork(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "control",
		Description: ControlDesc,
		InputSchema: ControlSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ControlInput) (*mcp.CallToolResult, any, error) {
		res, err := b.Control(ctx, in, confirm)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "reply",
		Description: ReplyDesc,
		InputSchema: ReplySchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ReplyInput) (*mcp.CallToolResult, any, error) {
		res, err := b.Reply(ctx, in, confirm)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "memory",
		Description: MemoryDesc,
		InputSchema: MemorySchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in MemoryInput) (*mcp.CallToolResult, any, error) {
		res, err := b.Memory(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})
}

// registerSetPolicyTool adds set_policy, served by backend, to srv.
func registerSetPolicyTool(srv *mcp.Server, backend PolicyBackend) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_policy",
		Description: SetPolicyDesc,
		InputSchema: SetPolicySchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SetPolicyInput) (*mcp.CallToolResult, any, error) {
		res, err := backend.SetPolicy(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(res)
	})
}

// setPolicyDirectives are every directive set_policy takes.
func setPolicyDirectives() []any {
	out := make([]any, 0, len(store.DirectiveKinds)+2)
	for _, k := range store.DirectiveKinds {
		out = append(out, k)
	}
	return append(out, SetPolicyAgentSetup, SetPolicyEnd)
}

// registerRequestOverrideTool adds the external request_override, served by b, to srv.
func registerRequestOverrideTool(srv *mcp.Server, b OverrideBackend) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "request_override",
		Description: RequestOverrideDesc,
		InputSchema: RequestOverrideSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RequestOverrideInput) (*mcp.CallToolResult, any, error) {
		o, err := b.RequestOverride(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return JSONToolResult(externalOverrideReply(o))
	})
}

// externalOverrideReply is the external request_override result: there is no chat to
// tell later, so it says where the decision shows.
func externalOverrideReply(o store.Override) map[string]any {
	return map[string]any{
		"override": o.SID, "status": o.Status, "consequences": o.Consequences,
		"message": "Waiting for the user in Syre (Needs you). Don't act as if it were approved; the decision shows in inspect kind=events.",
	}
}

// The fleet tools' descriptions, shared by the MCP server and the Orchestrator's tool
// definitions.
const (
	FleetStatusDesc     = "Fleet summary by capability with directives and holds; detail=machines (or machine set): facts, headroom, policy (read-only), load per session; detail=history: a subject's or machine's load."
	BacklogDesc         = "Compact table of projects/repos, issues (sid, title, status, lease, blockers), and ad-hoc tasks."
	ManageWorkDesc      = "Batch create/update/cancel/requeue issues or tasks. explain: dispatch dry run (where and why); migrate (id, machine, note) moves a task and its work; switch_machine (id=chat, machine) moves an idle chat itself; group: machine=a,b; promote/rollback/apply_runbook (project, id=environment, repo) only ask: a person approves."
	ControlDesc         = "Act on an issue, session, machine, project or fleet. allow_wait: a stalled session may wait minutes more. Resume/undrain need the user's confirmation."
	ReplyDesc           = "Steer a running task, issue or chat with a message."
	MemoryDesc          = "Save or recall concise fleet/project/session memory entries."
	RequestOverrideDesc = "Break glass: ask the user for a time-boxed exception to holds or machine policy rules. Returns at once; applies only once the user approves."
	SetPolicyDesc       = "Set a tightening policy directive. Loosening (end, with the directive as target; raising caps; a less strict guardrail mode) needs request_override."
)

// InspectToolDescription is the shared MCP and orchestrator description of inspect.
const InspectToolDescription = "Read a capped page (200 lines default, max 2000) of a record; offset=next_offset pages on. target: an issue or task (placement, attempts; profile: or a work key); events, audit: a machine, task or none; rules: optional; pipeline, deploy, incident, runbook: a project or one of its records; blame: repo= and path=file:line."

// The fleet tools' input schemas, shared by the MCP server and the Orchestrator's tool
// definitions.
var (
	FleetStatusSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"detail":  map[string]any{"type": "string", "enum": []any{"summary", "machines", "history"}},
			"machine": map[string]any{"type": "string"},
			"subject": map[string]any{"type": "string", "description": "task:<id> or chat:<id>"},
			"range":   map[string]any{"type": "string", "enum": []any{"1h", "12h", "24h", "3d", "1w"}},
		},
	}

	BacklogSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"project":      map[string]any{"type": "string"},
			"parent":       map[string]any{"type": "string"},
			"issue_status": map[string]any{"type": "string", "enum": anySlice(store.IssueStatuses), "description": "only issues in this status"},
			"priority":     map[string]any{"type": "string"},
			"task_status":  map[string]any{"type": "string", "enum": anySlice(protocol.TaskStatuses), "description": "only ad-hoc tasks in this status"},
			"limit":        map[string]any{"type": "integer"},
		},
	}

	ManageWorkSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []any{"create", "update", "cancel", "requeue", "dispatch", "explain", "migrate", "switch_machine", "create_project", "add_repo", "label", "unlabel", "group", "ungroup", "promote", "rollback", "apply_runbook"},
			},
			"batch_notify": map[string]any{"type": "string", "enum": anySlice(BatchNotifyModes), "description": "dispatch: on_all_done_or_failure = one pulse when all settle; failures and questions at once"},
			"items": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":             map[string]any{"type": "string"},
						"project":        map[string]any{"type": "string"},
						"parent":         map[string]any{"type": "string"},
						"kind":           map[string]any{"type": "string", "enum": anySlice(store.IssueKinds), "description": "create, update: the issue's kind"},
						"title":          map[string]any{"type": "string"},
						"body":           map[string]any{"type": "string"},
						"status":         map[string]any{"type": "string"},
						"priority":       map[string]any{"type": "string"},
						"acceptance":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"labels":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"blocked_by":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"repos":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"verify_cmd":     map[string]any{"type": "string"},
						"hints":          map[string]any{"type": "object"},
						"note":           map[string]any{"type": "string"},
						"agent":          map[string]any{"type": "string"},
						"model":          map[string]any{"type": "string"},
						"machine":        map[string]any{"type": "string"},
						"repo":           map[string]any{"type": "string", "description": "Not for issues: they take repos"},
						"prompt":         map[string]any{"type": "string"},
						"mode":           map[string]any{"type": "string", "enum": []any{"oneshot", "interactive"}, "description": "dispatch: oneshot (default) runs to completion; interactive stays open to steer until the agent exits"},
						"remote_url":     map[string]any{"type": "string"},
						"default_branch": map[string]any{"type": "string"},
						"delivery_mode":  map[string]any{"type": "string"},
						"work_kind":      map[string]any{"type": "string", "description": "dispatch: the kind of work (build, test, ml-train, review, …), part of the work key"},
						"work_key":       map[string]any{"type": "string"},
						"requirements":   map[string]any{"type": "object", "description": "dispatch: os, arch, gpu, gpu_vendor, min_vram_gb, min_ram_gb, tools{name:min_ver}, auth[]"},
					},
				},
			},
		},
		"required": []any{"action", "items"},
	}

	ControlSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"scope":   map[string]any{"type": "string", "enum": []any{"issue", "session", "machine", "project", "fleet"}},
			"target":  map[string]any{"type": "string"},
			"action":  map[string]any{"type": "string", "enum": []any{"pause", "resume", "stop", "drain", "undrain", "suspend", "veto", "allow_wait", "autopilot_play", "autopilot_pause"}},
			"reason":  map[string]any{"type": "string"},
			"grace_s": map[string]any{"type": "integer"},
			"minutes": map[string]any{"type": "integer"},
		},
		"required": []any{"scope", "action"},
	}

	ReplySchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target":  map[string]any{"type": "string"},
			"message": map[string]any{"type": "string"},
			"resume":  map[string]any{"type": "boolean"},
		},
		"required": []any{"target", "message"},
	}

	InspectSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target":    map[string]any{"type": "string"},
			"kind":      map[string]any{"type": "string", "enum": []any{"digest", "diff_stat", "diff", "stderr", "log", "transcript", "file", "result", "events", "audit", "profile", "placement", "attempts", "rules", "pipeline", "deploy", "incident", "runbook", "snapshot", "blame"}},
			"repo":      map[string]any{"type": "string"},
			"path":      map[string]any{"type": "string"},
			"max_lines": map[string]any{"type": "integer"},
			"offset":    map[string]any{"type": "integer"},
		},
		"required": []any{"kind"},
	}

	MemorySchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":  map[string]any{"type": "string", "enum": []any{"save", "recall"}},
			"scope":   map[string]any{"type": "string"},
			"key":     map[string]any{"type": "string"},
			"summary": map[string]any{"type": "string"},
			"limit":   map[string]any{"type": "integer"},
		},
		"required": []any{"action"},
	}

	RequestOverrideSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"scope":            map[string]any{"type": "string", "enum": []any{"hold", "session", "machine", "policy"}},
			"target":           map[string]any{"type": "string", "description": "The hold, the task or chat, or the machine"},
			"rules":            map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": anySlice(policy.Rules)}},
			"duration_minutes": map[string]any{"type": "integer", "description": "1-1440, from approval"},
			"reason":           map[string]any{"type": "string"},
		},
		"required": []any{"scope", "target", "duration_minutes", "reason"},
	}

	SetPolicySchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target":      map[string]any{"type": "string"},
			"directive":   map[string]any{"type": "string", "enum": setPolicyDirectives()},
			"until":       map[string]any{"type": "string", "description": "RFC3339 expiry"},
			"reason":      map[string]any{"type": "string"},
			"constraints": map[string]any{"type": "object"},
		},
		"required": []any{"target", "directive"},
	}
)

// anySlice is a JSON Schema enum of values.
func anySlice[T any](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
