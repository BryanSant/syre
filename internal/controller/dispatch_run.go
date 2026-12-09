package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// dispatchRun is one dispatch (FleetService.dispatchTask) from its request to its start.
// Each phase is a method that fills in or narrows the request and records what the
// later phases read.
type dispatchRun struct {
	s   *FleetService
	h   *Hub
	req fleetapi.DispatchRequest
	// issueTitle is the title the task names its issue by.
	issueTitle string

	// normalize: the request's session kind, mode and launch options with defaults.
	sessionKind     string
	explicitAgent   bool
	explicitAccount bool
	explicitModel   bool
	origin          string
	mode            string
	permMode        store.PermissionMode
	orphanPolicy    string
	useCheckout     bool
	timeoutSecs     int

	// begin: the task's ids and cause.
	taskID    string
	taskSID   string
	causedBy  store.Cause
	automatic bool

	// openFleet: the machines placement offers the work.
	fleet    placementFleet
	workers  []store.Worker
	pinnedID string
	// earlier are the machines ruled out before scoring, for the placement log.
	earlier []fleetapi.Rejection
	// issueID is the issue the work is for (openFleet).
	issueID string

	// route and chooseProvider: where routing and the provider policy send the work.
	requestedAgent   string
	requestedAccount string
	routingDec       *fleetapi.RoutingDecision
	routingWait      bool
	routingPolicy    *store.RoutingPolicy
	routingStage     string
	routingIssueCtx  routing.IssueContext
	switchExcluded   []store.RoutingEntry
	bestOnMachine    bool
	provider         routing.ProviderDecision

	// placementOpts: what placement asks of a machine.
	kind         string
	workKey      string
	inherited    bool
	container    *protocol.ContainerSpec
	peak         uint64
	popts        routing.PlacementOpts
	dispatchUnit string
	affinity     epicAffinityPlan
	parentChatID string
	approval     protocol.ApprovalMode
	gate         *gateRun

	// selectMachine and settle: the machine chosen, if any, and what the result says.
	selected   store.Worker
	outcome    fleetapi.PlacementOutcome
	ok         bool
	warnings   []string
	affExplain *fleetapi.EpicAffinityExplain

	// buildTask and persist.
	useAgentChat bool
	pinned       bool
}

// resolveRefs resolves the request's refs to ids and fills its project and repo from its
// issue and repo; a repo or project it names that does not exist fails the dispatch.
func (d *dispatchRun) resolveRefs(ctx context.Context) error {
	s, req := d.s, &d.req
	ids.ResolveAll(ctx, s.store, map[ids.Kind][]*string{
		ids.Machine: {&req.WorkerSelector.WorkerID},
		ids.Project: {&req.ProjectID},
		ids.Repo:    {&req.RepoID},
		ids.Issue:   {&req.IssueID},
	})
	d.issueTitle = textutil.Clip(req.IssueTitle, 160)
	if issueID := strings.TrimSpace(req.IssueID); issueID != "" {
		if tk, err := s.store.GetIssue(ctx, issueID); err == nil {
			if d.issueTitle == "" {
				d.issueTitle = textutil.Clip(tk.Title, 160)
			}
			if req.ProjectID == "" {
				req.ProjectID = tk.ProjectID
			}
			if req.RepoID == "" {
				if bindings, bErr := s.store.ListIssueRepoBindings(ctx, tk.ID); bErr == nil && len(bindings) > 0 {
					req.RepoID = bindings[0].RepoID
				}
			}
		}
	}
	if repoID := strings.TrimSpace(req.RepoID); repoID != "" {
		repo, err := s.store.GetRepo(ctx, repoID)
		if err != nil {
			return fmt.Errorf("repo %s not found: %w", repoID, err)
		}
		if req.ProjectID == "" {
			if pid, ok := repo.UnambiguousProjectID(); ok {
				req.ProjectID = pid
			}
		}
	}
	if projID := strings.TrimSpace(req.ProjectID); projID != "" {
		if _, err := s.store.GetProject(ctx, projID); err != nil {
			return fmt.Errorf("project %s not found: %w", projID, err)
		}
	}
	if strings.TrimSpace(req.ProjectID) == "" {
		req.ProjectID = store.DefaultProjectID
	}
	return nil
}

