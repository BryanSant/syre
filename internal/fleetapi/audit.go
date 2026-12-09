package fleetapi

import (
	"strconv"

	"github.com/BryanSant/syre/internal/store"
)

// ListAuditInput is the read-only MCP list_audit tool input.
type ListAuditInput struct {
	WorkerID string `json:"worker_id,omitempty" jsonschema:"only events on this worker/host ID"`
	TaskID   string `json:"task_id,omitempty" jsonschema:"only events for this task ID"`
	User     string `json:"user,omitempty" jsonschema:"only events by this user"`
	Action   string `json:"action,omitempty" jsonschema:"only this action, e.g. task.steer, task.cancel, git.commit"`
	Since    string `json:"since,omitempty" jsonschema:"RFC3339 lower time bound"`
	Until    string `json:"until,omitempty" jsonschema:"RFC3339 upper time bound"`
	BeforeID int64  `json:"before_id,omitzero" jsonschema:"page cursor: next_cursor of the previous call"`
	Limit    int    `json:"limit,omitzero" jsonschema:"max events (default 100, max 500)"`
}

// Query is in as the query parameters of GET /api/audit.
func (in ListAuditInput) Query() map[string][]string {
	q := map[string][]string{}
	set := func(k, v string) {
		if v != "" {
			q[k] = []string{v}
		}
	}
	set("worker_id", in.WorkerID)
	set("task_id", in.TaskID)
	set("user", in.User)
	set("action", in.Action)
	set("since", in.Since)
	set("until", in.Until)
	if in.BeforeID > 0 {
		set("before_id", strconv.FormatInt(in.BeforeID, 10))
	}
	if in.Limit > 0 {
		set("limit", strconv.Itoa(in.Limit))
	}
	return q
}

// AuditListResponse is the GET /api/audit response. NextCursor, when non-zero, is
// the before_id that fetches the next (older) page.
type AuditListResponse struct {
	Events     []store.AuditEvent `json:"events"`
	NextCursor int64              `json:"next_cursor,omitzero"`
}
