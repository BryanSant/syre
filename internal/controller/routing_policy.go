package controller

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

const (
	// routingPolicySetting stores the JSON-encoded fleet default RoutingPolicy in settings (SYR-7PHCM).
	routingPolicySetting = "routing_policy"
)

func parseRoutingPolicy(raw string) *store.RoutingPolicy {
	return parsePolicy(raw, store.NormalizeRoutingPolicy)
}

// parsePolicy decodes a stored JSON policy and normalizes it; nil when it is unset or
// does not parse.
func parsePolicy[P any](raw string, normalize func(*P) *P) *P {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var p P
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil
	}
	return normalize(&p)
}

// overlayLists layers per-key lists: each later layer's non-empty list replaces the
// key's list from the layers before it. The lists are copied.
func overlayLists[K comparable, V any](layers ...map[K][]V) map[K][]V {
	out := map[K][]V{}
	for _, layer := range layers {
		for k, list := range layer {
			if len(list) > 0 {
				out[k] = slices.Clone(list)
			}
		}
	}
	return out
}

func (h *Hub) fleetRoutingPolicy(ctx context.Context) *store.RoutingPolicy {
	if h == nil || h.store == nil {
		return nil
	}
	raw, _, err := h.store.GetSetting(ctx, routingPolicySetting)
	if err != nil {
		return nil
	}
	return parseRoutingPolicy(raw)
}

// mergeRoutingPolicies overlays project-level stage rules onto the fleet default.
// Any stage with rules on project overrides that stage from fleet; stages not
// specified on project inherit from fleet.
func mergeRoutingPolicies(fleet, project *store.RoutingPolicy) *store.RoutingPolicy {
	fleet = store.NormalizeRoutingPolicy(fleet)
	project = store.NormalizeRoutingPolicy(project)
	if fleet == nil && project == nil {
		return nil
	}
	var layers []map[string][]store.RoutingRule
	for _, p := range []*store.RoutingPolicy{fleet, project} {
		if p != nil {
			layers = append(layers, p.Stages)
		}
	}
	stages := overlayLists(layers...)
	if len(stages) == 0 {
		return nil
	}
	return &store.RoutingPolicy{Stages: stages}
}

func (h *Hub) effectiveRoutingPolicy(ctx context.Context, projectID string) *store.RoutingPolicy {
	fleet := h.fleetRoutingPolicy(ctx)
	if h == nil || h.store == nil || strings.TrimSpace(projectID) == "" {
		return fleet
	}
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return fleet
	}
	return mergeRoutingPolicies(fleet, proj.RoutingPolicy)
}

// --- Hub runtime helpers -------------------------------------------------------

func (h *Hub) activeRoutingCounts(ctx context.Context) map[string]int {
	counts := map[string]int{}
	if h == nil || h.store == nil {
		return counts
	}
	// A task run in a chat is counted once, through its chat. ParentChatID is not that:
	// it names the chat that spawned the task (a PTY task an orchestrator started has
	// one and no chat of its own).
	countedTasks := map[string]bool{}
	if sessions, err := h.store.ListChatSessions(ctx, 500); err == nil {
		for _, cs := range sessions {
			if cs.Backend != store.ChatBackendAgent {
				continue
			}
			if cs.Status.Busy() {
				if cs.TaskID != "" {
					countedTasks[cs.TaskID] = true
				}
				if id := strings.TrimSpace(cs.AccountID); id != "" {
					counts[id]++
				}
				if ag := strings.ToLower(strings.TrimSpace(cs.Agent)); ag != "" {
					counts[ag]++
				}
			}
		}
	}
	for _, status := range []protocol.TaskStatus{protocol.TaskStatusAssigned, protocol.TaskStatusRunning} {
		if tasks, err := h.store.ListTasks(ctx, status, "", 500); err == nil {
			for _, t := range tasks {
				if countedTasks[t.ID] {
					continue
				}
				if ag := strings.ToLower(strings.TrimSpace(t.Agent)); ag != "" && ag != "shell" {
					counts[ag]++
				}
			}
		}
	}
	return counts
}

func (h *Hub) routingIssueContext(ctx context.Context, tk store.Issue, projectIssues []store.Issue) routing.IssueContext {
	rc := routing.IssueContext{
		IssueID:  tk.ID,
		Kind:     tk.Kind,
		Labels:   tk.Labels,
		Priority: tk.Priority,
	}
	if tk.ParentID == "" {
		return rc
	}
	byID := make(map[string]store.Issue, len(projectIssues)+1)
	for _, t := range projectIssues {
		byID[t.ID] = t
	}
	if len(projectIssues) == 0 && h != nil && h.store != nil && tk.ProjectID != "" {
		if all, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: tk.ProjectID, Limit: 2000}); err == nil {
			for _, t := range all {
				byID[t.ID] = t
			}
		}
	}
	byID[tk.ID] = tk
	if epic, _ := resolveIssueAncestors(tk, byID); epic != nil {
		rc.EpicID = epic.ID
		rc.EpicSID = epic.SID
	}
	return rc
}

