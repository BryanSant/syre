package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/decision"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Reviews and delivery (SYR-H50YW): the Work board is private between the user and their
// agents. Review decisions (approve / request changes) and Expedite live on the hub.
// Request changes returns the note to the agent; Approve delivers the branch according to
// the repo's delivery mode (direct / pr_merge / pr_open / keep_branch). Expedited queued
// tasks are placed before the rest (SchedulePending).

// ReviewResult is the reply to a review decision.
type ReviewResult struct {
	Review store.Review `json:"review"`
	// FollowUpTaskID/SID: the session started with the requested changes (or conflict).
	FollowUpTaskID  string `json:"follow_up_task_id,omitempty"`
	FollowUpTaskSID string `json:"follow_up_task_sid,omitempty"`
	// Delivered says how requested changes reached the agent: the next turn of the work's
	// chat, typed into the running terminal session, or a follow-up terminal session.
	Delivered review.ChangesVia `json:"delivered,omitempty"`
}

// saveReview applies change to the session's review (a new one when it has none),
// stores it and tells every browser. Reviews are read-modify-written under reviewMu.
func (h *Hub) saveReview(ctx context.Context, taskID, chatID string, change func(*store.Review)) (store.Review, error) {
	r, _, err := h.saveReviewIf(ctx, taskID, chatID, func(r *store.Review) bool {
		change(r)
		return true
	})
	return r, err
}

// saveReviewIf is saveReview for a change that may decline: when change reports false,
// nothing is written and the review is returned as it is.
func (h *Hub) saveReviewIf(ctx context.Context, taskID, chatID string, change func(*store.Review) bool) (store.Review, bool, error) {
	h.reviewMu.Lock()
	defer h.reviewMu.Unlock()
	r, err := h.store.GetReview(ctx, taskID, chatID)
	if errors.Is(err, store.ErrNotFound) {
		r, err = store.Review{TaskID: taskID, ChatID: chatID}, nil
	}
	if err != nil {
		return r, false, err
	}
	if !change(&r) {
		return r, false, nil
	}
	saved, err := h.store.SaveReview(ctx, r)
	if err != nil {
		return saved, false, err
	}
	h.broadcastFleetUpdate(protocol.FleetKindReview, saved)
	return saved, true, nil
}

// SetExpedite puts a task or chat in (or takes it out of) the Expedite lane. An
// expedited queued task is placed before the rest of the queue.
func (h *Hub) SetExpedite(ctx context.Context, taskID, chatID string, on bool) (store.Review, error) {
	r, err := h.saveReview(ctx, taskID, chatID, func(r *store.Review) {
		if r.Expedite == on {
			return
		}
		r.Expedite = on
		r.ExpeditedAt = nil
		if on {
			now := time.Now().UTC()
			r.ExpeditedAt = &now
		}
	})
	if err == nil && on && taskID != "" {
		h.kickScheduler()
	}
	return r, err
}

// expeditedTasks returns the ids of expedited tasks.
func (h *Hub) expeditedTasks(ctx context.Context) map[string]bool {
	all, err := h.store.ListReviews(ctx)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, r := range all {
		if r.Expedite && r.TaskID != "" {
			out[r.TaskID] = true
		}
	}
	return out
}

// ReviewTask records the user's decision on finished work. Request changes hands the note
// back to the agent (the next turn of its chat, a steer, or a follow-up session). Approve
// runs the repo's delivery mode (direct, pr_merge, pr_open, or keep_branch). Outcomes are
// recorded on the task timeline and audit log. A person's verdict comes through the review
// domain (internal/review), which records its round and compiles the inline comments into
// the prompt (decideTask).
func (h *Hub) ReviewTask(ctx context.Context, svc *FleetService, taskID string, decision store.ReviewVerdict, note string) (ReviewResult, error) {
	return h.decideTask(ctx, svc, taskID, decision, note, note)
}

