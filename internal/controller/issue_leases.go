package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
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
	if raw, _, err := h.store.GetSetting(ctx, verifyTimeoutSetting); err == nil {
		if raw = strings.TrimSpace(raw); raw != "" {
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
	if raw, _, err := h.store.GetSetting(ctx, issueLeaseTTLSetting); err == nil {
		if raw = strings.TrimSpace(raw); raw != "" {
			if sec, err := strconv.Atoi(raw); err == nil && sec >= minIssueLeaseTTLSeconds && sec <= maxIssueLeaseTTLSeconds {
				return time.Duration(sec) * time.Second
			}
		}
	}
	return store.DefaultIssueLeaseTTL
}

// issueWorkerSelector maps an issue's placement hints onto a WorkerSelector.
func (h *Hub) issueWorkerSelector(ctx context.Context, tk store.Issue) fleetapi.WorkerSelector {
	sel := h.hintsSelector(ctx, tk.Hints)
	// A project that names a container image runs its issues in one (SYR-4HJ5Q).
	sel.Container = h.projectContainerSpec(ctx, tk.ProjectID) != nil
	// A run that ran out of memory, disk or time asks for a larger machine (SYR-DNFEV).
	h.largerClass(ctx, tk, &sel)
	return sel
}

// hintsSelector maps the machine part of an issue's placement hints onto a
// WorkerSelector (requiresSelector).
func (h *Hub) hintsSelector(ctx context.Context, hints store.IssueHints) fleetapi.WorkerSelector {
	return h.requiresSelector(ctx, fleet.Requires{Machine: hints.Machine, OS: hints.OS, Arch: hints.Arch, GPU: hints.GPU,
		MinRAMGB: hints.MinRAMGB, Tools: hints.Tools})
}

// requiresSelector maps what work requires of a machine (an issue's hints, a domain's
// fleet.Ask) onto a WorkerSelector: os, arch, machine, min_ram_gb, gpu, tools.
func (h *Hub) requiresSelector(ctx context.Context, hints fleet.Requires) fleetapi.WorkerSelector {
	sel := fleetapi.WorkerSelector{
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
	p, ok := h.schedulerPass(ctx)
	if !ok {
		return
	}
	for _, tk := range p.issues {
		// A pause stored while this pass runs wins before the claim and before the send
		// (checked there).
		if ctx.Err() != nil {
			return
		}
		if !p.scheduleIssue(ctx, tk, waits) {
			return
		}
	}
}

// schedulerPass builds the scheduler's issue pass: the autopilot projects that play, their
// dispatchable issues in dispatch order and the fleet. It is false when there is nothing
// to place (the fleet is paused, no project plays, no issue is ready, no machine takes
// work).
func (h *Hub) schedulerPass(ctx context.Context) (*issuePass, bool) {
	if h.fleetPaused(ctx) {
		return nil, false
	}
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return nil, false
	}
	globalOn := h.autopilotGlobal(ctx)
	p := &issuePass{h: h, projects: make(map[string]store.Project, len(projects))}
	for _, proj := range projects {
		if isProjectAutopilotPlaying(proj, globalOn, false, h.directives.ProjectPaused(ctx, proj.ID)) {
			p.projects[proj.ID] = proj
		}
	}
	if len(p.projects) == 0 {
		return nil, false
	}

	// Batch any ready issues missing repo bindings or marked needs_decomposition into a pulse.
	h.scanIssuesAwaitingDecomposition(ctx, p.projects)

	issues, err := h.store.ListDispatchableIssues(ctx, "", 200)
	if err != nil || len(issues) == 0 {
		return nil, false
	}

	// Snapshot the fleet after reading autopilot/issue state so an in-flight scheduler
	// pass kicked before a newer worker registered cannot pair a stale worker snapshot
	// with freshly enabled autopilot or newly ready issues.
	p.fleet, err = h.placementFleet(ctx)
	if err != nil || len(p.fleet.workers) == 0 {
		return nil, false
	}

	saved, _ := h.store.GetAllSettings(ctx)
	p.applySettings(saved)
	p.leaseTTL = h.issueLeaseTTL(ctx)
	p.routingCounts = h.activeRoutingCounts(ctx)

	// Load project issues once per active project that has dispatchable work so
	// ready-queue ordering (dispatch_unit) and epic machine affinity (epic_affinity)
	// are computed deterministically without repeated store scans (SYR-RMP1P).
	p.projIssues = make(map[string][]store.Issue, len(p.projects))
	for _, tk := range issues {
		if _, ok := p.projects[tk.ProjectID]; !ok {
			continue
		}
		if _, loaded := p.projIssues[tk.ProjectID]; !loaded {
			all, _ := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: tk.ProjectID, Limit: 2000})
			p.projIssues[tk.ProjectID] = all
		}
	}
	p.issues = p.order(issues)
	p.epicWorkers = map[string]string{}

	p.caps = h.loadProjectCaps(ctx)
	p.providers = h.loadProviderPass(ctx)
	return p, true
}

