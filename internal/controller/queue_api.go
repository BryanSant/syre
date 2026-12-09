package controller

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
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
	Kind               string           `json:"kind"`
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
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	projByID := make(map[string]store.Project, len(projects))
	for _, p := range projects {
		projByID[p.ID] = p
	}

	ready, err := h.store.ListIssues(ctx, store.IssueFilter{
		ProjectID: projectID,
		Status:    store.IssueStatusReady,
		Limit:     200,
	})
	if err != nil {
		return nil, err
	}
	if len(ready) == 0 {
		return []QueueItem{}, nil
	}

	// Preload all issues per represented project for DAG blocker checks,
	// dispatch_unit ordering, epic ancestry, and epic affinity.
	projIssues := make(map[string][]store.Issue)
	projIssueByID := make(map[string]map[string]store.Issue)
	for _, tk := range ready {
		if _, loaded := projIssues[tk.ProjectID]; loaded {
			continue
		}
		all, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: tk.ProjectID, Limit: 2000})
		if err != nil {
			return nil, err
		}
		projIssues[tk.ProjectID] = all
		m := make(map[string]store.Issue, len(all))
		for _, t := range all {
			m[t.ID] = t
		}
		projIssueByID[tk.ProjectID] = m
	}

	type resolvedBinding struct {
		binding store.IssueRepoBinding
		repo    store.Repo
	}
	bindingsByIssue := make(map[string][]resolvedBinding, len(ready))
	candidates := make([]store.Issue, 0, len(ready))
	// A store failure fails the preview; only a repo or blocker that is gone is skipped.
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

	for _, tk := range ready {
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
			return nil, bErr
		}
		if len(bindings) == 0 {
			continue
		}
		resolved := make([]resolvedBinding, 0, len(bindings))
		reposOK := true
		for _, b := range bindings {
			repo, ok, rErr := repoByID(b.RepoID)
			if rErr != nil {
				return nil, rErr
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
		if p, ok := projByID[tk.ProjectID]; ok && p.Autonomy.OptimisticChaining != nil && *p.Autonomy.OptimisticChaining {
			optimistic = true
		}
		edges, eErr := h.store.ListIssueEdges(ctx, tk.ID)
		if eErr != nil {
			return nil, eErr
		}
		blocked := false
		byID := projIssueByID[tk.ProjectID]
		for _, e := range edges {
			blk, ok := byID[e.BlockedByID]
			if !ok {
				loaded, gErr := h.store.GetIssue(ctx, e.BlockedByID)
				switch {
				case gErr == nil:
					blk, ok = loaded, true
				case !errors.Is(gErr, store.ErrNotFound):
					return nil, gErr
				}
			}
			if !ok || blockerSatisfied(blk, optimistic) {
				continue
			}
			blocked = true
			break
		}
		if blocked {
			continue
		}
		bindingsByIssue[tk.ID] = resolved
		candidates = append(candidates, tk)
	}

	if len(candidates) == 0 {
		return []QueueItem{}, nil
	}

	saved, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return nil, err
	}
	defaultAgent := strings.TrimSpace(saved["default_agent"])
	defaultModel := strings.TrimSpace(saved["default_model"])
	permMode := store.PermissionMode(strings.TrimSpace(saved["default_permission_mode"]))
	if permMode == "" {
		permMode = store.PermissionFullAccess
	}
	fleetUnit := parseDispatchUnit(saved[dispatchUnitSetting])
	fleetRouting := parseRoutingPolicy(saved[routingPolicySetting])
	routingCounts := h.activeRoutingCounts(ctx)
	fleetPaused := h.fleetPaused(ctx)
	globalAutopilot := h.autopilotGlobal(ctx)

	ordered := orderDispatchableIssues(candidates, projIssues, func(pid string) string {
		if p, ok := projByID[pid]; ok {
			return effectiveDispatchUnitForProject(fleetUnit, p)
		}
		return fleetUnit
	})

	// The fleet as the issue scheduler sees it; the preview asks the same placement gate
	// (placement_gate.go), as a dry run (no policy block counters).
	fleet, err := h.placementFleet(ctx)
	if err != nil {
		return nil, err
	}
	gctx := withDryRun(ctx)

	providers := h.loadProviderPass(ctx)
	idx := providers.idx
	passEpicWorkers := map[string]string{}
	out := make([]QueueItem, 0, len(ordered))

	for _, tk := range ordered {
		proj := projByID[tk.ProjectID]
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
		if byID := projIssueByID[tk.ProjectID]; byID != nil {
			if epic, _ := resolveIssueAncestors(tk, byID); epic != nil {
				item.EpicID = epic.ID
				item.EpicSID = epic.SID
				item.EpicRef = store.IssueRef(*epic)
				item.EpicTitle = epic.Title
			}
		}

		// 1. Check issue-level hold (or active session hold on a prior task of this issue).
		if hd, held, _ := h.holdVerdictIn(ctx, fleet.holds, holdCheck{issueID: tk.ID}); held {
			item.Held = true
			item.HoldID = hd.ID
			item.HoldSID = hd.SID
			item.WaitReason = QueueWaitHeld
			item.WaitDetail = hd.Summary
		} else if tasks, tErr := h.store.ListTasksByIssue(ctx, tk.ID); tErr == nil {
			for _, t := range tasks {
				if hd, held, _ := h.holdVerdictIn(ctx, fleet.holds, holdCheck{taskID: t.ID, sessionOnly: true}); held {
					item.Held = true
					item.HoldID = hd.ID
					item.HoldSID = hd.SID
					item.WaitReason = QueueWaitHeld
					item.WaitDetail = hd.Summary
					break
				}
			}
		}

		// 2. Routing prediction (agent / model / effort / wait_for_reset).
		routingStage := issueRoutingStage(tk)
		pinnedAgent := strings.TrimSpace(tk.Hints.Agent) != ""
		pinnedModel := strings.TrimSpace(tk.Hints.Model) != ""
		agent := strings.TrimSpace(tk.Hints.Agent)
		model := strings.TrimSpace(tk.Hints.Model)
		effort := strings.TrimSpace(tk.Hints.Effort)
		accountID := ""
		bestOnMachineRule := false
		routingWaitForReset := false
		var routingPolicy *store.RoutingPolicy
		var routingIssueCtx RoutingIssueContext

		if !pinnedAgent && !pinnedModel {
			routingPolicy = mergeRoutingPolicies(fleetRouting, proj.RoutingPolicy)
			if routingPolicy != nil {
				routingIssueCtx = h.routingIssueContext(ctx, tk, projIssues[tk.ProjectID])
				if rule, _, matched := matchingRoutingRule(routingPolicy, routingStage, routingIssueCtx); matched {
					if rule.Strategy == store.RoutingStrategyBestOnMachine {
						bestOnMachineRule = true
					} else {
						rd := evaluateRoutingPolicy(routingPolicy, RoutingInput{
							Stage:         routingStage,
							Issue:         routingIssueCtx,
							ProviderIndex: idx,
							ActiveCounts:  routingCounts,
						})
						if rd.WaitForReset {
							routingWaitForReset = true
							if item.WaitReason == "" {
								item.WaitReason = QueueWaitForReset
								item.WaitDetail = rd.Reason
								item.ResetsAt = rd.ResetsAt
							}
							if rd.BlockedEntry != nil {
								agent = textutil.FirstNonBlank(agent, rd.BlockedEntry.Agent)
								model = textutil.FirstNonBlank(model, rd.BlockedEntry.Model)
								effort = textutil.FirstNonBlank(effort, rd.BlockedEntry.Effort)
							}
						} else if rd.Selected.Agent != "" || rd.Selected.AccountID != "" {
							agent = rd.Selected.Agent
							accountID = rd.Selected.AccountID
							if model == "" {
								model = rd.Selected.Model
							}
							if effort == "" {
								effort = rd.Selected.Effort
							}
						}
					}
				}
			}
		}
		if agent == "" && !bestOnMachineRule {
			agent = defaultAgent
		}
		if model == "" && !bestOnMachineRule {
			model = defaultModel
		}

		// 3. Machine placement prediction.
		resolved := bindingsByIssue[tk.ID]
		firstBinding := resolved[0].binding
		holdText := strings.TrimSpace(tk.Title + "\n" + tk.Body)
		sel := h.issueWorkerSelector(ctx, tk)

		eligible, _ := filterScope(fleet.workers, h.issueScope(ctx, tk.ID))

		if bestOnMachineRule {
			eligible = filterProviderWorkers(eligible, "", idx)
		} else if !routingWaitForReset {
			dec := providers.decide(agent, accountID, pinnedAgent, eligible)
			if dec.Wait {
				if item.WaitReason == "" {
					item.WaitReason = QueueWaitForReset
					item.ResetsAt = dec.Until
					if dec.BlockedAgent != "" {
						item.WaitDetail = dec.BlockedAgent + " disabled or exhausted"
					}
				}
			} else {
				agent = dec.Agent
				if dec.AccountID != "" {
					accountID = dec.AccountID
				}
				eligible = filterProviderWorkers(eligible, agent, idx)
			}
		}

		issueKey := h.workKeyFor(ctx, store.Attempt{IssueID: tk.ID}, store.Task{ProjectID: tk.ProjectID, RepoID: firstBinding.RepoID})
		peak := h.expectedPeak(ctx, issueKey, "")
		localityFn := func(w store.Worker) (int, bool, bool) {
			matched := 0
			for _, rb := range resolved {
				if _, ok := h.repoCheckoutPath(ctx, w.ID, rb.repo); ok {
					matched++
				} else if !repoCloneable(rb.repo) {
					return 0, false, false
				}
			}
			return matched, matched == len(resolved), true
		}
		scope := h.placementScopeOf(ctx, tk.ProjectID, firstBinding.RepoID, "", cmp.Or(firstBinding.TargetBranch, firstBinding.BaseBranch), issueKey)
		affPlan, affFn := h.epicAffinityForIssueWithIssues(ctx, tk.ProjectID, tk.ID, projIssues[tk.ProjectID], passEpicWorkers)
		// The approval mode is the task's, checked again when it dispatches.
		popts := h.withAccounts(ctx, h.placementOpts(ctx, scope, peak, tk.ID, localityFn), agent, accountID, "", true)
		popts.EpicAffinity = affFn
		popts.Gate = h.newGateRun(gctx, &fleet, placementAsk{
			automatic: true, work: protocol.WorkIssue, subject: "issues",
			hold: holdCheck{text: holdText}, reserveMB: int(cmp.Or(peak, capacity.UnknownTaskPeakMB)),
		}).check

		w, pout, ok := SelectWorkerScored(eligible, fleet.occupied, sel, agent, permMode, popts)
		if ok {
			item.PredictedMachine = w.Name
			item.PredictedMachineID = w.ID
			item.PredictedOS = w.OS
			if affPlan.epicID != "" && passEpicWorkers[affPlan.epicID] == "" {
				passEpicWorkers[affPlan.epicID] = w.ID
			}
			if bestOnMachineRule {
				rd := evaluateRoutingPolicy(routingPolicy, RoutingInput{
					Stage:           routingStage,
					Issue:           routingIssueCtx,
					ProviderIndex:   idx,
					ActiveCounts:    routingCounts,
					MachineAccounts: h.workerAccounts(ctx, w.ID),
					MachineAgents:   w.Agents,
				})
				if rd.WaitForReset {
					if item.WaitReason == "" {
						item.WaitReason = QueueWaitForReset
						item.WaitDetail = rd.Reason
						item.ResetsAt = rd.ResetsAt
					}
					if rd.BlockedEntry != nil {
						agent = textutil.FirstNonBlank(agent, rd.BlockedEntry.Agent)
						model = textutil.FirstNonBlank(model, rd.BlockedEntry.Model)
						effort = textutil.FirstNonBlank(effort, rd.BlockedEntry.Effort)
					}
				} else if rd.Selected.Agent != "" || rd.Selected.AccountID != "" {
					agent = rd.Selected.Agent
					if model == "" {
						model = rd.Selected.Model
					}
					if effort == "" {
						effort = rd.Selected.Effort
					}
				}
				if agent == "" {
					agent = defaultAgent
				}
				if model == "" {
					model = defaultModel
				}
			}
			if agent == "" {
				agent = pickAllowedAgent(w, idx)
			}
		} else if item.WaitReason == "" {
			item.WaitReason = QueueWaitNoEligibleMachine
			item.WaitDetail = rejectionSummary(pout.Rejected)
		}

		// 4. Pause status if not already held or waiting for reset.
		if item.WaitReason == "" {
			if fleetPaused {
				item.WaitReason = QueueWaitFleetPaused
			} else if !isProjectAutopilotPlaying(proj, globalAutopilot, false, h.projectDirectivePaused(ctx, proj.ID)) {
				item.WaitReason = QueueWaitAutopilotPaused
			}
		}

		item.PredictedAgent = agent
		item.PredictedModel = model
		item.PredictedEffort = effort
		out = append(out, item)
	}

	return out, nil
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
