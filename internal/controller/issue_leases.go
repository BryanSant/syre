package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/store"
)

const (
	issueLeaseTTLSetting        = "issue_lease_ttl_seconds"
	defaultIssueLeaseTTLSeconds = 600 // 10 minutes
	minIssueLeaseTTLSeconds     = 10
	maxIssueLeaseTTLSeconds     = 86400

	verifyTimeoutSetting        = "verify_timeout_seconds"
	defaultVerifyTimeoutSeconds = 1200 // 20 minutes
	minVerifyTimeoutSeconds     = 10
	maxVerifyTimeoutSeconds     = 86400

	defaultIssueRetryLimit = 2
	verifyRepairMaxTokens  = 200
)

// verifyTimeout returns the configured verification command timeout (Hub override ->
// controller setting -> 20 minutes default).
func (h *Hub) verifyTimeout(ctx context.Context) time.Duration {
	if h.VerifyTimeout > 0 {
		return h.VerifyTimeout
	}
	if saved, err := h.store.GetAllSettings(ctx); err == nil {
		if raw := strings.TrimSpace(saved[verifyTimeoutSetting]); raw != "" {
			if sec, err := strconv.Atoi(raw); err == nil && sec >= minVerifyTimeoutSeconds && sec <= maxVerifyTimeoutSeconds {
				return time.Duration(sec) * time.Second
			}
		}
	}
	return time.Duration(defaultVerifyTimeoutSeconds) * time.Second
}

// issueAutonomy resolves effective retry_limit and escalate_on_blocker for tk
// (issue override > project default > built-in default: retry_limit=2, escalate_on_blocker=false).
func (h *Hub) issueAutonomy(ctx context.Context, tk store.Issue) (retryLimit int, escalateOnBlocker bool) {
	retryLimit = defaultIssueRetryLimit
	var proj store.Project
	if tk.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			proj = p
		}
	}
	if tk.Autonomy.RetryLimit != nil {
		retryLimit = *tk.Autonomy.RetryLimit
	} else if proj.Autonomy.RetryLimit != nil {
		retryLimit = *proj.Autonomy.RetryLimit
	}
	if tk.Autonomy.EscalateOnBlocker != nil {
		escalateOnBlocker = *tk.Autonomy.EscalateOnBlocker
	} else if proj.Autonomy.EscalateOnBlocker != nil {
		escalateOnBlocker = *proj.Autonomy.EscalateOnBlocker
	}
	return retryLimit, escalateOnBlocker
}

// issueApprovalPolicy resolves effective approval_mode for issueID
// (issue override > project default > built-in default "autonomous").
func (h *Hub) issueApprovalPolicy(ctx context.Context, issueID string) string {
	if issueID == "" {
		return store.AutonomyApprovalAutonomous
	}
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return store.AutonomyApprovalAutonomous
	}
	if m := strings.ToLower(strings.TrimSpace(tk.Autonomy.ApprovalMode)); m != "" {
		return m
	}
	if tk.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			if m := strings.ToLower(strings.TrimSpace(p.Autonomy.ApprovalMode)); m != "" {
				return m
			}
		}
	}
	return store.AutonomyApprovalAutonomous
}

// issueApprovalMode selects the autonomous approval mode for an issue chat:
// Full access on non-sandboxed workers, capped at SandboxMaxRisk (Auto) on
// sandboxed workers.
func issueApprovalMode(agent string, sandboxed bool, acct *protocol.AgentAccount) protocol.ApprovalMode {
	maxRisk := 4
	if sandboxed {
		maxRisk = protocol.SandboxMaxRisk
	}
	if acct == nil || len(acct.Approvals) == 0 {
		if sandboxed {
			return protocol.ApprovalModeAuto
		}
		return protocol.ApprovalModeFullAccess
	}
	return highestSafeApprovalMode(acct.Approvals, maxRisk)
}

func highestSafeApprovalMode(modes []protocol.AgentApprovalMode, maxRisk int) protocol.ApprovalMode {
	bestRisk := -1
	var best protocol.ApprovalMode
	for _, m := range modes {
		if m.Disabled != "" || m.Risk > maxRisk {
			continue
		}
		if m.Risk > bestRisk {
			bestRisk = m.Risk
			best = m.ID
		}
	}
	return best
}

func isVerifyFailureDigest(dig *protocol.RunDigest) bool {
	if dig == nil {
		return false
	}
	if dig.Verify != nil && dig.Verify.Exit != 0 {
		return true
	}
	return dig.Failure != nil && dig.Failure.Category == protocol.ErrKindVerify
}

// formatVerifyRepairPrompt builds a compact self-repair prompt capped at ~200 tokens:
//
//	Verification failed (attempt N/M). Fix the failures below, then end your turn.
//	<cmd>
//	<failing tests>
//	<tail>
func formatVerifyRepairPrompt(attempt, retryLimit int, dig *protocol.RunDigest) string {
	header := fmt.Sprintf("Verification failed (attempt %d/%d). Fix the failures below, then end your turn.", attempt, retryLimit)
	var cmdLine string
	if dig != nil && dig.Verify != nil && strings.TrimSpace(dig.Verify.Cmd) != "" {
		cmdLine = strings.TrimSpace(dig.Verify.Cmd)
	}
	var tests []string
	var tail []string
	if dig != nil && dig.Failure != nil {
		tests = append(tests, dig.Failure.Tests...)
		tail = append(tail, dig.Failure.Tail...)
	}

	render := func(tList, tailLines []string) string {
		var b strings.Builder
		b.WriteString(header)
		if cmdLine != "" {
			b.WriteByte('\n')
			b.WriteString(cmdLine)
		}
		if len(tList) > 0 {
			b.WriteByte('\n')
			b.WriteString("Failing tests: ")
			b.WriteString(strings.Join(tList, ", "))
		}
		if len(tailLines) > 0 {
			b.WriteByte('\n')
			b.WriteString(strings.Join(tailLines, "\n"))
		}
		return b.String()
	}

	out := render(tests, tail)
	if protocol.EstimateTokens(out) <= verifyRepairMaxTokens {
		return out
	}
	// 1. Trim tail lines from the front (oldest first, preserving most recent output).
	for len(tail) > 0 && protocol.EstimateTokens(out) > verifyRepairMaxTokens {
		tail = tail[1:]
		out = render(tests, tail)
	}
	// 2. Trim failing test names from the end.
	for len(tests) > 0 && protocol.EstimateTokens(out) > verifyRepairMaxTokens {
		tests = tests[:len(tests)-1]
		out = render(tests, tail)
	}
	// 3. Hard cap if still over budget.
	if protocol.EstimateTokens(out) > verifyRepairMaxTokens {
		maxChars := verifyRepairMaxTokens * 4
		runes := []rune(out)
		if len(runes) > maxChars {
			out = string(runes[:maxChars])
		}
	}
	return out
}

// issueLeaseTTL returns the configured issue lease TTL (Hub override -> controller
// setting -> 10 minutes default).
func (h *Hub) issueLeaseTTL(ctx context.Context) time.Duration {
	if h.IssueLeaseTTL > 0 {
		return h.IssueLeaseTTL
	}
	if saved, err := h.store.GetAllSettings(ctx); err == nil {
		if raw := strings.TrimSpace(saved[issueLeaseTTLSetting]); raw != "" {
			if sec, err := strconv.Atoi(raw); err == nil && sec >= minIssueLeaseTTLSeconds && sec <= maxIssueLeaseTTLSeconds {
				return time.Duration(sec) * time.Second
			}
		}
	}
	return store.DefaultIssueLeaseTTL
}

// issueWorkerSelector maps an issue's placement hints onto a WorkerSelector.
func (h *Hub) issueWorkerSelector(ctx context.Context, tk store.Issue) WorkerSelector {
	sel := h.hintsSelector(ctx, tk.Hints)
	// A project that names a container image runs its issues in one (SYR-4HJ5Q).
	sel.Container = h.projectContainerSpec(ctx, tk.ProjectID) != nil
	// A run that ran out of memory, disk or time asks for a larger machine (SYR-DNFEV).
	h.largerClass(ctx, tk, &sel)
	return sel
}

