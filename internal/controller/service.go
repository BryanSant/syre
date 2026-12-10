package controller

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// FleetService is the shared application service used by REST API, MCP Server,
// and the Built-in Orchestrator Chat.
type FleetService struct {
	store store.Store
	hub   *Hub
}

func NewFleetService(st store.Store, hub *Hub) *FleetService {
	return &FleetService{store: st, hub: hub}
}

// toWorkerView builds the API/WebSocket view of a worker row with its live
// active-task count and latest metrics. Facts are decoded from the cached JSON.
func toWorkerView(w store.Worker, active int, metrics *protocol.WorkerMetrics) fleetapi.WorkerStatusView {
	facts := protocol.DecodeMachineFacts(w.FactsJSON)
	return fleetapi.WorkerStatusView{
		Policy:           workerPolicy(w),
		PolicyRefusing:   policyRefusal(workerPolicy(w), active, metrics, facts, time.Now()),
		ID:               w.ID,
		SID:              w.SID,
		Name:             w.Name,
		HostGroup:        w.HostGroup,
		OS:               w.OS,
		Arch:             w.Arch,
		Isolation:        w.Isolation,
		PermissionMode:   w.PermissionMode,
		Agents:           w.Agents,
		Tags:             w.Tags,
		Status:           w.Status,
		ActiveTasks:      active,
		LastSeenAt:       w.LastSeenAt,
		Metrics:          metrics,
		Facts:            facts,
		Version:          w.Version,
		Launch:           w.Launch,
		Transport:        transportFor(w.Launch),
		SSHTarget:        w.SSHTarget,
		LaunchState:      w.LaunchState,
		LaunchError:      w.LaunchError,
		LaunchAt:         w.LaunchAt,
		ParentWorkerID:   w.ParentWorkerID,
		GuestKind:        w.GuestKind,
		GuestTarget:      w.GuestTarget,
		Drained:          w.Drained,
		DrainedAt:        w.DrainedAt,
		DefaultShell:     w.DefaultShell,
		AgentsUseGitBash: w.AgentsUseGitBash,
	}
}

func (s *FleetService) FleetStatus(ctx context.Context) (fleetapi.FleetStatusResult, error) {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return fleetapi.FleetStatusResult{}, err
	}
	fleet := s.hub.fleetOf(ctx, workers)
	counts := fleet.occupied
	labels, _ := s.store.ListMachineLabels(ctx)
	views := make([]fleetapi.WorkerStatusView, 0, len(workers))
	totalActive := 0
	for _, w := range workers {
		ac := counts[w.ID]
		totalActive += ac
		st := w.Status
		if st == store.WorkerOnline && !s.hub.IsWorkerConnected(w.ID) {
			st = store.WorkerOffline
		}
		view := toWorkerView(w, ac, s.hub.WorkerMetrics(w.ID))
		view.Labels = labels[w.ID]
		view.Status = st
		view.WakeLock = s.hub.workerWakeLockView(w.ID)
		s.hub.decorateSpool(&view)
		view.Restart = s.hub.workerRestartView(w.ID)
		share := s.hub.workerShare(w)
		view.Share = &share
		if st == store.WorkerOnline {
			view.Load = s.hub.workerLoad(w.ID)
			view.Headroom = s.hub.workerHeadroom(ctx, w)
			view.Meters = s.hub.machineMeters(ctx, w)
			_, adm := s.hub.machineAdmissionIn(ctx, &fleet, w.ID)
			view.Admission = &adm
		}
		views = append(views, view)
	}
	cap := s.computeFleetCapacity(ctx, views, time.Now())
	return fleetapi.FleetStatusResult{
		Workers:          views,
		ActiveTasksCount: totalActive,
		Pause:            s.hub.fleetPause(ctx),
		Capacity:         &cap,
	}, nil
}

type SessionDefaultsResult struct {
	MachineID       string   `json:"machine_id"`
	MachineSource   string   `json:"machine_source"` // "explicit" | "localhost" | "last_used" | "guess"
	Agent           string   `json:"agent"`
	AgentSource     string   `json:"agent_source"` // "explicit" | "default" | "last_used" | "guess"
	Model           string   `json:"model"`
	ModelSource     string   `json:"model_source"` // "explicit" | "default" | "last_used" | "capabilities" | "" (agent default)
	AvailableAgents []string `json:"available_agents"`
}