// normalize settles the session kind ("chat" | "terminal"), applies the Machine/Agent/
// Model cascade where asked, and defaults the origin, mode, repo path, permission and
// orphan policy, checkout and timeout; a request missing what its kind needs fails.
func (d *dispatchRun) normalize(ctx context.Context) error {
	req := &d.req
	d.sessionKind = strings.ToLower(strings.TrimSpace(req.SessionKind))
	if d.sessionKind == "" {
		if req.Agent == "shell" {
			d.sessionKind = "terminal"
		} else {
			d.sessionKind = "chat"
		}
	}
	d.explicitAgent = strings.TrimSpace(req.Agent) != ""
	d.explicitAccount = strings.TrimSpace(req.AccountID) != ""
	d.explicitModel = strings.TrimSpace(req.Model) != ""
	if d.sessionKind == "terminal" && !d.explicitAgent {
		req.Agent = "shell"
	}
	if d.sessionKind == "chat" && (!d.explicitAgent || (req.Origin == protocol.TaskOriginDirect && strings.TrimSpace(req.Model) == "")) {
		resolved, rErr := d.s.ResolveSessionDefaults(ctx, req.WorkerSelector.WorkerID, req.Agent, req.Model)
		if rErr == nil {
			if req.WorkerSelector.WorkerID == "" && req.Origin == protocol.TaskOriginDirect && resolved.MachineID != "" {
				req.WorkerSelector.WorkerID = resolved.MachineID
			}
			if strings.TrimSpace(req.Agent) == "" {
				req.Agent = resolved.Agent
			}
			if strings.TrimSpace(req.Model) == "" && req.Origin == protocol.TaskOriginDirect {
				req.Model = resolved.Model
			}
		}
	}
	if strings.TrimSpace(req.Agent) == "" {
		return fmt.Errorf("agent is required")
	}

	d.origin = req.Origin
	if d.origin == "" {
		d.origin = protocol.TaskOriginOrchestrator
	}
	d.mode = req.Mode
	if d.mode == "" {
		if req.Agent == "shell" || d.sessionKind == "terminal" || d.origin == protocol.TaskOriginDirect || d.origin == protocol.TaskOriginScratch {
			d.mode = protocol.TaskModeInteractive
		} else {
			d.mode = protocol.TaskModeOneshot
		}
	}
	if err := checkDispatchMode(d.mode); err != nil {
		return err
	}
	if strings.TrimSpace(req.RepoPath) == "" {
		if d.origin == protocol.TaskOriginDirect || d.origin == protocol.TaskOriginScratch || req.Agent == "shell" || d.sessionKind == "terminal" {
			req.RepoPath = "~"
		} else {
			return fmt.Errorf("repo_path is required")
		}
	}
	if strings.TrimSpace(req.Prompt) == "" && req.Agent != "shell" && d.mode != protocol.TaskModeInteractive {
		return fmt.Errorf("prompt is required")
	}

	d.permMode = store.PermissionMode(req.PermissionMode)
	if d.permMode == "" {
		d.permMode = store.PermissionFullAccess
	}
	d.orphanPolicy = req.OrphanPolicy
	if d.orphanPolicy == "" {
		d.orphanPolicy = protocol.OrphanPolicyFail
	}
	d.useCheckout = true
	if req.UseCheckout != nil {
		d.useCheckout = *req.UseCheckout
	}
	d.timeoutSecs = 3600
	if req.TimeoutSeconds != nil {
		d.timeoutSecs = *req.TimeoutSeconds
	}
	return nil
}

// begin takes the task's ids and its cause; automatic work is refused while the fleet is
// paused.
func (d *dispatchRun) begin(ctx context.Context) error {
	d.taskID = ids.UUID()
	var err error
	if d.taskSID, err = d.s.store.NewSID(ctx, ids.Task); err != nil {
		return err
	}
	d.causedBy = cause.From(ctx)
	d.automatic = cause.IsAutomatic(d.causedBy)
	// Pause everything stops automatic dispatching; the user may still start work by hand.
	if d.automatic && d.h.fleetPaused(ctx) {
		return errFleetPaused
	}
	return nil
}

