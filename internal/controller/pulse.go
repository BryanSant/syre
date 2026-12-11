package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// pulsePart is the Hub state of pulse and delivery: the batches of fleet events and
// autopilot triggers for orchestrators.
type pulsePart struct {
	// delivery batches fleet events for the orchestrator chat (see delivery.go).
	delivery deliveryState
	// pulse batches actionable autopilot/board triggers for orchestrators (see pulse.go).
	pulse         pulseState
	autopilot     autopilotRuntimeState
	PulseDebounce time.Duration
	pulseNow      func() time.Time
}

// init sets the pulse clock.
func (p *pulsePart) init() { p.pulseNow = time.Now }

const (
	pulseDebounceSetting        = "pulse_debounce_seconds"
	defaultPulseDebounceSeconds = 20
	minPulseDebounceSeconds     = 1
	maxPulseDebounceSeconds     = 3600

	needsDecompositionLabel = "needs_decomposition"
)

type pulseState struct {
	// deliverMu serializes deliverPulses: a delivery reads the cursor, builds the pulse
	// and only then moves the cursor, so two at once would send the same triggers twice.
	deliverMu        sync.Mutex
	mu               sync.Mutex
	pending          bool
	latest           string
	mcpCursor        int64
	mcpServers       []*mcp.Server
	decomposedPulsed map[string]bool
	// idleMu makes checkProjectBoardIdle one step: reading the project's Play, looking at
	// its board and turning Play off. The stored Play is the only record that a project
	// was finished, so a second check always sees it.
	idleMu           sync.Mutex
	issueCreatorChat map[string]string          // issueID -> chatID that created/updated it via MCP
	deferredDecomp   map[string]map[string]bool // chatID -> set of issueIDs deferred while mid-turn
	issuePulsedTask  map[string]time.Time       // taskID -> last issue-transition pulse time (dedupes task pulse)
}

// pulseTriggerMeta is stored in FleetEvent.MetaJSON for EventKindPulse rows.
type pulseTriggerMeta struct {
	Kind          protocol.PulseTriggerKind `json:"kind"`
	ProjectID     string                    `json:"project_id,omitempty"`
	ProjectName   string                    `json:"project_name,omitempty"`
	IssueID       string                    `json:"issue_id,omitempty"`
	IssueSID      string                    `json:"issue_sid,omitempty"`
	UnblockedSIDs []string                  `json:"unblocked_sids,omitempty"`
	Followups     int                       `json:"followups,omitzero"`
	Category      protocol.ErrorKind        `json:"category,omitempty"`
	Summary       string                    `json:"summary,omitempty"`
	ProjectLevel  bool                      `json:"project_level,omitzero"`
	Autopilot     bool                      `json:"autopilot,omitzero"`
}

func (h *Hub) pulseClock() time.Time {
	if h.pulseNow != nil {
		return h.pulseNow()
	}
	return time.Now()
}

// pulseDebounce returns the configured board pulse debounce window
// (Hub override -> controller setting pulse_debounce_seconds -> 20s default).
func (h *Hub) pulseDebounce(ctx context.Context) time.Duration {
	if h.PulseDebounce > 0 {
		return h.PulseDebounce
	}
	if raw, _, err := h.store.GetSetting(ctx, pulseDebounceSetting); err == nil {
		if raw = strings.TrimSpace(raw); raw != "" {
			if sec, err := strconv.Atoi(raw); err == nil && sec >= minPulseDebounceSeconds && sec <= maxPulseDebounceSeconds {
				return time.Duration(sec) * time.Second
			}
		}
	}
	return time.Duration(defaultPulseDebounceSeconds) * time.Second
}

func (h *Hub) schedulePulseDelivery() {
	h.pulse.mu.Lock()
	if h.pulse.pending {
		h.pulse.mu.Unlock()
		return
	}
	h.pulse.pending = true
	h.pulse.mu.Unlock()

	started := h.goBackground(func(ctx context.Context) {
		t := time.NewTimer(h.pulseDebounce(ctx))
		defer t.Stop()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h.pulse.mu.Lock()
		h.pulse.pending = false
		h.pulse.mu.Unlock()
		h.deliverPulses(ctx)
	})
	if !started {
		h.pulse.mu.Lock()
		h.pulse.pending = false
		h.pulse.mu.Unlock()
	}
}

// RegisterPulseMCPServer registers an external MCP server to receive pulse notifications
// (notifications/message and notifications/resources/updated for syre://pulse).
func (h *Hub) RegisterPulseMCPServer(srv *mcp.Server) {
	if srv == nil {
		return
	}
	h.pulse.mu.Lock()
	defer h.pulse.mu.Unlock()
	if !slices.Contains(h.pulse.mcpServers, srv) {
		h.pulse.mcpServers = append(h.pulse.mcpServers, srv)
	}
}

// LatestPulse returns the most recently emitted board pulse, or a live snapshot when no
// pulse has been emitted yet.
func (h *Hub) LatestPulse(ctx context.Context) (string, error) {
	h.pulse.mu.Lock()
	latest := h.pulse.latest
	h.pulse.mu.Unlock()
	if latest != "" {
		return latest, nil
	}
	return h.buildBoardPulse(ctx, nil).Text(), nil
}

// LatestPulse returns the latest board pulse for MCP resource reads.
func (s *FleetService) LatestPulse(ctx context.Context) (string, error) {
	return s.hub.LatestPulse(ctx)
}

// RegisterPulseMCPServer registers an external MCP server for pulse push notifications.
func (s *FleetService) RegisterPulseMCPServer(srv *mcp.Server) {
	s.hub.RegisterPulseMCPServer(srv)
}

// restorePulseCursor starts the external MCP orchestrators' cursor at the newest pulse
// trigger already stored, so the first pulse after a hub restart carries only what
// happened since, not up to 200 old triggers.
func (h *Hub) restorePulseCursor(ctx context.Context) {
	evs, err := h.store.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 1})
	if err != nil || len(evs) == 0 {
		return
	}
	h.pulse.mu.Lock()
	h.pulse.mcpCursor = max(h.pulse.mcpCursor, evs[0].ID)
	h.pulse.mu.Unlock()
}

