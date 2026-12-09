package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Project narration (SYR-H5BXK): the orchestrator states each project's current goal (its
// headline) and, when useful, a one-line "now" for a task, with the set_narration tool.
// Gaps are filled from facts in the UI (task title, the live tool label, the issue
// title), so nothing is ever blank. See docs/design/activity.md.

// Narration limits (runes).
const (
	maxHeadline  = 140
	maxNarration = 120
)

// SetNarrationInput is the set_narration MCP tool input.
type SetNarrationInput struct {
	Project  string `json:"project,omitempty" jsonschema:"Project id, sid (p…) or name. Defaults to the task's project when task is given."`
	Headline string `json:"headline,omitempty" jsonschema:"The project's current goal in one line (max 140 chars), e.g. 'Ship the questions queue to mobile'. Set it when a plan starts or changes, not for every step."`
	Task     string `json:"task,omitempty" jsonschema:"Task id or sid (t…) for the 'now' line."`
	Now      string `json:"now,omitempty" jsonschema:"One line (max 120 chars) on what the task is doing toward the goal, e.g. 'Porting the queue card to the phone layout'. Syre shows live tool activity by itself."`
}

// SetNarrationResult is the set_narration MCP tool output.
type SetNarrationResult struct {
	ProjectID  string `json:"project_id,omitempty"`
	ProjectSID string `json:"project_sid,omitempty"`
	Headline   string `json:"headline,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	TaskSID    string `json:"task_sid,omitempty"`
	Now        string `json:"now,omitempty"`
}

// NarrationBackend sets project headlines and task narration (FleetService).
type NarrationBackend interface {
	SetNarration(ctx context.Context, in SetNarrationInput) (SetNarrationResult, error)
}

// narrationLine normalizes a narration to one line and checks its length.
func narrationLine(field, s string, max int) (string, error) {
	s = strings.Join(strings.Fields(s), " ")
	if n := utf8.RuneCountInString(s); n > max {
		return "", fmt.Errorf("%s is %d characters; keep it to one line of at most %d", field, n, max)
	}
	return s, nil
}

// SetNarration implements NarrationBackend.
func (s *FleetService) SetNarration(ctx context.Context, in SetNarrationInput) (SetNarrationResult, error) {
	headline, err := narrationLine("headline", in.Headline, maxHeadline)
	if err != nil {
		return SetNarrationResult{}, err
	}
	now, err := narrationLine("now", in.Now, maxNarration)
	if err != nil {
		return SetNarrationResult{}, err
	}
	if headline == "" && now == "" {
		return SetNarrationResult{}, errors.New("give a headline (with project or task) and/or a now line (with task)")
	}
	if now != "" && strings.TrimSpace(in.Task) == "" {
		return SetNarrationResult{}, errors.New("a now line needs the task it describes (task)")
	}
	var res SetNarrationResult
	at := time.Now().UTC()
	var task *store.Task
	if ref := strings.TrimSpace(in.Task); ref != "" {
		t, err := s.store.GetTask(ctx, ids.Resolve(ctx, s.store, ids.Task, ref))
		if err != nil {
			return SetNarrationResult{}, fmt.Errorf("task %q not found", ref)
		}
		task = &t
	}
	if headline != "" {
		projID := ""
		if ref := strings.TrimSpace(in.Project); ref != "" {
			projID = s.resolveProjectRef(ctx, ref)
			if projID == "" {
				return SetNarrationResult{}, fmt.Errorf("project %q not found", ref)
			}
		} else if task != nil {
			projID = task.ProjectID
		}
		if projID == "" {
			return SetNarrationResult{}, errors.New("a headline needs its project (project) or a task in it (task)")
		}
		if err := s.store.SetProjectHeadline(ctx, projID, headline, at); err != nil {
			return SetNarrationResult{}, err
		}
		p, err := s.store.GetProject(ctx, projID)
		if err != nil {
			return SetNarrationResult{}, err
		}
		s.hub.broadcastFleetUpdate(protocol.FleetKindProject, p)
		res.ProjectID, res.ProjectSID, res.Headline = p.ID, p.SID, p.Headline
	}
	if now != "" && task != nil {
		if err := s.store.SetTaskNarration(ctx, task.ID, now, at); err != nil {
			return SetNarrationResult{}, err
		}
		t, err := s.store.GetTask(ctx, task.ID)
		if err != nil {
			return SetNarrationResult{}, err
		}
		s.hub.broadcastFleetUpdate(protocol.FleetKindTask, t)
		res.TaskID, res.TaskSID, res.Now = t.ID, t.SID, t.Narration
	}
	return res, nil
}

// resolveProjectRef resolves a project id, sid or (case-insensitive) name.
func (s *FleetService) resolveProjectRef(ctx context.Context, ref string) string {
	if id := ids.Resolve(ctx, s.store, ids.Project, ref); id != "" {
		if _, err := s.store.GetProject(ctx, id); err == nil {
			return id
		}
	}
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return ""
	}
	for _, p := range projects {
		if strings.EqualFold(p.Name, ref) {
			return p.ID
		}
	}
	return ""
}

// detectIssue returns the first ka issue id in texts ("" when none).
func detectIssue(texts ...string) string {
	for _, t := range texts {
		if m := question.KaIDRe.FindStringSubmatch(t); m != nil {
			return m[1]
		}
	}
	return ""
}

// resolveTaskIssue looks the task's issue title up with ka (in the background) and
// broadcasts the task when it is found.
func (h *Hub) resolveTaskIssue(taskID, issueID string) {
	if issueID == "" {
		return
	}
	h.goBackground(func(ctx context.Context) {
		rctx, cancel := context.WithTimeout(ctx, question.RefResolveTimeout)
		raw, err := h.kaShow(rctx, issueID)
		cancel()
		if err != nil {
			return
		}
		var t struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(raw, &t) != nil || strings.TrimSpace(t.Title) == "" {
			return
		}
		if err := h.store.SetTaskIssue(ctx, taskID, issueID, textutil.Clip(t.Title, 160)); err != nil {
			return
		}
		if updated, err := h.store.GetTask(ctx, taskID); err == nil {
			h.broadcastFleetUpdate(protocol.FleetKindTask, updated)
		}
	})
}