func isLocalhostWorker(w store.Worker, localHostname string) bool {
	name := strings.ToLower(strings.TrimSpace(w.Name))
	hg := strings.ToLower(strings.TrimSpace(w.HostGroup))
	if name == "localhost" || name == "127.0.0.1" || hg == "localhost" {
		return true
	}
	if w.Tags["local"] == "true" || w.Tags["host"] == "localhost" {
		return true
	}
	if localHostname != "" {
		lh := strings.ToLower(strings.TrimSpace(localHostname))
		shortLH := strings.Split(lh, ".")[0]
		if name == lh || name == shortLH || hg == lh || hg == shortLH {
			return true
		}
	}
	return false
}

func workerHasAgent(w store.Worker, agent string) bool {
	for _, a := range w.Agents {
		if strings.EqualFold(a, agent) {
			return true
		}
	}
	return false
}

// ResolveSessionDefaults resolves Machine (default localhost), Agent (default -> last used -> guess),
// and Model (default -> last used -> the agent account's reported default) for a new Chat session.
func (s *FleetService) ResolveSessionDefaults(ctx context.Context, reqMachine, reqAgent, reqModel string) (SessionDefaultsResult, error) {
	reqMachine = ids.Resolve(ctx, s.store, ids.Machine, reqMachine)
	saved, _ := s.store.GetAllSettings(ctx)
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return SessionDefaultsResult{}, err
	}
	online := make([]store.Worker, 0, len(workers))
	for _, w := range workers {
		if w.Status == store.WorkerOnline && s.hub.IsWorkerConnected(w.ID) {
			online = append(online, w)
		}
	}
	pool := online
	if len(pool) == 0 {
		pool = workers
	}

	d := &sessionDefaults{saved: saved, res: SessionDefaultsResult{AvailableAgents: []string{}}}
	if s.hub != nil {
		for _, a := range s.hub.subscriptions.FleetAccounts(ctx) {
			d.order = append(d.order, a.Agent)
		}
	}
	d.machine(pool, reqMachine)
	// Collect non-shell coding agents available on the resolved machine.
	if d.chosen != nil {
		for _, a := range d.chosen.Agents {
			if a != "shell" {
				d.res.AvailableAgents = append(d.res.AvailableAgents, a)
			}
		}
	}
	d.agent(reqAgent)
	d.model(ctx, s, reqModel)
	return d.res, nil
}

// sessionDefaults is one ResolveSessionDefaults call: the saved settings, the machine
// chosen, and the result as each cascade fills it.
type sessionDefaults struct {
	saved map[string]string
	// order is the agents in the person's order of subscriptions: the first-run guess.
	order  []string
	chosen *store.Worker
	res    SessionDefaultsResult
}

// machine runs the machine cascade: explicit -> localhost -> last_used -> first available.
func (d *sessionDefaults) machine(pool []store.Worker, reqMachine string) {
	res := &d.res
	localHost, _ := os.Hostname()
	if m := strings.TrimSpace(reqMachine); m != "" {
		res.MachineID = m
		res.MachineSource = "explicit"
		for i := range pool {
			if pool[i].ID == m || strings.EqualFold(pool[i].Name, m) {
				d.chosen = &pool[i]
				res.MachineID = pool[i].ID
				break
			}
		}
	}
	if d.chosen == nil && res.MachineID == "" {
		for i := range pool {
			if isLocalhostWorker(pool[i], localHost) {
				d.chosen = &pool[i]
				res.MachineID = pool[i].ID
				res.MachineSource = "localhost"
				break
			}
		}
	}
	if d.chosen == nil && res.MachineID == "" {
		if last := strings.TrimSpace(d.saved["last_used_machine"]); last != "" {
			for i := range pool {
				if pool[i].ID == last {
					d.chosen = &pool[i]
					res.MachineID = pool[i].ID
					res.MachineSource = "last_used"
					break
				}
			}
		}
	}
	if d.chosen == nil && res.MachineID == "" && len(pool) > 0 {
		d.chosen = &pool[0]
		res.MachineID = pool[0].ID
		res.MachineSource = "guess"
	}
}

// agent runs the agent cascade: explicit -> configured default -> last used -> smart
// first-run guess.
func (d *sessionDefaults) agent(reqAgent string) {
	res, chosen := &d.res, d.chosen
	if a := strings.TrimSpace(reqAgent); a != "" {
		res.Agent = a
		res.AgentSource = "explicit"
		return
	}
	if defA := strings.TrimSpace(d.saved["default_agent"]); defA != "" && (chosen == nil || workerHasAgent(*chosen, defA)) {
		res.Agent = defA
		res.AgentSource = "default"
		return
	}
	if lastA := strings.TrimSpace(d.saved["last_used_agent"]); lastA != "" && lastA != "shell" && (chosen == nil || workerHasAgent(*chosen, lastA)) {
		res.Agent = lastA
		res.AgentSource = "last_used"
		return
	}
	for _, pref := range d.order {
		if chosen != nil && workerHasAgent(*chosen, pref) {
			res.Agent = pref
			res.AgentSource = "guess"
			break
		}
	}
	if res.Agent == "" && len(res.AvailableAgents) > 0 {
		res.Agent = res.AvailableAgents[0]
		res.AgentSource = "guess"
	}
	if res.Agent == "" {
		res.Agent = "claude"
		res.AgentSource = "guess"
	}
}

