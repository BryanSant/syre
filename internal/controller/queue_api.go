package controller

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// QueueItem is one ready/re-queued issue in the queue's "Up next"
// conveyor-belt view with its deterministic placement preview and hold/steering state (SYR-0BC4D).
// QueueWaitReason is why a ready issue in the queue preview is not starting ("" when
// nothing holds it back).
type QueueWaitReason string

const (
	QueueWaitHeld              QueueWaitReason = "held"
	QueueWaitForReset          QueueWaitReason = "wait_for_reset"
	QueueWaitNoEligibleMachine QueueWaitReason = "no_eligible_machine"
	QueueWaitFleetPaused       QueueWaitReason = "fleet_paused"
	QueueWaitAutopilotPaused   QueueWaitReason = "autopilot_paused"
)

type QueueItem struct {
	IssueID            string           `json:"issue_id"`
	SID                string           `json:"sid"`
	Slug               string           `json:"slug"`
	ExternalID         string           `json:"external_id,omitempty"`
	DisplayID          string           `json:"display_id"`
	Ref                string           `json:"ref"`
	ProjectID          string           `json:"project_id"`
	ProjectName        string           `json:"project_name"`
	ParentID           string           `json:"parent_id,omitempty"`
	EpicID             string           `json:"epic_id,omitempty"`
	EpicSID            string           `json:"epic_sid,omitempty"`
	EpicRef            string           `json:"epic_ref,omitempty"`
	EpicTitle          string           `json:"epic_title,omitempty"`
	Kind               store.IssueKind  `json:"kind"`
	Title              string           `json:"title"`
	Priority           string           `json:"priority"`
	Attempt            int              `json:"attempt,omitzero"`
	Requeued           bool             `json:"requeued,omitzero"`
	QueueRank          int              `json:"queue_rank,omitzero"`
	SteeringNote       string           `json:"steering_note,omitempty"`
	Hints              store.IssueHints `json:"hints,omitzero"`
	Held               bool             `json:"held,omitzero"`
	HoldID             string           `json:"hold_id,omitempty"`
	HoldSID            string           `json:"hold_sid,omitempty"`
	PredictedMachine   string           `json:"predicted_machine,omitempty"`
	PredictedMachineID string           `json:"predicted_machine_id,omitempty"`
	PredictedOS        string           `json:"predicted_os,omitempty"`
	PredictedAgent     string           `json:"predicted_agent,omitempty"`
	PredictedModel     string           `json:"predicted_model,omitempty"`
	PredictedEffort    string           `json:"predicted_effort,omitempty"`
	WaitReason         QueueWaitReason  `json:"wait_reason,omitempty"`
	WaitDetail         string           `json:"wait_detail,omitempty"`
	ResetsAt           *time.Time       `json:"resets_at,omitzero"`
}

// buildQueue returns the ordered list of ready/re-queued dispatchable issues
// (including held ready issues so operators can inspect and resume them) along with
// a deterministic placement preview for each issue.
func (h *Hub) buildQueue(ctx context.Context, projectID string) ([]QueueItem, error) {
	in, err := h.loadQueueInputs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if len(in.ready) == 0 {
		return []QueueItem{}, nil
	}
	candidates, bindingsByIssue, err := h.queueCandidates(ctx, in)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return []QueueItem{}, nil
	}
	p, err := h.previewPass(ctx, in, candidates)
	if err != nil {
		return nil, err
	}
	fleetPaused := h.fleetPaused(ctx)
	globalAutopilot := h.autopilotGlobal(ctx)

	out := make([]QueueItem, 0, len(p.issues))
	for _, tk := range p.issues {
		item := p.previewIssue(ctx, tk, in.issueByID[tk.ProjectID], bindingsByIssue[tk.ID])

		// 4. Pause status if not already held or waiting for reset.
		if item.WaitReason == "" {
			proj := p.projects[tk.ProjectID]
			if fleetPaused {
				item.WaitReason = QueueWaitFleetPaused
			} else if !isProjectAutopilotPlaying(proj, globalAutopilot, false, h.directives.ProjectPaused(ctx, proj.ID)) {
				item.WaitReason = QueueWaitAutopilotPaused
			}
		}
		out = append(out, item)
	}

	return out, nil
}

