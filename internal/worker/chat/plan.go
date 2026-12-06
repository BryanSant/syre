package chat

import (
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// PlanStatus maps an agent's own word for a plan step's status to the plan card's; a
// word it does not know is pending.
func PlanStatus(s string) protocol.PlanItemStatus {
	switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(s, "-", "_"), " ", "_")) {
	case "done", "complete", "completed", "finished", "success", "succeeded":
		return protocol.PlanCompleted
	case "in_progress", "inprogress", "active", "running", "started":
		return protocol.PlanInProgress
	}
	return protocol.PlanPending
}

// StopReasonOf maps an agent's own word for why a turn ended (the Anthropic API's
// stop_reason, ACP's stopReason, an observed session's record) to Syre's. "",
// stop_sequence, tool_use and a word it does not know read as end_turn.
func StopReasonOf(reason string) protocol.StopReason {
	switch reason {
	case "max_tokens":
		return protocol.StopMaxTokens
	case "max_turns", "max_turn_requests":
		return protocol.StopMaxTurns
	case "refusal":
		return protocol.StopRefusal
	case "cancelled", "canceled", "interrupted", "aborted":
		return protocol.StopCancelled
	case "error", "failed":
		return protocol.StopError
	}
	return protocol.StopEndTurn
}