// recordPulseTrigger persists an actionable pulse trigger as a FleetEvent(kind="pulse")
// and schedules debounced delivery.
func (h *Hub) recordPulseTrigger(ctx context.Context, meta pulseTriggerMeta, workerID, taskID, chatID string) {
	if h == nil || h.store == nil {
		return
	}
	summary := formatPulseTriggerSummary(meta)
	b, err := json.Marshal(meta, protocol.JSONOptions)
	if err != nil {
		return
	}
	pctx := cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "pulse", Confidence: store.ConfidenceCertain})
	h.recordFleetEvent(pctx, store.FleetEvent{
		Kind:     store.EventKindPulse,
		Action:   string(meta.Kind),
		WorkerID: workerID,
		TaskID:   taskID,
		ChatID:   chatID,
		Summary:  summary,
		MetaJSON: string(b),
	})
}

func formatPulseTriggerSummary(m pulseTriggerMeta) string {
	return string(protocol.BoardPulse{
		Triggers: []protocol.PulseTrigger{metaToProtocolTrigger(m)},
	}.Triggers[0].Kind) + ": " + m.IssueSID + " " + m.Summary
}

func parsePulseMeta(e store.FleetEvent) (pulseTriggerMeta, bool) {
	if e.Kind != store.EventKindPulse || e.MetaJSON == "" {
		return pulseTriggerMeta{}, false
	}
	var m pulseTriggerMeta
	if err := json.Unmarshal([]byte(e.MetaJSON), &m, protocol.JSONOptions); err != nil {
		return pulseTriggerMeta{}, false
	}
	return m, true
}

func metaToProtocolTrigger(m pulseTriggerMeta) protocol.PulseTrigger {
	return protocol.PulseTrigger{
		Kind:          m.Kind,
		IssueSID:      m.IssueSID,
		UnblockedSIDs: m.UnblockedSIDs,
		Followups:     m.Followups,
		Category:      m.Category,
		Project:       m.ProjectName,
		Summary:       m.Summary,
	}
}

// pulseIssueTransition records a pulse trigger when an issue transitions to an actionable
// state (review, failed, awaiting_decision) or has followups in its digest, and checks whether the
// project's autopilot board went idle.
func (h *Hub) pulseIssueTransition(ctx context.Context, tk store.Issue, task *store.Task, dig *protocol.RunDigest, fallbackCategory protocol.ErrorKind) {
	if h == nil || h.store == nil {
		return
	}
	var proj store.Project
	if tk.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			proj = p
		}
	}

	followups := 0
	if dig != nil {
		followups = len(dig.Followups)
	} else if task != nil {
		followups = len(task.Followups)
	}
	// With expand_scope off, followups need no judgment: file them to the backlog under
	// the same parent and keep them out of the pulse. With it on, the Orchestrator triages.
	if followups > 0 && !h.issueExpandScope(ctx, tk, proj) {
		h.fileFollowupsToBacklog(ctx, tk, task, dig)
		followups = 0
	}

	var workerID, taskID string
	if task != nil {
		workerID = task.WorkerID
		taskID = task.ID
	} else if tk.Lease != nil {
		workerID = tk.Lease.WorkerID
		taskID = tk.Lease.TaskID
	}

	var kind protocol.PulseTriggerKind
	var category protocol.ErrorKind
	var summary string
	var unblocked []string
	switch tk.Status {
	case store.IssueStatusReview:
		kind = protocol.PulseTriggerReview
		unblocked = h.unblockedIssueSIDs(ctx, tk.ID, proj)
	case store.IssueStatusFailed:
		kind = protocol.PulseTriggerFailed
		if dig != nil && dig.Failure != nil && dig.Failure.Category != "" {
			category = dig.Failure.Category
		} else {
			category = fallbackCategory
		}
	case store.IssueStatusAwaitingDecision:
		kind = protocol.PulseTriggerAwaitingDecision
		if dig != nil && dig.Question != nil && strings.TrimSpace(dig.Question.Text) != "" {
			summary = protocol.FormatPulseAwaitingDecisionExcerpt(dig.Question.Text)
		}
		if dig != nil && dig.Failure != nil && dig.Failure.Category != "" {
			category = dig.Failure.Category
		} else {
			category = fallbackCategory
		}
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusDone, store.IssueStatusCanceled:
		fallthrough
	default:
		if followups > 0 {
			kind = protocol.PulseTriggerFollowups
		}
	}

	globalOn := h.autopilotGlobal(ctx)
	fleetPaused := h.fleetPaused(ctx)
	projectPlaying := isProjectAutopilotPlaying(proj, globalOn, fleetPaused, h.directives.ProjectPaused(ctx, proj.ID))

	// An item of a dispatch batch (batch_barrier.go): its routine review waits for the
	// batch; a failure, a question and followups to triage are told now.
	ref := batchItemRef{TaskID: taskID, IssueID: tk.ID}
	var batchTold *batchCompletion
	switch tk.Status {
	case store.IssueStatusReview, store.IssueStatusDone:
		var member bool
		if member, batchTold = h.batches.Settle(ref, batchDone, batchLine(tk.SID, tk.Title)); member && kind == protocol.PulseTriggerReview && followups == 0 {
			kind = ""
			h.markIssuePulsedTask(taskID)
		}
	case store.IssueStatusFailed:
		_, batchTold = h.batches.Settle(ref, batchFailed, batchLine(tk.SID, tk.Title))
	case store.IssueStatusCanceled, store.IssueStatusBacklog:
		// Canceled, or taken off the board: nothing more comes from it.
		_, batchTold = h.batches.Settle(ref, batchGone, batchLine(tk.SID, tk.Title))
	case store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusAwaitingDecision:
	}
	if kind != "" {
		if taskID != "" {
			h.markIssuePulsedTask(taskID)
		}
		if note := h.batches.Progress(ref); note != "" {
			summary = strings.TrimPrefix(summary+" · "+note, " · ")
		}
		h.recordPulseTrigger(ctx, pulseTriggerMeta{
			Kind:          kind,
			ProjectID:     tk.ProjectID,
			ProjectName:   proj.Name,
			IssueID:       tk.ID,
			IssueSID:      tk.SID,
			UnblockedSIDs: unblocked,
			Followups:     followups,
			Category:      category,
			Summary:       summary,
			Autopilot:     projectPlaying,
		}, workerID, taskID, "")
	}
	h.pulseBatchSettled(ctx, batchTold, tk.ProjectID, proj.Name, workerID)

	if projectPlaying && tk.Status != store.IssueStatusRunning && tk.Status != store.IssueStatusAwaitingDecision {
		h.checkProjectBoardIdle(ctx, tk.ProjectID)
	}
}

