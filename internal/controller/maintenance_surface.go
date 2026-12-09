package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// The maintenance domain (internal/maintenance) as the hub adapts its legacy core and the
// other domains to it, and the Orchestrator's surface of it: the maintenance_tripped pulse
// trigger. Schedules are a person's (REST, the web app); the MCP schema has no room and
// needs none (docs/design/maintenance.md).

// coreMaintenanceProjects is maintenance.Projects over the hub's projects.
type coreMaintenanceProjects struct{ h *Hub }

func (c coreMaintenanceProjects) Project(ctx context.Context, id string) (maintenance.Project, error) {
	p, err := c.h.store.GetProject(ctx, id)
	if err != nil {
		return maintenance.Project{}, notFoundAs(maintenance.ErrNotFound, err, runbook.ErrNotFound, githost.ErrNotFound)
	}
	return maintenance.Project{ID: p.ID, Name: p.Name}, nil
}

func (c coreMaintenanceProjects) FindProject(ctx context.Context, ref string) (maintenance.Project, error) {
	p, err := c.h.resolveProject(ctx, ref)
	if err != nil {
		return maintenance.Project{}, notFoundAs(maintenance.ErrNotFound, err, runbook.ErrNotFound, githost.ErrNotFound)
	}
	return maintenance.Project{ID: p.ID, Name: p.Name}, nil
}

// coreMaintenanceMachines is maintenance.Machines over the fleet.
type coreMaintenanceMachines struct{ h *Hub }

func (c coreMaintenanceMachines) Machine(ctx context.Context, ref string) (maintenance.Machine, error) {
	w, err := c.h.store.GetWorker(ctx, c.h.resolveMachine(ctx, strings.TrimSpace(ref)))
	if err != nil {
		return maintenance.Machine{}, domainErr{err: fmt.Errorf("no machine %s", ref), kind: maintenance.ErrNotFound}
	}
	return maintenance.Machine{ID: w.ID, Name: w.Name, OS: w.OS}, nil
}

// coreMaintenanceIssues is maintenance.IssueFiler over the hub's issues, the same
// tracker the incident domain files into (coreIssues): chores labelled maintenance, in
// the backlog, their notes.
type coreMaintenanceIssues struct{ h *Hub }

func maintenanceIssue(tk store.Issue) maintenance.Issue {
	st := maintenance.IssueActive
	switch tk.Status {
	case store.IssueStatusDone:
		st = maintenance.IssueDone
	case store.IssueStatusCanceled:
		st = maintenance.IssueCanceled
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview, store.IssueStatusFailed:
	}
	return maintenance.Issue{ID: tk.ID, Ref: store.IssueDisplayID(tk), Status: st}
}

func (c coreMaintenanceIssues) File(ctx context.Context, ch maintenance.Chore) (maintenance.Issue, error) {
	priority := "P2"
	if ch.Urgent {
		priority = "P1"
	}
	tk, err := c.h.fileSystemIssue(ctx, store.Issue{ProjectID: ch.ProjectID, Kind: store.IssueKindChore, Title: ch.Title, Body: ch.Body,
		Labels: []string{maintenance.Label}, Priority: priority, Status: store.IssueStatusBacklog}, ch.Marker, "")
	if err != nil {
		return maintenance.Issue{}, notFoundAs(maintenance.ErrNotFound, err, runbook.ErrNotFound, githost.ErrNotFound)
	}
	return maintenanceIssue(tk), nil
}

func (c coreMaintenanceIssues) Issue(ctx context.Context, id string) (maintenance.Issue, error) {
	tk, err := c.h.store.GetIssue(ctx, id)
	if err != nil {
		return maintenance.Issue{}, notFoundAs(maintenance.ErrNotFound, err, runbook.ErrNotFound, githost.ErrNotFound)
	}
	return maintenanceIssue(tk), nil
}

func (c coreMaintenanceIssues) Comment(ctx context.Context, issueID, body string) error {
	return notFoundAs(maintenance.ErrNotFound, c.h.commentAsSyre(ctx, issueID, body), runbook.ErrNotFound, githost.ErrNotFound)
}

func (c coreMaintenanceIssues) OpenIssues(ctx context.Context, projectID string) (int, error) {
	return c.h.openLabelledIssues(ctx, projectID, store.IssueKindChore, maintenance.Label)
}

// runbookApplied is maintenance.Runbooks over the runbook domain.
type runbookApplied struct{ books *runbook.Service }

func (r runbookApplied) Applied(ctx context.Context, projectID, repoRef, envRef string) (maintenance.Runbook, error) {
	rev, env, err := r.books.LastApplied(ctx, projectID, repoRef, envRef)
	if err != nil {
		return maintenance.Runbook{}, notFoundAs(maintenance.ErrNotFound, err, runbook.ErrNotFound, githost.ErrNotFound)
	}
	return maintenance.Runbook{Repo: rev.Repo, SHA: rev.SHA, Digest: rev.Digest, Environment: env.Name, Steps: rev.Steps}, nil
}

// hostedMirrors is maintenance.Mirrors over the git host's mirrors.
type hostedMirrors struct {
	h   *Hub
	git *githost.Service
}

func (m hostedMirrors) Mirror(ctx context.Context, projectID, repoRef string) (maintenance.MirrorStatus, error) {
	r, err := resolveRepoIn(ctx, m.h.store, projectID, repoRef)
	if err != nil {
		return maintenance.MirrorStatus{}, notFoundAs(maintenance.ErrNotFound, fmt.Errorf("no repo %s in the project: %w", repoRef, err), runbook.ErrNotFound, githost.ErrNotFound)
	}
	if !r.Hosted() {
		return maintenance.MirrorStatus{}, fmt.Errorf("%w: %s is not hosted by this hub, so it has no mirror", maintenance.ErrNotFound, r.Name)
	}
	v, ok, err := m.git.Mirror(ctx, r.ID)
	if err != nil {
		return maintenance.MirrorStatus{}, notFoundAs(maintenance.ErrNotFound, err, runbook.ErrNotFound, githost.ErrNotFound)
	}
	if !ok {
		return maintenance.MirrorStatus{}, fmt.Errorf("%w: %s has no mirror (Projects and repos → Mirror on)", maintenance.ErrNotFound, r.Name)
	}
	return maintenance.MirrorStatus{Repo: r.Name, Machine: v.Machine, InSync: v.State == githost.MirrorSynced, Error: v.Error,
		RequestedAt: v.RequestedAt, SyncedAt: v.SyncedAt}, nil
}

// onMaintenanceResponded subscribes to maintenance.CheckResponded: a schedule that
// tripped (or went from warn to fail) is a pulse trigger, with what happened to its
// issue. A redelivered event records the trigger again, which is harmless.
func (h *Hub) onMaintenanceResponded(ctx context.Context, _ events.Meta, ev maintenance.CheckResponded) error {
	s := ev.What + " (" + ev.ScheduleSID + "): " + textutil.Clip(ev.Summary, 110)
	switch ev.Issue {
	case maintenance.IssueFiled:
		s += "; filed " + ev.IssueRef
	case maintenance.IssueNoted:
		s += "; noted on " + ev.IssueRef
	case maintenance.IssueCapped:
		s += "; not filed: the project is at its cap of open maintenance issues"
	}
	// The pulse line reads "maintenance check failed: …" or "maintenance check warns: …".
	if ev.Verdict == maintenance.VerdictWarn {
		s = "warns: " + s
	} else {
		s = "failed: " + s
	}
	h.recordProjectPulse(ctx, protocol.PulseTriggerMaintenanceTripped, ev.ProjectID, "", s)
	return nil
}