// decideTask is ReviewTask with prompt, what the agent gets for changes requested (the
// review domain's Request changes; the note when ""), apart from the note the delivery
// record keeps.
func (h *Hub) decideTask(ctx context.Context, svc *FleetService, taskID string, decision store.ReviewVerdict, note, prompt string) (ReviewResult, error) {
	var res ReviewResult
	if decision != store.ReviewApproved && decision != store.ReviewChangesRequested {
		return res, fmt.Errorf("%w: decision must be %q or %q", errBadRequest, store.ReviewApproved, store.ReviewChangesRequested)
	}
	note = strings.TrimSpace(note)
	prompt = cmp.Or(strings.TrimSpace(prompt), note)
	if decision == store.ReviewChangesRequested && prompt == "" {
		return res, fmt.Errorf("%w: say what should change", errBadRequest)
	}
	if decision == store.ReviewChangesRequested && note == "" {
		note = textutil.EllipsizeBytes(textutil.FirstLine(prompt), 200)
	}
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return res, err
	}
	causedBy := cause.From(ctx)
	now := h.deliveryClock()
	cur, err := h.saveReview(ctx, t.ID, "", func(r *store.Review) {
		r.Decision, r.Note, r.DecidedBy, r.DecidedAt = decision, note, textutil.FirstNonBlank(causedBy.ActorID, causedBy.Actor), &now
		r.FollowUpTaskID = ""
	})
	if err != nil {
		return res, err
	}
	h.recordReviewDecision(ctx, t, cur)
	verb := "Approved"
	if decision == store.ReviewChangesRequested {
		verb = "Changes requested: " + textutil.Clip(note, 200)
	}
	h.appendTaskEvent(ctx, t.ID, "review", verb)
	h.recordAudit(ctx, store.AuditEvent{
		Action:   audit.TaskReview,
		WorkerID: t.WorkerID,
		TaskID:   t.ID,
		Message:  verb,
		MetaJSON: audit.Meta(map[string]any{"decision": decision}),
	})

	if decision == store.ReviewChangesRequested {
		res.Delivered, res.FollowUpTaskID, res.FollowUpTaskSID, err = h.deliverChanges(ctx, svc, t, prompt)
		var delMsg string
		if err != nil {
			h.logger.Warn("could not deliver requested changes", "task_id", t.ID, "err", err)
			delMsg = "The note did not reach the agent: " + err.Error()
		}
		res.Review, err = h.saveReview(ctx, t.ID, "", func(r *store.Review) {
			r.FollowUpTaskID = res.FollowUpTaskID
			if delMsg != "" {
				r.DeliveryMessage = delMsg
			}
		})
		return res, err
	}

	return h.deliverApproved(ctx, svc, t, cur)
}

// recordReviewDecision keeps a Review decision for the decision timing
// (docs/design/factory.md, "Decision timing"; plan decision 10 is revisited on it): how
// long the work waited in Review and whether this is the first decision on it. The work
// is the issue, else the task whose requested changes this follow-up session carries,
// else the task. It became available when the session's last turn ended (or it
// completed), or when an earlier decision on this task was made, whichever came later.
// A failure is logged: the decision itself stands.
func (h *Hub) recordReviewDecision(ctx context.Context, t store.Task, r store.Review) {
	if r.DecidedAt == nil {
		return
	}
	d := store.ReviewDecision{TaskID: t.ID, IssueID: t.IssueID, ProjectID: t.ProjectID, Subject: t.IssueID, Decision: r.Decision,
		DecidedBy: r.DecidedBy, DecidedAt: *r.DecidedAt}
	if d.Subject == "" {
		d.Subject = h.reviewSubject(ctx, t.ID)
	}
	d.AvailableAt = t.CreatedAt
	for _, at := range []*time.Time{t.StartedAt, t.CompletedAt, t.TurnEndedAt} {
		if at != nil && at.After(d.AvailableAt) {
			d.AvailableAt = *at
		}
	}
	if prev, err := h.store.ListReviewDecisions(ctx, store.ReviewDecisionFilter{Since: d.AvailableAt}); err == nil {
		for _, p := range prev {
			if p.TaskID == t.ID && p.DecidedAt.After(d.AvailableAt) && p.DecidedAt.Before(d.DecidedAt) {
				d.AvailableAt = p.DecidedAt
			}
		}
	}
	d.AvailableAt = minTime(d.AvailableAt, d.DecidedAt)
	if _, err := h.store.AddReviewDecision(context.WithoutCancel(ctx), d); err != nil {
		h.logger.Warn("record a review decision failed", "task_id", t.ID, "err", err)
	}
}