// scheduleIssue places and starts tk's run if it can; it is false when a fleet pause
// ends the pass.
func (p *issuePass) scheduleIssue(ctx context.Context, tk store.Issue, waits *[]placementWait) bool {
	h := p.h
	if _, ok := p.projects[tk.ProjectID]; !ok {
		return true
	}
	// The project is at its concurrency cap: the issue waits its turn (SYR-WZGZ6).
	if _, full := p.caps.full(tk.ProjectID); full {
		return true
	}
	resolved, ok := p.bindings(ctx, tk)
	if !ok {
		return true
	}
	r := p.route(ctx, tk)
	if r.wait != nil {
		return true
	}
	pl := p.place(ctx, tk, &r, resolved)
	if pl.providerWait != nil {
		return true
	}
	if !pl.ok {
		*waits = append(*waits, pl.gate.waits()...)
		h.noteWaiting(ctx, "issue:"+tk.ID, pl.workKey, pl.outcome, placementWorkInfo{peak: pl.peak, routing: r.decision,
			dispatchUnit: p.dispatchUnit(tk.ProjectID)})
		return true
	}
	p.resolveOnMachine(ctx, pl.worker, &r)
	if r.wait != nil || r.agent == "" {
		return true
	}
	if h.checkAccountLoggedIn(ctx, pl.worker.ID, r.agent, r.account) != nil {
		return true
	}
	run := &issueRun{tk: tk, route: r, pl: pl, binding: resolved[0].binding}
	switch p.claim(ctx, run) {
	case claimStop:
		return false
	case claimSkip:
		return true
	case claimOK:
	}
	if !p.createRun(ctx, run) {
		return true
	}
	return p.start(ctx, run)
}

// bindings are tk's repo bindings with their repos; false when it has none or one of its
// repos cannot be read.
func (p *issuePass) bindings(ctx context.Context, tk store.Issue) ([]resolvedBinding, bool) {
	bindings, err := p.h.store.ListIssueRepoBindings(ctx, tk.ID)
	if err != nil || len(bindings) == 0 {
		return nil, false
	}
	resolved := make([]resolvedBinding, 0, len(bindings))
	for _, b := range bindings {
		repo, rErr := p.h.store.GetRepo(ctx, b.RepoID)
		if rErr != nil {
			return nil, false
		}
		resolved = append(resolved, resolvedBinding{binding: b, repo: repo})
	}
	return resolved, true
}

// issueRun is one issue's run the scheduler placed, from its claim to its start.
type issueRun struct {
	tk    store.Issue
	route issueRoute
	pl    issuePlacement
	// binding is the issue's first repo binding: the run's repo and branch.
	binding store.IssueRepoBinding

	claimed         store.Issue
	taskID, taskSID string
	chatID, chatSID string
	now             time.Time
	prompt          string
	dispatchUnit    string
	chat            store.ChatSession
	task            store.Task
}

// claimResult is how claiming an issue for its run went.
type claimResult int

const (
	// claimOK: the issue is leased to the run and its dispatch packet compiled.
	claimOK claimResult = iota
	// claimSkip: the issue is left for a later pass.
	claimSkip
	// claimStop: the fleet was paused; the pass ends.
	claimStop
)

// claim reserves the run's ids, leases the issue to it on the chosen machine and compiles
// its dispatch packet into the prompt; a packet that fails releases the issue, and says
// why it waits.
func (p *issuePass) claim(ctx context.Context, run *issueRun) claimResult {
	h, tk, w := p.h, run.tk, run.pl.worker
	var err error
	run.taskID = ids.UUID()
	if run.taskSID, err = h.store.NewSID(ctx, ids.Task); err != nil {
		return claimSkip
	}
	run.chatID = ids.UUID()
	if run.chatSID, err = h.store.NewSID(ctx, ids.Chat); err != nil {
		return claimSkip
	}

	if h.fleetPaused(ctx) {
		return claimStop
	}
	run.now = time.Now().UTC()
	claimedTk, ok, err := h.store.ClaimIssue(ctx, tk.ID, w.ID, run.taskID, run.now, p.leaseTTL)
	if err != nil || !ok {
		return claimSkip
	}
	run.claimed = claimedTk
	run.dispatchUnit = p.dispatchUnit(tk.ProjectID)
	pkt, err := h.CompileDispatchPacket(ctx, claimedTk.ID, PacketOptions{WorkerID: w.ID})
	if err != nil {
		// The issue goes back to ready, and inspect says why it waits.
		h.logger.Warn("compile dispatch packet failed; releasing lease", "issue_id", tk.ID, "err", err)
		_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
		h.noteWaiting(ctx, "issue:"+tk.ID, run.pl.workKey, fleetapi.PlacementOutcome{Rejected: []fleetapi.Rejection{{
			WorkerID: w.ID, WorkerName: w.Name, Reason: "dispatch packet: " + err.Error(),
		}}}, placementWorkInfo{peak: run.pl.peak, routing: run.route.decision, dispatchUnit: run.dispatchUnit})
		return claimSkip
	}
	p.placedEpicWork(run.pl, w.ID)
	h.logPlacement(ctx, "issue:"+tk.ID, run.pl.workKey, "scheduler", w.ID, run.pl.outcome, placementWorkInfo{
		peak:         run.pl.peak,
		dispatchUnit: run.dispatchUnit,
		epicAffinity: run.pl.affinity.explain(w, true),
		routing:      run.route.decision,
	})
	h.notePlaced("issue:" + tk.ID)
	run.prompt = FormatDispatchPrompt(pkt)
	return claimOK
}