// model runs the model cascade: explicit -> configured default -> last used ->
// capabilities.
func (d *sessionDefaults) model(ctx context.Context, s *FleetService, reqModel string) {
	res := &d.res
	if mod := strings.TrimSpace(reqModel); mod != "" {
		res.Model = mod
		res.ModelSource = "explicit"
	} else if defM := strings.TrimSpace(d.saved["default_model"]); defM != "" {
		res.Model = defM
		res.ModelSource = "default"
	} else if lastM := strings.TrimSpace(d.saved["last_used_model"]); lastM != "" {
		res.Model = lastM
		res.ModelSource = "last_used"
	} else if d.chosen != nil {
		// No guesses: the agent's own reported default model (capabilities), else
		// empty so the agent CLI uses its default.
		if a, ok := s.hub.lookupAccount(ctx, d.chosen.ID, res.Agent, ""); ok && a.DefaultModel != "" {
			res.Model = a.DefaultModel
			res.ModelSource = "capabilities"
		}
	}
}

// dispatchParentChat is the chat a dispatch belongs to: the one named, else the chat it
// came from, else the orchestrator or agent chat that asked.
func (s *FleetService) dispatchParentChat(ctx context.Context, named string, causedBy store.Cause) string {
	if id := strings.TrimSpace(named); id != "" {
		return id
	}
	if o, fromChat := cause.ChatOriginFrom(ctx); fromChat {
		return o.ID
	}
	if (causedBy.Actor == store.ActorOrchestrator || causedBy.Actor == store.ActorAgent) && causedBy.ActorID != "" {
		if _, err := s.store.GetChatSession(ctx, causedBy.ActorID); err == nil {
			return causedBy.ActorID
		}
	}
	return ""
}

// requestedApproval is the approval mode a dispatch asks for, before any machine is
// chosen: the one named, else its parent chat's (a Full access orchestrator's children
// are Full access), else the permission mode's (full_access is full-access, else auto).
// Placement needs it to skip accounts that can't enforce it.
func (s *FleetService) requestedApproval(ctx context.Context, named protocol.ApprovalMode, parentChatID string, permMode protocol.PermissionMode) protocol.ApprovalMode {
	mode := protocol.CanonicalApprovalMode(named)
	if mode == "" && parentChatID != "" {
		if parent, err := s.store.GetChatSession(ctx, parentChatID); err == nil {
			mode = protocol.CanonicalApprovalMode(parent.ApprovalMode)
		}
	}
	if mode == "" {
		if permMode == protocol.PermissionFullAccess {
			mode = protocol.ApprovalModeFullAccess
		} else {
			mode = protocol.ApprovalModeAuto
		}
	}
	return protocol.NormalizeApprovalMode(mode)
}

func (s *FleetService) DispatchTask(ctx context.Context, req fleetapi.DispatchRequest) (fleetapi.DispatchResult, error) {
	return s.dispatchTask(ctx, req, nil)
}

// dispatchTask places and starts req. onCreated, when set, runs once the task row
// exists, before it is sent to its machine (task migration records the task's attempt
// there, ahead of anything the run reports). Its phases are dispatchRun's methods.
func (s *FleetService) dispatchTask(ctx context.Context, req fleetapi.DispatchRequest, onCreated func(context.Context, store.Task)) (fleetapi.DispatchResult, error) {
	if req.DryRun {
		ctx = withDryRun(ctx)
	}
	d := &dispatchRun{s: s, h: s.hub, req: req}
	if err := d.resolveRefs(ctx); err != nil {
		return fleetapi.DispatchResult{}, err
	}
	if err := d.normalize(ctx); err != nil {
		return fleetapi.DispatchResult{}, err
	}
	if err := d.begin(ctx); err != nil {
		return fleetapi.DispatchResult{}, err
	}
	// Placements are serialized with the scheduler's: a dispatch sees the slots the one
	// before it took (parallel MCP tool calls would otherwise all see the same free slot).
	if !req.DryRun {
		s.hub.schedMu.Lock()
		defer s.hub.schedMu.Unlock()
	}
	if err := d.openFleet(ctx); err != nil {
		return fleetapi.DispatchResult{}, err
	}
	d.route(ctx)
	d.chooseProvider(ctx)
	if err := d.placementOpts(ctx); err != nil {
		return fleetapi.DispatchResult{}, err
	}
	if err := d.selectMachine(ctx); err != nil {
		return fleetapi.DispatchResult{}, err
	}
	d.settle(ctx)
	if req.DryRun {
		return d.dryRunResult(), nil
	}
	task := d.newTask()
	payload, err := d.startPayload(ctx, task)
	if err != nil {
		return fleetapi.DispatchResult{}, err
	}
	if err := d.persist(ctx, task, payload, onCreated); err != nil {
		return fleetapi.DispatchResult{}, err
	}
	return d.start(ctx, task, payload)
}