func (h *Hub) markIssuePulsedTask(taskID string) {
	if taskID == "" {
		return
	}
	now := time.Now()
	h.pulse.mu.Lock()
	if h.pulse.issuePulsedTask == nil {
		h.pulse.issuePulsedTask = map[string]time.Time{}
	}
	h.pulse.issuePulsedTask[taskID] = now
	if len(h.pulse.issuePulsedTask) > 256 {
		cutoff := now.Add(-time.Hour)
		for id, ts := range h.pulse.issuePulsedTask {
			if ts.Before(cutoff) {
				delete(h.pulse.issuePulsedTask, id)
			}
		}
	}
	h.pulse.mu.Unlock()
}

func (h *Hub) wasIssuePulsedTask(ctx context.Context, taskID string) bool {
	if taskID == "" {
		return false
	}
	// The issue's pulse covers the task transition that follows it, however long the
	// hub took in between (a busy hub, or a zero pulse debounce, used to let the task
	// pulse through as a duplicate). The mark is spent on that one transition; the age
	// bound only keeps a mark no transition followed from hiding a much later one.
	window := max(h.pulseDebounce(ctx), issuePulseCoversTask)
	h.pulse.mu.Lock()
	ts, ok := h.pulse.issuePulsedTask[taskID]
	delete(h.pulse.issuePulsedTask, taskID)
	h.pulse.mu.Unlock()
	return ok && time.Since(ts) < window
}

// issuePulseCoversTask is the least time an issue's pulse stands in for the transition
// of its task that follows it.
const issuePulseCoversTask = time.Minute

// isOwnSessionRun reports whether t is an Autopilot run: its parent chat is the agent
// chat it runs in (issue_leases.go), so the lease flow moves its issue and pulses for
// it. A task the Orchestrator dispatched names the Orchestrator's chat instead.
func (h *Hub) isOwnSessionRun(ctx context.Context, t store.Task) bool {
	if t.ParentChatID == "" {
		return false
	}
	cs, err := h.store.GetChatSession(ctx, t.ParentChatID)
	return err == nil && cs.TaskID == t.ID
}

// startOrchestratorIssueTask moves an unleased ready issue to running when a non-direct
// task linked to it starts or is assigned. Autopilot runs are left to the lease flow.
func (h *Hub) startOrchestratorIssueTask(ctx context.Context, t store.Task) {
	if h == nil || h.store == nil || t.IssueID == "" || isDirectIssueSession(t) || h.isOwnSessionRun(ctx, t) {
		return
	}
	tk, err := h.store.GetIssue(ctx, t.IssueID)
	if err != nil || tk.Lease != nil || tk.Status != store.IssueStatusReady {
		return
	}
	tk.Status = store.IssueStatusRunning
	updated, err := h.store.UpdateIssue(ctx, tk)
	if err != nil {
		return
	}
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
}

// finishOrchestratorIssueTask transitions an unleased issue linked to a non-direct task
// when that task finishes (completed -> review, failed -> failed) and emits an issue
// pulse via setUnleasedIssueStatus. It returns true when it transitioned the issue.
// Autopilot runs are left to the lease flow, which may already have put the issue back
// to ready for a retry.
func (h *Hub) finishOrchestratorIssueTask(ctx context.Context, t store.Task) bool {
	if h == nil || h.store == nil || t.IssueID == "" || isDirectIssueSession(t) || h.isOwnSessionRun(ctx, t) {
		return false
	}
	if t.Status != protocol.TaskStatusCompleted && t.Status != protocol.TaskStatusFailed {
		return false
	}
	tk, err := h.store.GetIssue(ctx, t.IssueID)
	if err != nil || tk.Lease != nil {
		return false
	}
	if tk.Status != store.IssueStatusRunning && tk.Status != store.IssueStatusReady && tk.Status != store.IssueStatusAwaitingDecision {
		return false
	}
	var dig *protocol.RunDigest
	if strings.TrimSpace(t.DigestJSON) != "" {
		var d protocol.RunDigest
		if json.Unmarshal([]byte(t.DigestJSON), &d, protocol.JSONOptions) == nil {
			dig = &d
		}
	}
	nextStatus := store.IssueStatusReview
	var pulseKind protocol.ErrorKind
	if t.Status == protocol.TaskStatusFailed {
		nextStatus, pulseKind = store.IssueStatusFailed, protocol.ErrKindAgentError
	}
	_, ok := h.setUnleasedIssueStatus(ctx, tk, nextStatus, &t, dig, pulseKind)
	return ok
}

// batchLine names a batch's item in the batch's summary: "SYR-AB12 (title)".
func batchLine(label, title string) string {
	if title = textutil.Clip(title, 40); title != "" {
		return label + " (" + title + ")"
	}
	return label
}

// registerDispatchBatch starts a dispatch batch (batch_barrier.go) of what a manage_work
// dispatch started, for the chat that asked, and returns its id ("" with nothing to wait
// for). An item that ended before the batch existed (it failed at once) has been told
// on its own already and is settled here, so the batch does not wait for it.
func (h *Hub) registerDispatchBatch(ctx context.Context, results []any) string {
	var refs []batchItemRef
	for _, r := range results {
		if dr, ok := r.(fleetapi.DispatchResult); ok && (dr.TaskID != "" || dr.IssueID != "") {
			refs = append(refs, batchItemRef{TaskID: dr.TaskID, IssueID: dr.IssueID})
		}
	}
	origin, _ := cause.ChatOriginFrom(ctx)
	id := h.batches.Register(origin.ID, refs)
	if id == "" {
		return ""
	}
	for _, ref := range refs {
		if ref.TaskID == "" {
			continue
		}
		t, err := h.store.GetTask(ctx, ref.TaskID)
		if err != nil || !protocol.IsTerminalTaskStatus(t.Status) {
			continue
		}
		outcome := batchGone
		switch t.Status {
		case protocol.TaskStatusCompleted:
			outcome = batchDone
		case protocol.TaskStatusFailed:
			outcome = batchFailed
		case protocol.TaskStatusQueued, protocol.TaskStatusAssigned, protocol.TaskStatusRunning, protocol.TaskStatusIdle,
			protocol.TaskStatusSuspended, protocol.TaskStatusCanceled, protocol.TaskStatusWaitingInput:
		}
		_, told := h.batches.Settle(ref, outcome, batchLine(cmp.Or(t.SID, t.ID), t.Title))
		h.pulseBatchSettled(ctx, told, t.ProjectID, "", t.WorkerID)
	}
	return id
}

