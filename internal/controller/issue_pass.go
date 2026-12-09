package controller

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// issuePass is one pass over the ready issues, read once: the projects whose issues it
// places, the issues in dispatch order, the fleet snapshot and the defaults and fleet
// policies placement uses. The scheduler places and starts what it can
// (scheduleDispatchableIssues); the queue preview asks the same questions as a dry run
// (buildQueue).
type issuePass struct {
	h *Hub
	// preview is the queue's dry run: the gate keeps no counters and a provider wait still
	// predicts a machine.
	preview bool
	// projects are the projects whose issues the pass places, by id.
	projects map[string]store.Project
	// issues are the pass's issues, in dispatch order.
	issues []store.Issue
	// projIssues are all issues of each project with work in the pass.
	projIssues map[string][]store.Issue
	fleet      placementFleet

	defaultAgent  string
	defaultModel  string
	permMode      protocol.PermissionMode
	fleetUnit     string
	fleetRouting  *store.RoutingPolicy
	fleetRecovery *store.RecoveryPolicy
	// routingCounts are the active sessions per account and agent, counted up as the
	// pass starts runs.
	routingCounts map[string]int
	providers     providerPass
	// epicWorkers is the machine each epic's work went to in this pass (epic affinity).
	epicWorkers map[string]string

	// The scheduler's alone.
	caps     *projectCaps
	leaseTTL time.Duration
}

// resolvedBinding is one of an issue's repo bindings with its repo.
type resolvedBinding struct {
	binding store.IssueRepoBinding
	repo    store.Repo
}

// applySettings reads the pass's defaults and fleet policies from the hub settings.
func (p *issuePass) applySettings(saved map[string]string) {
	p.defaultAgent = strings.TrimSpace(saved["default_agent"])
	p.defaultModel = strings.TrimSpace(saved["default_model"])
	p.permMode = protocol.PermissionMode(strings.TrimSpace(saved["default_permission_mode"]))
	if p.permMode == "" {
		p.permMode = protocol.PermissionFullAccess
	}
	p.fleetUnit = parseDispatchUnit(saved[dispatchUnitSetting])
	p.fleetRouting = parseRoutingPolicy(saved[routingPolicySetting])
	p.fleetRecovery = parseRecoveryPolicy(saved[recoveryPolicySetting])
}

// dispatchUnit is the dispatch unit of a project's issues: its own, else the fleet's.
func (p *issuePass) dispatchUnit(projectID string) string {
	if proj, ok := p.projects[projectID]; ok {
		return effectiveDispatchUnitForProject(p.fleetUnit, proj)
	}
	return p.fleetUnit
}

// order sorts issues into dispatch order, each project's by its dispatch unit.
func (p *issuePass) order(issues []store.Issue) []store.Issue {
	return orderDispatchableIssues(issues, p.projIssues, p.dispatchUnit)
}

// routeChoice is the agent, account, model and effort a routing step settles on.
type routeChoice struct {
	agent, account, model, effort string
}

// adopt takes a routing decision's selection when it names an agent or an account: those
// outright, the model and effort only where none is set yet. It reports whether it did.
func (c *routeChoice) adopt(rd fleetapi.RoutingDecision) bool {
	if rd.Selected.Agent == "" && rd.Selected.AccountID == "" {
		return false
	}
	c.agent = rd.Selected.Agent
	c.account = rd.Selected.AccountID
	if c.model == "" {
		c.model = rd.Selected.Model
	}
	if c.effort == "" {
		c.effort = rd.Selected.Effort
	}
	return true
}

// routingRuleMatch reports whether a rule of policy routes stage for the issue, and
// whether that rule is best_on_machine (decided once a machine is chosen).
func routingRuleMatch(policy *store.RoutingPolicy, stage string, issue routing.IssueContext) (matched, bestOnMachine bool) {
	rule, _, matched := routing.MatchingRule(policy, stage, issue)
	return matched, matched && rule.Strategy == store.RoutingStrategyBestOnMachine
}

// issueRoute is where routing sends an issue's run, before and after a machine is chosen.
type issueRoute struct {
	routeChoice
	stage string
	// pinnedAgent: the issue's hints name the agent.
	pinnedAgent bool
	// bestOnMachine: the matching rule picks from the chosen machine's agents.
	bestOnMachine bool
	policy        *store.RoutingPolicy
	issueCtx      routing.IssueContext
	// excluded are the entries the recovery policy rules out after earlier attempts.
	excluded []store.RoutingEntry
	// decision is the routing policy's last evaluation, for the placement log.
	decision *fleetapi.RoutingDecision
	// wait is the evaluation that said wait for a reset, if one did.
	wait *fleetapi.RoutingDecision
}