// openFleet snapshots the machines that take new work now, with any explicit
// concurrency caps and their active sessions (placement_gate.go), narrowed to the scopes
// the dispatch runs in.
func (d *dispatchRun) openFleet(ctx context.Context) error {
	h, req := d.h, &d.req
	var err error
	if d.fleet, err = h.placementFleet(ctx); err != nil {
		return err
	}
	d.workers = d.fleet.workers
	d.pinnedID = req.WorkerSelector.WorkerID
	d.earlier = append([]fleetapi.Rejection(nil), d.fleet.dropped...)
	// The issue the work is for: the request's, else one its title or prompt names. Scope,
	// routing, the placement gate and the task all go by it.
	d.issueID = cmp.Or(strings.TrimSpace(req.IssueID), detectIssue(req.Title, req.Prompt))

	// An Orchestrator chat sends work only to its machines (SYR-FJA2T), and an issue's work
	// only where its Run on allows (SYR-0M4QQ); from a chat about an issue, both hold. A
	// machine named outside them is refused, and unpinned work is placed inside them.
	var dropped []fleetapi.Rejection
	d.workers, dropped, err = applyScopes(d.fleet.all, d.workers, req.WorkerSelector,
		h.chatScope(ctx), h.issueScope(ctx, d.issueID))
	if err != nil {
		return err
	}
	d.earlier = append(d.earlier, dropped...)
	return nil
}

// adopt takes a routing decision's selection into the request (routeChoice.adopt) and
// reports whether there was one.
func (d *dispatchRun) adopt(rd fleetapi.RoutingDecision) bool {
	req := &d.req
	c := routeChoice{agent: req.Agent, account: req.AccountID, model: req.Model, effort: req.Effort}
	if !c.adopt(rd) {
		return false
	}
	req.Agent, req.AccountID, req.Model, req.Effort = c.agent, c.account, c.model, c.effort
	return true
}

// route applies the routing policy to an agent session that names no agent, account or
// model: a best_on_machine rule clears the agent and account until a machine is chosen,
// any other matching rule picks them now (or says wait for a reset).
func (d *dispatchRun) route(ctx context.Context) {
	h, req := d.h, &d.req
	req.AccountID = strings.TrimSpace(req.AccountID)
	d.requestedAgent, d.requestedAccount = req.Agent, req.AccountID
	if req.Agent == "shell" || d.sessionKind == "terminal" || d.explicitAgent || d.explicitAccount || d.explicitModel {
		return
	}
	var tkPtr *store.Issue
	if d.issueID != "" {
		if tk, err := d.s.store.GetIssue(ctx, d.issueID); err == nil {
			tkPtr = &tk
			if req.ProjectID == "" {
				req.ProjectID = tk.ProjectID
			}
			d.routingIssueCtx = h.routingIssueContext(ctx, tk, nil)
			recPolicy := h.effectiveRecoveryPolicy(ctx, tk.ProjectID)
			d.switchExcluded = h.switchExcludedEntries(ctx, tk.ID, recPolicy)
		}
	}
	d.routingStage = routing.DispatchStage(*req, tkPtr)
	if d.routingStage == "" {
		return
	}
	policy := h.effectiveRoutingPolicy(ctx, req.ProjectID)
	if policy == nil {
		return
	}
	d.routingPolicy = policy
	matched, bestOnMachine := routingRuleMatch(policy, d.routingStage, d.routingIssueCtx)
	if bestOnMachine {
		d.bestOnMachine = true
		req.Agent = ""
		req.AccountID = ""
	} else if matched {
		d.evaluateRouting(ctx)
	}
}