// pulseBatchSettled tells the chat that dispatched a batch that every item of it has
// settled (told nil: nothing to tell).
func (h *Hub) pulseBatchSettled(ctx context.Context, told *batchCompletion, projectID, projectName, workerID string) {
	if told == nil {
		return
	}
	h.recordPulseTrigger(ctx, pulseTriggerMeta{
		Kind: protocol.PulseTriggerBatchCompleted, ProjectID: projectID, ProjectName: projectName, Summary: told.Summary,
	}, workerID, "", told.ParentChatID)
}

// pulseTaskTransition emits a board pulse when an Orchestrator-dispatched task (with or
// without a linked issue, PTY or agent chat) reaches completed, failed, or waiting_input,
// targeted to its spawning ParentChatID (or the designated Orchestrator if none). It skips
// direct and scratch sessions, Autopilot runs (whose parent chat is their own session:
// their issue pulses for them), and tasks a linked issue transition already pulsed
// within the current debounce window.
func (h *Hub) pulseTaskTransition(ctx context.Context, t store.Task) {
	if h == nil || h.store == nil {
		return
	}
	if t.Origin == protocol.TaskOriginDirect || t.Origin == protocol.TaskOriginScratch {
		return
	}
	if t.ParentChatID == "" && t.Origin != protocol.TaskOriginOrchestrator {
		return
	}
	var kind protocol.PulseTriggerKind
	var stateLabel string
	switch t.Status {
	case protocol.TaskStatusCompleted:
		kind, stateLabel = protocol.PulseTriggerTaskCompleted, "completed"
	case protocol.TaskStatusFailed:
		kind, stateLabel = protocol.PulseTriggerTaskFailed, "failed"
	case protocol.TaskStatusWaitingInput:
		kind, stateLabel = protocol.PulseTriggerTaskWaitingInput, "waiting_input"
	case protocol.TaskStatusCanceled:
		// Nothing to tell about the task, but a dispatch batch waiting for it moves on.
		_, told := h.batches.Settle(batchItemRef{TaskID: t.ID, IssueID: t.IssueID}, batchGone, batchLine(cmp.Or(t.SID, t.ID), t.Title))
		h.pulseBatchSettled(ctx, told, t.ProjectID, "", t.WorkerID)
		return
	case protocol.TaskStatusQueued, protocol.TaskStatusAssigned, protocol.TaskStatusRunning, protocol.TaskStatusIdle, protocol.TaskStatusSuspended:
		fallthrough
	default:
		return
	}
	if h.wasIssuePulsedTask(ctx, t.ID) {
		return
	}
	targetChatID := ""
	if t.ParentChatID != "" {
		if cs, err := h.store.GetChatSession(ctx, t.ParentChatID); err == nil {
			if cs.TaskID == t.ID {
				return // an Autopilot run (isOwnSessionRun): its issue pulses for it
			}
			if cs.Backend == store.ChatBackendAgent && cs.FleetTools {
				targetChatID = t.ParentChatID
			}
		}
	}
	label := cmp.Or(t.SID, t.ID)
	summary := label + " → " + stateLabel
	if title := textutil.Clip(t.Title, 40); title != "" {
		summary += " (" + title + ")"
	}
	ref := batchItemRef{TaskID: t.ID, IssueID: t.IssueID}
	var batchTold *batchCompletion
	switch t.Status {
	case protocol.TaskStatusCompleted:
		var member bool
		if member, batchTold = h.batches.Settle(ref, batchDone, batchLine(label, t.Title)); member {
			h.pulseBatchSettled(ctx, batchTold, t.ProjectID, "", t.WorkerID)
			return
		}
	case protocol.TaskStatusFailed:
		_, batchTold = h.batches.Settle(ref, batchFailed, batchLine(label, t.Title))
	case protocol.TaskStatusQueued, protocol.TaskStatusAssigned, protocol.TaskStatusRunning, protocol.TaskStatusIdle,
		protocol.TaskStatusSuspended, protocol.TaskStatusCanceled, protocol.TaskStatusWaitingInput:
	}
	if note := h.batches.Progress(ref); note != "" {
		summary += " · " + note
	}
	defer func() { h.pulseBatchSettled(ctx, batchTold, t.ProjectID, "", t.WorkerID) }()
	var projName string
	if t.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, t.ProjectID); err == nil {
			projName = p.Name
		}
	}
	h.recordPulseTrigger(ctx, pulseTriggerMeta{
		Kind:        kind,
		ProjectID:   t.ProjectID,
		ProjectName: projName,
		IssueID:     t.IssueID,
		Summary:     summary,
	}, t.WorkerID, t.ID, targetChatID)
}

// unblockedIssueSIDs returns SIDs of ready issues blocked by issueID whose blockers are
// now all satisfied (respecting the project's optimistic_chaining setting).
func (h *Hub) unblockedIssueSIDs(ctx context.Context, issueID string, proj store.Project) []string {
	blocking, err := h.store.ListIssueBlocking(ctx, issueID)
	if err != nil || len(blocking) == 0 {
		return nil
	}
	optimistic := proj.Autonomy.OptimisticChaining != nil && *proj.Autonomy.OptimisticChaining
	var sids []string
	for _, edge := range blocking {
		dep, err := h.store.GetIssue(ctx, edge.IssueID)
		if err != nil || dep.Status != store.IssueStatusReady || store.IsContainerKind(dep.Kind) {
			continue
		}
		edges, err := h.store.ListIssueEdges(ctx, dep.ID)
		if err != nil {
			continue
		}
		allSatisfied := true
		for _, e := range edges {
			blk, bErr := h.store.GetIssue(ctx, e.BlockedByID)
			if bErr != nil {
				allSatisfied = false
				break
			}
			if blockerSatisfied(blk, optimistic) {
				continue
			}
			allSatisfied = false
			break
		}
		if allSatisfied {
			sids = append(sids, dep.SID)
		}
	}
	sort.Strings(sids)
	return sids
}

