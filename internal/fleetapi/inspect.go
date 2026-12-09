package fleetapi

import (
	"github.com/BryanSant/syre/internal/protocol"
)

// InspectRequest is one page of an issue/task artifact, task result, recent events, or audit log.
type InspectRequest struct {
	Target   string               `json:"target,omitempty" jsonschema:"Issue, task, or machine id/sid (optional for events/audit)"`
	Kind     protocol.InspectKind `json:"kind" jsonschema:"digest, diff_stat, diff, stderr, log, transcript, file, result, events, audit, or profile (work profiles of the target's work key, or of a work key given as target)"`
	Repo     string               `json:"repo,omitempty" jsonschema:"Repo name when issue has multiple bindings"`
	Path     string               `json:"path,omitempty" jsonschema:"Relative path (required for file, optional for diff/diff_stat)"`
	MaxLines int                  `json:"max_lines,omitempty" jsonschema:"Lines per page (default 200, max 2000)"`
	Offset   int                  `json:"offset,omitempty" jsonschema:"Line offset (use next_offset when truncated)"`
}

// InspectResult is one capped page. NextOffset is the offset to pass for the next page.
type InspectResult struct {
	Target     string               `json:"target"`
	Kind       protocol.InspectKind `json:"kind"`
	TaskID     string               `json:"task_id,omitempty"`
	TaskSID    string               `json:"task_sid,omitempty"`
	IssueID    string               `json:"issue_id,omitempty"`
	Repo       string               `json:"repo,omitempty"`
	Path       string               `json:"path,omitempty"`
	WorkerID   string               `json:"worker_id,omitempty"`
	Text       string               `json:"text"`
	Truncated  bool                 `json:"truncated"`
	Offset     int                  `json:"offset"`
	NextOffset int                  `json:"next_offset,omitempty"`
	MaxLines   int                  `json:"max_lines"`
	Note       string               `json:"note,omitempty"`
}

// InspectFailure is an inspect error with the HTTP status the REST handler should use.
type InspectFailure struct {
	Status int
	Msg    string
}

func (e *InspectFailure) Error() string {
	if e == nil {
		return ""
	}
	return e.Msg
}
