package fleetapi

import (
	"net/http"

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

// ApplyPage copies a text page into res.
func ApplyPage(res *InspectResult, page protocol.TextPage) {
	res.Text = page.Text
	res.Truncated = page.Truncated
	res.Offset = page.Offset
	res.NextOffset = page.NextOffset
	res.MaxLines = page.MaxLines
	res.Note = page.Note
}

// ErrAttemptsTarget is inspect kind=attempts without a target.
var ErrAttemptsTarget = &InspectFailure{Status: http.StatusBadRequest, Msg: "target is required: an issue or task"}

// IncidentTargetMsg says what inspect kind=incident needs.
const IncidentTargetMsg = "inspect kind=incident needs a target: a project or an incident"

// BlameTargetMsg is the error of inspect kind=blame without a line.
const BlameTargetMsg = "inspect kind=blame needs repo= (or target) and path=<file>:<line>"

// RunbookTargetMsg says what inspect kind=runbook takes.
const RunbookTargetMsg = "inspect kind=runbook needs a target: a project or an application (ap…)"

// SnapshotTargetMsg is the error of inspect kind=snapshot without a target.
const SnapshotTargetMsg = "inspect kind=snapshot needs a target: a chat"