func (s *FleetService) ListTasks(ctx context.Context, statusFilter protocol.TaskStatus, workerID string, limit int) ([]fleetapi.TaskListItem, error) {
	workerID = ids.Resolve(ctx, s.store, ids.Machine, workerID)
	tasks, err := s.store.ListTasks(ctx, statusFilter, workerID, limit)
	if err != nil {
		return nil, err
	}
	workerSIDs := s.workerSIDs(ctx)
	taskIDs := make([]string, len(tasks))
	for i, t := range tasks {
		taskIDs[i] = t.ID
	}
	latest, _ := s.store.LatestTaskEvents(ctx, taskIDs)
	now := time.Now().UTC()
	out := make([]fleetapi.TaskListItem, 0, len(tasks))
	for _, t := range tasks {
		var elapsed int64
		start := t.CreatedAt
		if t.StartedAt != nil {
			start = *t.StartedAt
		}
		if t.CompletedAt != nil {
			elapsed = int64(t.CompletedAt.Sub(start).Seconds())
		} else {
			elapsed = int64(now.Sub(start).Seconds())
		}
		if elapsed < 0 {
			elapsed = 0
		}

		out = append(out, fleetapi.TaskListItem{
			TaskID:         t.ID,
			TaskSID:        t.SID,
			WorkerID:       t.WorkerID,
			WorkerSID:      workerSIDs[t.WorkerID],
			Agent:          t.Agent,
			Status:         t.Status,
			Branch:         t.Branch,
			Workdir:        t.Workdir,
			Mode:           t.Mode,
			ElapsedSeconds: elapsed,
			LastMilestone:  latest[t.ID].Message,
			CreatedAt:      t.CreatedAt.Format(time.RFC3339),
			LastCause:      t.Cause,
			SuspendedBy:    t.SuspendedBy,
			Holds:          s.hub.holdLabelsFor(ctx, t.WorkerID, t.ID, t.ParentChatID),
		})
	}
	return out, nil
}

// workerSIDs maps every worker's id to its sid.
func (s *FleetService) workerSIDs(ctx context.Context) map[string]string {
	out := map[string]string{}
	if workers, err := s.store.ListWorkers(ctx); err == nil {
		for _, w := range workers {
			out[w.ID] = w.SID
		}
	}
	return out
}