// reviewSubject is the work a task's Review decides: the subject of the session whose
// requested changes taskID carries (a follow-up session), else taskID itself.
func (h *Hub) reviewSubject(ctx context.Context, taskID string) string {
	all, err := h.store.ListReviews(ctx)
	if err != nil {
		return taskID
	}
	for _, r := range all {
		if r.TaskID == "" || r.FollowUpTaskID != taskID {
			continue
		}
		if prev, err := h.store.GetTask(ctx, r.TaskID); err == nil && prev.IssueID != "" {
			return prev.IssueID
		}
		return h.reviewSubject(ctx, r.TaskID)
	}
	return taskID
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// ReviewDecisionSummary summarizes the Review decisions of the window before now (a
// project's, or every project's for projectID ""): how many, how long the work waited,
// and how often the first look approved it without changes.
func (h *Hub) ReviewDecisionSummary(ctx context.Context, projectID string, window time.Duration) (decision.Summary, error) {
	since := time.Now().UTC().Add(-window)
	ds, err := h.store.ListReviewDecisions(ctx, store.ReviewDecisionFilter{ProjectID: projectID, Since: since})
	if err != nil {
		return decision.Summary{}, err
	}
	samples := make([]decision.Sample, 0, len(ds))
	for _, d := range ds {
		samples = append(samples, decision.Sample{Waited: d.DecidedAt.Sub(d.AvailableAt), Approved: d.Decision == store.ReviewApproved,
			FirstLook: d.Round == 1})
	}
	return decision.Summarize(since, samples), nil
}

// deliverChanges hands requested changes to the agent the way a person's message reaches
// the work: the next turn of its chat when it has one (an issue's turn takes the issue
// back from review to running; a dormant chat is resumed), else typed into the terminal
// session while it still runs, else a follow-up terminal session in the same checkout
// with the note and the original task. An issue that takes no turn any more (delivered,
// canceled: a PR's review comments after its Approve) gets the follow-up session too.
func (h *Hub) deliverChanges(ctx context.Context, svc *FleetService, t store.Task, note string) (how review.ChangesVia, followID, followSID string, err error) {
	if cs, ok := h.workChat(ctx, t); ok && h.takesTurn(ctx, cs) {
		if cs.IssueID != "" {
			err = h.SendIssueTurn(ctx, cs.IssueID, note)
		} else {
			err = h.sendAgentChat(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: note})
		}
		if err != nil {
			return "", "", "", err
		}
		return review.ViaTurn, "", "", nil
	}
	if !protocol.IsTerminalTaskStatus(t.Status) {
		if err := h.SendSteer(t.ID, note, true); err != nil {
			return "", "", "", err
		}
		h.appendTaskEvent(ctx, t.ID, "steer", note)
		return review.ViaSteer, "", "", nil
	}
	if svc == nil {
		return "", "", "", errors.New("no dispatcher")
	}
	title := textutil.FirstNonBlank(t.Title, textutil.EllipsizeBytes(textutil.FirstLine(t.Prompt), 200))
	follow, err := svc.DispatchTask(ctx, fleetapi.DispatchRequest{
		WorkerSelector: fleetapi.WorkerSelector{WorkerID: t.WorkerID},
		Agent:          t.Agent,
		Model:          t.Model,
		ProjectID:      t.ProjectID,
		RepoID:         t.RepoID,
		RepoPath:       textutil.FirstNonBlank(t.EffectiveDir, t.Workdir),
		Branch:         t.Branch,
		Title:          textutil.Clip("Changes: "+title, 80),
		Prompt:         changeRequestPrompt(t, note),
		Mode:           "interactive",
		Origin:         protocol.TaskOriginDirect,
		PermissionMode: t.PermissionMode,
	})
	if err != nil {
		return "", "", "", err
	}
	return review.ViaFollowUp, follow.TaskID, follow.TaskSID, nil
}

