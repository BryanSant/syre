package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The legacy core's side of the epic consolidator (docs/design/epic-consolidator.md): the
// fan-out start of an epic child's checkouts, the event a child's passed gate publishes,
// an epic child's Approve (its work lands with the epic), and the adapter the domain
// declares for the core's issues, chats and machines. Everything else is the domain's
// (internal/epic).

// epicErr makes a store error the epic domain's.
func epicErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return domainErr{err: err, kind: epic.ErrNotFound}
	}
	return err
}

// epicStart is where an issue's checkout of repoID starts on a machine (nil: its base
// branch): an epic child's integration branch.
func (h *Hub) epicStart(ctx context.Context, issueID, repoID string) *protocol.CheckoutStart {
	if h.mods.epics == nil {
		return nil
	}
	s, err := h.mods.epics.StartFor(ctx, issueID, repoID)
	if err != nil {
		h.logger.Warn("start a checkout from the epic's integration branch failed; it starts from its base", "issue_id", issueID,
			"repo_id", repoID, "err", err)
		return nil
	}
	return s
}

// publishReviewReady tells the domains an issue's run passed its gate (the epic
// consolidator merges an epic child's work).
func (h *Hub) publishReviewReady(ctx context.Context, tk store.Issue, cs store.ChatSession) {
	h.publish(ctx, events.IssueReviewReady{IssueID: tk.ID, ProjectID: tk.ProjectID, TaskID: cs.TaskID, ChatID: cs.ID})
}

// consolidated is the delivery of an epic child's Approve: its work is (or will be) in
// the epic's integration branch, which the epic delivers once.
func (h *Hub) deliverConsolidated(ctx context.Context, t store.Task) (ReviewResult, bool, error) {
	if h.mods.epics == nil || t.IssueID == "" || !h.mods.epics.Consolidated(ctx, t.IssueID) {
		return ReviewResult{}, false, nil
	}
	ep, _, err := (coreEpicWork{h}).EpicOf(ctx, t.IssueID)
	if err != nil {
		return ReviewResult{}, true, err
	}
	msg := fmt.Sprintf("Accepted; it lands with epic %s's integration branch %s, delivered once.", ep.Ref, epic.IntegrationBranch(ep.SID))
	rv, err := h.saveReview(ctx, t.ID, "", func(r *store.Review) {
		r.DeliveryMode = store.DeliveryModeEpic
		r.DeliveryStatus = store.DeliveryStatusDelivered
		r.DeliveryMessage = msg
	})
	h.recordDeliveryOutcome(ctx, t, store.DeliveryModeEpic, store.DeliveryStatusDelivered, msg, map[string]any{"epic": ep.SID})
	return ReviewResult{Review: rv}, true, err
}

// projectEpicsBusy reports whether one of the project's open epics is still integrating
// its children's work.
func (h *Hub) projectEpicsBusy(ctx context.Context, projectID string) bool {
	if h.mods.epics == nil {
		return false
	}
	epics, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projectID, Kind: store.IssueKindEpic})
	if err != nil {
		return false
	}
	for _, ep := range epics {
		switch ep.Status {
		case store.IssueStatusReview, store.IssueStatusDone, store.IssueStatusCanceled:
			continue
		case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusFailed:
		}
		if h.mods.epics.Busy(ctx, ep.ID) {
			return true
		}
	}
	return false
}

// coreEpicWork is epic.Work over the hub's issues, chats and machines.
type coreEpicWork struct{ h *Hub }

func epicIssue(tk store.Issue) epic.Issue {
	return epic.Issue{ID: tk.ID, SID: tk.SID, Ref: store.IssueRef(tk), ProjectID: tk.ProjectID, Kind: string(tk.Kind), Status: string(tk.Status),
		Title: tk.Title, VerifyCmd: tk.VerifyCmd}
}

func (c coreEpicWork) Issue(ctx context.Context, ref string) (epic.Issue, error) {
	tk, err := c.h.store.GetIssueByRef(ctx, strings.TrimSpace(ref))
	if err != nil {
		return epic.Issue{}, epicErr(fmt.Errorf("issue %s: %w", ref, err))
	}
	return epicIssue(tk), nil
}

// EpicOf walks the issue's parents up to its nearest epic.
func (c coreEpicWork) EpicOf(ctx context.Context, issueID string) (epic.Issue, bool, error) {
	tk, err := c.h.store.GetIssue(ctx, issueID)
	if err != nil {
		return epic.Issue{}, false, epicErr(err)
	}
	for range 8 {
		if tk.ParentID == "" {
			return epic.Issue{}, false, nil
		}
		parent, err := c.h.store.GetIssue(ctx, tk.ParentID)
		if errors.Is(err, store.ErrNotFound) {
			return epic.Issue{}, false, nil
		}
		if err != nil {
			return epic.Issue{}, false, err
		}
		if parent.Kind == store.IssueKindEpic {
			return epicIssue(parent), true, nil
		}
		tk = parent
	}
	return epic.Issue{}, false, nil
}