func (s *FleetService) GetTaskResult(ctx context.Context, taskID string, wait bool, timeoutSeconds int) (fleetapi.TaskResult, error) {
	taskID = ids.Resolve(ctx, s.store, ids.Task, taskID)
	t, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return fleetapi.TaskResult{}, err
	}

	if wait && !protocol.IsTerminalTaskStatus(t.Status) {
		if timeoutSeconds <= 0 {
			timeoutSeconds = 300
		}
		waitCh, cancelWait := s.hub.WaitForTask(taskID)
		defer cancelWait()

		// Re-check store after registering waiter to avoid missing a racey transition.
		if latest, err := s.store.GetTask(ctx, taskID); err == nil && protocol.IsTerminalTaskStatus(latest.Status) {
			t = latest
		} else {
			timer := time.NewTimer(time.Duration(timeoutSeconds) * time.Second)
			defer timer.Stop()
			select {
			case doneTask := <-waitCh:
				t = doneTask
			case <-timer.C:
				if latest, err := s.store.GetTask(ctx, taskID); err == nil {
					t = latest
				}
			case <-ctx.Done():
				return fleetapi.TaskResult{}, ctx.Err()
			}
		}
	}

	var dur int64
	start := t.CreatedAt
	if t.StartedAt != nil {
		start = *t.StartedAt
	}
	end := time.Now().UTC()
	if t.CompletedAt != nil {
		end = *t.CompletedAt
	}
	dur = int64(end.Sub(start).Seconds())
	if dur < 0 {
		dur = 0
	}

	var gitSum *protocol.GitSummary
	if t.GitSummaryJSON != "" {
		var gs protocol.GitSummary
		if err := json.Unmarshal([]byte(t.GitSummaryJSON), &gs); err == nil {
			gitSum = &gs
		}
	}

	var runDigest *protocol.RunDigest
	summary := t.Summary
	if t.DigestJSON != "" {
		var d protocol.RunDigest
		if err := json.Unmarshal([]byte(t.DigestJSON), &d, protocol.JSONOptions); err == nil {
			runDigest = &d
			if text := d.Text(); text != "" {
				summary = text
			}
		}
	}

	var milestones []string
	if evs, err := s.store.ListLatestEvents(ctx, t.ID, 10); err == nil {
		for _, e := range evs {
			milestones = append(milestones, fmt.Sprintf("[%s] %s", e.Kind, e.Message))
		}
	}

	return fleetapi.TaskResult{
		TaskID:           t.ID,
		TaskSID:          t.SID,
		WorkerID:         t.WorkerID,
		Agent:            t.Agent,
		Status:           t.Status,
		ExitCode:         t.ExitCode,
		DurationSeconds:  dur,
		Summary:          summary,
		Digest:           runDigest,
		GitSummary:       gitSum,
		RecentMilestones: milestones,
		LastCause:        t.Cause,
		SuspendedBy:      t.SuspendedBy,
		Holds:            s.hub.holdLabelsFor(ctx, t.WorkerID, t.ID, t.ParentChatID),
	}, nil
}

func (s *FleetService) SteerTask(ctx context.Context, taskID, inputText string, appendNewline bool) (fleetapi.ActionResult, error) {
	taskID = ids.Resolve(ctx, s.store, ids.Task, taskID)
	t, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return fleetapi.ActionResult{}, err
	}
	if protocol.IsTerminalTaskStatus(t.Status) {
		return fleetapi.ActionResult{}, fmt.Errorf("task %s is already %s", t.SID, t.Status)
	}
	linkedChat, linkedErr := s.store.GetChatSessionByTaskID(ctx, taskID)
	hasLinkedChat := linkedErr == nil && linkedChat.ID != ""
	if causedBy := cause.From(ctx); cause.IsAutomatic(causedBy) {
		if t.Status == protocol.TaskStatusSuspended {
			return fleetapi.ActionResult{}, fmt.Errorf("task %s is suspended by the user; ask the user (ask_user) before steering it", t.SID)
		}
		holdChatID := t.ParentChatID
		if hasLinkedChat {
			holdChatID = linkedChat.ID
		}
		if hold, held := s.hub.holdBlocking(ctx, holdCheck{workerID: t.WorkerID, taskID: t.ID, chatID: holdChatID, text: inputText}); held {
			return fleetapi.ActionResult{}, holdError(hold, s.hub.workerLabel(ctx, t.WorkerID))
		}
	}
	if hasLinkedChat {
		if linkedChat.Status.Busy() {
			rt := s.hub.chatRT(linkedChat.ID)
			rt.mu.Lock()
			rt.followUps = append(rt.followUps, inputText)
			rt.mu.Unlock()
		} else if err := s.hub.sendAgentChat(ctx, linkedChat, hubchat.SendRequest{SessionID: linkedChat.ID, Content: inputText}); err != nil {
			return fleetapi.ActionResult{}, err
		}
	} else if err := s.hub.SendSteer(taskID, inputText, appendNewline); err != nil {
		return fleetapi.ActionResult{}, err
	}

	// Audit event
	ev := store.TaskEvent{
		TaskID:    taskID,
		Kind:      "control",
		Message:   fmt.Sprintf("Steer input sent (%d bytes)", len(inputText)),
		CreatedAt: time.Now().UTC(),
	}
	if id, err := s.store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindEvent, ev)
	// The steer text itself is never audited: it may carry secrets.
	s.hub.recordAudit(ctx, store.AuditEvent{
		Action:   audit.Steer,
		WorkerID: t.WorkerID,
		TaskID:   taskID,
		Message:  ev.Message,
		MetaJSON: audit.Meta(map[string]any{"bytes": len(inputText), "append_newline": appendNewline}),
	})

	return fleetapi.ActionResult{OK: true, TaskID: taskID, TaskSID: t.SID, Status: t.Status}, nil
}