// takesTurn reports whether the work's chat takes requested changes as its next turn: a
// chat without an issue always, an issue's while the issue runs or waits in review or for
// a decision (SendIssueTurn).
func (h *Hub) takesTurn(ctx context.Context, cs store.ChatSession) bool {
	if cs.IssueID == "" {
		return true
	}
	tk, err := h.store.GetIssue(ctx, cs.IssueID)
	if err != nil {
		return false
	}
	switch tk.Status {
	case store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview:
		return true
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusDone, store.IssueStatusFailed, store.IssueStatusCanceled:
	}
	return false
}

// workChat is the agent chat that does a task's work: the task's own, else (an issue's
// task) the issue's chat that does its work.
func (h *Hub) workChat(ctx context.Context, t store.Task) (store.ChatSession, bool) {
	if cs, err := h.store.GetChatSessionByTaskID(ctx, t.ID); err == nil && cs.Backend == store.ChatBackendAgent && cs.QuestionID == "" &&
		cs.Origin != store.ChatOriginReview {
		return cs, true
	}
	if t.IssueID == "" {
		return store.ChatSession{}, false
	}
	if chats := h.authorChats(ctx, t.IssueID); len(chats) > 0 {
		return chats[len(chats)-1], true
	}
	return store.ChatSession{}, false
}

// changeRequestPrompt is the prompt of the follow-up session that applies requested
// changes to finished work.
func changeRequestPrompt(t store.Task, note string) string {
	return strings.Join([]string{
		fmt.Sprintf("Changes requested on %s (%q):", t.SID, textutil.FirstNonBlank(t.Title, textutil.EllipsizeBytes(textutil.FirstLine(t.Prompt), 200))),
		strings.TrimSpace(note),
		"",
		"The original task was:",
		strings.TrimSpace(t.Prompt),
	}, "\n")
}

// appendTaskEvent adds a task timeline entry and tells the browsers.
func (h *Hub) appendTaskEvent(ctx context.Context, taskID, kind, msg string) {
	ev := store.TaskEvent{TaskID: taskID, Kind: kind, Message: msg, CreatedAt: time.Now().UTC()}
	if id, err := h.store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
		h.broadcastFleetUpdate(protocol.FleetKindEvent, ev)
	}
}

// --- acceptance criteria --------------------------------------------------------------

// Acceptance is what a task was asked to achieve: its issue's acceptance
// items, else the bullet lines of its prompt, else its goal.
type Acceptance struct {
	Source     string                 `json:"source"` // issue | prompt | goal
	IssueID    string                 `json:"issue_id,omitempty"`
	IssueTitle string                 `json:"issue_title,omitempty"`
	Items      []store.AcceptanceItem `json:"items"`
}

// maxAcceptance caps the criteria shown.
const maxAcceptance = 20

// TaskAcceptance returns the task's acceptance criteria: its issue's, as the hub stores
// them, else its prompt's.
func (h *Hub) TaskAcceptance(ctx context.Context, t store.Task) Acceptance {
	if t.IssueID != "" {
		if tk, err := h.store.GetIssue(ctx, t.IssueID); err == nil {
			items := make([]store.AcceptanceItem, 0, min(len(tk.Acceptance), maxAcceptance))
			for _, it := range tk.Acceptance {
				if s := strings.TrimSpace(it.Text); s != "" && len(items) < maxAcceptance {
					items = append(items, store.AcceptanceItem{Text: s, Done: it.Done})
				}
			}
			if len(items) > 0 {
				return Acceptance{Source: "issue", IssueID: t.IssueID, IssueTitle: textutil.FirstNonBlank(t.IssueTitle, tk.Title), Items: items}
			}
		}
	}
	return acceptanceFromPrompt(t.Prompt)
}

var (
	bulletRe   = regexp.MustCompile(`^(?:[-*•+]|\d+[.)])\s+`)
	checkboxRe = regexp.MustCompile(`(?i)^\[([ x])\]\s+`)
)