func hasNeedsDecompositionLabel(labels []string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), needsDecompositionLabel) {
			return true
		}
	}
	return false
}

func chatMidTurn(status protocol.ChatStatus) bool {
	return status == protocol.ChatStatusWorking || status == protocol.ChatStatusStarting
}

// pulseIssueDecompositionCheck checks whether tk awaits decomposition (status ready with
// no repo binding, or label needs_decomposition) and records a pulse trigger once until
// the issue's state changes. While the issue's creating chat is still mid-turn
// (working/starting), the pulse is deferred until that chat finishes its turn.
func (h *Hub) pulseIssueDecompositionCheck(ctx context.Context, tk store.Issue) {
	if h == nil || h.store == nil || store.IsContainerKind(tk.Kind) {
		return
	}
	needs := false
	switch tk.Status {
	case store.IssueStatusReady:
		if hasNeedsDecompositionLabel(tk.Labels) {
			needs = true
		} else if bindings, err := h.store.ListIssueRepoBindings(ctx, tk.ID); err == nil && len(bindings) == 0 {
			needs = true
		}
	case store.IssueStatusBacklog:
		if hasNeedsDecompositionLabel(tk.Labels) {
			needs = true
		}
	case store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview, store.IssueStatusDone, store.IssueStatusFailed, store.IssueStatusCanceled:
	}

	origin, hasOrigin := cause.ChatOriginFrom(ctx)

	h.pulse.mu.Lock()
	if h.pulse.decomposedPulsed == nil {
		h.pulse.decomposedPulsed = map[string]bool{}
	}
	if !needs {
		delete(h.pulse.decomposedPulsed, tk.ID)
		if creator := h.pulse.issueCreatorChat[tk.ID]; creator != "" {
			delete(h.pulse.issueCreatorChat, tk.ID)
			if set := h.pulse.deferredDecomp[creator]; set != nil {
				delete(set, tk.ID)
				if len(set) == 0 {
					delete(h.pulse.deferredDecomp, creator)
				}
			}
		}
		h.pulse.mu.Unlock()
		return
	}
	if h.pulse.decomposedPulsed[tk.ID] {
		h.pulse.mu.Unlock()
		return
	}
	creatorChatID := ""
	if hasOrigin {
		if h.pulse.issueCreatorChat == nil {
			h.pulse.issueCreatorChat = map[string]string{}
		}
		h.pulse.issueCreatorChat[tk.ID] = origin.ID
		creatorChatID = origin.ID
	} else {
		creatorChatID = h.pulse.issueCreatorChat[tk.ID]
	}
	h.pulse.mu.Unlock()

	if creatorChatID != "" {
		if cs, err := h.store.GetChatSession(ctx, creatorChatID); err == nil && chatMidTurn(cs.Status) {
			h.pulse.mu.Lock()
			if h.pulse.deferredDecomp == nil {
				h.pulse.deferredDecomp = map[string]map[string]bool{}
			}
			if h.pulse.deferredDecomp[creatorChatID] == nil {
				h.pulse.deferredDecomp[creatorChatID] = map[string]bool{}
			}
			h.pulse.deferredDecomp[creatorChatID][tk.ID] = true
			h.pulse.mu.Unlock()
			return
		}
	}

	h.pulse.mu.Lock()
	if h.pulse.decomposedPulsed[tk.ID] {
		h.pulse.mu.Unlock()
		return
	}
	h.pulse.decomposedPulsed[tk.ID] = true
	delete(h.pulse.issueCreatorChat, tk.ID)
	if creatorChatID != "" {
		if set := h.pulse.deferredDecomp[creatorChatID]; set != nil {
			delete(set, tk.ID)
			if len(set) == 0 {
				delete(h.pulse.deferredDecomp, creatorChatID)
			}
		}
	}
	h.pulse.mu.Unlock()

	var projName string
	var autopilot bool
	if tk.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			projName = p.Name
			autopilot = isProjectAutopilotPlaying(p, h.autopilotGlobal(ctx), h.fleetPaused(ctx), h.directives.ProjectPaused(ctx, p.ID))
		}
	}
	h.recordPulseTrigger(ctx, pulseTriggerMeta{
		Kind:         protocol.PulseTriggerNeedsDecomposition,
		ProjectID:    tk.ProjectID,
		ProjectName:  projName,
		IssueID:      tk.ID,
		IssueSID:     tk.SID,
		ProjectLevel: true,
		Autopilot:    autopilot,
	}, "", "", "")
}

// flushDeferredDecompositionChecks re-evaluates any issues whose needs_decomposition
// check was deferred while chatID was mid-turn.
func (h *Hub) flushDeferredDecompositionChecks(ctx context.Context, chatID string) {
	if h == nil || h.store == nil || chatID == "" {
		return
	}
	h.pulse.mu.Lock()
	set := h.pulse.deferredDecomp[chatID]
	delete(h.pulse.deferredDecomp, chatID)
	issueIDs := make([]string, 0, len(set))
	for id := range set {
		issueIDs = append(issueIDs, id)
	}
	h.pulse.mu.Unlock()

	for _, id := range issueIDs {
		if tk, err := h.store.GetIssue(ctx, id); err == nil {
			h.pulseIssueDecompositionCheck(ctx, tk)
		}
	}
}