// hintsSelector maps the machine part of an issue's placement hints onto a
// WorkerSelector (requiresSelector).
func (h *Hub) hintsSelector(ctx context.Context, hints store.IssueHints) WorkerSelector {
	return h.requiresSelector(ctx, fleet.Requires{Machine: hints.Machine, OS: hints.OS, Arch: hints.Arch, GPU: hints.GPU,
		MinRAMGB: hints.MinRAMGB, Tools: hints.Tools})
}

// requiresSelector maps what work requires of a machine (an issue's hints, a domain's
// fleet.Ask) onto a WorkerSelector: os, arch, machine, min_ram_gb, gpu, tools.
func (h *Hub) requiresSelector(ctx context.Context, hints fleet.Requires) WorkerSelector {
	sel := WorkerSelector{
		OS:   strings.TrimSpace(hints.OS),
		Arch: strings.TrimSpace(hints.Arch),
	}
	if m := strings.TrimSpace(hints.Machine); m != "" {
		if id, err := h.store.ResolveID(ctx, ids.Machine, m); err == nil {
			sel.WorkerID = id
		} else {
			sel.Name = m
		}
	}
	if hints.MinRAMGB > 0 {
		sel.MinRAMMB = uint64(hints.MinRAMGB) * 1024
	}
	sel.GPU = hints.GPU
	if len(hints.Tools) > 0 {
		sel.RequiredTools = make(map[string]string, len(hints.Tools))
		for _, tool := range hints.Tools {
			if t := strings.TrimSpace(tool); t != "" {
				sel.RequiredTools[t] = ""
			}
		}
	}
	return sel
}