// createRun writes the claimed run's chat and task rows; when one cannot be written the
// issue is released (and a written task canceled) and the run is dropped.
func (p *issuePass) createRun(ctx context.Context, run *issueRun) bool {
	h, tk := p.h, run.tk
	run.chat = p.runChat(ctx, run)
	run.task = p.runTask(ctx, run)
	if err := h.store.CreateTask(ctx, run.task); err != nil {
		h.logger.Warn("create task for claimed issue failed; releasing lease", "issue_id", tk.ID, "err", err)
		_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
		return false
	}
	if err := h.store.CreateChatSession(ctx, run.chat); err != nil {
		h.logger.Warn("create chat session for claimed issue failed; releasing lease", "issue_id", tk.ID, "err", err)
		_, _, _ = h.store.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady)
		_, _ = h.store.UpdateTaskStatus(ctx, run.taskID, protocol.TaskStatusCanceled, "chat creation failed", "", nil, cause.Scheduler)
		return false
	}
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, run.chat)
	if run.chat.AccountID != "" {
		p.routingCounts[run.chat.AccountID]++
	}
	if ag := strings.ToLower(strings.TrimSpace(run.chat.Agent)); ag != "" {
		p.routingCounts[ag]++
	}
	return true
}

// runChat is the agent chat the run is sent in, with its approval mode: plan for the plan
// stage, else the one the agent's account takes unless the issue asks for approvals.
func (p *issuePass) runChat(ctx context.Context, run *issueRun) store.ChatSession {
	h, tk, w, r := p.h, run.tk, run.pl.worker, run.route
	cs := store.ChatSession{
		ID:         run.chatID,
		SID:        run.chatSID,
		Title:      run.claimed.SID + ": " + tk.Title,
		Backend:    store.ChatBackendAgent,
		WorkerID:   w.ID,
		Agent:      r.agent,
		Model:      r.model,
		Effort:     r.effort,
		FleetTools: false,
		ProjectID:  tk.ProjectID,
		TaskID:     run.taskID,
		IssueID:    tk.ID,
		Origin:     store.ChatOriginAutopilot,
		Status:     protocol.ChatStatusStarting,
		CreatedAt:  run.now,
		UpdatedAt:  run.now,
		// The account chosen by routing policy or the placement scorer (most quota left; SYR-NCEHE).
		AccountID: textutil.FirstNonBlank(r.account, chosenAccount(run.pl.outcome, w.ID)),
	}
	h.resolveChatTarget(ctx, &cs)
	if r.stage == store.RoutingStagePlan {
		cs.ApprovalMode = protocol.ApprovalModePlan
	} else if h.issueApprovalPolicy(ctx, tk.ID) != store.AutonomyApprovalAsk {
		var acctPtr *protocol.AgentAccount
		if a, ok := h.lookupAccount(ctx, w.ID, cs.Agent, cs.AccountID); ok {
			acctPtr = &a
		}
		if mode := issueApprovalMode(cs.Agent, w.PermissionMode == protocol.PermissionSandboxed, acctPtr); mode != "" {
			cs.ApprovalMode = mode
		}
	}
	h.initNotesCursor(ctx, &cs)
	return cs
}

// runTask is the running task row of the run's chat.
func (p *issuePass) runTask(ctx context.Context, run *issueRun) store.Task {
	tk, b := run.tk, run.binding
	branch := b.TargetBranch
	if branch == "" {
		branch = b.BaseBranch
	}
	orphanPolicy := protocol.OrphanPolicyRequeue
	if tk.OrphanPolicy == store.IssueOrphanPolicyFail {
		orphanPolicy = protocol.OrphanPolicyFail
	}
	startedAt := run.now
	task := store.Task{
		ID:             run.taskID,
		SID:            run.taskSID,
		WorkerID:       run.pl.worker.ID,
		ProjectID:      tk.ProjectID,
		RepoID:         b.RepoID,
		Agent:          run.chat.Agent,
		Model:          run.chat.Model,
		SessionKind:    "chat",
		Branch:         branch,
		Mode:           "chat",
		Origin:         protocol.TaskOriginOrchestrator,
		PermissionMode: p.permMode,
		OrphanPolicy:   orphanPolicy,
		Prompt:         run.prompt,
		Status:         protocol.TaskStatusRunning,
		ParentChatID:   run.chatID,
		Title:          tk.Title,
		IssueID:        tk.ID,
		IssueTitle:     tk.Title,
		Cause:          &cause.Scheduler,
		CreatedAt:      run.now,
		StartedAt:      &startedAt,
	}
	task.WorkKey = p.h.taskWorkKey(ctx, tk.ID, task, "", "")
	return task
}