// queueInputs is what the queue preview reads up front: the projects, the ready issues,
// and all issues of each project with a ready one (for DAG blocker checks, dispatch_unit
// ordering, epic ancestry, and epic affinity).
type queueInputs struct {
	projByID   map[string]store.Project
	ready      []store.Issue
	projIssues map[string][]store.Issue
	issueByID  map[string]map[string]store.Issue
}

// loadQueueInputs reads the queue preview's inputs; ready is limited to projectID when it
// is set.
func (h *Hub) loadQueueInputs(ctx context.Context, projectID string) (queueInputs, error) {
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return queueInputs{}, err
	}
	in := queueInputs{
		projByID:   make(map[string]store.Project, len(projects)),
		projIssues: make(map[string][]store.Issue),
		issueByID:  make(map[string]map[string]store.Issue),
	}
	for _, p := range projects {
		in.projByID[p.ID] = p
	}

	in.ready, err = h.store.ListIssues(ctx, store.IssueFilter{
		ProjectID: projectID,
		Status:    store.IssueStatusReady,
		Limit:     200,
	})
	if err != nil {
		return queueInputs{}, err
	}

	for _, tk := range in.ready {
		if _, loaded := in.projIssues[tk.ProjectID]; loaded {
			continue
		}
		all, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: tk.ProjectID, Limit: 2000})
		if err != nil {
			return queueInputs{}, err
		}
		in.projIssues[tk.ProjectID] = all
		m := make(map[string]store.Issue, len(all))
		for _, t := range all {
			m[t.ID] = t
		}
		in.issueByID[tk.ProjectID] = m
	}
	return in, nil
}

// queueCandidates are the ready issues the scheduler could place: not containers, not
// leased, assigned to no one but Syre, bound to repos that exist, and not blocked; with
// each one's resolved bindings. A store failure fails the preview; only a repo or
// blocker that is gone is skipped.
func (h *Hub) queueCandidates(ctx context.Context, in queueInputs) ([]store.Issue, map[string][]resolvedBinding, error) {
	bindingsByIssue := make(map[string][]resolvedBinding, len(in.ready))
	candidates := make([]store.Issue, 0, len(in.ready))
	repos := map[string]*store.Repo{}
	repoByID := func(id string) (store.Repo, bool, error) {
		r, seen := repos[id]
		if !seen {
			got, err := h.store.GetRepo(ctx, id)
			switch {
			case err == nil:
				r = &got
			case !errors.Is(err, store.ErrNotFound):
				return store.Repo{}, false, err
			}
			repos[id] = r
		}
		if r == nil {
			return store.Repo{}, false, nil
		}
		return *r, true, nil
	}

	for _, tk := range in.ready {
		if store.IsContainerKind(tk.Kind) {
			continue
		}
		if tk.Lease != nil {
			continue
		}
		if a := strings.TrimSpace(tk.Assignee); a != "" && !strings.EqualFold(a, "agent/syre") {
			continue
		}
		bindings, bErr := h.store.ListIssueRepoBindings(ctx, tk.ID)
		if bErr != nil {
			return nil, nil, bErr
		}
		if len(bindings) == 0 {
			continue
		}
		resolved := make([]resolvedBinding, 0, len(bindings))
		reposOK := true
		for _, b := range bindings {
			repo, ok, rErr := repoByID(b.RepoID)
			if rErr != nil {
				return nil, nil, rErr
			}
			if !ok {
				reposOK = false
				break
			}
			resolved = append(resolved, resolvedBinding{binding: b, repo: repo})
		}
		if !reposOK {
			continue
		}

		// Respect blocked_by edges (and project optimistic_chaining).
		optimistic := false
		if p, ok := in.projByID[tk.ProjectID]; ok && p.Autonomy.OptimisticChaining != nil && *p.Autonomy.OptimisticChaining {
			optimistic = true
		}
		blocked, err := h.issueBlocked(ctx, tk, in.issueByID[tk.ProjectID], optimistic)
		if err != nil {
			return nil, nil, err
		}
		if blocked {
			continue
		}
		bindingsByIssue[tk.ID] = resolved
		candidates = append(candidates, tk)
	}
	return candidates, bindingsByIssue, nil
}