// scheduleDispatchableIssues runs at the end of each scheduler pass, after queued tasks;
// the gate refusals of issues it leaves waiting are added to waits.
// Precedence: fleet paused > project paused/directive > global/project play.
func (h *Hub) scheduleDispatchableIssues(ctx context.Context, waits *[]placementWait) {
	if h.fleetPaused(ctx) {
		return
	}
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return
	}
	globalOn := h.autopilotGlobal(ctx)
	autopilotProjects := make(map[string]store.Project, len(projects))
	for _, p := range projects {
		if isProjectAutopilotPlaying(p, globalOn, false, h.projectDirectivePaused(ctx, p.ID)) {
			autopilotProjects[p.ID] = p
		}
	}
	if len(autopilotProjects) == 0 {
		return
	}

	// Batch any ready issues missing repo bindings or marked needs_decomposition into a pulse.
	h.scanIssuesAwaitingDecomposition(ctx, autopilotProjects)

	issues, err := h.store.ListDispatchableIssues(ctx, "", 200)
	if err != nil || len(issues) == 0 {
		return
	}

	// Snapshot the fleet after reading autopilot/issue state so an in-flight scheduler
	// pass kicked before a newer worker registered cannot pair a stale worker snapshot
	// with freshly enabled autopilot or newly ready issues.
	fleet, err := h.placementFleet(ctx)
	if err != nil || len(fleet.workers) == 0 {
		return
	}

	saved, _ := h.store.GetAllSettings(ctx)
	defaultAgent := strings.TrimSpace(saved["default_agent"])
	defaultModel := strings.TrimSpace(saved["default_model"])
	permMode := store.PermissionMode(strings.TrimSpace(saved["default_permission_mode"]))
	if permMode == "" {
		permMode = store.PermissionFullAccess
	}
	leaseTTL := h.issueLeaseTTL(ctx)
	fleetUnit := fleetDispatchUnitFromMap(saved)
	fleetRouting := fleetRoutingPolicyFromMap(saved)
	fleetRecovery := fleetRecoveryPolicyFromMap(saved)
	routingCounts := h.activeRoutingCounts(ctx)

	// Load project issues once per active project that has dispatchable work so
	// ready-queue ordering (dispatch_unit) and epic machine affinity (epic_affinity)
	// are computed deterministically without repeated store scans (SYR-RMP1P).
	projIssues := make(map[string][]store.Issue, len(autopilotProjects))
	for _, tk := range issues {
		if _, ok := autopilotProjects[tk.ProjectID]; !ok {
			continue
		}
		if _, loaded := projIssues[tk.ProjectID]; !loaded {
			all, _ := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: tk.ProjectID, Limit: 2000})
			projIssues[tk.ProjectID] = all
		}
	}
	issues = orderDispatchableIssues(issues, projIssues, func(projectID string) string {
		if p, ok := autopilotProjects[projectID]; ok {
			return effectiveDispatchUnitForProject(fleetUnit, p)
		}
		return fleetUnit
	})
	passEpicWorkers := map[string]string{}

	caps := h.loadProjectCaps(ctx)
	for _, tk := range issues {
		if ctx.Err() != nil || h.fleetPaused(ctx) {
			return
		}
		if _, ok := autopilotProjects[tk.ProjectID]; !ok {
			continue
		}
		// The project is at its concurrency cap: the issue waits its turn (SYR-WZGZ6).
		if _, full := caps.full(tk.ProjectID); full {
			continue
		}
		bindings, err := h.store.ListIssueRepoBindings(ctx, tk.ID)
		if err != nil || len(bindings) == 0 {
			continue
		}
		type resolvedBinding struct {
			binding store.IssueRepoBinding
			repo    store.Repo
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
		firstBinding := bindings[0]
		holdText := strings.TrimSpace(tk.Title + "\n" + tk.Body)
		sel := h.issueWorkerSelector(ctx, tk)

		routingStage := issueRoutingStage(tk)
		pinnedAgent := strings.TrimSpace(tk.Hints.Agent) != ""
		pinnedModel := strings.TrimSpace(tk.Hints.Model) != ""
		agent := strings.TrimSpace(tk.Hints.Agent)
		model := strings.TrimSpace(tk.Hints.Model)
		effort := strings.TrimSpace(tk.Hints.Effort)
		accountID := ""
		var routingDec *RoutingDecision
		bestOnMachineRule := false
		var routingPolicy *store.RoutingPolicy
		var routingIssueCtx RoutingIssueContext
		var switchExcluded []store.RoutingEntry
		if !pinnedAgent && !pinnedModel {
			routingPolicy = mergeRoutingPolicies(fleetRouting, autopilotProjects[tk.ProjectID].RoutingPolicy)
			if routingPolicy != nil {
				recPolicy := mergeRecoveryPolicies(fleetRecovery, autopilotProjects[tk.ProjectID].RecoveryPolicy)
				switchExcluded = h.switchExcludedEntries(ctx, tk.ID, recPolicy)
				routingIssueCtx = h.routingIssueContext(ctx, tk, projIssues[tk.ProjectID])
				if rule, _, matched := matchingRoutingRule(routingPolicy, routingStage, routingIssueCtx); matched {
					if rule.Strategy == store.RoutingStrategyBestOnMachine {
						bestOnMachineRule = true
					} else {
						idx, _ := h.loadProviderIndex(ctx)
						rd := evaluateRoutingPolicy(routingPolicy, RoutingInput{
							Stage:         routingStage,
							Issue:         routingIssueCtx,
							ProviderIndex: idx,
							ActiveCounts:  routingCounts,
							Excluded:      switchExcluded,
						})
						routingDec = &rd
						if rd.WaitForReset {
							continue
						}
						if rd.Selected.Agent != "" || rd.Selected.AccountID != "" {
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

		eligible := fleet.workers

		// Locality preference: prefer machines with checkouts of all bound repos; machines
		// without a checkout are still eligible only if the missing repo has remote_url set.
		// The scorer weighs it against the headroom: a machine that can't fit the work's
		// expected peak is a last resort, checkout or not (SYR-WCH0N, SYR-YCQQ1).
		peak := h.expectedPeak(ctx, h.workKeyFor(ctx, store.Attempt{IssueID: tk.ID}, store.Task{ProjectID: tk.ProjectID, RepoID: firstBinding.RepoID}), "")
		// An issue run is the scheduler's own work: automatic (holds and admission apply).
		gate := h.newGateRun(ctx, &fleet, placementAsk{
			automatic: true, work: protocol.WorkIssue, subject: "issues",
			hold: holdCheck{text: holdText}, reserveMB: int(cmp.Or(peak, capacity.UnknownTaskPeakMB)),
		})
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

		// The issue's Run on limits where its work goes (SYR-0M4QQ).
		var scopeRejected []Rejection
		eligible, scopeRejected = filterScope(eligible, h.issueScope(ctx, tk.ID))

		var (
			dec providerDecision
			idx providerIndex
		)
		if bestOnMachineRule {
			idx, _ = h.loadProviderIndex(ctx)
			eligible = filterProviderWorkers(eligible, "", idx)
		} else {
			dec, idx = h.applyProviderPlacement(ctx, agent, accountID, pinnedAgent, eligible)
			if dec.Wait {
				continue
			}
			agent = dec.Agent
			if dec.AccountID != "" {
				accountID = dec.AccountID
			}
			eligible = filterProviderWorkers(eligible, agent, idx)
		}
		issueKey := h.workKeyFor(ctx, store.Attempt{IssueID: tk.ID}, store.Task{ProjectID: tk.ProjectID, RepoID: firstBinding.RepoID})
		scope := h.placementScopeOf(ctx, tk.ProjectID, firstBinding.RepoID, "", cmpOr(firstBinding.TargetBranch, firstBinding.BaseBranch), issueKey)
		affPlan, affFn := h.epicAffinityForIssueWithIssues(ctx, tk.ProjectID, tk.ID, projIssues[tk.ProjectID], passEpicWorkers)
		// The approval mode is the task's, checked again when it dispatches.
		popts := h.withAccounts(ctx, h.placementOpts(ctx, scope, peak, tk.ID, localityFn), agent, accountID, "", true)
		popts.EpicAffinity = affFn
		popts.Gate = gate.check
		w, pout, ok := SelectWorkerScored(eligible, fleet.occupied, sel, agent, permMode, popts)
		pout.Rejected = append(scopeRejected, pout.Rejected...)
		if !ok {
			*waits = append(*waits, gate.waits()...)
			h.noteWaiting(ctx, "issue:"+tk.ID, issueKey, pout, placementWorkInfo{peak: peak, routing: routingDec,
				dispatchUnit: effectiveDispatchUnitForProject(fleetUnit, autopilotProjects[tk.ProjectID])})
			continue
		}
		if bestOnMachineRule {
			rd := evaluateRoutingPolicy(routingPolicy, RoutingInput{
				Stage:           routingStage,
				Issue:           routingIssueCtx,
				ProviderIndex:   idx,
				ActiveCounts:    routingCounts,
				MachineAccounts: h.workerAccounts(ctx, w.ID),
				MachineAgents:   w.Agents,
				Excluded:        switchExcluded,
			})
			routingDec = &rd
			if rd.WaitForReset {
				continue
			}
			if rd.Selected.Agent != "" || rd.Selected.AccountID != "" {
				agent = rd.Selected.Agent
				accountID = rd.Selected.AccountID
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
			if agent == "" {
				continue
			}
		}
		if h.checkAccountLoggedIn(ctx, w.ID, agent, accountID) != nil {
			continue
		}

		taskID := ids.UUID()
		taskSID, err := h.store.NewSID(ctx, ids.Task)
		if err != nil {
			continue
		}
		chatID := ids.UUID()
		chatSID, err := h.store.NewSID(ctx, ids.Chat)
		if err != nil {
			continue
		}

		if h.fleetPaused(ctx) {
			return
		}
		now := time.Now().UTC()
		claimedTk, claimed, err := h.store.ClaimIssue(ctx, tk.ID, w.ID, taskID, now, leaseTTL)
		if err != nil || !claimed {
			continue
		}
		if affPlan.epicID != "" {
			passEpicWorkers[affPlan.epicID] = w.ID
		}
		dispatchUnit := effectiveDispatchUnitForProject(fleetUnit, autopilotProjects[tk.ProjectID])
		h.logPlacement(ctx, "issue:"+tk.ID, issueKey, "scheduler", w.ID, pout, placementWorkInfo{
			peak:         peak,
			dispatchUnit: dispatchUnit,
			epicAffinity: affPlan.explain(w, true),
			routing:      routingDec,
		})
		h.notePlaced("issue:" + tk.ID)

		pkt, err := h.CompileDispatchPacket(ctx, claimedTk.ID, PacketOptions{WorkerID: w.ID})
		if err != nil {
			h.logger.Warn("compile dispatch packet failed; releasing lease", "issue_id", tk.ID, "err", err)
			_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
			continue
		}
		prompt := FormatDispatchPrompt(pkt)

		branch := firstBinding.TargetBranch
		if branch == "" {
			branch = firstBinding.BaseBranch
		}
		orphanPolicy := protocol.OrphanPolicyRequeue
		if tk.OrphanPolicy == store.IssueOrphanPolicyFail {
			orphanPolicy = protocol.OrphanPolicyFail
		}

		cs := store.ChatSession{
			ID:         chatID,
			SID:        chatSID,
			Title:      claimedTk.SID + ": " + tk.Title,
			Backend:    store.ChatBackendAgent,
			WorkerID:   w.ID,
			Agent:      agent,
			Model:      model,
			Effort:     effort,
			FleetTools: false,
			ProjectID:  tk.ProjectID,
			TaskID:     taskID,
			IssueID:    tk.ID,
			Origin:     store.ChatOriginAutopilot,
			Status:     protocol.ChatStatusStarting,
			CreatedAt:  now,
			UpdatedAt:  now,
			// The account chosen by routing policy or the placement scorer (most quota left; SYR-NCEHE).
			AccountID: firstNonEmpty(accountID, chosenAccount(pout, w.ID)),
		}
		h.resolveChatTarget(ctx, &cs)
		if routingStage == store.RoutingStagePlan {
			cs.ApprovalMode = protocol.ApprovalModePlan
		} else if h.issueApprovalPolicy(ctx, tk.ID) != store.AutonomyApprovalAsk {
			var acctPtr *protocol.AgentAccount
			if a, ok := h.lookupAccount(ctx, w.ID, cs.Agent, cs.AccountID); ok {
				acctPtr = &a
			}
			if mode := issueApprovalMode(cs.Agent, w.PermissionMode == store.PermissionSandboxed, acctPtr); mode != "" {
				cs.ApprovalMode = mode
			}
		}
		h.initNotesCursor(ctx, &cs)

		startedAt := now
		task := store.Task{
			ID:             taskID,
			SID:            taskSID,
			WorkerID:       w.ID,
			ProjectID:      tk.ProjectID,
			RepoID:         firstBinding.RepoID,
			Agent:          cs.Agent,
			Model:          cs.Model,
			SessionKind:    "chat",
			Branch:         branch,
			Mode:           "chat",
			Origin:         protocol.TaskOriginOrchestrator,
			PermissionMode: permMode,
			OrphanPolicy:   orphanPolicy,
			Prompt:         prompt,
			Status:         protocol.TaskStatusRunning,
			ParentChatID:   chatID,
			Title:          tk.Title,
			IssueID:        tk.ID,
			IssueTitle:     tk.Title,
			Cause:          &causeScheduler,
			CreatedAt:      now,
			StartedAt:      &startedAt,
		}
		task.WorkKey = h.taskWorkKey(ctx, tk.ID, task, "", "")
		if err := h.store.CreateTask(ctx, task); err != nil {
			h.logger.Warn("create task for claimed issue failed; releasing lease", "issue_id", tk.ID, "err", err)
			_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
			continue
		}
		if err := h.store.CreateChatSession(ctx, cs); err != nil {
			h.logger.Warn("create chat session for claimed issue failed; releasing lease", "issue_id", tk.ID, "err", err)
			_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
			_, _ = h.store.UpdateTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, "chat creation failed", "", nil, causeScheduler)
			continue
		}
		h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
		if cs.AccountID != "" {
			routingCounts[cs.AccountID]++
		}
		if ag := strings.ToLower(strings.TrimSpace(cs.Agent)); ag != "" {
			routingCounts[ag]++
		}

		attemptN := h.beginAttempt(ctx, store.Attempt{
			IssueID:   tk.ID,
			TaskID:    taskID,
			ChatID:    chatID,
			Attempt:   claimedTk.Attempt,
			WorkerID:  w.ID,
			AccountID: cs.AccountID,
			Agent:     cs.Agent,
			Model:     cs.Model,
			QueuedAt:  &task.CreatedAt,
			StartedAt: task.StartedAt,
		})
		// Fleet pause beats an in-flight pass. The open is the point of no return:
		// a pause stored while the packet was compiled must not still dispatch.
		if h.fleetPaused(ctx) {
			h.abandonAttempt(ctx, tk.ID, taskID, attemptN)
			_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
			_, _ = h.store.UpdateTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, "fleet paused", "", nil, causeScheduler)
			h.closeChat(ctx, cs.ID)
			return
		}
		if err := h.sendAgentChat(ctx, cs, chatSendRequest{SessionID: cs.ID, Content: prompt}); err != nil {
			h.abandonAttempt(ctx, tk.ID, taskID, attemptN)
			h.logger.Warn("dispatch of issue chat failed; releasing issue back to ready",
				"issue_id", tk.ID, "task_id", taskID, "chat_id", chatID, "worker_id", w.ID, "err", err)
			_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
			_, _ = h.store.UpdateTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, "dispatch failed", "", nil, causeScheduler)
			h.closeChat(ctx, cs.ID)
			continue
		}
		// The run started: its substitution is noted on its attempt and audited, once. A
		// placement that did not start was undone above and is tried again by a later pass.
		h.recordAttemptSubstitution(ctx, taskID, tk.ID, w.ID, cs.Agent, cs.AccountID, dec.Substitution, attemptN)

		gate.started(w.ID)
		caps.started(tk.ProjectID)
		if updatedTask, err := h.store.GetTask(ctx, taskID); err == nil {
			h.recordTaskTransition(ctx, updatedTask, "", causeScheduler, "placed issue "+claimedTk.SID+" on "+w.Name)
			h.broadcastFleetUpdate(protocol.FleetKindTask, updatedTask)
		}
		h.broadcastFleetUpdate(protocol.FleetKindIssue, claimedTk)
	}
}

// issueChatBindings builds the issue SID and per-repo bindings for opening an issue-backed
// agent chat on workerID.
func (h *Hub) issueChatBindings(ctx context.Context, issueID, workerID string) (string, []protocol.TaskRepoBinding) {
	if issueID == "" {
		return "", nil
	}
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return "", nil
	}
	bindings, err := h.store.ListIssueRepoBindings(ctx, tk.ID)
	if err != nil || len(bindings) == 0 {
		return tk.SID, nil
	}
	type boundRepo struct {
		binding store.IssueRepoBinding
		repo    store.Repo
	}
	bound := make([]boundRepo, 0, len(bindings))
	for _, b := range bindings {
		repo, rErr := h.store.GetRepo(ctx, b.RepoID)
		if rErr != nil {
			continue
		}
		bound = append(bound, boundRepo{binding: b, repo: repo})
	}
	sort.Slice(bound, func(i, j int) bool {
		if bound[i].repo.Name != bound[j].repo.Name {
			return bound[i].repo.Name < bound[j].repo.Name
		}
		return bound[i].repo.ID < bound[j].repo.ID
	})
	out := make([]protocol.TaskRepoBinding, 0, len(bound))
	for _, br := range bound {
		checkoutPath := ""
		if workerID != "" {
			checkoutPath, _ = h.repoCheckoutPath(ctx, workerID, br.repo)
			if checkoutPath == "" {
				// The source of a checkout a migration or a machine switch restored there,
				// until the machine reports a checkout of the repo.
				checkoutPath = h.placed.get(workerID, tk.ID, br.repo.Name)
			}
		}
		baseBranch := strings.TrimSpace(br.binding.BaseBranch)
		if baseBranch == "" {
			baseBranch = strings.TrimSpace(br.repo.DefaultBranch)
		}
		targetBranch := strings.TrimSpace(br.binding.TargetBranch)
		if targetBranch == "" {
			targetBranch = h.issueBranch(ctx, tk)
		}
		var stackOn []string
		if stack := h.resolveRepoStack(ctx, tk.ID, br.repo.ID, br.repo.Name, baseBranch); len(stack) > 0 {
			stackOn = make([]string, 0, len(stack))
			for _, sb := range stack {
				stackOn = append(stackOn, sb.Branch)
			}
		}
		remote := br.repo.RemoteURL
		if workerID != "" {
			remote = h.repoRemote(ctx, br.repo, workerID)
		}
		start := h.epicStart(ctx, tk.ID, br.repo.ID)
		if start != nil {
			stackOn = nil // the integration branch holds what the epic's children merged
		}
		out = append(out, protocol.TaskRepoBinding{
			Start:        start,
			RepoID:       br.repo.ID,
			RepoName:     br.repo.Name,
			RemoteURL:    remote,
			Hosted:       br.repo.Hosted(),
			CheckoutPath: checkoutPath,
			BaseBranch:   baseBranch,
			TargetBranch: targetBranch,
			StackOn:      stackOn,
			Pipeline:     br.repo.Pipeline,
		})
	}
	return tk.SID, out
}

// SendIssueTurn sends a follow-up prompt into the issue's open agent chat session
// (used by self-repair and review follow-ups). The issue must be in running, awaiting_decision,
// or review status. A reviewed issue moves back to running only once the turn is sent:
// a turn that could not be sent (its machine offline, its account signed out) leaves the
// finished work in review, and the chat says why.
func (h *Hub) SendIssueTurn(ctx context.Context, issueID, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("prompt text is required")
	}
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return err
	}
	switch tk.Status {
	case store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview:
	default:
		return fmt.Errorf("issue %s is in status %q and cannot accept a turn", tk.SID, tk.Status)
	}
	cs, err := h.activeIssueChat(ctx, tk)
	if err != nil {
		return err
	}
	if err := h.sendAgentChat(ctx, cs, chatSendRequest{SessionID: cs.ID, Content: text}); err != nil {
		return err
	}
	if tk.Status == store.IssueStatusReview {
		if updated, wrote, uErr := store.MutateIssue(ctx, h.store, tk.ID, func(cur *store.Issue) (bool, error) {
			if cur.Status != store.IssueStatusReview || cur.Lease != nil {
				return false, nil
			}
			cur.Status = store.IssueStatusRunning
			return true, nil
		}); uErr == nil && wrote {
			h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		}
		if cs.TaskID != "" {
			_, _ = h.setTaskStatus(ctx, cs.TaskID, protocol.TaskStatusRunning, "", "", nil, causeScheduler)
		}
	}
	return nil
}

