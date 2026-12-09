package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// The legacy core's side of the review domain (docs/design/review.md): what a review's
// subject is (an issue's work, or a task's without one), how a person's verdict is carried
// out (reviews.go: the delivery record, delivery, the changes as the next turn of the
// work's chat), and the CI of the change's heads. Rounds, seen files, comments and guides
// are the domain's (internal/review).

// reviewErr makes a store error the review domain's.
func reviewErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return domainErr{err: err, kind: review.ErrNotFound}
	}
	return err
}

// coreReviewWork is review.Work over the hub's issues, tasks and chats.
type coreReviewWork struct{ h *Hub }

func (c coreReviewWork) Subject(ctx context.Context, ref review.SubjectRef) (review.Subject, error) {
	h := c.h
	switch {
	case strings.TrimSpace(ref.Task) != "":
		id := ids.Resolve(ctx, h.store, ids.Task, strings.TrimSpace(ref.Task))
		t, err := h.store.GetTask(ctx, id)
		if err != nil {
			return review.Subject{}, reviewErr(fmt.Errorf("task %s: %w", ref.Task, err))
		}
		if t.IssueID != "" {
			if tk, err := h.store.GetIssue(ctx, t.IssueID); err == nil {
				return c.issueSubject(ctx, tk, &t), nil
			}
		}
		return c.taskSubject(ctx, t), nil
	case strings.TrimSpace(ref.Issue) != "":
		id := ids.Resolve(ctx, h.store, ids.Issue, strings.TrimSpace(ref.Issue))
		tk, err := h.store.GetIssue(ctx, id)
		if err != nil {
			return review.Subject{}, reviewErr(fmt.Errorf("issue %s: %w", ref.Issue, err))
		}
		return c.issueSubject(ctx, tk, nil), nil
	case ref.Chat != "":
		cs, err := h.store.GetChatSession(ctx, ref.Chat)
		if err != nil {
			return review.Subject{}, reviewErr(fmt.Errorf("chat %s: %w", ref.Chat, err))
		}
		if cs.IssueID != "" {
			if tk, err := h.store.GetIssue(ctx, cs.IssueID); err == nil {
				return c.issueSubject(ctx, tk, nil), nil
			}
		}
		if cs.TaskID != "" {
			if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil {
				return c.taskSubject(ctx, t), nil
			}
		}
		return review.Subject{}, fmt.Errorf("%w: chat %s works on no issue or task", review.ErrNotFound, cs.SID)
	}
	return review.Subject{}, fmt.Errorf("%w: no task, issue or chat named", review.ErrInvalid)
}