// start begins the run's attempt and sends the prompt to its chat, then books it as
// started; a pause stored meanwhile (false: the pass ends) or a send that fails undoes
// the run.
func (p *issuePass) start(ctx context.Context, run *issueRun) bool {
	h, tk, w, cs := p.h, run.tk, run.pl.worker, run.chat
	attemptN := h.beginAttempt(ctx, store.Attempt{
		IssueID:   tk.ID,
		TaskID:    run.taskID,
		ChatID:    run.chatID,
		Attempt:   run.claimed.Attempt,
		WorkerID:  w.ID,
		AccountID: cs.AccountID,
		Agent:     cs.Agent,
		Model:     cs.Model,
		QueuedAt:  &run.task.CreatedAt,
		StartedAt: run.task.StartedAt,
	})
	// Fleet pause beats an in-flight pass. The open is the point of no return:
	// a pause stored while the packet was compiled must not still dispatch.
	if h.fleetPaused(ctx) {
		p.undoRun(ctx, run, attemptN, "fleet paused")
		return false
	}
	if err := h.sendAgentChat(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: run.prompt}); err != nil {
		h.logger.Warn("dispatch of issue chat failed; releasing issue back to ready",
			"issue_id", tk.ID, "task_id", run.taskID, "chat_id", run.chatID, "worker_id", w.ID, "err", err)
		p.undoRun(ctx, run, attemptN, "dispatch failed")
		return true
	}
	// The run started: its substitution is noted on its attempt and audited, once. A
	// placement that did not start was undone above and is tried again by a later pass.
	h.recordAttemptSubstitution(ctx, run.taskID, tk.ID, w.ID, cs.Agent, cs.AccountID, run.pl.provider.Substitution, attemptN)

	run.pl.gate.started(w.ID)
	p.caps.started(tk.ProjectID)
	if updatedTask, err := h.store.GetTask(ctx, run.taskID); err == nil {
		h.recordTaskTransition(ctx, updatedTask, "", cause.Scheduler, "placed issue "+run.claimed.SID+" on "+w.Name)
		h.broadcastFleetUpdate(protocol.FleetKindTask, updatedTask)
	}
	h.broadcastFleetUpdate(protocol.FleetKindIssue, run.claimed)
	return true
}