// issueBlocked reports whether a blocked_by edge of tk still holds it: its blocker,
// looked up in byID and else in the store, is not satisfied yet (blockerSatisfied). A
// blocker that is gone does not block.
func (h *Hub) issueBlocked(ctx context.Context, tk store.Issue, byID map[string]store.Issue, optimistic bool) (bool, error) {
	edges, err := h.store.ListIssueEdges(ctx, tk.ID)
	if err != nil {
		return false, err
	}
	for _, e := range edges {
		blk, ok := byID[e.BlockedByID]
		if !ok {
			loaded, gErr := h.store.GetIssue(ctx, e.BlockedByID)
			switch {
			case gErr == nil:
				blk, ok = loaded, true
			case !errors.Is(gErr, store.ErrNotFound):
				return false, gErr
			}
		}
		if !ok || blockerSatisfied(blk, optimistic) {
			continue
		}
		return true, nil
	}
	return false, nil
}

// previewPass is the queue preview's issue pass over candidates: every project, the fleet
// as the issue scheduler sees it, and the same placement gate (placement_gate.go) asked
// as a dry run.
func (h *Hub) previewPass(ctx context.Context, in queueInputs, candidates []store.Issue) (*issuePass, error) {
	saved, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return nil, err
	}
	p := &issuePass{h: h, preview: true, projects: in.projByID, projIssues: in.projIssues}
	p.applySettings(saved)
	p.routingCounts = h.activeRoutingCounts(ctx)
	p.issues = p.order(candidates)
	if p.fleet, err = h.placementFleet(ctx); err != nil {
		return nil, err
	}
	p.providers = h.loadProviderPass(ctx)
	p.epicWorkers = map[string]string{}
	return p, nil
}

// previewIssue is tk's queue item: what holds it back, and where the scheduler would run
// it with which agent, model and effort.
func (p *issuePass) previewIssue(ctx context.Context, tk store.Issue, byID map[string]store.Issue, resolved []resolvedBinding) QueueItem {
	item := queueItemBase(tk, p.projects[tk.ProjectID], byID)

	// 1. Check issue-level hold (or active session hold on a prior task of this issue).
	p.heldReason(ctx, tk, &item)

	// 2. Routing prediction (agent / model / effort / wait_for_reset).
	r := p.route(ctx, tk)
	if r.wait != nil {
		noteRoutingWait(&item, *r.wait)
	}

	// 3. Machine placement prediction.
	pl := p.place(ctx, tk, &r, resolved)
	if dec := pl.providerWait; dec != nil && item.WaitReason == "" {
		item.WaitReason = QueueWaitForReset
		item.ResetsAt = dec.Until
		if dec.BlockedAgent != "" {
			item.WaitDetail = dec.BlockedAgent + " disabled or exhausted"
		}
	}
	if pl.ok {
		w := pl.worker
		item.PredictedMachine = w.Name
		item.PredictedMachineID = w.ID
		item.PredictedOS = w.OS
		p.resolveOnMachine(ctx, w, &r)
		if r.wait != nil {
			noteRoutingWait(&item, *r.wait)
		}
		// The scheduler would start it there: its epic's next sibling prefers that machine.
		if item.WaitReason == "" && r.agent != "" {
			p.placedEpicWork(pl, w.ID)
		}
	} else if item.WaitReason == "" {
		item.WaitReason = QueueWaitNoEligibleMachine
		item.WaitDetail = rejectionSummary(pl.outcome.Rejected)
	}

	item.PredictedAgent = r.agent
	item.PredictedModel = r.model
	item.PredictedEffort = r.effort
	return item
}