// authorChats are an issue's chats that do its work (not a question's side conversation,
// not a reviewer), oldest first.
func (h *Hub) authorChats(ctx context.Context, issueID string) []store.ChatSession {
	all, err := h.store.ListChatSessionsByIssue(ctx, issueID)
	if err != nil {
		return nil
	}
	out := slices.DeleteFunc(all, func(cs store.ChatSession) bool {
		return cs.Backend != store.ChatBackendAgent || cs.QuestionID != "" || cs.Origin == store.ChatOriginReview
	})
	slices.SortStableFunc(out, func(a, b store.ChatSession) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// issueSubject is an issue's review subject: its work is the chat of task (else of its
// lease's task, else its latest run's chat).
func (c coreReviewWork) issueSubject(ctx context.Context, tk store.Issue, task *store.Task) review.Subject {
	h := c.h
	sub := review.Subject{Kind: review.SubjectIssue, ID: tk.ID, SID: store.IssueDisplayID(tk), Title: tk.Title, ProjectID: tk.ProjectID, IssueID: tk.ID}
	for _, a := range tk.Acceptance {
		sub.Acceptance = append(sub.Acceptance, a.Text)
	}
	chats := h.authorChats(ctx, tk.ID)
	pick := func(taskID string) bool {
		for _, cs := range chats {
			if taskID != "" && cs.TaskID == taskID {
				sub.ChatID, sub.TaskID, sub.MachineID = cs.ID, cs.TaskID, cs.WorkerID
				return true
			}
		}
		return false
	}
	switch {
	case task != nil && pick(task.ID):
	case tk.Lease != nil && pick(tk.Lease.TaskID):
	case len(chats) > 0:
		cs := chats[len(chats)-1]
		sub.ChatID, sub.TaskID, sub.MachineID = cs.ID, cs.TaskID, cs.WorkerID
	}
	if task != nil && sub.TaskID == "" {
		sub.TaskID = task.ID
	}
	if sub.TaskID == "" && tk.Lease != nil {
		sub.TaskID = tk.Lease.TaskID
	}
	if task == nil && sub.TaskID != "" {
		if t, err := h.store.GetTask(ctx, sub.TaskID); err == nil {
			task = &t
		}
	}
	branches := map[string]store.TaskCheckout{}
	if task != nil {
		for _, wt := range task.Checkouts {
			branches[wt.RepoName] = wt
		}
		sub.MachineID = cmp.Or(sub.MachineID, task.WorkerID)
	}
	if bindings, err := h.store.ListIssueRepoBindings(ctx, tk.ID); err == nil {
		for _, b := range bindings {
			repo, err := h.store.GetRepo(ctx, b.RepoID)
			if err != nil {
				continue
			}
			wt := branches[repo.Name]
			sub.Repos = append(sub.Repos, review.SubjectRepo{RepoID: repo.ID, Repo: repo.Name, Branch: cmp.Or(wt.Branch, b.TargetBranch), Base: wt.BaseSHA})
		}
	}
	return sub
}

// taskSubject is a task's review subject (a task without an issue): its chat when it has
// one.
func (c coreReviewWork) taskSubject(ctx context.Context, t store.Task) review.Subject {
	h := c.h
	sub := review.Subject{Kind: review.SubjectTask, ID: t.ID, SID: t.SID, Title: textutil.FirstNonBlank(t.Title, textutil.EllipsizeBytes(textutil.FirstLine(t.Prompt), 200)), ProjectID: t.ProjectID,
		TaskID: t.ID, MachineID: t.WorkerID}
	for _, a := range acceptanceFromPrompt(t.Prompt).Items {
		sub.Acceptance = append(sub.Acceptance, a.Text)
	}
	if cs, err := h.store.GetChatSessionByTaskID(ctx, t.ID); err == nil && cs.Backend == store.ChatBackendAgent {
		sub.ChatID = cs.ID
	}
	if t.RepoID != "" {
		if repo, err := h.store.GetRepo(ctx, t.RepoID); err == nil {
			sub.Repos = append(sub.Repos, review.SubjectRepo{RepoID: repo.ID, Repo: repo.Name, Branch: t.Branch})
		}
	}
	return sub
}

// coreReviewDelivery is review.Delivery: a person's verdict on the task's delivery record,
// carried out by the core (reviews.go).
type coreReviewDelivery struct{ h *Hub }

func (c coreReviewDelivery) Decide(ctx context.Context, d review.Decision) (review.Outcome, error) {
	res, err := c.h.decideTask(ctx, c.h.deliveryService(), d.TaskID, store.ReviewVerdict(d.Verdict), d.Note, d.Text)
	if err != nil {
		if errors.Is(err, errBadRequest) {
			return review.Outcome{}, domainErr{err: err, kind: review.ErrInvalid}
		}
		return review.Outcome{}, reviewErr(err)
	}
	return review.Outcome{Via: res.Delivered, FollowUpTaskID: res.FollowUpTaskID, FollowUpTaskSID: res.FollowUpTaskSID, Record: res.Review}, nil
}

// reviewCI is review.CI: the pipeline domain's run at a head, and the forge's checks of
// it (external_checks.go).
type reviewCI struct{ h *Hub }

// ciTimeout bounds a forge's answer for a review's CI.
const ciTimeout = 10 * time.Second

func (c reviewCI) PipelineRun(ctx context.Context, repoID, branch, sha string) (*review.PipelineCI, error) {
	pipes := c.h.mods.pipelines
	if pipes == nil {
		return nil, nil
	}
	runs, err := pipes.List(ctx, pipeline.RunFilter{RepoID: repoID, Ref: branch, Limit: 50})
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		if r.SHA != sha {
			continue
		}
		out := &review.PipelineCI{RunID: r.ID, RunSID: r.SID, State: review.CIPending, Detail: strings.TrimSpace(r.State + " " + r.Error)}
		switch r.State {
		case protocol.PipelinePassed:
			out.State = review.CIPassed
		case protocol.PipelineFailed, protocol.PipelineError, protocol.PipelineCanceled:
			out.State = review.CIFailed
		case protocol.PipelineSkipped:
			out.State = review.CINone
		}
		return out, nil
	}
	return nil, nil
}

func (c reviewCI) External(ctx context.Context, repoID, sha string) (*review.ExternalCI, error) {
	repo, err := c.h.store.GetRepo(ctx, repoID)
	if err != nil {
		return nil, reviewErr(err)
	}
	if repo.Hosted() || strings.TrimSpace(repo.RemoteURL) == "" {
		return nil, nil
	}
	cctx, cancel := context.WithTimeout(ctx, ciTimeout)
	defer cancel()
	st, err := c.h.commitChecks(cctx, repoID, sha)
	if err != nil {
		return nil, err
	}
	x := externalCheck(st)
	out := &review.ExternalCI{Summary: x.Summary, URL: x.URL}
	switch x.State {
	case deploy.ExternalNone, deploy.ExternalNotRequired, deploy.ExternalUnknown:
		out.State = review.CINone
	case deploy.ExternalPending:
		out.State = review.CIPending
	case deploy.ExternalPassed:
		out.State = review.CIPassed
	case deploy.ExternalFailed:
		out.State = review.CIFailed
	}
	return out, nil
}