func (h *Hub) activeIssueChat(ctx context.Context, tk store.Issue) (store.ChatSession, error) {
	if tk.Lease != nil && tk.Lease.TaskID != "" {
		if cs, err := h.store.GetChatSessionByTaskID(ctx, tk.Lease.TaskID); err == nil {
			return cs, nil
		}
	}
	sessions, err := h.store.ListChatSessionsByIssue(ctx, tk.ID)
	if err != nil {
		return store.ChatSession{}, err
	}
	for _, cs := range sessions {
		if cs.Backend == store.ChatBackendAgent && cs.QuestionID == "" {
			return cs, nil
		}
	}
	return store.ChatSession{}, fmt.Errorf("no agent chat session found for issue %s", tk.SID)
}

// closeIssueChats closes all agent chat sessions associated with issueID.
func (h *Hub) closeIssueChats(ctx context.Context, issueID string) {
	if issueID == "" {
		return
	}
	sessions, err := h.store.ListChatSessionsByIssue(ctx, issueID)
	if err != nil {
		return
	}
	for _, cs := range sessions {
		if cs.Backend == store.ChatBackendAgent && cs.QuestionID == "" {
			h.closeChat(ctx, cs.ID)
		}
	}
}

// stopIssueChatsWithGrace gracefully stops (cancel turn -> wait grace -> close session)
// all agent chat sessions associated with issueID, returning how many were signaled.
func (h *Hub) stopIssueChatsWithGrace(ctx context.Context, issueID string, graceS int) int {
	if issueID == "" {
		return 0
	}
	graceS = protocol.NormalizeStopGraceS(graceS)
	sessions, err := h.store.ListChatSessionsByIssue(ctx, issueID)
	if err != nil {
		return 0
	}
	n := 0
	for _, cs := range sessions {
		if cs.Backend == store.ChatBackendAgent && cs.QuestionID == "" {
			if _, err := h.stopChatWithGrace(ctx, cs, graceS, false); err == nil {
				n++
			}
		}
	}
	return n
}