// scanIssuesAwaitingDecomposition checks ready/backlog issues in autopilot projects for
// items needing decomposition (no repo binding or needs_decomposition label).
func (h *Hub) scanIssuesAwaitingDecomposition(ctx context.Context, autopilotProjects map[string]store.Project) {
	for pid := range autopilotProjects {
		ready, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: pid, Status: store.IssueStatusReady, Limit: 200})
		if err == nil {
			for _, tk := range ready {
				h.pulseIssueDecompositionCheck(ctx, tk)
			}
		}
		backlog, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: pid, Status: store.IssueStatusBacklog, Limit: 200})
		if err == nil {
			for _, tk := range backlog {
				if hasNeedsDecompositionLabel(tk.Labels) {
					h.pulseIssueDecompositionCheck(ctx, tk)
				}
			}
		}
	}
}

// projectHasWaitingIssues reports whether a ready, repo-bound issue in projectID can
// still run: either dispatchable now or waiting on a blocker that may finish (e.g. one in
// review). Only a failed or canceled blocker makes it unrunnable. Counting dispatchable
// issues here too keeps the idle check consistent when a blocker finishes between this
// check and the dispatchable check above.
func (h *Hub) projectHasWaitingIssues(ctx context.Context, projectID string) (bool, error) {
	ready, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projectID, Status: store.IssueStatusReady})
	if err != nil || len(ready) == 0 {
		return false, err
	}
	edges, err := h.store.ListIssueEdgesByProject(ctx, projectID)
	if err != nil {
		return false, err
	}
	blockers := map[string][]string{}
	for _, e := range edges {
		blockers[e.IssueID] = append(blockers[e.IssueID], e.BlockedByID)
	}
	// A blocker shared by several issues is read once.
	dead := map[string]bool{}
	blockerDead := func(id string) bool {
		if d, ok := dead[id]; ok {
			return d
		}
		blk, err := h.store.GetIssue(ctx, id)
		d := err == nil && (blk.Status == store.IssueStatusFailed || blk.Status == store.IssueStatusCanceled)
		dead[id] = d
		return d
	}
	for _, tk := range ready {
		if tk.Kind == store.IssueKindInitiative || tk.Kind == store.IssueKindEpic {
			continue
		}
		if b, err := h.store.ListIssueRepoBindings(ctx, tk.ID); err != nil || len(b) == 0 {
			continue // awaiting decomposition, not Autopilot work
		}
		runnable := true
		for _, id := range blockers[tk.ID] {
			if blockerDead(id) {
				runnable = false
				break
			}
		}
		if runnable {
			return true, nil
		}
	}
	return false, nil
}

// checkProjectBoardIdle finishes an autopilot project whose board is idle: when it has no
// dispatchable, running or awaiting_decision issue left and none waiting on a blocker
// (review does not count as work left), it turns Play off and records one board_idle
// pulse.
//
// It runs one at a time and reads Play inside that step. Play being off, as stored, is
// what says a project was finished: a check that waited for another one sees it and
// does nothing. Turning Play on again over a board that is still idle finishes the
// project again.
func (h *Hub) checkProjectBoardIdle(ctx context.Context, projectID string) {
	if h == nil || h.store == nil || projectID == "" {
		return
	}
	h.pulse.idleMu.Lock()
	defer h.pulse.idleMu.Unlock()
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil || !isProjectAutopilotPlaying(proj, h.autopilotGlobal(ctx), h.fleetPaused(ctx), h.directives.ProjectPaused(ctx, proj.ID)) {
		return
	}
	if disp, err := h.store.ListDispatchableIssues(ctx, projectID, 1); err != nil || len(disp) > 0 {
		return
	}
	if running, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projectID, Status: store.IssueStatusRunning, Limit: 1}); err != nil || len(running) > 0 {
		return
	}
	if needs, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projectID, Status: store.IssueStatusAwaitingDecision, Limit: 1}); err != nil || len(needs) > 0 {
		return
	}
	// Work waiting on a blocker that is still in review (or otherwise unfinished) is not
	// finished: keep Play on so the dependent dispatches once the blocker is done.
	if waiting, err := h.projectHasWaitingIssues(ctx, projectID); err != nil || waiting {
		return
	}
	// An epic whose children's work is still being integrated makes more work (a
	// conflict-resolution issue, its one delivery): not finished either.
	if h.projectEpicsBusy(ctx, projectID) {
		return
	}

	// Play goes off before the final pulse is recorded, so the pulse shows the final
	// autopilot state. If that could not be stored the project is not finished: no pulse
	// claims it is, and the next check tries again.
	if !h.finishProjectAutopilot(ctx, proj) {
		return
	}
	h.recordPulseTrigger(ctx, pulseTriggerMeta{
		Kind:         protocol.PulseTriggerBoardIdle,
		ProjectID:    proj.ID,
		ProjectName:  proj.Name,
		ProjectLevel: true,
		Autopilot:    true,
	}, "", "", "")
}

// NotifyDirectiveExpiring is the hook point for expiring policy directives (A6) and
// overrides. When chatID is empty, the trigger is project/fleet-level and reaches all
// orchestrators; when chatID is set, it targets that orchestrator.
func (h *Hub) NotifyDirectiveExpiring(ctx context.Context, projectID, chatID, summary string) {
	if h == nil || h.store == nil {
		return
	}
	var projName string
	if projectID != "" {
		if p, err := h.store.GetProject(ctx, projectID); err == nil {
			projName = p.Name
		}
	}
	h.recordPulseTrigger(ctx, pulseTriggerMeta{
		Kind:         protocol.PulseTriggerDirectiveExpiring,
		ProjectID:    projectID,
		ProjectName:  projName,
		Summary:      strings.TrimSpace(summary),
		ProjectLevel: chatID == "",
	}, "", "", chatID)
}