// waitOn records that rd says wait for a reset; the entry it would have used stands in
// for whatever is not chosen yet (the preview's prediction).
func (r *issueRoute) waitOn(rd fleetapi.RoutingDecision) {
	r.wait = &rd
	if rd.BlockedEntry != nil {
		r.agent = textutil.FirstNonBlank(r.agent, rd.BlockedEntry.Agent)
		r.model = textutil.FirstNonBlank(r.model, rd.BlockedEntry.Model)
		r.effort = textutil.FirstNonBlank(r.effort, rd.BlockedEntry.Effort)
	}
}

// route is the routing of tk before a machine is chosen: its hints, else the routing
// policy's choice (a best_on_machine rule waits for the machine), else the defaults.
func (p *issuePass) route(ctx context.Context, tk store.Issue) issueRoute {
	r := issueRoute{
		stage:       routing.IssueStage(tk),
		pinnedAgent: strings.TrimSpace(tk.Hints.Agent) != "",
		routeChoice: routeChoice{
			agent:  strings.TrimSpace(tk.Hints.Agent),
			model:  strings.TrimSpace(tk.Hints.Model),
			effort: strings.TrimSpace(tk.Hints.Effort),
		},
	}
	pinnedModel := strings.TrimSpace(tk.Hints.Model) != ""
	if !r.pinnedAgent && !pinnedModel {
		proj := p.projects[tk.ProjectID]
		r.policy = mergeRoutingPolicies(p.fleetRouting, proj.RoutingPolicy)
		if r.policy != nil {
			recPolicy := mergeRecoveryPolicies(p.fleetRecovery, proj.RecoveryPolicy)
			r.excluded = p.h.switchExcludedEntries(ctx, tk.ID, recPolicy)
			r.issueCtx = p.h.routingIssueContext(ctx, tk, p.projIssues[tk.ProjectID])
			matched, bestOnMachine := routingRuleMatch(r.policy, r.stage, r.issueCtx)
			if bestOnMachine {
				r.bestOnMachine = true
			} else if matched {
				rd := routing.Evaluate(r.policy, routing.Input{
					Stage:         r.stage,
					Issue:         r.issueCtx,
					ProviderIndex: p.providers.idx,
					ActiveCounts:  p.routingCounts,
					Excluded:      r.excluded,
				})
				r.decision = &rd
				if rd.WaitForReset {
					r.waitOn(rd)
				} else {
					r.adopt(rd)
				}
			}
		}
	}
	if !r.bestOnMachine {
		p.fillDefaults(&r)
	}
	return r
}

// fillDefaults sets the default agent and model where routing named none.
func (p *issuePass) fillDefaults(r *issueRoute) {
	if r.agent == "" {
		r.agent = p.defaultAgent
	}
	if r.model == "" {
		r.model = p.defaultModel
	}
}

// issuePlacement is the machine placement chose for an issue's run, and what it asked.
type issuePlacement struct {
	worker  store.Worker
	outcome fleetapi.PlacementOutcome
	ok      bool
	// provider is the provider policy's decision (its substitution is the run's).
	provider routing.ProviderDecision
	// providerWait is set when the provider policy says wait; the scheduler places
	// nothing then, the preview still predicts a machine.
	providerWait *routing.ProviderDecision
	gate         *gateRun
	affinity     epicAffinityPlan
	workKey      string
	peak         uint64
}