// renewWorkerIssueLeases extends leases for every issue leased to workerID whose
// task (or the chat session running it) is currently active in the worker's heartbeat.
// Fleet leases always carry their task id (ClaimIssue and MoveIssueLease require it).
func (h *Hub) renewWorkerIssueLeases(ctx context.Context, workerID string, activeTaskIDs, activeChatIDs []string, now time.Time) {
	if workerID == "" {
		return
	}
	leased, err := h.store.ListLeasedIssuesByWorker(ctx, workerID)
	if err != nil || len(leased) == 0 {
		return
	}
	activeTasks := make(map[string]bool, len(activeTaskIDs))
	for _, id := range activeTaskIDs {
		activeTasks[id] = true
	}
	activeChats := make(map[string]bool, len(activeChatIDs))
	for _, id := range activeChatIDs {
		activeChats[id] = true
	}
	var issueIDs []string
	for _, tk := range leased {
		if tk.Lease == nil || tk.Lease.TaskID == "" {
			continue
		}
		var alive bool
		if cs, err := h.store.GetChatSessionByTaskID(ctx, tk.Lease.TaskID); err == nil {
			// A run Syre holds open for a declared wait_for lives while its machine does.
			alive = activeChats[cs.ID] || h.stallHoldsRun(cs.ID)
		} else {
			alive = activeTasks[tk.Lease.TaskID]
		}
		if alive {
			issueIDs = append(issueIDs, tk.ID)
		}
	}
	if len(issueIDs) == 0 {
		return
	}
	if _, err := h.store.RenewLeases(ctx, workerID, issueIDs, now, h.issueLeaseTTL(ctx)); err != nil {
		h.logger.Warn("renew issue leases failed", "worker_id", workerID, "err", err)
	}
}