// buildBoardPulse assembles the current fleet and board snapshot along with the batched
// triggers from pulseEvents.
func (h *Hub) buildBoardPulse(ctx context.Context, pulseEvents []store.FleetEvent) protocol.BoardPulse {
	p := protocol.BoardPulse{
		AutopilotState: protocol.PulseAutopilotOff,
		Time:           h.pulseClock().Local().Format("15:04"),
	}

	// Autopilot state
	if h.fleetPaused(ctx) {
		p.AutopilotState = protocol.PulseAutopilotPaused
	} else {
		globalOn := h.autopilotGlobal(ctx)
		if projects, err := h.store.ListProjects(ctx); err == nil {
			for _, proj := range projects {
				if isProjectAutopilotPlaying(proj, globalOn, false, h.directives.ProjectPaused(ctx, proj.ID)) {
					p.AutopilotState = protocol.PulseAutopilotOn
					break
				}
			}
		}
	}

	// Fleet state
	if workers, err := h.store.ListWorkers(ctx); err == nil {
		p.FleetTotal = len(workers)
		sort.Slice(workers, func(i, j int) bool { return workers[i].Name < workers[j].Name })
		heldWorkers := map[string]bool{}
		if holds, hErr := h.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true}); hErr == nil {
			for _, hd := range holds {
				if hd.WorkerID != "" && hd.ScopeKind == store.HoldScopeMachine {
					heldWorkers[hd.WorkerID] = true
				}
			}
		}
		var dirs []store.Directive
		if list, dErr := h.store.ListDirectives(ctx, store.DirectiveFilter{OpenOnly: true, Limit: 1000}); dErr == nil {
			dirs = list
		}
		loc := h.pulseClock().Location()
		now := h.directiveClock()
		for _, w := range workers {
			if h.IsWorkerConnected(w.ID) {
				p.FleetUp++
			}
			var states []string
			if phrase := directive.FleetPhrase(w, dirs, now, loc); phrase != "" {
				states = append(states, phrase)
			}
			if heldWorkers[w.ID] {
				states = append(states, "held")
			}
			if len(states) > 0 {
				p.FleetNotable = append(p.FleetNotable, w.Name+" "+strings.Join(states, ", "))
			}
		}
		p.FleetNotable = append(p.FleetNotable, h.providerWaitPhrases(ctx, loc)...)
	}

	// Board counts
	if issues, err := h.store.ListIssues(ctx, store.IssueFilter{Limit: 1000}); err == nil {
		for _, tk := range issues {
			if store.IsContainerKind(tk.Kind) {
				continue
			}
			switch tk.Status {
			case store.IssueStatusReady:
				p.Ready++
			case store.IssueStatusRunning:
				p.Running++
			case store.IssueStatusAwaitingDecision:
				p.AwaitingDecision++
				if len(p.AwaitingDecisionSIDs) < 3 {
					p.AwaitingDecisionSIDs = append(p.AwaitingDecisionSIDs, tk.SID)
				}
			case store.IssueStatusReview:
				p.Review++
			case store.IssueStatusBacklog, store.IssueStatusDone, store.IssueStatusFailed, store.IssueStatusCanceled:
			}
		}
	}
	if disp, err := h.store.ListDispatchableIssues(ctx, "", 1000); err == nil {
		p.Dispatchable = len(disp)
	}

	// Coalesce triggers
	p.Triggers = coalescePulseTriggers(pulseEvents)
	return p
}

func coalescePulseTriggers(events []store.FleetEvent) []protocol.PulseTrigger {
	if len(events) == 0 {
		return nil
	}
	var out []protocol.PulseTrigger
	var decompSIDs []string
	decompSeen := map[string]bool{}
	idleSeen := map[string]bool{}
	for _, e := range events {
		m, ok := parsePulseMeta(e)
		if !ok {
			continue
		}
		switch m.Kind {
		case protocol.PulseTriggerNeedsDecomposition:
			if m.IssueSID != "" && !decompSeen[m.IssueSID] {
				decompSeen[m.IssueSID] = true
				decompSIDs = append(decompSIDs, m.IssueSID)
			}
		case protocol.PulseTriggerBoardIdle:
			key := m.ProjectID
			if key == "" {
				key = m.ProjectName
			}
			if !idleSeen[key] {
				idleSeen[key] = true
				out = append(out, metaToProtocolTrigger(m))
			}
		case protocol.PulseTriggerReview, protocol.PulseTriggerFailed, protocol.PulseTriggerAwaitingDecision,
			protocol.PulseTriggerFollowups, protocol.PulseTriggerDirectiveExpiring,
			protocol.PulseTriggerTaskCompleted, protocol.PulseTriggerTaskFailed, protocol.PulseTriggerTaskWaitingInput,
			protocol.PulseTriggerStalledSession, protocol.PulseTriggerPipelineFailed,
			protocol.PulseTriggerDeployAwaitingApproval, protocol.PulseTriggerDeployRolledBack,
			protocol.PulseTriggerIncidentOpened, protocol.PulseTriggerIncidentResolved,
			protocol.PulseTriggerMaintenanceTripped, protocol.PulseTriggerExecCheckin,
			protocol.PulseTriggerExecFinished, protocol.PulseTriggerBatchCompleted:
			out = append(out, metaToProtocolTrigger(m))
		default:
			out = append(out, metaToProtocolTrigger(m))
		}
	}
	if len(decompSIDs) > 0 {
		out = append(out, protocol.PulseTrigger{
			Kind:      protocol.PulseTriggerNeedsDecomposition,
			IssueSIDs: decompSIDs,
		})
	}
	return out
}

// pulseTriggerPage is how many pulse triggers one read takes.
const pulseTriggerPage = 200

// pulseTriggersAfter returns every pulse trigger after cursor afterID, oldest first,
// read a page at a time so a burst of triggers loses none.
func (h *Hub) pulseTriggersAfter(ctx context.Context, afterID int64) []store.FleetEvent {
	var out []store.FleetEvent
	for {
		page, err := h.store.ListFleetEvents(ctx, store.FleetEventFilter{
			Kind: store.EventKindPulse, AfterID: afterID, Limit: pulseTriggerPage, Oldest: true,
		})
		if err != nil {
			h.logger.Warn("could not read pulse triggers", "err", err)
			return out
		}
		out = append(out, page...)
		if len(page) < pulseTriggerPage {
			return out
		}
		afterID = page[len(page)-1].ID
	}
}

