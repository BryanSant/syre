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