// evaluateRouting evaluates the routing policy before a machine is chosen, against the
// pinned machine's accounts and agents when the work names one.
func (d *dispatchRun) evaluateRouting(ctx context.Context) {
	h := d.h
	idx, _ := h.loadProviderIndex(ctx)
	in := routing.Input{
		Stage:         d.routingStage,
		Issue:         d.routingIssueCtx,
		ProviderIndex: idx,
		ActiveCounts:  h.activeRoutingCounts(ctx),
		Excluded:      d.switchExcluded,
	}
	if d.pinnedID != "" {
		in.MachineAccounts = h.subscriptions.WorkerAccounts(ctx, d.pinnedID)
		for _, w := range d.workers {
			if w.ID == d.pinnedID {
				in.MachineAgents = w.Agents
				break
			}
		}
	}
	rd := routing.Evaluate(d.routingPolicy, in)
	if rd.Matched {
		d.routingDec = &rd
		if rd.WaitForReset {
			d.routingWait = true
		} else {
			d.adopt(rd)
		}
	}
}

// chooseProvider applies the provider policy to an agent session: it may substitute the
// agent and account, and rules out the machines that may not run them.
func (d *dispatchRun) chooseProvider(ctx context.Context) {
	h, req := d.h, &d.req
	if req.Agent == "shell" || d.sessionKind == "terminal" {
		return
	}
	if d.bestOnMachine {
		idx, _ := h.loadProviderIndex(ctx)
		beforeProvider := d.workers
		d.workers = filterProviderWorkers(d.workers, "", idx)
		d.earlier = append(d.earlier, droppedBy(beforeProvider, d.workers, "the provider policy")...)
		return
	}
	var idx routing.ProviderIndex
	d.provider, idx = h.applyProviderPlacement(ctx, req.Agent, req.AccountID, false, d.workers)
	req.Agent = d.provider.Agent
	req.AccountID = d.provider.AccountID
	beforeProvider := d.workers
	d.workers = filterProviderWorkers(d.workers, req.Agent, idx)
	d.earlier = append(d.earlier, droppedBy(beforeProvider, d.workers, "the provider policy for "+req.Agent)...)
}

// placementOpts builds what placement asks of a machine: the work key and its
// requirements, a container, the expected peak, the placement scope and rules, epic
// affinity, accounts that can enforce the approval mode, and the placement gate. Work
// pinned to a machine a hold or its policy refuses fails here.
func (d *dispatchRun) placementOpts(ctx context.Context) error {
	h, req := d.h, &d.req
	var kindOK bool
	if d.kind, kindOK = normalizeWorkKind(req.Kind); !kindOK {
		return fmt.Errorf("kind %q: use letters, digits, - or _ (build, test, ml-train, review, …)", req.Kind)
	}
	d.workKey = h.taskWorkKey(ctx, "", store.Task{ProjectID: req.ProjectID, RepoID: req.RepoID, Workdir: req.RepoPath, IssueID: d.issueID},
		d.kind, req.WorkKey)
	var reqs fleetapi.WorkRequirements
	reqs, d.inherited = h.workRequirements(ctx, d.workKey, req.Requirements, cause.DescribeActor(d.causedBy))
	reqs.Apply(&req.WorkerSelector)
	// hermetic_container: a project that names an image runs its agent sessions in a
	// container, so they go to a machine that can (terminals stay on the host).
	if req.Agent != "shell" && d.sessionKind != "terminal" {
		if d.container = h.projectContainerSpec(ctx, req.ProjectID); d.container != nil {
			req.WorkerSelector.Container = true
		}
	}
	d.peak = h.expectedPeak(ctx, d.workKey, "")
	scope := h.placementScopeOf(ctx, req.ProjectID, req.RepoID, req.RepoPath, req.Branch, d.workKey)
	d.popts = h.placementOpts(ctx, scope, d.peak, cmp.Or(req.Seed, d.taskID), nil)
	d.dispatchUnit = h.effectiveDispatchUnit(ctx, req.ProjectID)
	var affFn func(store.Worker) float64
	d.affinity, affFn = h.epicAffinityForIssue(ctx, req.ProjectID, d.issueID)
	d.popts.EpicAffinity = affFn
	d.parentChatID = d.s.dispatchParentChat(ctx, req.ParentChatID, d.causedBy)
	d.approval = d.s.requestedApproval(ctx, req.ApprovalMode, d.parentChatID, d.permMode)
	if d.sessionKind != "terminal" {
		d.popts = h.withAccounts(ctx, d.popts, req.Agent, req.AccountID, d.approval, d.automatic)
	}
	// The placement gate (placement_gate.go) asks the same as for the scheduler's work,
	// as whoever dispatched it: a person's work is held only by the machine policy and an
	// explicit concurrency cap; automatic work also by holds and admission.
	reserve := d.peak
	if reserve == 0 && req.Agent != "shell" && d.sessionKind != "terminal" {
		reserve = capacity.UnknownTaskPeakMB
	}
	d.gate = h.newGateRun(ctx, &d.fleet, placementAsk{
		automatic: d.automatic, work: taskWork(d.issueID), subject: "dispatch",
		hold: holdCheck{text: req.Prompt}, reserveMB: int(reserve),
	})
	d.popts.Gate = d.gate.admit
	// Work pinned to a machine that a hold or its policy refuses says why instead of
	// waiting: those end on the user's say, not on the machine's next report.
	if d.pinnedID != "" {
		if w, found := d.fleet.worker(d.pinnedID); found {
			v := d.gate.check(w)
			if v.hold != nil {
				return holdError(*v.hold, w.Name)
			}
			if v.policy != nil {
				return &errPolicyRefused{machine: w.Name, v: v.policy}
			}
		}
	}
	return nil
}