// queueItemBase is tk's queue item before the preview: the issue, its project and its
// epic (from byID, the project's issues).
func queueItemBase(tk store.Issue, proj store.Project, byID map[string]store.Issue) QueueItem {
	item := QueueItem{
		IssueID:      tk.ID,
		SID:          tk.SID,
		Slug:         tk.Slug,
		ExternalID:   tk.ExternalID,
		DisplayID:    store.IssueDisplayID(tk),
		Ref:          store.IssueRef(tk),
		ProjectID:    tk.ProjectID,
		ProjectName:  proj.Name,
		ParentID:     tk.ParentID,
		Kind:         tk.Kind,
		Title:        tk.Title,
		Priority:     tk.Priority,
		Attempt:      tk.Attempt,
		Requeued:     tk.Attempt > 0,
		QueueRank:    tk.QueueRank,
		SteeringNote: tk.SteeringNote,
		Hints:        tk.Hints,
	}
	if byID != nil {
		if epic, _ := resolveIssueAncestors(tk, byID); epic != nil {
			item.EpicID = epic.ID
			item.EpicSID = epic.SID
			item.EpicRef = store.IssueRef(*epic)
			item.EpicTitle = epic.Title
		}
	}
	return item
}

// heldReason marks item held when a hold covers tk, or an active session hold covers one
// of its earlier tasks.
func (p *issuePass) heldReason(ctx context.Context, tk store.Issue, item *QueueItem) {
	hold := func(hd store.Hold) {
		item.Held = true
		item.HoldID = hd.ID
		item.HoldSID = hd.SID
		item.WaitReason = QueueWaitHeld
		item.WaitDetail = hd.Summary
	}
	if hd, held, _ := p.h.holdVerdictIn(ctx, p.fleet.holds, holdCheck{issueID: tk.ID}); held {
		hold(hd)
		return
	}
	tasks, err := p.h.store.ListTasksByIssue(ctx, tk.ID)
	if err != nil {
		return
	}
	for _, t := range tasks {
		if hd, held, _ := p.h.holdVerdictIn(ctx, p.fleet.holds, holdCheck{taskID: t.ID, sessionOnly: true}); held {
			hold(hd)
			return
		}
	}
}

// noteRoutingWait says a routing rule holds item's issue until rd's reset, unless
// something already holds it.
func noteRoutingWait(item *QueueItem, rd fleetapi.RoutingDecision) {
	if item.WaitReason != "" {
		return
	}
	item.WaitReason = QueueWaitForReset
	item.WaitDetail = rd.Reason
	item.ResetsAt = rd.ResetsAt
}