func (c coreEpicWork) Children(ctx context.Context, epicID string) ([]epic.Issue, error) {
	kids, err := c.h.store.ListIssues(ctx, store.IssueFilter{ParentID: epicID})
	if err != nil {
		return nil, err
	}
	var out []epic.Issue
	for _, k := range kids {
		if k.Status == store.IssueStatusCanceled {
			continue
		}
		out = append(out, epicIssue(k))
	}
	return out, nil
}

// Repos are the issue's bound repos; an epic's, its children's.
func (c coreEpicWork) Repos(ctx context.Context, issueID string) ([]epic.RepoRef, error) {
	h := c.h
	seen := map[string]bool{}
	var out []epic.RepoRef
	add := func(id string) error {
		bindings, err := h.store.ListIssueRepoBindings(ctx, id)
		if err != nil {
			return err
		}
		for _, b := range bindings {
			if seen[b.RepoID] {
				continue
			}
			repo, err := h.store.GetRepo(ctx, b.RepoID)
			if err != nil {
				continue
			}
			seen[repo.ID] = true
			out = append(out, epicRepo(repo))
		}
		return nil
	}
	if err := add(issueID); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		kids, err := h.store.ListIssues(ctx, store.IssueFilter{ParentID: issueID})
		if err != nil {
			return nil, err
		}
		for _, k := range kids {
			if err := add(k.ID); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func epicRepo(r store.Repo) epic.RepoRef {
	return epic.RepoRef{ID: r.ID, Name: r.Name, DefaultBranch: r.DefaultBranch, Pipeline: r.Pipeline}
}

func (c coreEpicWork) Repo(ctx context.Context, repoID string) (epic.RepoRef, error) {
	r, err := c.h.store.GetRepo(ctx, repoID)
	if err != nil {
		return epic.RepoRef{}, epicErr(fmt.Errorf("repo %s: %w", repoID, err))
	}
	return epicRepo(r), nil
}

func (c coreEpicWork) Chats(ctx context.Context, issueID string) ([]string, error) {
	chats, err := c.h.store.ListChatSessionsByIssue(ctx, issueID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(chats))
	for _, cs := range chats {
		if cs.QuestionID == "" && cs.Origin != store.ChatOriginReview {
			out = append(out, cs.ID)
		}
	}
	return out, nil
}

func (c coreEpicWork) CommitMessage(ctx context.Context, issueID, repoID, subject string) string {
	h := c.h
	if h.mods.provenance == nil {
		return subject
	}
	issueSID, chatSID := "", ""
	if tk, err := h.store.GetIssue(ctx, issueID); err == nil {
		issueSID = tk.SID
	}
	if chats, err := h.store.ListChatSessionsByIssue(ctx, issueID); err == nil && len(chats) > 0 {
		chatSID = chats[len(chats)-1].SID
	}
	return h.mods.provenance.CommitMessage(ctx, repoID, subject, issueSID, chatSID)
}

// OpenResolution files a chore under the epic, bound to the repo as the conflicting
// child is, whose checkout starts from the integration branch with the child's work (or
// the default branch's new head) merged in and the conflicts left (StartFor).
func (c coreEpicWork) OpenResolution(ctx context.Context, r epic.Resolution) (epic.Issue, error) {
	h := c.h
	// What is merged in: a child's work, or the default branch's head.
	what, title, hints, base := r.Branch+"'s new head "+gitutil.ShortSHA(r.Head), "Resolve the conflicts merging "+r.Branch+" into epic "+r.Epic.SID,
		store.IssueHints{}, ""
	if r.Child.ID != "" {
		child, err := h.store.GetIssue(ctx, r.Child.ID)
		if err != nil {
			return epic.Issue{}, err
		}
		what, title, hints = r.Child.Ref+"'s work", "Resolve the conflicts merging "+r.Child.SID+" into epic "+r.Epic.SID, child.Hints
		if bindings, err := h.store.ListIssueRepoBindings(ctx, child.ID); err == nil {
			for _, b := range bindings {
				if b.RepoID == r.Repo.ID {
					base = b.BaseBranch
				}
			}
		}
	}
	// One paragraph: the dispatch packet's objective carries the body's first.
	body := fmt.Sprintf("Your checkout of %s starts on epic %s's integration branch %s with %s merged in and the conflicts left in %s: "+
		"resolve each conflicting file, keeping what both sides meant, and commit the merge.",
		r.Repo.Name, r.Epic.Ref, epic.IntegrationBranch(r.Epic.SID), what, strings.Join(r.Files, ", "))
	fix, err := h.store.CreateIssue(ctx, store.Issue{ProjectID: r.Epic.ProjectID, ParentID: r.Epic.ID, Kind: store.IssueKindChore,
		Title: title, Body: body, Status: store.IssueStatusReady, Hints: hints,
		Acceptance: []store.AcceptanceItem{{Text: "The integration branch merges " + what + " without conflict markers"}}})
	if err != nil {
		return epic.Issue{}, err
	}
	if err := h.store.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: fix.ID, RepoID: r.Repo.ID, BaseBranch: base}); err != nil {
		return epic.Issue{}, err
	}
	h.broadcastFleetUpdate(protocol.FleetKindIssue, fix)
	h.kickScheduler()
	return epicIssue(fix), nil
}

