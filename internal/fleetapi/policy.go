package fleetapi

import (
	"github.com/BryanSant/syre/internal/store"
)

// PolicyConstraints are the optional kind-specific fields of set_policy.
type PolicyConstraints struct {
	Fallback       string `json:"fallback,omitempty" jsonschema:"Agent to prefer when provider.disable blocks the target"`
	Scope          string `json:"scope,omitempty" jsonschema:"provider.disable scope: agent or account"`
	MaxConcurrency *int   `json:"max_concurrency,omitempty" jsonschema:"machine.throttle concurrency cap (0 accepts nothing new)"`
	CPUCeilingPct  *int   `json:"cpu_ceiling_pct,omitempty" jsonschema:"machine.throttle CPU ceiling percent"`
	SuspendRunning bool   `json:"suspend_running,omitempty" jsonschema:"machine.pause: also suspend work that is already running"`
	Guardrails     string `json:"guardrails,omitempty" jsonschema:"machine.guardrails mode: passthrough, adaptive or adaptive_strict (stricter applies at once; looser needs request_override)"`
	AgentSetup     string `json:"agent_setup,omitempty" jsonschema:"agent.setup mode: managed, layered, or host_specific"`
	AgentProfile   string `json:"agent_profile,omitempty" jsonschema:"agent.setup profile id or name"`
}

// SetPolicyInput is set_policy(target, directive, until?, constraints?, reason).
// directive "end" with the directive as target asks to end a directive.
type SetPolicyInput struct {
	Target      string             `json:"target" jsonschema:"Machine, project, issue, global, agent name (codex) or account id the directive applies to; for end, the directive id or sid (dr…)"`
	Directive   string             `json:"directive" jsonschema:"machine.pause, machine.throttle, machine.drain, machine.guardrails, provider.disable, autopilot.pause, agent.setup, or end"`
	Until       string             `json:"until,omitempty" jsonschema:"RFC3339 time the directive lasts until. Omit to leave it open-ended"`
	Reason      string             `json:"reason,omitempty" jsonschema:"Why this policy change"`
	Constraints *PolicyConstraints `json:"constraints,omitempty" jsonschema:"Kind-specific fields: fallback, scope, max_concurrency, cpu_ceiling_pct, suspend_running, guardrails"`
}

// SetPolicyResult is a successful tool result. Loosens is true when the change
// was not applied and the Orchestrator must call request_override. Pending is set
// when orchestrator_policy_writes is confirm.
type SetPolicyResult struct {
	Applied *store.Directive      `json:"applied,omitempty"`
	Pending *store.PolicyProposal `json:"pending,omitempty"`
	Message string                `json:"message,omitempty"`
	Loosens bool                  `json:"loosens,omitempty"`
}

// set_policy directives besides the stored directive kinds.
const (
	SetPolicyAgentSetup = "agent.setup"
	SetPolicyEnd        = "end"
)