// StageRoutingRequest describes a deterministic stage routing lookup (SYR-GAQXS).
// Callers may specify ProjectID, an optional Issue, TargetWorkerID, and/or
// WorkerSelector (e.g. OS/machine constraints for verify stage).
type StageRoutingRequest struct {
	Stage          string
	ProjectID      string
	Issue          *store.Issue
	TargetWorkerID string
	WorkerSelector fleetapi.WorkerSelector
}

// StageRoutingResult pairs the RoutingDecision with the resolved target WorkerID
// when machine/OS constraints or a target host were evaluated.
type StageRoutingResult struct {
	Decision fleetapi.RoutingDecision `json:"decision"`
	WorkerID string                   `json:"worker_id,omitempty"`
}

// ResolveStageRouting deterministically evaluates the effective RoutingPolicy
// for req.Stage (plan, implement, verify, review, orchestrate), honoring target
// host and OS/machine selector constraints when provided (SYR-GAQXS).
func (h *Hub) ResolveStageRouting(ctx context.Context, req StageRoutingRequest) StageRoutingResult {
	stage := strings.ToLower(strings.TrimSpace(req.Stage))
	if h == nil || !store.ValidRoutingStage(stage) {
		return StageRoutingResult{Decision: fleetapi.RoutingDecision{Matched: false, Stage: stage}}
	}
	projectID := strings.TrimSpace(req.ProjectID)
	var tkCtx routing.IssueContext
	if req.Issue != nil {
		if projectID == "" {
			projectID = req.Issue.ProjectID
		}
		tkCtx = h.routingIssueContext(ctx, *req.Issue, nil)
	}
	policy := h.effectiveRoutingPolicy(ctx, projectID)
	if policy == nil {
		return StageRoutingResult{Decision: fleetapi.RoutingDecision{Matched: false, Stage: stage}}
	}
	rule, ruleIdx, matched := routing.MatchingRule(policy, stage, tkCtx)
	if !matched {
		return StageRoutingResult{Decision: fleetapi.RoutingDecision{Matched: false, Stage: stage}}
	}
	sr := &stageRoute{h: h, req: req, policy: policy, stage: stage, tkCtx: tkCtx, rule: rule, ruleIdx: ruleIdx}
	sr.idx, _ = h.loadProviderIndex(ctx)
	sr.activeCounts = h.activeRoutingCounts(ctx)

	targetID := textutil.FirstNonBlank(strings.TrimSpace(req.TargetWorkerID), strings.TrimSpace(req.WorkerSelector.WorkerID))
	if targetID != "" {
		return sr.onTarget(ctx, targetID)
	}
	if routing.HasSelectorConstraints(req.WorkerSelector) {
		return sr.onSelector(ctx)
	}
	return StageRoutingResult{Decision: sr.evaluate(ctx, nil)}
}

// stageRoute is one ResolveStageRouting lookup once a rule matched: the policy, the
// stage and issue it evaluates for, the matched rule and the provider pass inputs.
type stageRoute struct {
	h            *Hub
	req          StageRoutingRequest
	policy       *store.RoutingPolicy
	stage        string
	tkCtx        routing.IssueContext
	rule         store.RoutingRule
	ruleIdx      int
	idx          routing.ProviderIndex
	activeCounts map[string]int
}

// refused is the matched rule's decision with no entry selected, for reason.
func (sr *stageRoute) refused(reason string) StageRoutingResult {
	return StageRoutingResult{
		Decision: fleetapi.RoutingDecision{
			Matched:      true,
			Stage:        sr.stage,
			RuleName:     sr.rule.Name,
			RuleIndex:    sr.ruleIdx,
			Strategy:     sr.rule.Strategy,
			OnExhaustion: sr.rule.OnExhaustion,
			Reason:       reason,
		},
	}
}

// evaluate evaluates the policy fleet-wide (w nil) or against machine w's accounts and
// agents.
func (sr *stageRoute) evaluate(ctx context.Context, w *store.Worker) fleetapi.RoutingDecision {
	in := routing.Input{
		Stage:         sr.stage,
		Issue:         sr.tkCtx,
		ProviderIndex: sr.idx,
		ActiveCounts:  sr.activeCounts,
	}
	if w != nil {
		in.MachineAccounts = sr.h.subscriptions.WorkerAccounts(ctx, w.ID)
		in.MachineAgents = w.Agents
	}
	return routing.Evaluate(sr.policy, in)
}