// syncIssueFromChatEvent maps agent chat events onto the bound issue and task run record:
//   - session_ready        -> persists provisioned workdir + checkouts on chat/task
//   - elicitation          -> issue awaiting_decision (lease kept, chat kept open)
//   - elicitation_resolved -> issue running (lease kept, chat kept open)
//   - turn_end (ok)        -> persist digest, issue review (lease released, chat kept open)
//   - turn_end (cancelled) -> persist digest, issue canceled (lease released, chat closed)
//   - turn_end (error) / error -> persist digest with failure category, issue failed (lease released, chat closed)
func (h *Hub) syncIssueFromChatEvent(ctx context.Context, cs store.ChatSession, ev protocol.AgentChatEvent) {
	// A cross-reviewer's chat names its issue but is not the issue's run: its turn
	// end is the verdict (onCrossReviewEvent), not the run's end.
	if cs.IssueID == "" || cs.QuestionID != "" || cs.Origin == store.ChatOriginReview {
		return
	}
	tk, err := h.store.GetIssue(ctx, cs.IssueID)
	if err != nil {
		return
	}
	var task *store.Task
	if cs.TaskID != "" {
		if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil {
			task = &t
		}
	}

	if ev.Kind == protocol.EventSessionReady {
		if ev.Workdir != "" && cs.Cwd != ev.Workdir {
			cs.Cwd = ev.Workdir
			_ = h.store.UpdateChatSession(ctx, cs)
		}
		if task != nil {
			if ev.Workdir != "" {
				_ = h.store.UpdateTaskAssignment(ctx, task.ID, cs.WorkerID, ev.Workdir)
			}
			if len(ev.Checkouts) > 0 {
				wts := make([]store.TaskCheckout, len(ev.Checkouts))
				for i, wt := range ev.Checkouts {
					wts[i] = store.TaskCheckout{
						RepoName:   wt.RepoName,
						SourcePath: wt.SourcePath,
						Path:       wt.Path,
						Branch:     wt.Branch,
						BaseSHA:    wt.BaseSHA,
						Prep:       wt.Prep,
					}
				}
				_ = h.store.UpdateTaskCheckouts(ctx, task.ID, wts)
			}
		}
		return
	}

	// Build a fallback digest for hub-generated elicitations (ask_user) or errors when syred
	// did not attach one.
	dig := ev.Digest
	if dig == nil && task != nil {
		switch ev.Kind {
		case protocol.EventElicitation:
			if ev.Elicitation != nil {
				dig = &protocol.RunDigest{
					IssueSID: tk.SID,
					Status:   protocol.DigestStatusAwaitingDecision,
					Agent:    cs.Agent,
					Model:    cs.Model,
					Question: &protocol.DigestQuestion{Text: protocol.FormatElicitationText(ev.Elicitation)},
				}
			}
		case protocol.EventError:
			if ev.Error != nil && ev.Error.Kind == protocol.ErrKindConflict {
				dig = &protocol.RunDigest{
					IssueSID: tk.SID,
					Status:   protocol.DigestStatusAwaitingDecision,
					Agent:    cs.Agent,
					Model:    cs.Model,
					Question: &protocol.DigestQuestion{Text: ev.Error.Message},
				}
			} else if ev.Error != nil {
				cat := ev.Error.Kind
				if cat == "" || cat == protocol.ErrKindExit || cat == protocol.ErrKindOther || cat == protocol.ErrKindProtocol {
					cat = protocol.ErrKindAgentError
				}
				if cat == protocol.ErrKindNotFound {
					cat = protocol.ErrKindMissingTool
				}
				dig = &protocol.RunDigest{
					IssueSID: tk.SID,
					Status:   protocol.DigestStatusFailed,
					Agent:    cs.Agent,
					Model:    cs.Model,
					Summary:  ev.Error.Message,
					Failure:  &protocol.DigestFailure{Category: cat},
				}
			}
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
			protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitationOK,
			protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent,
			protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	// Keep merged digest around for pulse triggers below.
	var mergedDig *protocol.RunDigest
	if dig != nil {
		d := *dig
		// The issue counter names the attempt. The worker's per-turn count
		// climbs on follow-ups that stay on the same attempt row.
		d.Attempt = max(tk.Attempt, 1)
		if task != nil {
			mergeTaskFollowupsIntoDigest(&d, task.Followups)
			keepDirectChatChanges(*task, &d)
			if b, err := json.Marshal(&d, protocol.JSONOptions); err == nil {
				_ = h.store.UpdateTaskDigest(ctx, task.ID, string(b))
			}
		}
		mergedDig = &d
	}

	// The user's own session on the issue moves it only when it starts and ends
	// (direct_issue.go): its turns only run and idle its task.
	if task != nil && task.ParentChatID == cs.ID && isDirectChatSession(*task) {
		h.syncDirectChatSession(ctx, cs, *task, ev)
		return
	}

	// Only drive issue transitions if this chat belongs to the issue's current run.
	if tk.Lease != nil && tk.Lease.TaskID != "" && cs.TaskID != "" && tk.Lease.TaskID != cs.TaskID {
		return
	}

	switch ev.Kind {
	case protocol.EventElicitation:
		if tk.Status == store.IssueStatusRunning || tk.Status == store.IssueStatusAwaitingDecision {
			if tk.Status == store.IssueStatusRunning {
				if updated, ok := h.moveRunIssue(ctx, tk.ID, cs.TaskID, store.IssueStatusRunning, store.IssueStatusAwaitingDecision); ok {
					h.pulseIssueTransition(ctx, updated, task, mergedDig, "question")
				}
			}
			h.finishIssueAttempt(ctx, tk, cs, task, mergedDig, store.AttemptAwaitingDecision, "", nil, 0)
		}
		if task != nil && !protocol.IsTerminalTaskStatus(task.Status) {
			_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusWaitingInput, "", "", nil, causeScheduler)
		}

	case protocol.EventElicitationOK:
		if tk.Status == store.IssueStatusAwaitingDecision {
			h.moveRunIssue(ctx, tk.ID, cs.TaskID, store.IssueStatusAwaitingDecision, store.IssueStatusRunning)
		}
		if task != nil && task.Status == protocol.TaskStatusWaitingInput {
			_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusRunning, "", "", nil, causeScheduler)
		}

	case protocol.EventTurnEnd:
		if tk.Status != store.IssueStatusRunning && tk.Status != store.IssueStatusAwaitingDecision {
			return
		}
		if ev.StopReason == protocol.StopCancelled && h.stallInterrupted(cs.ID, ev.TurnID) {
			// Syre interrupted the turn (stall handling): the run goes on with its note.
			return
		}
		summary := ""
		if dig != nil {
			summary = dig.Summary
		}
		switch ev.StopReason {
		case protocol.StopCancelled:
			h.finishIssueAttempt(ctx, tk, cs, task, mergedDig, store.AttemptCanceled, protocol.ErrKindCanceled, nil, 0)
			if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusCanceled); err == nil && changed {
				h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
				h.checkProjectBoardIdle(ctx, updated.ProjectID)
			}
			if task != nil && !protocol.IsTerminalTaskStatus(task.Status) {
				_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCanceled, summary, "", nil, causeScheduler)
			}
			h.closeChat(ctx, cs.ID)
		case "error":
			errCode := 1
			h.finishIssueAttempt(ctx, tk, cs, task, mergedDig, store.AttemptFailed, "", &errCode, 0)
			if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusFailed); err == nil && changed {
				h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
				h.pulseIssueTransition(ctx, updated, task, mergedDig, protocol.ErrKindAgentError)
			}
			if task != nil && !protocol.IsTerminalTaskStatus(task.Status) {
				code := 1
				_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusFailed, summary, "", &code, causeScheduler)
			}
			h.closeChat(ctx, cs.ID)
		case protocol.StopEndTurn, protocol.StopMaxTokens, protocol.StopMaxTurns, protocol.StopRefusal, protocol.StopInferredIdle, "":
			if cs.Status == protocol.ChatStatusAwaitingDecision {
				return
			}
			if h.stallHoldsRun(cs.ID) {
				// The session declared wait_for and ended its turn: Syre waits and wakes it,
				// and the run (lease, slots) stays open meanwhile.
				return
			}
			if isVerifyFailureDigest(dig) {
				retryLimit, escalateOnBlocker := h.issueAutonomy(ctx, tk)
				currentAttempt := max(tk.Attempt, 1)
				if dig != nil && dig.Attempt > currentAttempt {
					currentAttempt = dig.Attempt
				}
				exitCode := 1
				if dig != nil && dig.Verify != nil && dig.Verify.Exit != 0 {
					exitCode = dig.Verify.Exit
				}
				h.finishIssueAttempt(ctx, tk, cs, task, mergedDig, store.AttemptFailed, protocol.ErrKindVerify, &exitCode, currentAttempt)
				// Attempts the guardrails shed were not the work failing: they do not
				// spend the retry budget.
				if currentAttempt-h.issueShedCount(ctx, tk.ID) < retryLimit {
					tk.Attempt = currentAttempt + 1
					if updated, _, uErr := store.MutateIssue(ctx, h.store, tk.ID, func(cur *store.Issue) (bool, error) {
						cur.Attempt = tk.Attempt
						return true, nil
					}); uErr == nil {
						h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
					}
					repairN := 0
					if task != nil {
						repairN = h.beginAttempt(ctx, store.Attempt{
							IssueID:   tk.ID,
							TaskID:    task.ID,
							ChatID:    cs.ID,
							Attempt:   tk.Attempt,
							WorkerID:  cs.WorkerID,
							AccountID: cs.AccountID,
							Agent:     cs.Agent,
							Model:     cs.Model,
						})
					}
					repairPrompt := formatVerifyRepairPrompt(currentAttempt, retryLimit, dig)
					if sErr := h.SendIssueTurn(ctx, tk.ID, repairPrompt); sErr == nil {
						return
					} else {
						if task != nil {
							h.abandonAttempt(ctx, tk.ID, task.ID, repairN)
						}
						h.logger.Warn("self-repair turn dispatch failed; escalating issue",
							"issue_id", tk.ID, "issue_sid", tk.SID, "attempt", currentAttempt, "err", sErr)
					}
				}
				// Retries exhausted (or repair dispatch failed). The failed row was
				// recorded above; exitCode is the verify command's exit.
				if escalateOnBlocker {
					if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusAwaitingDecision); err == nil && changed {
						h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
						h.pulseIssueTransition(ctx, updated, task, mergedDig, protocol.ErrKindVerify)
						h.kickScheduler()
					} else if tk.Lease == nil {
						h.setUnleasedIssueStatus(ctx, tk, store.IssueStatusAwaitingDecision, task, mergedDig, protocol.ErrKindVerify)
					}
					if task != nil && !protocol.IsTerminalTaskStatus(task.Status) {
						_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusWaitingInput, summary, "", &exitCode, causeScheduler)
					}
					return
				}
				if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusFailed); err == nil && changed {
					h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
					h.pulseIssueTransition(ctx, updated, task, mergedDig, protocol.ErrKindVerify)
					h.kickScheduler()
				} else if tk.Lease == nil {
					h.setUnleasedIssueStatus(ctx, tk, store.IssueStatusFailed, task, mergedDig, protocol.ErrKindVerify)
				}
				if task != nil && !protocol.IsTerminalTaskStatus(task.Status) {
					_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusFailed, summary, "", &exitCode, causeScheduler)
				}
				h.closeChat(ctx, cs.ID)
				return
			}
			// Optional cross-agent review before the issue reaches review (crossreview.go).
			if h.maybeStartCrossReview(ctx, tk, cs, task, mergedDig, summary) {
				return
			}
			h.completeIssueRun(ctx, tk, cs, task, mergedDig, summary)
		}

	case protocol.EventError:
		if tk.Status != store.IssueStatusRunning && tk.Status != store.IssueStatusAwaitingDecision {
			return
		}
		if ev.Error != nil && ev.Error.Kind == protocol.ErrKindConflict {
			errCode := 1
			h.finishIssueAttempt(ctx, tk, cs, task, mergedDig, store.AttemptAwaitingDecision, protocol.ErrKindConflict, &errCode, 0)
			if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusAwaitingDecision); err == nil && changed {
				h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
				h.pulseIssueTransition(ctx, updated, task, mergedDig, protocol.ErrKindConflict)
				h.kickScheduler()
			} else if tk.Lease == nil {
				h.setUnleasedIssueStatus(ctx, tk, store.IssueStatusAwaitingDecision, task, mergedDig, protocol.ErrKindConflict)
			}
			if task != nil {
				_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusWaitingInput, ev.Error.Message, "", &errCode, causeScheduler)
			}
			h.closeChat(ctx, cs.ID)
			return
		}
		if ev.Error != nil && ev.Error.Kind == protocol.ErrKindMemoryPressureShed {
			h.handleIssueShed(ctx, tk, cs, task, mergedDig, ev.Error)
			return
		}
		errCode := 1
		if ev.Error != nil && ev.Error.ExitCode != nil {
			errCode = *ev.Error.ExitCode
		}
		// What failed decides what happens next (SYR-DNFEV): the classifier's category
		// when the digest has one, else the error's kind.
		var category protocol.ErrorKind
		if mergedDig != nil && mergedDig.Failure != nil {
			category = mergedDig.Failure.Category
		}
		if category == "" && ev.Error != nil {
			category = ev.Error.Kind
		}
		if category == "" || category == protocol.ErrKindExit || category == protocol.ErrKindOther {
			category = protocol.ErrKindAgentError
		}
		h.finishIssueAttempt(ctx, tk, cs, task, mergedDig, store.AttemptFailed, category, &errCode, 0)
		next, note := h.retryOutcome(ctx, tk, category)
		pulseKind := category
		if next == store.IssueStatusFailed && pulseKind != protocol.ErrKindAgentError {
			pulseKind = protocol.ErrKindAgentError
		}
		if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, next); err == nil && changed {
			h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
			if next != store.IssueStatusReady {
				h.pulseIssueTransition(ctx, updated, task, mergedDig, pulseKind)
			}
		} else if tk.Lease == nil {
			if updated, wrote, uErr := h.mutateUnleasedIssue(ctx, tk.ID, next); uErr == nil && wrote {
				h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
				if next != store.IssueStatusReady {
					h.pulseIssueTransition(ctx, updated, task, mergedDig, pulseKind)
				}
			}
		}
		if next == store.IssueStatusReady {
			h.logger.Info("issue run failed; retrying", "issue_id", tk.ID, "issue_sid", tk.SID, "category", category)
			h.kickScheduler()
		}
		if task != nil {
			msg := note
			var code *int
			if ev.Error != nil {
				msg = strings.TrimSpace(ev.Error.Message + " " + note)
				code = ev.Error.ExitCode
			}
			if code == nil {
				c := 1
				code = &c
			}
			_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusFailed, msg, "", code, causeScheduler)
		}
		h.closeChat(ctx, cs.ID)
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventUsage,
		protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob, protocol.EventUserMessage,
		protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// isTaskLeasedIssue reports whether t is currently the active leased task of a Syre issue.