func (c coreEpicWork) Note(ctx context.Context, issueID, text string) {
	if _, err := c.h.store.CreateIssueComment(ctx, store.IssueComment{IssueID: issueID, Kind: store.CommentKindNote, Author: "syre",
		Body: text, CreatedAt: time.Now().UTC()}); err != nil {
		c.h.logger.Warn("note on an issue failed", "issue_id", issueID, "err", err)
	}
}

// Machine is the linked machine of the latest chat among prefer's issues, else any linked
// machine.
func (c coreEpicWork) Machine(ctx context.Context, ep epic.Issue, prefer []string) (string, error) {
	h := c.h
	for _, issueID := range prefer {
		chats, err := h.store.ListChatSessionsByIssue(ctx, issueID)
		if err != nil {
			continue
		}
		for i := len(chats) - 1; i >= 0; i-- {
			if w := chats[i].WorkerID; w != "" && h.IsWorkerConnected(w) {
				return w, nil
			}
		}
	}
	workers, err := h.store.ListWorkers(ctx)
	if err != nil {
		return "", err
	}
	for _, w := range workers {
		if h.IsWorkerConnected(w.ID) {
			return w.ID, nil
		}
	}
	return "", fmt.Errorf("no machine is linked to run epic %s's gate", ep.Ref)
}

// Deliver records the epic's delivery task (its integration branch's checkouts on the
// gate's machine) and moves the epic to review: Approve delivers the branch once, as the
// repo's delivery mode says.
func (c coreEpicWork) Deliver(ctx context.Context, d epic.Delivery) (string, error) {
	h := c.h
	ep, err := h.store.GetIssue(ctx, d.Epic.ID)
	if err != nil {
		return "", err
	}
	sid, err := h.store.NewSID(ctx, ids.Task)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	wts := make([]store.TaskCheckout, 0, len(d.Repos))
	for _, p := range d.Repos {
		wts = append(wts, store.TaskCheckout{RepoName: p.Repo, SourcePath: p.Source, Path: p.Path, Branch: p.Branch, BaseSHA: p.Base})
	}
	workdir := wts[0].Path
	if len(wts) > 1 {
		workdir = pathutil.ParentOf(workdir)
	}
	repoID := ""
	if len(d.Repos) == 1 {
		repoID = d.Repos[0].RepoID
	}
	cause := store.Cause{Actor: store.ActorSystem, Confidence: store.ConfidenceCertain}
	t := store.Task{ID: ids.UUID(), SID: sid, WorkerID: d.Machine, ProjectID: ep.ProjectID, RepoID: repoID, IssueID: ep.ID, IssueTitle: ep.Title,
		Title: "Deliver epic " + store.IssueRef(ep), Prompt: "The integration branch " + epic.IntegrationBranch(ep.SID) + " of epic " + store.IssueRef(ep),
		SessionKind: "delivery", Mode: "oneshot", Origin: protocol.TaskOriginOrchestrator, Branch: epic.IntegrationBranch(ep.SID),
		PermissionMode: protocol.PermissionFullAccess, OrphanPolicy: "fail", Status: protocol.TaskStatusCompleted, Workdir: workdir,
		EffectiveDir: workdir, Cause: &cause, CreatedAt: now, StartedAt: &now, CompletedAt: &now,
		Summary: "The integration branch passed its gate; approve to deliver it once."}
	if err := h.store.CreateTask(ctx, t); err != nil {
		return "", err
	}
	if err := h.store.UpdateTaskCheckouts(ctx, t.ID, wts); err != nil {
		return "", err
	}
	updated, _, err := store.MutateIssue(ctx, h.store, ep.ID, func(cur *store.Issue) (bool, error) {
		cur.Status = store.IssueStatusReview
		return true, nil
	})
	if err != nil {
		return "", err
	}
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	if nt, err := h.store.GetTask(ctx, t.ID); err == nil {
		h.broadcastFleetUpdate(protocol.FleetKindTask, nt)
	}
	h.pulseIssueTransition(ctx, updated, &t, nil, "")
	return t.ID, nil
}