// handleQueue serves GET /api/queue.
func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	projectID := ids.Resolve(r.Context(), s.store, ids.Project, strings.TrimSpace(r.URL.Query().Get("project_id")))
	items, err := s.hub.buildQueue(r.Context(), projectID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleSteerIssue serves POST /api/issues/{id}/steer for pre-flight steering
// (hints.agent, hints.model, hints.effort, hints.machine, hints.os, steering_note, queue_rank).
func (s *Server) handleSteerIssue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Agent        *string `json:"agent"`
		Model        *string `json:"model"`
		Effort       *string `json:"effort"`
		Machine      *string `json:"machine"`
		OS           *string `json:"os"`
		SteeringNote *string `json:"steering_note"`
		QueueRank    *int    `json:"queue_rank"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	updated, _, err := store.MutateIssue(r.Context(), s.store, id, func(tk *store.Issue) (bool, error) {
		if body.Agent != nil {
			tk.Hints.Agent = strings.TrimSpace(*body.Agent)
		}
		if body.Model != nil {
			tk.Hints.Model = strings.TrimSpace(*body.Model)
		}
		if body.Effort != nil {
			tk.Hints.Effort = strings.TrimSpace(*body.Effort)
		}
		if body.Machine != nil {
			tk.Hints.Machine = strings.TrimSpace(*body.Machine)
		}
		if body.OS != nil {
			tk.Hints.OS = strings.TrimSpace(*body.OS)
		}
		if body.SteeringNote != nil {
			tk.SteeringNote = strings.TrimSpace(*body.SteeringNote)
		}
		if body.QueueRank != nil {
			tk.QueueRank = *body.QueueRank
		}
		return true, nil
	})
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	if updated.Status == store.IssueStatusReady {
		s.hub.kickScheduler()
	}
	hubapi.WriteJSON(w, http.StatusOK, updated)
}

// handleQueueReorder serves POST /api/queue/reorder.
// Supports:
//   - {"bump_issue_id": "..."}: pins the issue at queue_rank=1 and moves the other pinned ready issues after it.
//   - {"issue_ids": ["...", "..."]}: assigns queue_rank = 1, 2, ... in the supplied order, and
//     moves the other pinned ready issues after them.
//   - {"clear_issue_id": "..."}: clears queue_rank back to 0 (default policy order).
//
// Every id is resolved before anything is written, and the ranks are written in one
// transaction, so pinned ranks stay distinct.
func (s *Server) handleQueueReorder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BumpIssueID  string   `json:"bump_issue_id"`
		ClearIssueID string   `json:"clear_issue_id"`
		IssueIDs     []string `json:"issue_ids"`
		ProjectID    string   `json:"project_id"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	ctx := r.Context()
	getIssue := func(ref string) (store.Issue, error) {
		return s.store.GetIssue(ctx, ids.Resolve(ctx, s.store, ids.Issue, strings.TrimSpace(ref)))
	}

	var order []store.Issue // issues to pin first, in order
	switch {
	case strings.TrimSpace(body.BumpIssueID) != "":
		target, err := getIssue(body.BumpIssueID)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		order = []store.Issue{target}
	case strings.TrimSpace(body.ClearIssueID) != "":
		target, err := getIssue(body.ClearIssueID)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		if target.QueueRank != 0 {
			if !s.writeQueueRanks(ctx, w, map[string]int{target.ID: 0}) {
				return
			}
		}
	case len(body.IssueIDs) > 0:
		seen := make(map[string]bool, len(body.IssueIDs))
		for _, raw := range body.IssueIDs {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			tk, err := getIssue(raw)
			if err != nil {
				writeWorkError(w, err)
				return
			}
			if !seen[tk.ID] {
				seen[tk.ID] = true
				order = append(order, tk)
			}
		}
	default:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "bump_issue_id, clear_issue_id, or issue_ids is required"})
		return
	}
	if len(order) > 0 {
		ready, err := s.store.ListIssues(ctx, store.IssueFilter{Status: store.IssueStatusReady})
		if err != nil {
			writeWorkError(w, err)
			return
		}
		if !s.writeQueueRanks(ctx, w, pinRanks(order, ready)) {
			return
		}
	}

	projectID := ids.Resolve(ctx, s.store, ids.Project, strings.TrimSpace(body.ProjectID))
	items, err := s.hub.buildQueue(ctx, projectID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
}

// pinRanks ranks order 1, 2, ... and the other pinned (queue_rank > 0) issues of ready
// after them, in their current rank order. It returns only the ranks that change.
func pinRanks(order, ready []store.Issue) map[string]int {
	first := make(map[string]bool, len(order))
	for _, tk := range order {
		first[tk.ID] = true
	}
	var rest []store.Issue
	for _, tk := range ready {
		if tk.QueueRank > 0 && !first[tk.ID] {
			rest = append(rest, tk)
		}
	}
	slices.SortStableFunc(rest, func(a, b store.Issue) int { return cmp.Compare(a.QueueRank, b.QueueRank) })
	ranks := map[string]int{}
	for i, tk := range append(slices.Clone(order), rest...) {
		if tk.QueueRank != i+1 {
			ranks[tk.ID] = i + 1
		}
	}
	return ranks
}

// writeQueueRanks writes ranks and broadcasts the issues it changed; on an error it
// writes the response and returns false.
func (s *Server) writeQueueRanks(ctx context.Context, w http.ResponseWriter, ranks map[string]int) bool {
	if len(ranks) == 0 {
		return true
	}
	updated, err := s.store.SetIssueQueueRanks(ctx, ranks)
	if err != nil {
		writeWorkError(w, err)
		return false
	}
	for _, tk := range updated {
		s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
	}
	return true
}

// registerQueueRoutes registers the queue routes: the queue, reorder and issue steering.
func (s *Server) registerQueueRoutes() {
	s.mux.Handle("POST /api/issues/{id}/steer", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleSteerIssue)))
	s.mux.Handle("GET /api/queue", s.requireBrowserAuth(s.handleQueue))
	s.mux.Handle("POST /api/queue/reorder", s.requireBrowserAuth(s.handleQueueReorder))
}