func (h *Hub) isTaskLeasedIssue(ctx context.Context, t store.Task) bool {
	if t.IssueID == "" {
		return false
	}
	tk, err := h.store.GetIssue(ctx, t.IssueID)
	return err == nil && tk.Lease != nil && tk.Lease.TaskID == t.ID
}

// expireIssueLeases expires leases past their deadline and applies each issue's orphan_policy.
func (h *Hub) expireIssueLeases(ctx context.Context, now time.Time) {
	expired, err := h.store.ExpireLeases(ctx, now)
	if err != nil || len(expired) == 0 {
		return
	}
	requeued := false
	for _, ex := range expired {
		h.logger.Warn("issue lease expired",
			"issue_id", ex.Issue.ID,
			"issue_sid", ex.Issue.SID,
			"worker_id", ex.WorkerID,
			"task_id", ex.TaskID,
			"orphan_policy", ex.Issue.OrphanPolicy,
			"next_status", ex.Issue.Status,
		)
		if ex.TaskID != "" {
			h.markAttemptLost(ctx, ex.Issue.ID, ex.TaskID, ex.WorkerID, ex.Issue.Attempt)
			h.forgetTask(ex.TaskID)
			code := -1
			_, _ = h.setTaskStatus(ctx, ex.TaskID, protocol.TaskStatusFailed, "issue lease expired", "", &code, causeReaper)
		}
		h.closeIssueChats(ctx, ex.Issue.ID)
		h.broadcastFleetUpdate(protocol.FleetKindIssue, ex.Issue)
		if ex.Issue.Status == store.IssueStatusReady {
			requeued = true
		} else if ex.Issue.Status == store.IssueStatusFailed {
			h.pulseIssueTransition(ctx, ex.Issue, nil, nil, protocol.ErrKindTimeout)
		}
	}
	if requeued {
		h.kickScheduler()
	}
}

// RequeueIssue breaks any active lease on issueID, moves it back to ready, cancels its
// running task (if any), and records an attributed audit + fleet timeline entry.
func (h *Hub) RequeueIssue(ctx context.Context, issueID, note string) (store.Issue, error) {
	return h.breakIssueLease(ctx, issueID, store.IssueStatusReady, AuditIssueRequeue, "requeue", note, 0)
}

// CancelIssue breaks any active lease on issueID, moves it to canceled, cancels its
// running task (if any), and records an attributed audit + fleet timeline entry.
func (h *Hub) CancelIssue(ctx context.Context, issueID, note string) (store.Issue, error) {
	return h.CancelIssueWithGrace(ctx, issueID, note, protocol.DefaultStopGraceS)
}

// CancelIssueWithGrace gracefully stops an issue's chat(s) and leased task with graceS
// before moving it to canceled, with audit attribution and batched orchestrator fleet events.
func (h *Hub) CancelIssueWithGrace(ctx context.Context, issueID, note string, graceS int) (store.Issue, error) {
	return h.breakIssueLease(ctx, issueID, store.IssueStatusCanceled, AuditIssueCancel, "cancel", note, protocol.NormalizeStopGraceS(graceS))
}

func (h *Hub) breakIssueLease(ctx context.Context, issueID, nextStatus, auditAction, verb, note string, graceS int) (store.Issue, error) {
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return store.Issue{}, err
	}
	cause := causeFrom(ctx)
	defer h.beginDeliveryBatch()()
	priorStatus := tk.Status
	var priorWorkerID, priorTaskID string
	if tk.Lease != nil {
		priorWorkerID = tk.Lease.WorkerID
		priorTaskID = tk.Lease.TaskID
	}

	updated, _, err := h.store.ReleaseIssue(ctx, tk.ID, nextStatus)
	if err != nil {
		return store.Issue{}, err
	}

	h.stopIssueRun(ctx, tk.ID, priorTaskID, graceS, cause, "issue "+verb+"d")

	msg := fmt.Sprintf("%s %sd issue %s (%s)", capitalize(describeActor(cause)), verb, tk.SID, tk.Title)
	if n := strings.TrimSpace(note); n != "" {
		msg += ": " + n
	}
	meta := map[string]any{
		"issue_id":     tk.ID,
		"issue_sid":    tk.SID,
		"prior_status": priorStatus,
		"next_status":  updated.Status,
		"note":         strings.TrimSpace(note),
	}
	if graceS > 0 {
		meta["grace_s"] = graceS
	}
	h.recordAudit(ctx, store.AuditEvent{
		Action:   auditAction,
		WorkerID: priorWorkerID,
		TaskID:   priorTaskID,
		Message:  msg,
		MetaJSON: auditMeta(meta),
	})
	h.recordIntervention(ctx, cause, auditAction, priorWorkerID, priorTaskID, "", msg)
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	if nextStatus == store.IssueStatusReady {
		h.kickScheduler()
	} else if nextStatus == store.IssueStatusCanceled {
		h.checkProjectBoardIdle(ctx, updated.ProjectID)
	}
	return updated, nil
}

// stopIssueRun stops or closes the agent chat sessions bound to issueID and cancels
// its run's task taskID (when set and still going), attributing it to cause; summary is
// the canceled task's summary when no worker took the cancel.
func (h *Hub) stopIssueRun(ctx context.Context, issueID, taskID string, graceS int, cause store.Cause, summary string) {
	if graceS > 0 {
		h.stopIssueChatsWithGrace(ctx, issueID, graceS)
	} else {
		h.closeIssueChats(ctx, issueID)
	}
	if taskID == "" {
		return
	}
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil || protocol.IsTerminalTaskStatus(t.Status) {
		return
	}
	h.setPendingCause(taskID, protocol.TaskStatusCanceled, cause)
	var sent bool
	if graceS > 0 {
		sent = h.SendCancelWithGrace(taskID, graceS)
	} else {
		sent = h.SendCancel(taskID)
	}
	if !sent {
		_, _ = h.setTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, summary, "", nil, cause)
	}
}

// errIssueLeasedMeanwhile is setIssueStatus's signal that a run claimed the issue
// between its read and its write.
var errIssueLeasedMeanwhile = errors.New("issue was leased meanwhile")

// isRunStatus reports whether status is one a run works in, keeping its lease.
func isRunStatus(status string) bool {
	return status == store.IssueStatusRunning || status == store.IssueStatusAwaitingDecision
}