func (s *FleetService) CancelTask(ctx context.Context, taskID string) (fleetapi.ActionResult, error) {
	return s.hub.cancelTaskWithGrace(ctx, ids.Resolve(ctx, s.store, ids.Task, taskID), "", protocol.DefaultStopGraceS)
}

func (s *FleetService) CancelTaskWithGrace(ctx context.Context, taskID string, graceS int) (fleetapi.ActionResult, error) {
	return s.hub.cancelTaskWithGrace(ctx, ids.Resolve(ctx, s.store, ids.Task, taskID), "", graceS)
}

// cancelTask cancels a task with the cause in ctx using the default grace period.
func (h *Hub) cancelTask(ctx context.Context, taskID, note string) (fleetapi.ActionResult, error) {
	return h.cancelTaskWithGrace(ctx, taskID, note, protocol.DefaultStopGraceS)
}

// cancelTaskWithGrace cancels a task with the cause in ctx and a normalized grace period.
// note (a veto reason) is added to the audit message. A cancel by the user that no agent
// asked for places a hold on the session so the orchestrator doesn't simply restart it.
func (h *Hub) cancelTaskWithGrace(ctx context.Context, taskID, note string, graceS int) (fleetapi.ActionResult, error) {
	graceS = protocol.NormalizeStopGraceS(graceS)
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return fleetapi.ActionResult{}, err
	}
	if t.Origin == protocol.TaskOriginExternal {
		return fleetapi.ActionResult{}, fmt.Errorf("task %s was started outside Syre: observed sessions cannot be canceled from Syre", t.SID)
	}
	if protocol.IsTerminalTaskStatus(t.Status) {
		return fleetapi.ActionResult{OK: true, TaskID: taskID, TaskSID: t.SID, Status: t.Status}, nil
	}
	linkedChat, linkedErr := h.store.GetChatSessionByTaskID(ctx, taskID)
	hasLinkedChat := linkedErr == nil && linkedChat.ID != ""
	causedBy := cause.From(ctx)
	if cause.IsAutomatic(causedBy) {
		holdChatID := t.ParentChatID
		if hasLinkedChat {
			holdChatID = linkedChat.ID
		}
		if hold, held := h.holdBlocking(ctx, holdCheck{taskID: t.ID, chatID: holdChatID, sessionOnly: true}); held {
			return fleetapi.ActionResult{}, holdError(hold, h.workerLabel(ctx, t.WorkerID))
		}
	}
	audit := func(msg string) {
		if note != "" {
			msg += " (" + note + ")"
		}
		h.recordAudit(ctx, store.AuditEvent{
			Action:   audit.Cancel,
			WorkerID: t.WorkerID,
			TaskID:   taskID,
			Message:  msg,
			MetaJSON: audit.Meta(map[string]any{"prior_status": t.Status, "grace_s": graceS}),
		})
	}
	defer h.beginDeliveryBatch()()
	h.recordIntervention(ctx, causedBy, "cancel", t.WorkerID, t.ID, t.ParentChatID,
		fmt.Sprintf("%s canceled task %s (%s) on %s (grace %ds)", textutil.Capitalize(cause.DescribeActor(causedBy)), t.SID, t.Agent, h.workerLabel(ctx, t.WorkerID), graceS))
	hold := func() {
		h.holdAfterIntervention(ctx, causedBy, holdSpec{scope: store.HoldScopeSession, workerID: t.WorkerID, taskID: t.ID,
			summary: fmt.Sprintf("The user canceled task %s on %s", t.SID, h.workerLabel(ctx, t.WorkerID))})
	}
	if hasLinkedChat {
		audit("Canceled chat-backed task")
		// Canceled before its chat stops, so the session it backs ends canceled.
		_, _ = h.setTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, "canceled", "", nil, causedBy)
		_, _ = h.StopChatWithGrace(ctx, linkedChat.ID, graceS)
		hold()
		return fleetapi.ActionResult{OK: true, TaskID: taskID, TaskSID: t.SID, Status: protocol.TaskStatusCanceled}, nil
	}
	if t.Status == protocol.TaskStatusQueued {
		audit("Canceled while queued")
		_, _ = h.setTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, "canceled while queued", "", nil, causedBy)
		hold()
		return fleetapi.ActionResult{OK: true, TaskID: taskID, TaskSID: t.SID, Status: protocol.TaskStatusCanceled}, nil
	}

	h.setPendingCause(taskID, protocol.TaskStatusCanceled, causedBy)
	if !h.SendCancelWithGrace(taskID, graceS) {
		audit("Canceled (worker unreachable)")
		_, _ = h.setTaskStatus(ctx, taskID, protocol.TaskStatusCanceled, "canceled (worker unreachable)", "", nil, causedBy)
		hold()
		return fleetapi.ActionResult{OK: true, TaskID: taskID, TaskSID: t.SID, Status: protocol.TaskStatusCanceled}, nil
	}

	ev := store.TaskEvent{
		TaskID:    taskID,
		Kind:      "control",
		Message:   "Cancellation requested",
		CreatedAt: time.Now().UTC(),
	}
	if id, err := h.store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	h.broadcastFleetUpdate(protocol.FleetKindEvent, ev)
	audit("Cancellation requested")
	hold()
	return fleetapi.ActionResult{OK: true, TaskID: taskID, TaskSID: t.SID, Status: protocol.TaskStatusCanceled}, nil
}