// acceptanceFromPrompt takes the prompt's bullet, numbered and checkbox lines ("- [x]"
// counts as met), else its first line as the goal.
func acceptanceFromPrompt(prompt string) Acceptance {
	var items []store.AcceptanceItem
	for line := range strings.SplitSeq(prompt, "\n") {
		l := strings.TrimSpace(line)
		bullet := bulletRe.MatchString(l)
		l = bulletRe.ReplaceAllString(l, "")
		done := false
		if m := checkboxRe.FindStringSubmatch(l); m != nil {
			done, bullet = strings.EqualFold(m[1], "x"), true
			l = l[len(m[0]):]
		}
		if !bullet {
			continue
		}
		if l = strings.TrimSpace(l); l != "" {
			items = append(items, store.AcceptanceItem{Text: l, Done: done})
		}
		if len(items) == maxAcceptance {
			break
		}
	}
	if len(items) > 0 {
		return Acceptance{Source: "prompt", Items: items}
	}
	if goal := textutil.EllipsizeBytes(textutil.FirstLine(prompt), 200); goal != "" {
		return Acceptance{Source: "goal", Items: []store.AcceptanceItem{{Text: goal}}}
	}
	return Acceptance{Source: "goal", Items: []store.AcceptanceItem{}}
}

// --- HTTP -----------------------------------------------------------------------------

var errBadRequest = errors.New("bad request")

func writeReviewError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	case errors.Is(err, errBadRequest):
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")})
	default:
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

// GET /api/reviews
func (s *Server) handleListReviews(w http.ResponseWriter, r *http.Request) {
	all, err := s.store.ListReviews(r.Context())
	if err != nil {
		writeReviewError(w, err)
		return
	}
	if all == nil {
		all = []store.Review{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"reviews": all})
}

// GET /api/review-decisions?project=&days= (decision.Summary; 30 days by default)
func (s *Server) handleReviewDecisions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := ""
	if ref := strings.TrimSpace(r.URL.Query().Get("project")); ref != "" {
		p, err := s.hub.resolveProject(ctx, ref)
		if err != nil {
			writeReviewError(w, err)
			return
		}
		projectID = p.ID
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days")) // absent or not a number: the default window
	sum, err := s.hub.ReviewDecisionSummary(ctx, projectID, decision.Window(days))
	if err != nil {
		writeReviewError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, sum)
}

// PUT /api/tasks/{id}/expedite and /api/chats/{id}/expedite {"expedite": true|false}
func (s *Server) handleExpedite(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Expedite bool `json:"expedite"`
		}
		if !hubapi.DecodeJSON(w, r, &body) {
			return
		}
		id := r.PathValue("id")
		var err error
		if kind == "task" {
			_, err = s.store.GetTask(r.Context(), id)
		} else {
			_, err = s.store.GetChatSession(r.Context(), id)
		}
		if err != nil {
			writeReviewError(w, err)
			return
		}
		taskID, chatID := id, ""
		if kind != "task" {
			taskID, chatID = "", id
		}
		rv, err := s.hub.SetExpedite(r.Context(), taskID, chatID, body.Expedite)
		if err != nil {
			writeReviewError(w, err)
			return
		}
		hubapi.WriteJSON(w, http.StatusOK, map[string]any{"review": rv})
	}
}

// GET /api/tasks/{id}/acceptance
func (s *Server) handleTaskAcceptance(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTask(r.Context(), r.PathValue("id"))
	if err != nil {
		writeReviewError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, s.hub.TaskAcceptance(r.Context(), t))
}

// registerReviewRoutes registers the review routes: delivery plans, acceptance, expedite, reviews and review decisions.
func (s *Server) registerReviewRoutes() {
	s.mux.Handle("GET /api/tasks/{id}/delivery", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskDeliveryPlan)))
	s.mux.Handle("GET /api/tasks/{id}/acceptance", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskAcceptance)))
	s.mux.Handle("PUT /api/tasks/{id}/expedite", s.requireBrowserAuth(s.byRef(ids.Task, s.handleExpedite("task"))))
	s.mux.Handle("PUT /api/chats/{id}/expedite", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleExpedite("chat"))))
	s.mux.Handle("GET /api/reviews", s.requireBrowserAuth(s.handleListReviews))
	s.mux.Handle("GET /api/review-decisions", s.requireBrowserAuth(s.handleReviewDecisions))
}