// onTarget evaluates against the named target machine, refusing when it is unknown or
// fails the selector's constraints.
func (sr *stageRoute) onTarget(ctx context.Context, targetID string) StageRoutingResult {
	w, err := sr.h.store.GetWorker(ctx, targetID)
	if err != nil {
		return sr.refused("target worker not found")
	}
	if routing.HasSelectorConstraints(sr.req.WorkerSelector) {
		if why := routing.SelectorMismatch(w, sr.req.WorkerSelector, "", ""); why != "" {
			return sr.refused("target worker does not satisfy machine/OS constraints: " + why)
		}
	}
	return StageRoutingResult{Decision: sr.evaluate(ctx, &w), WorkerID: w.ID}
}

// onSelector evaluates against the scheduling machines that meet the selector's
// constraints: on the best of them for best_on_machine, else through onMatching.
func (sr *stageRoute) onSelector(ctx context.Context) StageRoutingResult {
	h, req := sr.h, sr.req
	workers := h.schedulingWorkers(ctx)
	if req.Issue != nil {
		workers, _ = filterScope(workers, h.issueScope(ctx, req.Issue.ID))
	}
	matching := make([]store.Worker, 0, len(workers))
	for _, w := range workers {
		if routing.SelectorMismatch(w, req.WorkerSelector, "", "") == "" {
			matching = append(matching, w)
		}
	}
	if len(matching) == 0 {
		return sr.refused("no online worker satisfies machine/OS constraints")
	}
	counts := h.slotUse(ctx)
	if sr.rule.Strategy == store.RoutingStrategyBestOnMachine {
		w, _, ok := routing.SelectWorkerScored(matching, counts, req.WorkerSelector, "", "", routing.PlacementOpts{})
		if !ok {
			w = matching[0]
		}
		return StageRoutingResult{Decision: sr.evaluate(ctx, &w), WorkerID: w.ID}
	}
	return sr.onMatching(ctx, matching, counts)
}

// onMatching evaluates fleet-wide first; if the selected entry can run on a matching
// worker, it pairs it with that worker. Otherwise it falls back to evaluating against
// each matching worker's local accounts so OS/machine constraints are always respected.
func (sr *stageRoute) onMatching(ctx context.Context, matching []store.Worker, counts map[string]int) StageRoutingResult {
	h := sr.h
	rd := sr.evaluate(ctx, nil)
	if rd.WaitForReset {
		return StageRoutingResult{Decision: rd}
	}
	if rd.Selected.Agent != "" || rd.Selected.AccountID != "" {
		popts := h.withAccounts(ctx, routing.PlacementOpts{}, rd.Selected.Agent, rd.Selected.AccountID, "", true)
		if w, _, ok := routing.SelectWorkerScored(matching, counts, sr.req.WorkerSelector, rd.Selected.Agent, "", popts); ok {
			if h.checkAccountLoggedIn(ctx, w.ID, rd.Selected.Agent, rd.Selected.AccountID) == nil {
				return StageRoutingResult{Decision: rd, WorkerID: w.ID}
			}
		}
	}
	var firstWait *StageRoutingResult
	for _, w := range matching {
		local := sr.evaluate(ctx, &w)
		if local.Selected.Agent != "" || local.Selected.AccountID != "" {
			return StageRoutingResult{Decision: local, WorkerID: w.ID}
		}
		if local.WaitForReset && firstWait == nil {
			cp := StageRoutingResult{Decision: local, WorkerID: w.ID}
			firstWait = &cp
		}
	}
	if firstWait != nil {
		return *firstWait
	}
	return sr.refused("no eligible routing entry available on workers matching machine/OS constraints")
}

// ResolveVerifyRouting resolves the effective "verify" stage routing policy,
// honoring explicit OS/machine constraints on sel (and inheriting issue placement
// hints when tk is provided and sel does not override them) (SYR-GAQXS).
func (h *Hub) ResolveVerifyRouting(ctx context.Context, projectID string, tk *store.Issue, sel fleetapi.WorkerSelector) StageRoutingResult {
	if tk != nil {
		if projectID == "" {
			projectID = tk.ProjectID
		}
		hintSel := h.issueWorkerSelector(ctx, *tk)
		if sel.WorkerID == "" && sel.Name == "" {
			sel.WorkerID = hintSel.WorkerID
			sel.Name = hintSel.Name
		}
		if sel.OS == "" {
			sel.OS = hintSel.OS
		}
		if sel.Arch == "" {
			sel.Arch = hintSel.Arch
		}
		if !sel.GPU && hintSel.GPU {
			sel.GPU = true
		}
		if sel.MinRAMMB == 0 {
			sel.MinRAMMB = hintSel.MinRAMMB
		}
		if len(sel.RequiredTools) == 0 && len(hintSel.RequiredTools) > 0 {
			sel.RequiredTools = hintSel.RequiredTools
		}
	}
	return h.ResolveStageRouting(ctx, StageRoutingRequest{
		Stage:          store.RoutingStageVerify,
		ProjectID:      projectID,
		Issue:          tk,
		WorkerSelector: sel,
	})
}