// selectMachine scores the machines (SelectWorkerScored), settles a best_on_machine rule
// on the one chosen, takes the scorer's account when none was asked for, and moves work
// off a logged-out account; it fails when no machine has the account logged in.
func (d *dispatchRun) selectMachine(ctx context.Context) error {
	h, req := d.h, &d.req
	counts := d.fleet.occupied
	d.selected, d.outcome, d.ok = routing.SelectWorkerScored(d.workers, counts, req.WorkerSelector, req.Agent, d.permMode, d.popts)
	if d.ok && d.bestOnMachine && d.routingPolicy != nil {
		d.routeOnMachine(ctx)
	}
	// No account asked for: the one the scorer chose there (most quota left).
	if d.ok && req.AccountID == "" {
		req.AccountID = chosenAccount(d.outcome, d.selected.ID)
	}
	if !d.ok {
		return nil
	}
	// Never start work on a logged-out account: place it elsewhere if the
	// selector allows, otherwise refuse with the re-login hint.
	loggedOut := h.checkAccountLoggedIn(ctx, d.selected.ID, req.Agent, req.AccountID)
	if loggedOut == nil {
		return nil
	}
	eligible := make([]store.Worker, 0, len(d.workers))
	for _, w := range d.workers {
		if h.checkAccountLoggedIn(ctx, w.ID, req.Agent, req.AccountID) == nil {
			eligible = append(eligible, w)
		}
	}
	if d.selected, d.outcome, d.ok = routing.SelectWorkerScored(eligible, counts, req.WorkerSelector, req.Agent, d.permMode, d.popts); !d.ok {
		return loggedOut
	}
	if d.requestedAccount == "" {
		req.AccountID = chosenAccount(d.outcome, d.selected.ID)
	}
	return nil
}

// routeOnMachine evaluates a best_on_machine rule against the chosen machine's accounts
// and agents; with no selection the request's own agent and account stand.
func (d *dispatchRun) routeOnMachine(ctx context.Context) {
	h, req := d.h, &d.req
	idx, _ := h.loadProviderIndex(ctx)
	rd := routing.Evaluate(d.routingPolicy, routing.Input{
		Stage:           d.routingStage,
		Issue:           d.routingIssueCtx,
		ProviderIndex:   idx,
		ActiveCounts:    h.activeRoutingCounts(ctx),
		MachineAccounts: h.subscriptions.WorkerAccounts(ctx, d.selected.ID),
		MachineAgents:   d.selected.Agents,
		Excluded:        d.switchExcluded,
	})
	d.routingDec = &rd
	if rd.WaitForReset {
		d.routingWait = true
	} else if !d.adopt(rd) {
		req.Agent = d.requestedAgent
		req.AccountID = d.requestedAccount
	}
}