// --- orchestrator.ContextProvider & daemon-first RPC helpers ---

// BuildCompactContext produces a token-efficient (<~400 token) live snapshot of fleet facts,
// taxonomy, active sessions, and persisted SQLite memory for the Orchestrator system prompt.
func (s *FleetService) BuildCompactContext(ctx context.Context, sessionID string) string {
	var b strings.Builder
	fs, err := s.FleetStatus(ctx)
	if err == nil && len(fs.Workers) > 0 {
		b.WriteString("Machines:\n")
		for _, w := range fs.Workers {
			line := fmt.Sprintf("- %s (id=%s, %s, %s/%s, active=%d, agents=[%s]",
				w.Name, cmp.Or(w.SID, w.ID), w.Status, w.OS, w.Arch, w.ActiveTasks, strings.Join(w.Agents, ","))
			if w.Facts != nil {
				line += fmt.Sprintf(", virt=%s, %dc/%dGB RAM, %dGB free",
					w.Facts.Virtualization, w.Facts.CPUCores, w.Facts.RAMTotalMB/1024, w.Facts.DiskFreeGB)
				if len(w.Facts.Tools) > 0 {
					var tools []string
					for k, v := range w.Facts.Tools {
						tools = append(tools, k+":"+v)
					}
					sort.Strings(tools)
					if len(tools) > 8 {
						tools = tools[:8]
					}
					line += ", tools=[" + strings.Join(tools, ",") + "]"
				}
				if len(w.Facts.AuthReady) > 0 {
					var ready []string
					for k, ok := range w.Facts.AuthReady {
						if ok {
							ready = append(ready, k)
						}
					}
					sort.Strings(ready)
					if len(ready) > 0 {
						line += ", auth_ready=[" + strings.Join(ready, ",") + "]"
					}
				}
			}
			line += ")\n"
			b.WriteString(line)
		}
	}

	if projects, err := s.store.ListProjects(ctx); err == nil && len(projects) > 0 {
		var pNames []string
		for _, p := range projects {
			pNames = append(pNames, p.Name)
		}
		repos, _ := s.store.ListRepos(ctx, "")
		b.WriteString(fmt.Sprintf("Projects: %d (%s), %d repos\n",
			len(projects), strings.Join(pNames, ", "), len(repos)))
	}

	if fleetMem, err := s.store.ListMemory(ctx, "fleet", 6); err == nil && len(fleetMem) > 0 {
		b.WriteString("Fleet Memory:\n")
		for _, m := range fleetMem {
			b.WriteString(fmt.Sprintf("- %s: %s\n", m.Key, m.Summary))
		}
	}
	if sessionID != "" {
		if sessMem, err := s.store.ListMemory(ctx, "session:"+sessionID, 6); err == nil && len(sessMem) > 0 {
			for _, m := range sessMem {
				if m.Key == "thread_checkpoint" {
					continue
				}
				b.WriteString(fmt.Sprintf("- [session] %s: %s\n", m.Key, m.Summary))
			}
		}
	}
	return b.String()
}