// undoRun takes back a run that did not start: its attempt, the issue's lease (back to
// ready), its task (canceled, saying why) and its chat.
func (p *issuePass) undoRun(ctx context.Context, run *issueRun, attemptN int, why string) {
	h := p.h
	h.abandonAttempt(ctx, run.tk.ID, run.taskID, attemptN)
	_, _, _ = h.store.ReleaseIssue(ctx, run.tk.ID, store.IssueStatusReady)
	_, _ = h.store.UpdateTaskStatus(ctx, run.taskID, protocol.TaskStatusCanceled, why, "", nil, cause.Scheduler)
	h.closeChat(ctx, run.chat.ID)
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
				checkoutPath = h.sessionMoves.Placed(workerID, tk.ID, br.repo.Name)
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
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusDone, store.IssueStatusFailed, store.IssueStatusCanceled:
		fallthrough
	default:
		return fmt.Errorf("issue %s is in status %q and cannot accept a turn", tk.SID, tk.Status)
	}
	cs, err := h.activeIssueChat(ctx, tk)
	if err != nil {
		return err
	}
	if err := h.sendAgentChat(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: text}); err != nil {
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
			_, _ = h.setTaskStatus(ctx, cs.TaskID, protocol.TaskStatusRunning, "", "", nil, cause.Scheduler)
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
			alive = activeChats[cs.ID] || h.stalls.HoldsRun(cs.ID)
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
	r, ok := h.loadIssueRunEvent(ctx, cs, ev)
	if !ok {
		return
	}
	if ev.Kind == protocol.EventSessionReady {
		r.applySessionReady(ctx)
		return
	}
	r.dig = r.digest()
	r.persistDigest(ctx)

	// The user's own session on the issue moves it only when it starts and ends
	// (direct_issue.go): its turns only run and idle its task.
	if r.task != nil && r.task.ParentChatID == cs.ID && isDirectChatSession(*r.task) {
		h.syncDirectChatSession(ctx, cs, *r.task, ev)
		return
	}

	// Only drive issue transitions if this chat belongs to the issue's current run.
	if r.tk.Lease != nil && r.tk.Lease.TaskID != "" && cs.TaskID != "" && r.tk.Lease.TaskID != cs.TaskID {
		return
	}

	switch ev.Kind {
	case protocol.EventElicitation:
		r.onElicitation(ctx)
	case protocol.EventElicitationOK:
		r.onElicitationResolved(ctx)
	case protocol.EventTurnEnd:
		r.onTurnEnd(ctx)
	case protocol.EventError:
		r.onError(ctx)
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventUsage,
		protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob, protocol.EventUserMessage,
		protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// issueRunEvent is one chat event syncIssueFromChatEvent applies to the issue run
// the chat belongs to: the chat, its issue and task, and the event's digest.
type issueRunEvent struct {
	h    *Hub
	cs   store.ChatSession
	ev   protocol.AgentChatEvent
	tk   store.Issue
	task *store.Task
	// dig is the event's digest, or the fallback digest built for it.
	dig *protocol.RunDigest
	// merged is dig with the attempt number and the task's follow-ups merged in;
	// it is what attempts and pulse triggers record.
	merged *protocol.RunDigest
}

// loadIssueRunEvent loads the issue and task an issue run's chat names; it reports
// false for chats that are not an issue's run (no issue, question chats,
// cross-reviewers) or whose issue is gone.
func (h *Hub) loadIssueRunEvent(ctx context.Context, cs store.ChatSession, ev protocol.AgentChatEvent) (*issueRunEvent, bool) {
	// A cross-reviewer's chat names its issue but is not the issue's run: its turn
	// end is the verdict (onCrossReviewEvent), not the run's end.
	if cs.IssueID == "" || cs.QuestionID != "" || cs.Origin == store.ChatOriginReview {
		return nil, false
	}
	tk, err := h.store.GetIssue(ctx, cs.IssueID)
	if err != nil {
		return nil, false
	}
	r := &issueRunEvent{h: h, cs: cs, ev: ev, tk: tk}
	if cs.TaskID != "" {
		if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil {
			r.task = &t
		}
	}
	return r, true
}

// applySessionReady persists the workdir and checkouts the daemon provisioned on the
// chat and its task.
func (r *issueRunEvent) applySessionReady(ctx context.Context) {
	h, cs, ev, task := r.h, r.cs, r.ev, r.task
	if ev.Workdir != "" && cs.Cwd != ev.Workdir {
		cs.Cwd = ev.Workdir
		_ = h.store.UpdateChatSession(ctx, cs)
	}
	if task == nil {
		return
	}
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

// digest returns the event's digest, or for hub-generated elicitations (ask_user)
// and errors syred did not attach one to, a fallback digest built from the event.
func (r *issueRunEvent) digest() *protocol.RunDigest {
	ev, tk, cs := r.ev, r.tk, r.cs
	if ev.Digest != nil || r.task == nil {
		return ev.Digest
	}
	switch ev.Kind {
	case protocol.EventElicitation:
		if ev.Elicitation != nil {
			return &protocol.RunDigest{
				IssueSID: tk.SID,
				Status:   protocol.DigestStatusAwaitingDecision,
				Agent:    cs.Agent,
				Model:    cs.Model,
				Question: &protocol.DigestQuestion{Text: protocol.FormatElicitationText(ev.Elicitation)},
			}
		}
	case protocol.EventError:
		if ev.Error != nil && ev.Error.Kind == protocol.ErrKindConflict {
			return &protocol.RunDigest{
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
			return &protocol.RunDigest{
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
	return nil
}

// persistDigest sets merged from dig (the issue's attempt number, the task's
// follow-ups and direct-chat changes) and stores it on the task.
func (r *issueRunEvent) persistDigest(ctx context.Context) {
	if r.dig == nil {
		return
	}
	d := *r.dig
	// The issue counter names the attempt. The worker's per-turn count
	// climbs on follow-ups that stay on the same attempt row.
	d.Attempt = max(r.tk.Attempt, 1)
	if r.task != nil {
		mergeTaskFollowupsIntoDigest(&d, r.task.Followups)
		keepDirectChatChanges(*r.task, &d)
		if b, err := json.Marshal(&d, protocol.JSONOptions); err == nil {
			_ = r.h.store.UpdateTaskDigest(ctx, r.task.ID, string(b))
		}
	}
	r.merged = &d
}

// summary is the digest's summary, the text a finished task records.
func (r *issueRunEvent) summary() string {
	if r.dig == nil {
		return ""
	}
	return r.dig.Summary
}

// setTaskStatusIfLive moves the run's task to status unless it has none or it has
// already ended.
func (r *issueRunEvent) setTaskStatusIfLive(ctx context.Context, status protocol.TaskStatus, msg string, code *int) {
	if r.task != nil && !protocol.IsTerminalTaskStatus(r.task.Status) {
		_, _ = r.h.setTaskStatus(ctx, r.task.ID, status, msg, "", code, cause.Scheduler)
	}
}

// onElicitation moves a running issue to awaiting_decision, records the attempt as
// awaiting a decision and the task as waiting for input.
func (r *issueRunEvent) onElicitation(ctx context.Context) {
	h, tk, cs := r.h, r.tk, r.cs
	if tk.Status == store.IssueStatusRunning || tk.Status == store.IssueStatusAwaitingDecision {
		if tk.Status == store.IssueStatusRunning {
			if updated, ok := h.moveRunIssue(ctx, tk.ID, cs.TaskID, store.IssueStatusRunning, store.IssueStatusAwaitingDecision); ok {
				h.pulseIssueTransition(ctx, updated, r.task, r.merged, "question")
			}
		}
		h.finishIssueAttempt(ctx, tk, cs, r.task, r.merged, store.AttemptAwaitingDecision, "", nil, 0)
	}
	r.setTaskStatusIfLive(ctx, protocol.TaskStatusWaitingInput, "", nil)
}

// onElicitationResolved moves an issue awaiting a decision, and its waiting task,
// back to running.
func (r *issueRunEvent) onElicitationResolved(ctx context.Context) {
	h, tk, task := r.h, r.tk, r.task
	if tk.Status == store.IssueStatusAwaitingDecision {
		h.moveRunIssue(ctx, tk.ID, r.cs.TaskID, store.IssueStatusAwaitingDecision, store.IssueStatusRunning)
	}
	if task != nil && task.Status == protocol.TaskStatusWaitingInput {
		_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusRunning, "", "", nil, cause.Scheduler)
	}
}

// onTurnEnd ends a live run's turn by its stop reason: cancelled, errored, or done
// (which may retry a failed verify, wait on a declared wait_for, or go to review).
func (r *issueRunEvent) onTurnEnd(ctx context.Context) {
	tk, ev := r.tk, r.ev
	if tk.Status != store.IssueStatusRunning && tk.Status != store.IssueStatusAwaitingDecision {
		return
	}
	if ev.StopReason == protocol.StopCancelled && r.h.stalls.Interrupted(r.cs.ID, ev.TurnID) {
		// Syre interrupted the turn (stall handling): the run goes on with its note.
		return
	}
	switch ev.StopReason {
	case protocol.StopCancelled:
		r.turnCancelled(ctx)
	case "error":
		r.turnErrored(ctx)
	case protocol.StopEndTurn, protocol.StopMaxTokens, protocol.StopMaxTurns, protocol.StopRefusal, protocol.StopInferredIdle, "":
		r.turnDone(ctx)
	}
}

// turnCancelled records the attempt canceled, releases the issue as canceled and
// closes the chat.
func (r *issueRunEvent) turnCancelled(ctx context.Context) {
	h, tk, cs := r.h, r.tk, r.cs
	h.finishIssueAttempt(ctx, tk, cs, r.task, r.merged, store.AttemptCanceled, protocol.ErrKindCanceled, nil, 0)
	if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusCanceled); err == nil && changed {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		h.checkProjectBoardIdle(ctx, updated.ProjectID)
	}
	r.setTaskStatusIfLive(ctx, protocol.TaskStatusCanceled, r.summary(), nil)
	h.closeChat(ctx, cs.ID)
}

// turnErrored records the attempt failed, releases the issue as failed and closes
// the chat.
func (r *issueRunEvent) turnErrored(ctx context.Context) {
	h, tk, cs := r.h, r.tk, r.cs
	errCode := 1
	h.finishIssueAttempt(ctx, tk, cs, r.task, r.merged, store.AttemptFailed, "", &errCode, 0)
	if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusFailed); err == nil && changed {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		h.pulseIssueTransition(ctx, updated, r.task, r.merged, protocol.ErrKindAgentError)
	}
	code := 1
	r.setTaskStatusIfLive(ctx, protocol.TaskStatusFailed, r.summary(), &code)
	h.closeChat(ctx, cs.ID)
}

// turnDone handles a turn that ended normally: a chat awaiting a decision or held
// for a declared wait_for stays open, a failed verify retries or ends the run, and
// otherwise the run goes to cross-review or completes.
func (r *issueRunEvent) turnDone(ctx context.Context) {
	h := r.h
	if r.cs.Status == protocol.ChatStatusAwaitingDecision {
		return
	}
	if h.stalls.HoldsRun(r.cs.ID) {
		// The session declared wait_for and ended its turn: Syre waits and wakes it,
		// and the run (lease, slots) stays open meanwhile.
		return
	}
	if isVerifyFailureDigest(r.dig) {
		r.verifyFailed(ctx)
		return
	}
	// Optional cross-agent review before the issue reaches review (crossreview.go).
	if h.maybeStartCrossReview(ctx, r.tk, r.cs, r.task, r.merged, r.summary()) {
		return
	}
	h.completeIssueRun(ctx, r.tk, r.cs, r.task, r.merged, r.summary())
}

// verifyFailed records the failed verify attempt and, while the retry budget lasts,
// sends a self-repair turn; once it is spent (or the repair turn cannot be sent)
// the issue escalates to awaiting_decision or fails.
func (r *issueRunEvent) verifyFailed(ctx context.Context) {
	h, dig := r.h, r.dig
	retryLimit, escalateOnBlocker := h.issueAutonomy(ctx, r.tk)
	currentAttempt := max(r.tk.Attempt, 1)
	if dig != nil && dig.Attempt > currentAttempt {
		currentAttempt = dig.Attempt
	}
	exitCode := 1
	if dig != nil && dig.Verify != nil && dig.Verify.Exit != 0 {
		exitCode = dig.Verify.Exit
	}
	h.finishIssueAttempt(ctx, r.tk, r.cs, r.task, r.merged, store.AttemptFailed, protocol.ErrKindVerify, &exitCode, currentAttempt)
	// Attempts the guardrails shed were not the work failing: they do not
	// spend the retry budget.
	if currentAttempt-h.issueShedCount(ctx, r.tk.ID) < retryLimit && r.sendVerifyRepair(ctx, currentAttempt, retryLimit) {
		return
	}
	// Retries exhausted (or repair dispatch failed). The failed row was
	// recorded above; exitCode is the verify command's exit.
	next := store.IssueStatusFailed
	if escalateOnBlocker {
		next = store.IssueStatusAwaitingDecision
	}
	if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, r.tk.ID, r.cs.TaskID, next); err == nil && changed {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		h.pulseIssueTransition(ctx, updated, r.task, r.merged, protocol.ErrKindVerify)
		h.kickScheduler()
	}
	if escalateOnBlocker {
		r.setTaskStatusIfLive(ctx, protocol.TaskStatusWaitingInput, r.summary(), &exitCode)
		return
	}
	r.setTaskStatusIfLive(ctx, protocol.TaskStatusFailed, r.summary(), &exitCode)
	h.closeChat(ctx, r.cs.ID)
}

// sendVerifyRepair bumps the issue's attempt, opens the next attempt row and sends
// the self-repair turn; it reports false (abandoning the row) when the turn could
// not be sent.
func (r *issueRunEvent) sendVerifyRepair(ctx context.Context, currentAttempt, retryLimit int) bool {
	h, cs, task := r.h, r.cs, r.task
	r.tk.Attempt = currentAttempt + 1
	if updated, _, uErr := store.MutateIssue(ctx, h.store, r.tk.ID, func(cur *store.Issue) (bool, error) {
		cur.Attempt = r.tk.Attempt
		return true, nil
	}); uErr == nil {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	}
	repairN := 0
	if task != nil {
		repairN = h.beginAttempt(ctx, store.Attempt{
			IssueID:   r.tk.ID,
			TaskID:    task.ID,
			ChatID:    cs.ID,
			Attempt:   r.tk.Attempt,
			WorkerID:  cs.WorkerID,
			AccountID: cs.AccountID,
			Agent:     cs.Agent,
			Model:     cs.Model,
		})
	}
	repairPrompt := formatVerifyRepairPrompt(currentAttempt, retryLimit, r.dig)
	sErr := h.SendIssueTurn(ctx, r.tk.ID, repairPrompt)
	if sErr == nil {
		return true
	}
	if task != nil {
		h.abandonAttempt(ctx, r.tk.ID, task.ID, repairN)
	}
	h.logger.Warn("self-repair turn dispatch failed; escalating issue",
		"issue_id", r.tk.ID, "issue_sid", r.tk.SID, "attempt", currentAttempt, "err", sErr)
	return false
}

// onError ends a live run on an agent error: a conflict waits for a decision, a
// memory-pressure shed requeues through handleIssueShed, and anything else fails
// the attempt and retries or fails the issue by its category.
func (r *issueRunEvent) onError(ctx context.Context) {
	h, tk, ev := r.h, r.tk, r.ev
	if tk.Status != store.IssueStatusRunning && tk.Status != store.IssueStatusAwaitingDecision {
		return
	}
	if ev.Error != nil && ev.Error.Kind == protocol.ErrKindConflict {
		r.errorConflict(ctx)
		return
	}
	if ev.Error != nil && ev.Error.Kind == protocol.ErrKindMemoryPressureShed {
		h.handleIssueShed(ctx, tk, r.cs, r.task, r.merged, ev.Error)
		return
	}
	r.errorFailed(ctx)
}

// errorConflict records a conflicted attempt, releases the issue to
// awaiting_decision and closes the chat.
func (r *issueRunEvent) errorConflict(ctx context.Context) {
	h, tk, cs := r.h, r.tk, r.cs
	errCode := 1
	h.finishIssueAttempt(ctx, tk, cs, r.task, r.merged, store.AttemptAwaitingDecision, protocol.ErrKindConflict, &errCode, 0)
	if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, store.IssueStatusAwaitingDecision); err == nil && changed {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		h.pulseIssueTransition(ctx, updated, r.task, r.merged, protocol.ErrKindConflict)
		h.kickScheduler()
	}
	if r.task != nil {
		_, _ = h.setTaskStatus(ctx, r.task.ID, protocol.TaskStatusWaitingInput, r.ev.Error.Message, "", &errCode, cause.Scheduler)
	}
	h.closeChat(ctx, cs.ID)
}

// errorFailed records the failed attempt under its failure category, releases the
// issue to the status retryOutcome picks (ready retries) and closes the chat.
func (r *issueRunEvent) errorFailed(ctx context.Context) {
	h, tk, cs, ev := r.h, r.tk, r.cs, r.ev
	errCode := 1
	if ev.Error != nil && ev.Error.ExitCode != nil {
		errCode = *ev.Error.ExitCode
	}
	// What failed decides what happens next (SYR-DNFEV): the classifier's category
	// when the digest has one, else the error's kind.
	var category protocol.ErrorKind
	if r.merged != nil && r.merged.Failure != nil {
		category = r.merged.Failure.Category
	}
	if category == "" && ev.Error != nil {
		category = ev.Error.Kind
	}
	if category == "" || category == protocol.ErrKindExit || category == protocol.ErrKindOther {
		category = protocol.ErrKindAgentError
	}
	h.finishIssueAttempt(ctx, tk, cs, r.task, r.merged, store.AttemptFailed, category, &errCode, 0)
	next, note := h.retryOutcome(ctx, tk, category)
	pulseKind := category
	if next == store.IssueStatusFailed && pulseKind != protocol.ErrKindAgentError {
		pulseKind = protocol.ErrKindAgentError
	}
	if updated, changed, err := h.store.ReleaseIssueFromTask(ctx, tk.ID, cs.TaskID, next); err == nil && changed {
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		if next != store.IssueStatusReady {
			h.pulseIssueTransition(ctx, updated, r.task, r.merged, pulseKind)
		}
	}
	if next == store.IssueStatusReady {
		h.logger.Info("issue run failed; retrying", "issue_id", tk.ID, "issue_sid", tk.SID, "category", category)
		h.kickScheduler()
	}
	if r.task != nil {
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
		_, _ = h.setTaskStatus(ctx, r.task.ID, protocol.TaskStatusFailed, msg, "", code, cause.Scheduler)
	}
	h.closeChat(ctx, cs.ID)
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
			_, _ = h.setTaskStatus(ctx, ex.TaskID, protocol.TaskStatusFailed, "issue lease expired", "", &code, cause.Reaper)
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
	return h.breakIssueLease(ctx, issueID, store.IssueStatusReady, audit.IssueRequeue, "requeue", note, 0)
}

// CancelIssue breaks any active lease on issueID, moves it to canceled, cancels its
// running task (if any), and records an attributed audit + fleet timeline entry.
func (h *Hub) CancelIssue(ctx context.Context, issueID, note string) (store.Issue, error) {
	return h.CancelIssueWithGrace(ctx, issueID, note, protocol.DefaultStopGraceS)
}

// CancelIssueWithGrace gracefully stops an issue's chat(s) and leased task with graceS
// before moving it to canceled, with audit attribution and batched orchestrator fleet events.
func (h *Hub) CancelIssueWithGrace(ctx context.Context, issueID, note string, graceS int) (store.Issue, error) {
	return h.breakIssueLease(ctx, issueID, store.IssueStatusCanceled, audit.IssueCancel, "cancel", note, protocol.NormalizeStopGraceS(graceS))
}

func (h *Hub) breakIssueLease(ctx context.Context, issueID string, nextStatus store.IssueStatus, auditAction, verb, note string, graceS int) (store.Issue, error) {
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return store.Issue{}, err
	}
	causedBy := cause.From(ctx)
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

	h.stopIssueRun(ctx, tk.ID, priorTaskID, graceS, causedBy, "issue "+verb+"d")

	msg := fmt.Sprintf("%s %sd issue %s (%s)", textutil.Capitalize(cause.DescribeActor(causedBy)), verb, tk.SID, tk.Title)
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
		MetaJSON: audit.Meta(meta),
	})
	h.recordIntervention(ctx, causedBy, auditAction, priorWorkerID, priorTaskID, "", msg)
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
func (h *Hub) stopIssueRun(ctx context.Context, issueID, taskID string, graceS int, causedBy store.Cause, summary string) {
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
	h.setPendingCause(taskID, protocol.TaskStatusCanceled, causedBy)
	var sent bool
	if graceS > 0 {
		sent = h.SendCancelWithGrace(taskID, graceS)
	} else {
		sent = h.SendCancel(taskID)
	}
	if !sent {
		_, _ = h.setTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, summary, "", nil, causedBy)
	}
}