// applyChatStageRouting consults the effective RoutingPolicy for orchestrator
// chats (stage="orchestrate") and plan/verify-stage chats (stage="plan"|"verify")
// when the caller did not explicitly pin agent, account, or model (SYR-GAQXS).
func (h *Hub) applyChatStageRouting(ctx context.Context, cs *store.ChatSession) {
	if h == nil || cs == nil {
		return
	}
	if strings.TrimSpace(cs.Agent) != "" || strings.TrimSpace(cs.AccountID) != "" || strings.TrimSpace(cs.Model) != "" {
		return
	}
	var tk *store.Issue
	if cs.IssueID != "" && h.store != nil {
		if loaded, err := h.store.GetIssue(ctx, cs.IssueID); err == nil {
			tk = &loaded
		}
	}
	if cs.FleetTools && h.orchestratorSubscription(ctx, cs) {
		return
	}
	stage := ""
	switch {
	case cs.FleetTools:
		stage = store.RoutingStageOrchestrate
	case protocol.CanonicalApprovalMode(cs.ApprovalMode) == protocol.ApprovalModePlan:
		stage = store.RoutingStagePlan
	case tk != nil:
		if ts := routing.IssueStage(*tk); ts == store.RoutingStagePlan || ts == store.RoutingStageVerify {
			stage = ts
		}
	}
	if stage == "" {
		return
	}
	res := h.ResolveStageRouting(ctx, StageRoutingRequest{
		Stage:          stage,
		ProjectID:      cs.ProjectID,
		Issue:          tk,
		TargetWorkerID: cs.WorkerID,
	})
	if !res.Decision.Matched || res.Decision.WaitForReset {
		return
	}
	if res.Decision.Selected.Agent == "" && res.Decision.Selected.AccountID == "" {
		return
	}
	cs.Agent = res.Decision.Selected.Agent
	cs.AccountID = res.Decision.Selected.AccountID
	if cs.Model == "" {
		cs.Model = res.Decision.Selected.Model
	}
	if cs.Effort == "" {
		cs.Effort = res.Decision.Selected.Effort
	}
}

// orchestratorSubscription puts an Orchestrator chat on the subscription a person named
// for it (Agents: the crown), with that subscription's default model and effort; false
// when none is named or the one named cannot be used now (signed out, set aside, used
// up), which leaves the chat to the routing policy and the person's order.
func (h *Hub) orchestratorSubscription(ctx context.Context, cs *store.ChatSession) bool {
	id := h.subscriptions.OrchestratorSubscription(ctx)
	if id == "" {
		return false
	}
	idx, err := h.loadProviderIndex(ctx)
	if err != nil || idx.AccountDisabled(id) {
		return false
	}
	at := slices.IndexFunc(idx.Reported, func(a protocol.AgentAccount) bool { return a.ID == id })
	if at < 0 || idx.AgentBlocked(idx.Reported[at].Agent) {
		return false
	}
	a := idx.Reported[at]
	if !strings.EqualFold(cs.Agent, a.Agent) {
		cs.AgentSessionID = ""
	}
	cs.Model, cs.Effort = "", ""
	applyAccountDefaults(cs, a)
	return true
}

// moveOrchestratorToItsSubscription puts the live Orchestrator chat on the subscription
// named for it, when that changed (a new crown, or new defaults on the crowned one).
func (h *Hub) moveOrchestratorToItsSubscription(ctx context.Context) {
	cs, ok := h.orchestratorChat(ctx)
	if !ok {
		return
	}
	before := cs
	if !h.orchestratorSubscription(ctx, &cs) {
		return
	}
	if cs.WorkerID != "" && !h.workerCanRun(ctx, cs.WorkerID, cs.Agent, cs.AccountID) {
		cs.WorkerID = ""
		h.resolveChatTarget(ctx, &cs)
	}
	if cs.Agent == before.Agent && cs.AccountID == before.AccountID && cs.Model == before.Model && cs.Effort == before.Effort && cs.WorkerID == before.WorkerID {
		return
	}
	if err := h.store.UpdateChatSession(ctx, cs); err != nil {
		h.logger.Warn("move the Orchestrator to its subscription", "chat", cs.ID, "error", err)
		return
	}
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
}