// setIssueStatus changes issue issueID's status. It is the one way the issue bus
// (issue_transition), manage_work and the REST API change it. A status a run works in
// (running, awaiting_decision) keeps the issue's lease. Any other status ends the run
// that holds it: the lease is released and, unless byRun (the run itself moved its
// issue), the run's task is canceled and its chats closed. It then does what the new
// status asks for (issueStatusChanged). Callers check who may move a leased issue.
func (h *Hub) setIssueStatus(ctx context.Context, issueID, next string, byRun bool) (store.Issue, error) {
	next = strings.ToLower(strings.TrimSpace(next))
	if !store.ValidIssueStatus(next) {
		return store.Issue{}, fmt.Errorf("%w: unknown status %q (valid: %s)", store.ErrInvalidWork, next, strings.Join(store.IssueStatuses, ", "))
	}
	const tries = 4
	for try := 1; ; try++ {
		cur, err := h.store.GetIssue(ctx, issueID)
		if err != nil {
			return store.Issue{}, err
		}
		prior := cur.Status
		if cur.Lease == nil || isRunStatus(next) {
			updated, wrote, err := store.MutateIssue(ctx, h.store, issueID, func(t *store.Issue) (bool, error) {
				if t.Lease != nil && !isRunStatus(next) {
					return false, errIssueLeasedMeanwhile
				}
				prior = t.Status
				if t.Status == next {
					return false, nil
				}
				t.Status = next
				return true, nil
			})
			if errors.Is(err, errIssueLeasedMeanwhile) && try < tries {
				continue
			}
			if err != nil {
				return store.Issue{}, err
			}
			if wrote {
				h.issueStatusChanged(ctx, prior, updated, byRun)
			}
			return updated, nil
		}
		// A run holds the lease and next ends it. Only that run's lease is released: a
		// lease that moved to another run meanwhile is read again.
		var taskID string
		if cur.Lease.HolderType == store.LeaseHolderFleet {
			taskID = cur.Lease.TaskID
		}
		updated, changed, err := h.store.ReleaseIssueFromTask(ctx, issueID, taskID, next)
		if err != nil {
			return store.Issue{}, err
		}
		if !changed && updated.Lease != nil && try < tries {
			continue
		}
		if !byRun {
			h.stopIssueRun(ctx, issueID, taskID, 0, causeFrom(ctx), "issue moved to "+next)
		}
		if changed {
			h.issueStatusChanged(ctx, prior, updated, byRun)
		}
		return updated, nil
	}
}

// issueStatusChanged broadcasts an issue whose status moved from prior and does what its
// new status asks for: a closed issue's chats close (not when its own run moved it,
// byRun: that run is still answering) and a done one's checkouts are cleaned; its pulse
// rises; its signal scope closes; the board's idle check and the scheduler run.
func (h *Hub) issueStatusChanged(ctx context.Context, prior string, updated store.Issue, byRun bool) {
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	if updated.Status == prior {
		return
	}
	if isClosedStatus(updated.Status) {
		if !byRun {
			h.closeIssueChats(ctx, updated.ID)
		}
		if signalsStore := h.SignalsStore(); signalsStore != nil {
			_ = signalsStore.CloseScope(ctx, updated.SID, signals.DefaultCloseGrace)
		}
	}
	switch updated.Status {
	case store.IssueStatusDone:
		issueID := updated.ID
		h.goBackground(func(ctx context.Context) { _ = h.CleanupIssueCheckouts(ctx, issueID) })
		h.checkProjectBoardIdle(ctx, updated.ProjectID)
	case store.IssueStatusCanceled:
		h.checkProjectBoardIdle(ctx, updated.ProjectID)
	case store.IssueStatusReview, store.IssueStatusFailed, store.IssueStatusAwaitingDecision:
		h.pulseIssueTransition(ctx, updated, nil, nil, "")
	}
	switch updated.Status {
	case store.IssueStatusReady, store.IssueStatusDone, store.IssueStatusReview:
		h.kickScheduler()
	}
}

// setUnleasedIssueStatus moves an issue that holds no lease to status: it saves and
// broadcasts it, raises the issue's pulse trigger and wakes the scheduler. It is how a
// run that isn't (or is no longer) leased moves its issue: a follow-up turn from
// review, and a direct session ending (direct_issue.go).
func (h *Hub) setUnleasedIssueStatus(ctx context.Context, tk store.Issue, status string, task *store.Task, dig *protocol.RunDigest, pulseKind protocol.ErrorKind) (store.Issue, bool) {
	updated, wrote, err := h.mutateUnleasedIssue(ctx, tk.ID, status)
	if err != nil || !wrote {
		return tk, false
	}
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	h.pulseIssueTransition(ctx, updated, task, dig, pulseKind)
	h.kickScheduler()
	return updated, true
}

// mutateUnleasedIssue sets issue issueID's status while it holds no lease: a run the
// scheduler claimed meanwhile decides its status itself. It reports whether it wrote.
func (h *Hub) mutateUnleasedIssue(ctx context.Context, issueID, status string) (store.Issue, bool, error) {
	return store.MutateIssue(ctx, h.store, issueID, func(cur *store.Issue) (bool, error) {
		if cur.Lease != nil {
			return false, nil
		}
		cur.Status = status
		return true, nil
	})
}

// moveRunIssue moves the issue of the run taskID from status from to status to, while
// it is still in from and no other run holds its lease, and broadcasts it. It reports
// whether it moved the issue.
func (h *Hub) moveRunIssue(ctx context.Context, issueID, taskID, from, to string) (store.Issue, bool) {
	updated, wrote, err := store.MutateIssue(ctx, h.store, issueID, func(cur *store.Issue) (bool, error) {
		if cur.Status != from || (cur.Lease != nil && cur.Lease.TaskID != "" && taskID != "" && cur.Lease.TaskID != taskID) {
			return false, nil
		}
		cur.Status = to
		return true, nil
	})
	if err != nil || !wrote {
		return updated, false
	}
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	return updated, true
}

// noteSyreChanged records on the issue whether the run that reached review changed
// .syre/ (RunDigest.SyreChanged), and comments when it did. Such a run's gate ran the
// pipeline of its base commit, and only a person's Approve accepts it: no autonomy
// policy lets work build on it or deliver it first (blockerSatisfied). It returns the
// recorded value.
func (h *Hub) noteSyreChanged(ctx context.Context, issueID string, dig *protocol.RunDigest) bool {
	var repos []string
	if dig != nil {
		repos = dig.SyreChanged
	}
	changed := len(repos) > 0
	_, wrote, err := store.MutateIssue(ctx, h.store, issueID, func(cur *store.Issue) (bool, error) {
		if cur.SyreChanged == changed {
			return false, nil
		}
		cur.SyreChanged = changed
		return true, nil
	})
	if err != nil {
		h.logger.Warn("could not record a .syre/ change on the issue", "issue_id", issueID, "err", err)
		return changed
	}
	if !wrote {
		return changed
	}
	if changed {
		body := fmt.Sprintf("This run changed .syre/ in %s. Its gate ran the pipeline from the base commit, and a person must approve it in Review before anything builds on it.",
			strings.Join(repos, ", "))
		_, _ = h.store.CreateIssueComment(ctx, store.IssueComment{IssueID: issueID, Author: "syre", Body: body, CreatedAt: time.Now().UTC()})
	}
	return changed
}

// completeIssueRun records a verified, successful run and moves the issue to review
// (releasing its lease), or back to review after a follow-up turn.
func (h *Hub) completeIssueRun(ctx context.Context, tk store.Issue, cs store.ChatSession, task *store.Task, mergedDig *protocol.RunDigest, summary string) {
	okStatus := store.AttemptReview
	if mergedDig != nil && mergedDig.Status == protocol.DigestStatusCompleted {
		okStatus = store.AttemptCompleted
	}
	if mergedDig != nil && mergedDig.Failure != nil && mergedDig.Failure.Category == protocol.ErrKindCanceled {
		okStatus = store.AttemptCanceled
	}
	okCode := 0
	h.finishIssueAttempt(ctx, tk, cs, task, mergedDig, okStatus, "", &okCode, 0)
	tk.SyreChanged = h.noteSyreChanged(ctx, tk.ID, mergedDig)
	if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusReview); err == nil && changed {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		h.pulseIssueTransition(ctx, updated, task, mergedDig, "")
		h.kickScheduler()
		h.publishReviewReady(ctx, updated, cs)
	} else if tk.Lease == nil {
		// Follow-up turn from review (no active lease): transition back to review.
		if updated, ok := h.setUnleasedIssueStatus(ctx, tk, store.IssueStatusReview, task, mergedDig, ""); ok {
			h.publishReviewReady(ctx, updated, cs)
		}
	}
	if task != nil {
		code := 0
		_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCompleted, summary, "", &code, causeScheduler)
	}
}