// deliverPulses runs after the pulse debounce window expires:
//   - updates the latest pulse and pushes MCP notifications to external MCP orchestrators;
//   - starts a turn in every idle internal Orchestrator chat whose work or projects are affected
//     (busy orchestrators receive it prepended to their next prompt: prepareNote).
func (h *Hub) deliverPulses(ctx context.Context) {
	// One delivery at a time. A trigger recorded just as the debounce of earlier ones ran
	// out schedules a delivery of its own; when the first is slower than the debounce the
	// two would overlap, both read the cursor before either moved it, and an external
	// orchestrator would get the same pulse twice.
	h.pulse.deliverMu.Lock()
	defer h.pulse.deliverMu.Unlock()
	// 1. External MCP orchestrators + latest pulse snapshot.
	h.pulse.mu.Lock()
	afterID := h.pulse.mcpCursor
	h.pulse.mu.Unlock()

	evs := h.pulseTriggersAfter(ctx, afterID)
	if len(evs) > 0 {
		maxID := evs[len(evs)-1].ID
		pulseText := h.buildBoardPulse(ctx, evs).Text()

		h.pulse.mu.Lock()
		if maxID > h.pulse.mcpCursor {
			h.pulse.mcpCursor = maxID
		}
		h.pulse.latest = pulseText
		servers := append([]*mcp.Server(nil), h.pulse.mcpServers...)
		h.pulse.mu.Unlock()

		h.notifyPulseMCPServers(ctx, servers)
	}

	// 2. Internal Orchestrator / spawning chats (idle -> new turn; busy -> left for their next prompt: prepareNote).
	// ProjectLevel and unscoped pulses route exclusively to the single designated orchestrator chat;
	// task- and issue-scoped pulses route to their spawning chat (ParentChatID), falling back
	// to the designated orchestrator if none.
	router := h.newPulseRouter(ctx)
	for _, chatID := range router.candidateChatIDs(evs) {
		cs, err := h.store.GetChatSession(ctx, chatID)
		if err != nil || cs.Backend != store.ChatBackendAgent || !cs.FleetTools {
			continue
		}
		if !cs.Status.Idle() || cs.WorkerID == "" || h.workerConnFor(cs.WorkerID) == nil {
			continue
		}
		events := h.undeliveredEvents(ctx, cs)
		if len(events) == 0 {
			continue
		}
		isDesignated := cs.ID == router.designatedID
		work := h.orchestratorWorkOf(ctx, cs.ID)
		hasPulse := false
		hasNonPulse := false
		for _, e := range events {
			if e.Kind == store.EventKindPulse {
				if router.targetsChat(ctx, cs.ID, e) {
					hasPulse = true
				}
			} else if work.affects(cs.ID, isDesignated, e) {
				hasNonPulse = true
			}
		}
		if !hasPulse {
			continue
		}
		dctx := cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "pulse", Confidence: store.ConfidenceCertain})
		note := h.prepareNote(dctx, cs.ID)
		if note.text == "" {
			continue
		}
		content := note.text
		if hasNonPulse {
			content += "\nThe user is in charge: don't undo or work around their actions. If this affects work you started, tell the user what is paused or blocked and ask (ask_user) whether to restart, wait or change plans."
		}
		if err := h.sendAgentChatNote(dctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: content, TurnID: ids.UUID()}, &note); err != nil {
			h.logger.Warn("orchestrator pulse delivery failed", "chat_id", cs.ID, "err", err)
			continue
		}
		h.recordFleetEvent(dctx, store.FleetEvent{
			Kind: store.EventKindNotice, Action: "orchestrator_pulse", ChatID: cs.ID, WorkerID: cs.WorkerID,
			Summary: fmt.Sprintf("Syre pushed a board pulse to the orchestrator (chat %s)", cs.SID),
		})
	}
}

func (h *Hub) notifyPulseMCPServers(ctx context.Context, servers []*mcp.Server) {
	for _, srv := range servers {
		if srv == nil {
			continue
		}
		_ = srv.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{
			URI: fleetapi.PulseResourceURI,
		})
	}
}

// issueExpandScope resolves autonomy.expand_scope: issue override, then project, then off.
func (h *Hub) issueExpandScope(ctx context.Context, tk store.Issue, proj store.Project) bool {
	if tk.Autonomy.ExpandScope != nil {
		return *tk.Autonomy.ExpandScope
	}
	if proj.ID == "" && tk.ProjectID != "" {
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			proj = p
		}
	}
	if proj.Autonomy.ExpandScope != nil {
		return *proj.Autonomy.ExpandScope
	}
	return false
}

// fileFollowupsToBacklog files a run's followups as backlog issues under the same parent
// as tk (labelled followup), skipping any already filed with the same title there.
func (h *Hub) fileFollowupsToBacklog(ctx context.Context, tk store.Issue, task *store.Task, dig *protocol.RunDigest) {
	var items []store.TaskFollowup
	if task != nil && len(task.Followups) > 0 {
		items = task.Followups
	} else if dig != nil {
		for _, f := range dig.Followups {
			items = append(items, store.TaskFollowup{Title: f})
		}
	}
	if len(items) == 0 {
		return
	}
	existing := map[string]bool{}
	filter := store.IssueFilter{ProjectID: tk.ProjectID}
	if tk.ParentID != "" {
		filter.ParentID = tk.ParentID
	}
	if list, err := h.store.ListIssues(ctx, filter); err == nil {
		for _, t := range list {
			existing[strings.ToLower(strings.TrimSpace(t.Title))] = true
		}
	}
	for _, f := range items {
		title := strings.TrimSpace(f.Title)
		if title == "" || existing[strings.ToLower(title)] {
			continue
		}
		var body strings.Builder
		if f.Why != "" {
			body.WriteString(strings.TrimSpace(f.Why) + "\n\n")
		}
		if f.Scope != "" {
			body.WriteString("Scope: " + strings.TrimSpace(f.Scope) + "\n\n")
		}
		body.WriteString("Found while working " + tk.SID + ".")
		created, err := h.store.CreateIssue(ctx, store.Issue{
			ProjectID: tk.ProjectID,
			ParentID:  tk.ParentID,
			Kind:      store.IssueKindChore,
			Title:     title,
			Body:      body.String(),
			Labels:    []string{"followup"},
			Priority:  "P2",
			Status:    store.IssueStatusBacklog,
		})
		if err != nil {
			h.logger.Warn("file followup failed", "issue_id", tk.ID, "title", title, "err", err)
			continue
		}
		existing[strings.ToLower(title)] = true
		h.broadcastFleetUpdate(protocol.FleetKindIssue, created)
	}
}