// settle decides whether the work starts on the chosen machine or is left queued (no
// agent the machine allows, a routing wait, its project at its concurrency cap) and
// collects the result's warnings and the placement log's rejections.
func (d *dispatchRun) settle(ctx context.Context) {
	h, req := d.h, &d.req
	if d.provider.Substitution != "" {
		d.warnings = append(d.warnings, d.provider.Substitution)
	}
	if d.ok && req.Agent == "" && d.sessionKind != "terminal" {
		idx, _ := h.loadProviderIndex(ctx)
		req.Agent = pickAllowedAgent(d.selected, idx)
		if req.Agent == "" {
			d.ok = false
			d.selected = store.Worker{}
		}
	}
	if d.routingWait {
		d.ok = false
		d.selected = store.Worker{}
	}
	// Automatic work of a project at its concurrency cap waits in the queue (SYR-WZGZ6).
	var capNote string
	if d.ok && d.automatic {
		if why, full := h.projectFull(ctx, req.ProjectID); full {
			d.ok, d.selected, capNote = false, store.Worker{}, why
		}
	}
	if !d.ok {
		// Leave the preference on the queued task. A later pass substitutes.
		req.Agent = d.requestedAgent
		req.AccountID = d.requestedAccount
		d.provider = routing.ProviderDecision{}
		d.warnings = nil
	}
	if d.ok {
		if a, found := h.lookupAccount(ctx, d.selected.ID, req.Agent, req.AccountID); found {
			if u, exhausted := a.ExhaustedWindow(time.Now()); exhausted {
				d.warnings = append(d.warnings, exhaustedWarning(a, u))
			}
		}
	}

	if d.inherited {
		d.warnings = append(d.warnings, "requirements inherited from work key "+d.workKey)
	}
	if capNote != "" {
		d.warnings = append(d.warnings, capNote+": queued")
	}
	if d.routingWait && d.routingDec != nil && d.routingDec.Reason != "" {
		d.warnings = append(d.warnings, d.routingDec.Reason)
	}
	d.outcome.Rejected = append(d.earlier, d.outcome.Rejected...)
	d.affExplain = d.affinity.explain(d.selected, d.ok)
}

// dryRunResult explains where the work would go, without dispatching it.
func (d *dispatchRun) dryRunResult() fleetapi.DispatchResult {
	ex := &fleetapi.PlacementExplanation{
		WorkKey:      d.workKey,
		DispatchUnit: d.dispatchUnit,
		EpicAffinity: d.affExplain,
		Routing:      d.routingDec,
		Detail: fleetapi.PlacementDetail{
			PlacementOutcome: d.outcome,
			PeakMB:           d.peak,
			Known:            d.peak > 0,
			DispatchUnit:     d.dispatchUnit,
			EpicAffinity:     d.affExplain,
			Routing:          d.routingDec,
		},
	}
	if d.ok {
		ex.WorkerID, ex.WorkerName = d.selected.ID, d.selected.Name
	}
	return fleetapi.DispatchResult{Status: "dry_run", WorkerID: ex.WorkerID, Agent: d.req.Agent, Model: strings.TrimSpace(d.req.Model), Warnings: d.warnings, Placement: ex}
}

