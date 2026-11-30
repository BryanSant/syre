package observe

import (
	"encoding/json"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// planItemMax bounds one plan item's text.
const planItemMax = 300

// planStatus maps an agent's own step status to the plan card's: pending, in_progress,
// completed.
func planStatus(s string) string {
	switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(s, "-", "_"), " ", "_")) {
	case "done", "complete", "completed", "finished", "success", "succeeded":
		return "completed"
	case "in_progress", "inprogress", "active", "running", "started":
		return "in_progress"
	}
	return "pending"
}

// planItem is one plan card entry; ok is false for an empty text.
func planItem(text, status string) (protocol.AgentPlanItem, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return protocol.AgentPlanItem{}, false
	}
	return protocol.AgentPlanItem{Text: chat.Redact(chat.Truncate(text, planItemMax)), Status: planStatus(status)}, true
}

// agyPlan is the plan an update_steps call sets: steps[{status,title}] (nil when none).
func agyPlan(args []byte) []protocol.AgentPlanItem {
	var a struct {
		Steps []struct {
			Status string `json:"status"`
			Title  string `json:"title"`
		} `json:"steps"`
	}
	if json.Unmarshal(args, &a) != nil {
		return nil
	}
	var out []protocol.AgentPlanItem
	for _, s := range a.Steps {
		if it, ok := planItem(s.Title, s.Status); ok {
			out = append(out, it)
		}
	}
	return out
}

// codexPlan is the plan an update_plan call sets: plan[{step,status}] (nil when none).
func codexPlan(input string) []protocol.AgentPlanItem {
	var a struct {
		Plan []struct {
			Step   string `json:"step"`
			Status string `json:"status"`
		} `json:"plan"`
	}
	if json.Unmarshal([]byte(input), &a) != nil {
		return nil
	}
	var out []protocol.AgentPlanItem
	for _, s := range a.Plan {
		if it, ok := planItem(s.Step, s.Status); ok {
			out = append(out, it)
		}
	}
	return out
}