// place chooses a machine for tk's run along r: the issue's Run on, the provider policy
// (which may substitute r's agent and account), locality of the bound repos, epic
// affinity and the placement gate, scored by SelectWorkerScored.
func (p *issuePass) place(ctx context.Context, tk store.Issue, r *issueRoute, resolved []resolvedBinding) issuePlacement {
	h := p.h
	firstBinding := resolved[0].binding
	sel := h.issueWorkerSelector(ctx, tk)
	var pl issuePlacement
	// Locality preference: prefer machines with checkouts of all bound repos; machines
	// without a checkout are still eligible only if the missing repo has remote_url set.
	// The scorer weighs it against the headroom: a machine that can't fit the work's
	// expected peak is a last resort, checkout or not (SYR-WCH0N, SYR-YCQQ1).
	pl.workKey = h.workKeyFor(ctx, store.Attempt{IssueID: tk.ID}, store.Task{ProjectID: tk.ProjectID, RepoID: firstBinding.RepoID})
	pl.peak = h.expectedPeak(ctx, pl.workKey, "")
	// An issue run is the scheduler's own work: automatic (holds and admission apply).
	// The preview asks the same gate as a dry run (no policy block counters).
	gctx := ctx
	if p.preview {
		gctx = withDryRun(ctx)
	}
	pl.gate = h.newGateRun(gctx, &p.fleet, placementAsk{
		automatic: true, work: protocol.WorkIssue, subject: "issues",
		hold: holdCheck{text: strings.TrimSpace(tk.Title + "\n" + tk.Body)}, reserveMB: int(cmp.Or(pl.peak, capacity.UnknownTaskPeakMB)),
	})

	// The issue's Run on limits where its work goes (SYR-0M4QQ).
	eligible, scopeRejected := filterScope(p.fleet.workers, h.issueScope(ctx, tk.ID))

	idx := p.providers.idx
	if r.bestOnMachine {
		eligible = filterProviderWorkers(eligible, "", idx)
	} else if r.wait == nil {
		pl.provider = p.providers.decide(r.agent, r.account, r.pinnedAgent, eligible)
		if pl.provider.Wait {
			pl.providerWait = &pl.provider
			if !p.preview {
				return pl
			}
		} else {
			r.agent = pl.provider.Agent
			if pl.provider.AccountID != "" {
				r.account = pl.provider.AccountID
			}
			eligible = filterProviderWorkers(eligible, r.agent, idx)
		}
	}
	scope := h.placementScopeOf(ctx, tk.ProjectID, firstBinding.RepoID, "", cmp.Or(firstBinding.TargetBranch, firstBinding.BaseBranch), pl.workKey)
	var affFn func(store.Worker) float64
	pl.affinity, affFn = h.epicAffinityForIssueWithIssues(ctx, tk.ProjectID, tk.ID, p.projIssues[tk.ProjectID], p.epicWorkers)
	// The approval mode is the task's, checked again when it dispatches.
	popts := h.withAccounts(ctx, h.placementOpts(ctx, scope, pl.peak, tk.ID, p.locality(ctx, resolved)), r.agent, r.account, "", true)
	popts.EpicAffinity = affFn
	popts.Gate = pl.gate.admit
	pl.worker, pl.outcome, pl.ok = routing.SelectWorkerScored(eligible, p.fleet.occupied, sel, r.agent, p.permMode, popts)
	pl.outcome.Rejected = append(scopeRejected, pl.outcome.Rejected...)
	return pl
}

// placedEpicWork records that the work of pl's epic went to workerID in this pass, so
// its next sibling prefers that machine (epic affinity).
func (p *issuePass) placedEpicWork(pl issuePlacement, workerID string) {
	if pl.affinity.epicID != "" {
		p.epicWorkers[pl.affinity.epicID] = workerID
	}
}

// locality scores a machine by the bound repos it has checkouts of; a machine missing a
// repo that cannot be cloned there is not eligible.
func (p *issuePass) locality(ctx context.Context, resolved []resolvedBinding) routing.LocalityScoreFn {
	return func(w store.Worker) (int, bool, bool) {
		matched := 0
		for _, rb := range resolved {
			if _, ok := p.h.repoCheckoutPath(ctx, w.ID, rb.repo); ok {
				matched++
			} else if !repoCloneable(rb.repo) {
				return 0, false, false
			}
		}
		return matched, matched == len(resolved), true
	}
}

// resolveOnMachine settles r's agent on the chosen machine w: a best_on_machine rule is
// evaluated against w's accounts and agents (r.wait is set when it says wait) and the
// defaults fill what it leaves, then an agent w allows stands in when none is named.
func (p *issuePass) resolveOnMachine(ctx context.Context, w store.Worker, r *issueRoute) {
	idx := p.providers.idx
	if r.bestOnMachine {
		rd := routing.Evaluate(r.policy, routing.Input{
			Stage:           r.stage,
			Issue:           r.issueCtx,
			ProviderIndex:   idx,
			ActiveCounts:    p.routingCounts,
			MachineAccounts: p.h.subscriptions.WorkerAccounts(ctx, w.ID),
			MachineAgents:   w.Agents,
			Excluded:        r.excluded,
		})
		r.decision = &rd
		if rd.WaitForReset {
			r.waitOn(rd)
		} else {
			r.adopt(rd)
		}
		p.fillDefaults(r)
	}
	if r.agent == "" {
		r.agent = pickAllowedAgent(w, idx)
	}
}