// newTask is the task row: assigned to the chosen machine, running at once when it
// starts as an agent chat, else queued.
func (d *dispatchRun) newTask() store.Task {
	req := &d.req
	task := store.Task{
		ID:             d.taskID,
		SID:            d.taskSID,
		ProjectID:      req.ProjectID,
		RepoID:         req.RepoID,
		Agent:          req.Agent,
		Model:          strings.TrimSpace(req.Model),
		SessionKind:    d.sessionKind,
		Workdir:        req.RepoPath,
		EffectiveDir:   req.RepoPath,
		Branch:         req.Branch,
		Mode:           d.mode,
		Origin:         d.origin,
		PermissionMode: d.permMode,
		OrphanPolicy:   d.orphanPolicy,
		Prompt:         req.Prompt,
		Status:         protocol.TaskStatusQueued,
		Cause:          &d.causedBy,
		CreatedAt:      time.Now().UTC(),
		Title:          textutil.Clip(req.Title, 80),
		IssueID:        d.issueID,
		IssueTitle:     d.issueTitle,
		WorkKey:        d.workKey,
		WorkKind:       d.kind,
	}
	task.ParentChatID = d.parentChatID
	d.useAgentChat = d.ok && d.h.runsAsChat(d.selected.ID, d.origin, d.mode, d.sessionKind, req.Agent, req.Prompt)
	if d.ok {
		task.WorkerID = d.selected.ID
		if d.useAgentChat {
			startedAt := task.CreatedAt
			task.Mode = "chat"
			task.Status = protocol.TaskStatusRunning
			task.StartedAt = &startedAt
		} else {
			task.Status = protocol.TaskStatusAssigned
		}
	}
	return task
}

// startPayload is what the machine is sent to start task: the launch options, the
// terminal shell (an unknown one fails), Git Bash, the approval mode capped on a
// sandboxed machine, the container, and the repo bindings of a PTY task placed now.
func (d *dispatchRun) startPayload(ctx context.Context, task store.Task) (protocol.TaskStartPayload, error) {
	req := &d.req
	shell := strings.TrimSpace(req.Shell)
	if shell != "" && !protocol.ValidTerminalShellID(shell) {
		return protocol.TaskStartPayload{}, fmt.Errorf("unknown terminal shell %q", shell)
	}
	if shell == "" && d.ok && (req.Agent == "shell" || d.sessionKind == "terminal") {
		shell = d.selected.DefaultShell
	}
	useGitBash := false
	if d.ok && req.Agent != "shell" && d.sessionKind != "terminal" {
		useGitBash = d.selected.AgentsUseGitBash
	}

	// The approval mode placement used, capped to auto on a sandboxed machine.
	resolvedApproval := d.approval
	if d.ok && d.selected.PermissionMode == store.PermissionSandboxed && protocol.IsFullAccessApproval(resolvedApproval) {
		resolvedApproval = protocol.ApprovalModeAuto
	}

	payload := protocol.TaskStartPayload{
		TaskID:         d.taskID,
		SID:            d.taskSID,
		Agent:          req.Agent,
		Model:          task.Model,
		SessionKind:    d.sessionKind,
		Workdir:        req.RepoPath,
		Branch:         req.Branch,
		UseCheckout:    d.useCheckout,
		CreateWorkdir:  req.CreateWorkdir,
		Prompt:         req.Prompt,
		Mode:           d.mode,
		PermissionMode: string(d.permMode),
		TimeoutSeconds: d.timeoutSecs,
		AccountID:      req.AccountID,
		ApprovalMode:   resolvedApproval,
		Effort:         strings.TrimSpace(req.Effort),
		Shell:          shell,
		UseGitBash:     useGitBash,
		Container:      d.container,
	}
	if d.ok && !d.useAgentChat {
		// The scheduler recomputes this for the machine it places a queued task on.
		payload.Bindings = d.h.taskRepoBindings(ctx, task, d.selected.ID)
	}
	return payload, nil
}

// persist writes the task with its selector and start payload, records its transition
// and placement, and runs onCreated.
func (d *dispatchRun) persist(ctx context.Context, task store.Task, payload protocol.TaskStartPayload, onCreated func(context.Context, store.Task)) error {
	h := d.h
	// The selector and full start payload are stored with the task, so a queued (or later
	// requeued) task keeps its constraints and launch options across controller restarts
	// and the scheduler never sees it without them.
	d.pinned = strings.TrimSpace(d.req.WorkerSelector.WorkerID) != ""
	spec := store.TaskStartSpec{WorkerPinned: d.pinned}
	if b, mErr := json.Marshal(d.req.WorkerSelector, protocol.JSONOptions); mErr == nil {
		spec.SelectorJSON = string(b)
	}
	if b, mErr := json.Marshal(payload, protocol.JSONOptions); mErr == nil {
		spec.PayloadJSON = string(b)
	}
	if err := d.s.store.CreateTaskWithStartSpec(ctx, task, spec); err != nil {
		return err
	}
	h.recordTaskTransition(ctx, task, "", d.causedBy, "")
	h.logPlacement(ctx, taskSubject(task.ID), d.workKey, deciderOf(d.causedBy), task.WorkerID, d.outcome, placementWorkInfo{
		peak:         d.peak,
		dispatchUnit: d.dispatchUnit,
		epicAffinity: d.affExplain,
		routing:      d.routingDec,
	})
	if onCreated != nil {
		onCreated(ctx, task)
	}
	return nil
}

