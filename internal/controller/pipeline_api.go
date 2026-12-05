package controller

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// PipelineQueueItem is one ready/re-queued ticket in the Pipeline "Up next"
// conveyor-belt view with its deterministic placement preview and hold/steering state (SYR-0BC4D).
type PipelineQueueItem struct {
	TicketID           string            `json:"ticket_id"`
	SID                string            `json:"sid"`
	Slug               string            `json:"slug"`
	ExternalID         string            `json:"external_id,omitempty"`
	DisplayID          string            `json:"display_id"`
	Ref                string            `json:"ref"`
	ProjectID          string            `json:"project_id"`
	ProjectName        string            `json:"project_name"`
	ParentID           string            `json:"parent_id,omitempty"`
	EpicID             string            `json:"epic_id,omitempty"`
	EpicSID            string            `json:"epic_sid,omitempty"`
	EpicRef            string            `json:"epic_ref,omitempty"`
	EpicTitle          string            `json:"epic_title,omitempty"`
	Kind               string            `json:"kind"`
	Title              string            `json:"title"`
	Priority           string            `json:"priority"`
	Attempt            int               `json:"attempt,omitzero"`
	Requeued           bool              `json:"requeued,omitzero"`
	QueueRank          int               `json:"queue_rank,omitzero"`
	SteeringNote       string            `json:"steering_note,omitempty"`
	Hints              store.TicketHints `json:"hints,omitzero"`
	Held               bool              `json:"held,omitzero"`
	HoldID             string            `json:"hold_id,omitempty"`
	HoldSID            string            `json:"hold_sid,omitempty"`
	PredictedMachine   string            `json:"predicted_machine,omitempty"`
	PredictedMachineID string            `json:"predicted_machine_id,omitempty"`
	PredictedOS        string            `json:"predicted_os,omitempty"`
	PredictedAgent     string            `json:"predicted_agent,omitempty"`
	PredictedModel     string            `json:"predicted_model,omitempty"`
	PredictedEffort    string            `json:"predicted_effort,omitempty"`
	WaitReason         string            `json:"wait_reason,omitempty"`
	WaitDetail         string            `json:"wait_detail,omitempty"`
	ResetsAt           *time.Time        `json:"resets_at,omitzero"`
}