// errIssueLeasedMeanwhile is setIssueStatus's signal that a run claimed the issue
// between its read and its write.
var errIssueLeasedMeanwhile = errors.New("issue was leased meanwhile")

// isRunStatus reports whether status is one a run works in, keeping its lease.
func isRunStatus(status store.IssueStatus) bool {
	return status == store.IssueStatusRunning || status == store.IssueStatusAwaitingDecision
}

// setIssueStatus changes issue issueID's status. It is the one way the issue bus
// (issue_transition), manage_work and the REST API change it. A status a run works in
// (running, awaiting_decision) keeps the issue's lease. Any other status ends the run
// that holds it: the lease is released and, unless byRun (the run itself moved its
// issue), the run's task is canceled and its chats closed. It then does what the new
// status asks for (issueStatusChanged). Callers check who may move a leased issue.
func (h *Hub) setIssueStatus(ctx context.Context, issueID string, next store.IssueStatus, byRun bool) (store.Issue, error) {
	if !store.ValidIssueStatus(next) {
		return store.Issue{}, fmt.Errorf("%w: unknown status %q (valid: %s)", store.ErrInvalidWork, next, joinEnum(store.IssueStatuses))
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
			h.stopIssueRun(ctx, issueID, taskID, 0, cause.From(ctx), "issue moved to "+string(next))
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
func (h *Hub) issueStatusChanged(ctx context.Context, prior store.IssueStatus, updated store.Issue, byRun bool) {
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
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning:
	}
	switch updated.Status {
	case store.IssueStatusReady, store.IssueStatusDone, store.IssueStatusReview:
		h.kickScheduler()
	case store.IssueStatusBacklog, store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusFailed, store.IssueStatusCanceled:
	}
}

// setUnleasedIssueStatus moves an issue that holds no lease to status: it saves and
// broadcasts it, raises the issue's pulse trigger and wakes the scheduler. It is how a
// run that isn't (or is no longer) leased moves its issue: a follow-up turn from
// review, and a direct session ending (direct_issue.go).
func (h *Hub) setUnleasedIssueStatus(ctx context.Context, tk store.Issue, status store.IssueStatus, task *store.Task, dig *protocol.RunDigest, pulseKind protocol.ErrorKind) (store.Issue, bool) {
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
func (h *Hub) mutateUnleasedIssue(ctx context.Context, issueID string, status store.IssueStatus) (store.Issue, bool, error) {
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
func (h *Hub) moveRunIssue(ctx context.Context, issueID, taskID string, from, to store.IssueStatus) (store.Issue, bool) {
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
	}
	if task != nil {
		code := 0
		_, _ = h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCompleted, summary, "", &code, cause.Scheduler)
	}
}