// rememberLastUsed persists the chat's Machine/Agent/Model as the defaults of later chat
// sessions.
func (d *dispatchRun) rememberLastUsed(ctx context.Context, task store.Task) {
	if d.sessionKind != "chat" || d.origin == protocol.TaskOriginScratch {
		return
	}
	lastUpdates := map[string]string{}
	if task.WorkerID != "" {
		lastUpdates["last_used_machine"] = task.WorkerID
	}
	if task.Agent != "" && task.Agent != "shell" {
		lastUpdates["last_used_agent"] = task.Agent
	}
	if task.Model != "" {
		lastUpdates["last_used_model"] = task.Model
	}
	if len(lastUpdates) > 0 {
		_ = d.s.store.SetSettings(ctx, lastUpdates)
	}
}

// start starts the task as an agent chat or on its machine's PTY (a send that fails
// requeues it), or leaves it queued for the scheduler, and reports the result.
func (d *dispatchRun) start(ctx context.Context, task store.Task, payload protocol.TaskStartPayload) (fleetapi.DispatchResult, error) {
	h, s := d.h, d.s
	// The substitution is the started run's (placement only substitutes when it places:
	// a queued task substitutes on the pass that starts it).
	substituted := func() {
		h.recordAttemptSubstitution(ctx, task.ID, task.IssueID, d.selected.ID, d.req.Agent, d.req.AccountID, d.provider.Substitution, 0)
	}
	d.rememberLastUsed(ctx, task)

	var spawnedChat store.ChatSession
	switch {
	case d.ok && d.useAgentChat:
		cs, err := h.startTaskChat(ctx, task, payload, d.selected.ID, d.causedBy)
		if err != nil {
			return fleetapi.DispatchResult{}, err
		}
		spawnedChat = cs
		substituted()
		d.gate.started(d.selected.ID)
	case d.ok:
		// A requeued task keeps the substituted agent, so its later start is this
		// substitution's run either way.
		substituted()
		if err := h.DispatchToWorker(d.selected.ID, payload); err != nil {
			_, _ = s.store.RequeueTask(ctx, d.taskID, "", d.pinned, cause.Scheduler)
			task.Status = protocol.TaskStatusQueued
			if !d.pinned {
				task.WorkerID = ""
			}
			h.kickScheduler()
		} else {
			d.gate.started(d.selected.ID)
		}
	default:
		// Left queued: a scheduler pass (after this placement lets go of the lock) asks
		// the gate again, records why it waits and looks again when the machine reports.
		h.kickScheduler()
	}

	h.broadcastFleetUpdate(protocol.FleetKindTask, task)
	if task.IssueTitle == "" {
		h.resolveTaskIssue(task.ID, task.IssueID)
	}
	if task.Status == protocol.TaskStatusAssigned || (d.useAgentChat && task.Status == protocol.TaskStatusRunning) {
		h.startOrchestratorIssueTask(ctx, task)
	}

	return fleetapi.DispatchResult{
		TaskID:           task.ID,
		TaskSID:          task.SID,
		ChatID:           spawnedChat.ID,
		ChatSID:          spawnedChat.SID,
		WorkerID:         task.WorkerID,
		ProjectID:        task.ProjectID,
		RepoID:           task.RepoID,
		IssueID:          task.IssueID,
		SessionKind:      task.SessionKind,
		Agent:            task.Agent,
		Model:            task.Model,
		Status:           task.Status,
		WorkdirEffective: task.EffectiveDir,
		Warnings:         d.warnings,
	}, nil
}