// buildPipelineQueue returns the ordered list of ready/re-queued dispatchable tickets
// (including held ready tickets so operators can inspect and resume them) along with
// a deterministic placement preview for each ticket.
func (h *Hub) buildPipelineQueue(ctx context.Context, projectID string) ([]PipelineQueueItem, error) {
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	projByID := make(map[string]store.Project, len(projects))
	for _, p := range projects {
		projByID[p.ID] = p
	}

	ready, err := h.store.ListTickets(ctx, store.TicketFilter{
		ProjectID: projectID,
		Status:    store.TicketStatusReady,
		Limit:     200,
	})
	if err != nil {
		return nil, err
	}
	if len(ready) == 0 {
		return []PipelineQueueItem{}, nil
	}

	// Preload all tickets per represented project for DAG blocker checks,
	// dispatch_unit ordering, epic ancestry, and epic affinity.
	projTickets := make(map[string][]store.Ticket)
	projTicketByID := make(map[string]map[string]store.Ticket)
	for _, tk := range ready {
		if _, loaded := projTickets[tk.ProjectID]; loaded {
			continue
		}
		all, err := h.store.ListTickets(ctx, store.TicketFilter{ProjectID: tk.ProjectID, Limit: 2000})
		if err != nil {
			continue
		}
		projTickets[tk.ProjectID] = all
		m := make(map[string]store.Ticket, len(all))
		for _, t := range all {
			m[t.ID] = t
		}
		projTicketByID[tk.ProjectID] = m
	}

	type resolvedBinding struct {
		binding store.TicketRepoBinding
		repo    store.Repo
	}
	bindingsByTicket := make(map[string][]resolvedBinding, len(ready))
	candidates := make([]store.Ticket, 0, len(ready))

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
		bindings, bErr := h.store.ListTicketRepoBindings(ctx, tk.ID)
		if bErr != nil || len(bindings) == 0 {
			continue
		}
		resolved := make([]resolvedBinding, 0, len(bindings))
		reposOK := true
		for _, b := range bindings {
			repo, rErr := h.store.GetRepo(ctx, b.RepoID)
			if rErr != nil {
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
		blocked := false
		if edges, eErr := h.store.ListTicketEdges(ctx, tk.ID); eErr == nil {
			byID := projTicketByID[tk.ProjectID]
			for _, e := range edges {
				blk, ok := byID[e.BlockedByID]
				if !ok {
					if loaded, gErr := h.store.GetTicket(ctx, e.BlockedByID); gErr == nil {
						blk = loaded
						ok = true
					}
				}
				if !ok {
					continue
				}
				if blk.Status == store.TicketStatusDone {
					continue
				}
				if optimistic && blk.Status == store.TicketStatusReview {
					continue
				}
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		bindingsByTicket[tk.ID] = resolved
		candidates = append(candidates, tk)
	}

	if len(candidates) == 0 {
		return []PipelineQueueItem{}, nil
	}

	saved, _ := h.store.GetAllSettings(ctx)
	defaultAgent := strings.TrimSpace(saved["default_agent"])
	defaultModel := strings.TrimSpace(saved["default_model"])
	permMode := store.PermissionMode(strings.TrimSpace(saved["default_permission_mode"]))
	if permMode == "" {
		permMode = store.PermissionFullAccess
	}
	fleetUnit := fleetDispatchUnitFromMap(saved)
	fleetRouting := fleetRoutingPolicyFromMap(saved)
	routingCounts := h.activeRoutingCounts(ctx)
	fleetPaused := h.fleetPaused(ctx)
	globalAutopilot := h.autopilotGlobal(ctx)
	now := time.Now().UTC()

	ordered := orderDispatchableTickets(candidates, projTickets, func(pid string) string {
		if p, ok := projByID[pid]; ok {
			return effectiveDispatchUnitForProject(fleetUnit, p)
		}
		return fleetUnit
	})

	// Snapshot active workers for placement preview.
	workers, counts, _, hasWorkers := h.schedulableWorkers(ctx)
	if hasWorkers {
		workers, _ = h.applyMachinePolicy(ctx, workers, counts, protocol.WorkTicket, "tickets")
		for _, w := range workers {
			if leased, err := h.store.ListLeasedTicketsByWorker(ctx, w.ID); err == nil && len(leased) > 0 {
				counts[w.ID] += len(leased)
			}
		}
	}

	idx, _ := h.loadProviderIndex(ctx)
	passEpicWorkers := map[string]string{}
	out := make([]PipelineQueueItem, 0, len(ordered))

	for _, tk := range ordered {
		proj := projByID[tk.ProjectID]
		item := PipelineQueueItem{
			TicketID:     tk.ID,
			SID:          tk.SID,
			Slug:         tk.Slug,
			ExternalID:   tk.ExternalID,
			DisplayID:    store.TicketDisplayID(tk),
			Ref:          store.TicketRef(tk),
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
		if byID := projTicketByID[tk.ProjectID]; byID != nil {
			if epic, _ := resolveTicketAncestors(tk, byID); epic != nil {
				item.EpicID = epic.ID
				item.EpicSID = epic.SID
				item.EpicRef = store.TicketRef(*epic)
				item.EpicTitle = epic.Title
			}
		}

		// 1. Check ticket-level hold (or active session hold on a prior task of this ticket).
		if hd, held, _ := h.holdVerdict(ctx, holdCheck{ticketID: tk.ID}); held {
			item.Held = true
			item.HoldID = hd.ID
			item.HoldSID = hd.SID
			item.WaitReason = "held"
			item.WaitDetail = hd.Summary
		} else if tasks, tErr := h.store.ListTasksByTicket(ctx, tk.ID); tErr == nil {
			for _, t := range tasks {
				if hd, held, _ := h.holdVerdict(ctx, holdCheck{taskID: t.ID, sessionOnly: true}); held {
					item.Held = true
					item.HoldID = hd.ID
					item.HoldSID = hd.SID
					item.WaitReason = "held"
					item.WaitDetail = hd.Summary
					break
				}
			}
		}

		// 2. Routing prediction (agent / model / effort / wait_for_reset).
		routingStage := ticketRoutingStage(tk)
		pinnedAgent := strings.TrimSpace(tk.Hints.Agent) != ""
		pinnedModel := strings.TrimSpace(tk.Hints.Model) != ""
		agent := strings.TrimSpace(tk.Hints.Agent)
		model := strings.TrimSpace(tk.Hints.Model)
		effort := strings.TrimSpace(tk.Hints.Effort)
		accountID := ""
		bestOnMachineRule := false
		routingWaitForReset := false
		var routingPolicy *store.RoutingPolicy
		var routingTicketCtx RoutingTicketContext

		if !pinnedAgent && !pinnedModel {
			routingPolicy = mergeRoutingPolicies(fleetRouting, proj.RoutingPolicy)
			if routingPolicy != nil {
				routingTicketCtx = h.routingTicketContext(ctx, tk, projTickets[tk.ProjectID])
				if rule, _, matched := matchingRoutingRule(routingPolicy, routingStage, routingTicketCtx); matched {
					if rule.Strategy == store.RoutingStrategyBestOnMachine {
						bestOnMachineRule = true
					} else {
						rd := evaluateRoutingPolicy(routingPolicy, RoutingInput{
							Stage:         routingStage,
							Ticket:        routingTicketCtx,
							ProviderIndex: idx,
							ActiveCounts:  routingCounts,
						})
						if rd.WaitForReset {
							routingWaitForReset = true
							if item.WaitReason == "" {
								item.WaitReason = "wait_for_reset"
								item.WaitDetail = rd.Reason
								item.ResetsAt = rd.ResetsAt
							}
							if rd.BlockedEntry != nil {
								agent = firstNonEmpty(agent, rd.BlockedEntry.Agent)
								model = firstNonEmpty(model, rd.BlockedEntry.Model)
								effort = firstNonEmpty(effort, rd.BlockedEntry.Effort)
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
		resolved := bindingsByTicket[tk.ID]
		firstBinding := resolved[0].binding
		holdText := strings.TrimSpace(tk.Title + "\n" + tk.Body)
		sel := h.ticketWorkerSelector(ctx, tk)

		eligible := make([]store.Worker, 0, len(workers))
		for _, w := range workers {
			if h.shedCooldown.active(w.ID, now) {
				continue
			}
			if _, held, _ := h.holdVerdict(ctx, holdCheck{workerID: w.ID, text: holdText}); !held {
				eligible = append(eligible, w)
			}
		}
		eligible, _ = filterScope(eligible, h.ticketScope(ctx, tk.ID))

		if bestOnMachineRule {
			eligible = filterProviderWorkers(eligible, "", idx)
		} else if !routingWaitForReset {
			dec, _ := h.applyProviderPlacement(ctx, agent, accountID, pinnedAgent, eligible)
			if dec.Wait {
				if item.WaitReason == "" {
					item.WaitReason = "wait_for_reset"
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

		peak := h.expectedPeak(ctx, h.workKeyFor(ctx, store.Attempt{TicketID: tk.ID}, store.Task{ProjectID: tk.ProjectID, RepoID: firstBinding.RepoID}), "")
		localityFn := func(w store.Worker) (int, bool, bool) {
			matched := 0
			for _, rb := range resolved {
				if _, ok := h.WorkerCheckoutPath(ctx, w.ID, rb.repo.RemoteURL); ok {
					matched++
				} else if strings.TrimSpace(rb.repo.RemoteURL) == "" {
					return 0, false, false
				}
			}
			return matched, matched == len(resolved), true
		}
		ticketKey := h.workKeyFor(ctx, store.Attempt{TicketID: tk.ID}, store.Task{ProjectID: tk.ProjectID, RepoID: firstBinding.RepoID})
		scope := h.placementScopeOf(ctx, tk.ProjectID, firstBinding.RepoID, "", cmpOr(firstBinding.TargetBranch, firstBinding.BaseBranch), ticketKey)
		affPlan, affFn := h.epicAffinityForTicketWithTickets(ctx, tk.ProjectID, tk.ID, projTickets[tk.ProjectID], passEpicWorkers)
		popts := h.withAccounts(ctx, h.placementOpts(ctx, scope, peak, tk.ID, localityFn), agent, accountID, true)
		popts.EpicAffinity = affFn

		if w, _, ok := SelectWorkerScored(eligible, counts, sel, agent, permMode, popts); ok {
			item.PredictedMachine = w.Name
			item.PredictedMachineID = w.ID
			item.PredictedOS = w.OS
			if affPlan.epicID != "" && passEpicWorkers[affPlan.epicID] == "" {
				passEpicWorkers[affPlan.epicID] = w.ID
			}
			if bestOnMachineRule {
				rd := evaluateRoutingPolicy(routingPolicy, RoutingInput{
					Stage:           routingStage,
					Ticket:          routingTicketCtx,
					ProviderIndex:   idx,
					ActiveCounts:    routingCounts,
					MachineAccounts: h.workerAccounts(ctx, w.ID),
					MachineAgents:   w.Agents,
				})
				if rd.WaitForReset {
					if item.WaitReason == "" {
						item.WaitReason = "wait_for_reset"
						item.WaitDetail = rd.Reason
						item.ResetsAt = rd.ResetsAt
					}
					if rd.BlockedEntry != nil {
						agent = firstNonEmpty(agent, rd.BlockedEntry.Agent)
						model = firstNonEmpty(model, rd.BlockedEntry.Model)
						effort = firstNonEmpty(effort, rd.BlockedEntry.Effort)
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
			item.WaitReason = "no_eligible_machine"
		}

		// 4. Pause status if not already held or waiting for reset.
		if item.WaitReason == "" {
			if fleetPaused {
				item.WaitReason = "fleet_paused"
			} else if !isProjectAutopilotPlaying(proj, globalAutopilot, false, h.projectDirectivePaused(ctx, proj.ID)) {
				item.WaitReason = "autopilot_paused"
			}
		}

		item.PredictedAgent = agent
		item.PredictedModel = model
		item.PredictedEffort = effort
		out = append(out, item)
	}

	return out, nil
}

// handlePipelineQueue serves GET /api/pipeline/queue.
func (s *Server) handlePipelineQueue(w http.ResponseWriter, r *http.Request) {
	projectID := resolveRef(r.Context(), s.store, ids.Project, strings.TrimSpace(r.URL.Query().Get("project_id")))
	items, err := s.hub.buildPipelineQueue(r.Context(), projectID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleSteerTicket serves POST /api/tickets/{id}/steer for pre-flight steering
// (hints.agent, hints.model, hints.effort, hints.machine, hints.os, steering_note, queue_rank).
func (s *Server) handleSteerTicket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tk, err := s.store.GetTicket(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	var body struct {
		Agent        *string `json:"agent"`
		Model        *string `json:"model"`
		Effort       *string `json:"effort"`
		Machine      *string `json:"machine"`
		OS           *string `json:"os"`
		SteeringNote *string `json:"steering_note"`
		QueueRank    *int    `json:"queue_rank"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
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

	updated, err := s.store.UpdateTicket(r.Context(), tk)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate("ticket", updated)
	if updated.Status == store.TicketStatusReady {
		s.hub.kickScheduler()
	}
	writeJSON(w, http.StatusOK, updated)
}

// handlePipelineReorder serves POST /api/pipeline/reorder.
// Supports:
//   - {"bump_ticket_id": "..."}: pins the ticket at queue_rank=1 and shifts existing pinned ready tickets down.
//   - {"ticket_ids": ["...", "..."]}: assigns queue_rank = 1, 2, ... in the supplied order.
//   - {"clear_ticket_id": "..."}: clears queue_rank back to 0 (default policy order).
func (s *Server) handlePipelineReorder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BumpTicketID  string   `json:"bump_ticket_id"`
		ClearTicketID string   `json:"clear_ticket_id"`
		TicketIDs     []string `json:"ticket_ids"`
		ProjectID     string   `json:"project_id"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	ctx := r.Context()

	switch {
	case strings.TrimSpace(body.BumpTicketID) != "":
		tid := resolveRef(ctx, s.store, ids.Ticket, strings.TrimSpace(body.BumpTicketID))
		target, err := s.store.GetTicket(ctx, tid)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		// Shift any currently pinned ready tickets (other than target) down by 1 so
		// target cleanly takes rank 1 while preserving relative order among prior pins.
		ready, err := s.store.ListTickets(ctx, store.TicketFilter{Status: store.TicketStatusReady, Limit: 500})
		if err != nil {
			writeWorkError(w, err)
			return
		}
		for _, other := range ready {
			if other.ID == target.ID || other.QueueRank <= 0 {
				continue
			}
			other.QueueRank++
			if updated, uErr := s.store.UpdateTicket(ctx, other); uErr == nil {
				s.hub.broadcastFleetUpdate("ticket", updated)
			}
		}
		target.QueueRank = 1
		updated, err := s.store.UpdateTicket(ctx, target)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		s.hub.broadcastFleetUpdate("ticket", updated)

	case strings.TrimSpace(body.ClearTicketID) != "":
		tid := resolveRef(ctx, s.store, ids.Ticket, strings.TrimSpace(body.ClearTicketID))
		target, err := s.store.GetTicket(ctx, tid)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		target.QueueRank = 0
		updated, err := s.store.UpdateTicket(ctx, target)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		s.hub.broadcastFleetUpdate("ticket", updated)

	case len(body.TicketIDs) > 0:
		seen := make(map[string]bool, len(body.TicketIDs))
		rank := 1
		for _, raw := range body.TicketIDs {
			ref := strings.TrimSpace(raw)
			if ref == "" {
				continue
			}
			tid := resolveRef(ctx, s.store, ids.Ticket, ref)
			if seen[tid] {
				continue
			}
			seen[tid] = true
			tk, err := s.store.GetTicket(ctx, tid)
			if err != nil {
				writeWorkError(w, err)
				return
			}
			tk.QueueRank = rank
			rank++
			updated, err := s.store.UpdateTicket(ctx, tk)
			if err != nil {
				writeWorkError(w, err)
				return
			}
			s.hub.broadcastFleetUpdate("ticket", updated)
		}

	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bump_ticket_id, clear_ticket_id, or ticket_ids is required"})
		return
	}

	projectID := resolveRef(ctx, s.store, ids.Project, strings.TrimSpace(body.ProjectID))
	items, err := s.hub.buildPipelineQueue(ctx, projectID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
}
