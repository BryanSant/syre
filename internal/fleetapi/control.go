package fleetapi

import ()

// SessionRefInput names a task or an agent chat.
type SessionRefInput struct {
	TaskID string `json:"task_id,omitempty" jsonschema:"Task id or sid (t…)"`
	ChatID string `json:"chat_id,omitempty" jsonschema:"Agent chat id or sid (c…)"`
}

// VetoInput is the veto_task tool input.
type VetoInput struct {
	TaskID string `json:"task_id" jsonschema:"Task id or sid (t…) to veto (it is canceled)"`
	Reason string `json:"reason" jsonschema:"wrong_approach, wrong_machine, not_now, dangerous or other"`
	Note   string `json:"note,omitempty" jsonschema:"The user's words: why, and what to do instead"`
}

// DrainInput is the drain_machine tool input.
type DrainInput struct {
	Machine string `json:"machine" jsonschema:"Machine id, sid (m…) or name"`
	Drained *bool  `json:"drained,omitzero" jsonschema:"true to drain (default), false to undrain"`
}

// RequestOverrideInput is the request_override MCP tool input (and POST /api/overrides).
type RequestOverrideInput struct {
	Scope           string   `json:"scope" jsonschema:"hold: lift one hold (h…) for a while; session: lift the session holds on one task or chat; machine: lift the machine and resource holds on a machine; policy: suspend machine policy rules (rules) on a machine"`
	Target          string   `json:"target" jsonschema:"hold: the hold id or sid (h…); session: the task (t…) or chat (c…); machine and policy: the machine (id, sid m… or name)"`
	Rules           []string `json:"rules,omitempty" jsonschema:"For policy: the machine policy rules to suspend"`
	DurationMinutes int      `json:"duration_minutes" jsonschema:"How long the override lasts once approved, in minutes (1-1440)"`
	Reason          string   `json:"reason" jsonschema:"Why you need it, in one or two sentences the user can judge"`
}

// RecentEventsInput is the recent_events MCP tool input.
type RecentEventsInput struct {
	Machine      string `json:"machine,omitempty" jsonschema:"Only events on this machine (id, sid m… or name)"`
	TaskID       string `json:"task_id,omitempty" jsonschema:"Only events about this task (id or sid t…)"`
	SinceMinutes int    `json:"since_minutes,omitzero" jsonschema:"How far back to look (default 120)"`
	Limit        int    `json:"limit,omitzero" jsonschema:"Maximum events (default 25, max 200)"`
	All          bool   `json:"all,omitzero" jsonschema:"Include routine status changes (default: only user actions, holds, requests, vetoes and failures)"`
}

// RecentEventsResult is the recent_events MCP tool output.
type RecentEventsResult struct {
	Events []RecentEvent `json:"events"`
	// ActiveHolds lists holds in effect on the selected scope.
	ActiveHolds []string `json:"active_holds,omitempty"`
	// OpenRequests lists requests still waiting for the user.
	OpenRequests []string `json:"open_requests,omitempty"`
	Paused       bool     `json:"paused,omitzero"`
}

// RecentEvent is one event as agents see it.
type RecentEvent struct {
	ID         int64  `json:"id"`
	At         string `json:"at"`
	Kind       string `json:"kind"`
	Action     string `json:"action,omitempty"`
	Actor      string `json:"actor"`
	Source     string `json:"source,omitempty"`
	Confidence string `json:"confidence"`
	Machine    string `json:"machine,omitempty"`
	Task       string `json:"task,omitempty"`
	Chat       string `json:"chat,omitempty"`
	Summary    string `json:"summary"`
	RequestID  string `json:"request_id,omitempty"`
	CommandID  string `json:"command_id,omitempty"`
	HoldID     string `json:"hold_id,omitempty"`
}

// AutopilotInput is the reusable input for autopilot control (exposed now via the MCP
// `autopilot` tool and reusable when folded into control/manage_work in A7).
type AutopilotInput struct {
	Project string `json:"project,omitempty" jsonschema:"Project id, sid (p…) or name; omit for global autopilot"`
	Action  string `json:"action" jsonschema:"Action: play, pause, or status"`
}

// AutopilotState is the fleet-wide autopilot snapshot (global switch + every project).
type AutopilotState struct {
	Global      bool                    `json:"global"`
	FleetPaused bool                    `json:"fleet_paused"`
	State       AutopilotPlayState      `json:"state"`
	Counts      AutopilotCounts         `json:"counts"`
	Projects    []AutopilotProjectState `json:"projects"`
}

// AutopilotPlayState is whether autopilot plays (AutopilotState.State,
// AutopilotProjectState.State).
type AutopilotPlayState string

const (
	AutopilotStatePlaying  AutopilotPlayState = "playing"
	AutopilotStatePaused   AutopilotPlayState = "paused"
	AutopilotStateFinished AutopilotPlayState = "finished" // the project's work is all done
)

// AutopilotCounts summarizes issue counts relevant to the autopilot loop.
type AutopilotCounts struct {
	Dispatchable     int `json:"dispatchable"`
	Running          int `json:"running"`
	AwaitingDecision int `json:"awaiting_decision"`
	Review           int `json:"review"`
}

// AutopilotProjectState is the effective autopilot state and counts for one project.
type AutopilotProjectState struct {
	ProjectID       string `json:"project_id"`
	ProjectSID      string `json:"project_sid"`
	ProjectName     string `json:"project_name"`
	Play            bool   `json:"play"`
	Autopilot       bool   `json:"autopilot"`
	AutopilotPaused bool   `json:"autopilot_paused"`
	Global          bool   `json:"global"`
	FleetPaused     bool   `json:"fleet_paused"`
	// DirectivePaused is an active autopilot.pause directive on this project.
	DirectivePaused bool               `json:"directive_paused,omitempty"`
	State           AutopilotPlayState `json:"state"`
	Counts          AutopilotCounts    `json:"counts"`
}