// ScanCheckouts deterministically scans one or all online machines via syred RPC (zero agent LLM calls).
func (s *FleetService) ScanCheckouts(ctx context.Context, workerID, rootPath, query string) (map[string]any, error) {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	var targets []store.Worker
	for _, w := range workers {
		if w.Status != store.WorkerOnline || !s.hub.IsWorkerConnected(w.ID) {
			continue
		}
		if workerID != "" && w.ID != workerID && w.SID != workerID && !strings.EqualFold(w.Name, workerID) {
			continue
		}
		targets = append(targets, w)
	}
	if len(targets) == 0 {
		return map[string]any{"scanned_workers": 0, "results": []any{}}, nil
	}

	type workerScan struct {
		WorkerID   string                       `json:"worker_id"`
		WorkerName string                       `json:"worker_name"`
		RootPath   string                       `json:"root_path,omitempty"`
		Matches    []protocol.CheckoutScanMatch `json:"matches"`
		NoOp       bool                         `json:"no_op"`
		Error      string                       `json:"error,omitempty"`
	}
	results := make([]workerScan, len(targets))
	var wg sync.WaitGroup
	for i, w := range targets {
		wg.Add(1)
		go func(idx int, wk store.Worker) {
			defer wg.Done()
			rpcCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			env, rErr := s.hub.RequestWorker(rpcCtx, wk.ID, protocol.MsgCheckoutScan, protocol.CheckoutScanRequest{
				RootPath: rootPath,
				Query:    query,
			})
			if rErr != nil {
				results[idx] = workerScan{WorkerID: wk.ID, WorkerName: wk.Name, Matches: []protocol.CheckoutScanMatch{}, Error: rErr.Error()}
				return
			}
			res, dErr := protocol.DecodePayload[protocol.CheckoutScanResult](env)
			if dErr != nil {
				results[idx] = workerScan{WorkerID: wk.ID, WorkerName: wk.Name, Matches: []protocol.CheckoutScanMatch{}, Error: dErr.Error()}
				return
			}
			results[idx] = workerScan{
				WorkerID:   wk.ID,
				WorkerName: wk.Name,
				RootPath:   res.RootPath,
				Matches:    res.Matches,
				NoOp:       len(res.Matches) == 0 && res.Error == "",
				Error:      res.Error,
			}
		}(i, w)
	}
	wg.Wait()

	return map[string]any{
		"scanned_workers": len(targets),
		"results":         results,
	}, nil
}

// --- orchestrator.ToolRunner implementation ---

func (s *FleetService) ToolDefinitions() []orchestrator.ToolDef {
	return []orchestrator.ToolDef{
		{Name: "fleet_status", Description: fleetapi.FleetStatusDesc, Parameters: fleetapi.FleetStatusSchema},
		{Name: "backlog", Description: fleetapi.BacklogDesc, Parameters: fleetapi.BacklogSchema},
		{Name: "manage_work", Description: fleetapi.ManageWorkDesc, Parameters: fleetapi.ManageWorkSchema},
		{Name: "control", Description: fleetapi.ControlDesc, Parameters: fleetapi.ControlSchema},
		{Name: "set_policy", Description: fleetapi.SetPolicyDesc, Parameters: fleetapi.SetPolicySchema},
		{Name: "reply", Description: fleetapi.ReplyDesc, Parameters: fleetapi.ReplySchema},
		{Name: "inspect", Description: fleetapi.InspectToolDescription, Parameters: fleetapi.InspectSchema},
		{Name: "memory", Description: fleetapi.MemoryDesc, Parameters: fleetapi.MemorySchema},
	}
}

func (s *FleetService) ExecuteTool(ctx context.Context, name string, args jsontext.Value) (any, error) {
	// Tool calls made by the Orchestrator LLM are audited as "orchestrator".
	ctx = audit.WithDefaultActor(ctx, string(audit.SourceOrchestrator), audit.SourceOrchestrator)
	switch name {
	case "fleet_status":
		var in fleetapi.FleetStatusInput
		if len(args) > 0 {
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, fmt.Errorf("invalid fleet_status args: %w", err)
			}
		}
		return s.FleetStatusView(ctx, in)

	case "backlog":
		var in fleetapi.BacklogInput
		if len(args) > 0 {
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, fmt.Errorf("invalid backlog args: %w", err)
			}
		}
		return s.Backlog(ctx, in)

	case "manage_work":
		var in fleetapi.ManageWorkInput
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid manage_work args: %w", err)
		}
		return s.ManageWork(ctx, in)

	case "control":
		var in fleetapi.ControlInput
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid control args: %w", err)
		}
		return s.Control(ctx, in, nil)

	case "set_policy":
		var in fleetapi.SetPolicyInput
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid set_policy args: %w", err)
		}
		return s.SetPolicy(ctx, in)

	case "reply":
		var in fleetapi.ReplyInput
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid reply args: %w", err)
		}
		return s.Reply(ctx, in, nil)

	case "inspect":
		var req fleetapi.InspectRequest
		if err := json.Unmarshal(args, &req); err != nil {
			return nil, fmt.Errorf("invalid inspect args: %w", err)
		}
		return s.Inspect(ctx, req)

	case "memory":
		var in fleetapi.MemoryInput
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("invalid memory args: %w", err)
		}
		return s.Memory(ctx, in)

	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}
