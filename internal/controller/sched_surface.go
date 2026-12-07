package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The Orchestrator's scheduling surface (SYR-QGCRG). Per docs/design/autopilot.md the
// scheduling capabilities are actions on the lean tools, not new tools:
//
//	fleet snapshot      fleet_status detail=machines (headroom, load, policy, facts)
//	explain placement   manage_work action=explain (dry run) · inspect kind=placement (why it went there)
//	profiles            inspect kind=profile
//	attempts            inspect kind=attempts
//	rules               inspect kind=rules (read-only: the Orchestrator never writes rules)
//	requeue             manage_work action=requeue
//	migrate             manage_work action=migrate
//	request_override    request_override (break glass; the user approves)
//
// Each has a REST twin with the same answer: POST /api/placement/explain,
// GET /api/issues/{id}/inspect?kind=placement, GET /api/work-profiles,
// GET /api/tasks/{id}/attempts (and /api/issues/{id}/attempts),
// GET /api/placement/rules[?target=], POST /api/tasks/{id}/requeue (and
// /api/issues/{id}/requeue), POST /api/tasks/{id}/migrate, POST /api/overrides.
// docs/design/autopilot.md ("Scheduling surface") is the reference for the scheduler skill.

// --- manage_work: dispatch / explain ------------------------------------------------------

// dispatchRequestFor builds the DispatchRequest of a manage_work dispatch (or explain)
// item, so a dry run takes exactly the path the real dispatch would.
func (s *FleetService) dispatchRequestFor(ctx context.Context, projID string, item WorkItemInput) DispatchRequest {
	req := DispatchRequest{
		ProjectID:    projID,
		Title:        item.Title,
		Agent:        item.Agent,
		Model:        item.Model,
		Prompt:       item.Prompt,
		Mode:         item.Mode,
		Kind:         item.Kind,
		WorkKey:      item.WorkKey,
		Requirements: item.Requirements,
	}
	if o, fromChat := chatOriginFrom(ctx); fromChat {
		req.ParentChatID = o.id
	} else if c := causeFrom(ctx); (c.Actor == store.ActorOrchestrator || c.Actor == store.ActorAgent) && c.ActorID != "" {
		if _, err := s.store.GetChatSession(ctx, c.ActorID); err == nil {
			req.ParentChatID = c.ActorID
		}
	}
	if ref := strings.TrimSpace(item.ID); ref != "" {
		tkID := resolveRef(ctx, s.store, ids.Issue, ref)
		if tk, err := s.store.GetIssue(ctx, tkID); err == nil {
			req.IssueID = tk.ID
			req.IssueTitle = oneLine(tk.Title, 160)
			if strings.TrimSpace(item.Project) == "" && tk.ProjectID != "" {
				req.ProjectID = tk.ProjectID
			}
			if strings.TrimSpace(req.Title) == "" && tk.Title != "" {
				req.Title = tk.Title
			}
			if strings.TrimSpace(item.Repo) == "" {
				if bindings, bErr := s.store.ListIssueRepoBindings(ctx, tk.ID); bErr == nil && len(bindings) > 0 {
					req.RepoID = bindings[0].RepoID
				}
			}
		}
	}
	if m := strings.TrimSpace(item.Machine); m != "" {
		resolved := s.hub.resolveMachine(ctx, m)
		if _, err := s.store.GetWorker(ctx, resolved); err == nil {
			req.WorkerSelector.WorkerID = resolved
		} else {
			req.WorkerSelector.Name = m
		}
	}
	if r := strings.TrimSpace(item.Repo); r != "" {
		if strings.HasPrefix(r, "/") || strings.HasPrefix(r, "~") || strings.HasPrefix(r, ".") || strings.ContainsAny(r, "/\\") {
			req.RepoPath = r
		} else if repo, rErr := s.resolveRepoInProject(ctx, req.ProjectID, r); rErr == nil {
			req.RepoID = repo.ID
			req.RepoPath = "~"
		} else {
			req.RepoPath = r
		}
	} else if req.RepoID != "" {
		req.RepoPath = "~"
	} else {
		req.RepoPath, req.CreateWorkdir = s.hub.defaultDispatchFolder(ctx)
	}
	return req
}

// --- manage_work: requeue ---------------------------------------------------------------

// errRequeueRefused marks a task requeue refused before anything changed.
var errRequeueRefused = errors.New("requeue refused")

// RequeueTask puts an unfinished ad-hoc task back in the queue, off its machine, for
// the scheduler to place again (manage_work action=requeue on a task, and
// POST /api/tasks/{id}/requeue): work stranded on a machine that went away. A task its
// connected machine still runs is refused (stop or migrate it), as is one that ended.
// An issue ref requeues the issue. An automatic caller (the Orchestrator) is refused by a
// hold on the session, as its stop and steer are.
func (s *FleetService) RequeueTask(ctx context.Context, ref, note string) (any, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("id is required for requeue")
	}
	tkID := resolveRef(ctx, s.store, ids.Issue, ref)
	if _, err := s.store.GetIssue(ctx, tkID); err == nil {
		updated, err := s.hub.RequeueIssue(ctx, tkID, note)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": updated.ID, "sid": updated.SID, "status": updated.Status}, nil
	}
	t, err := s.store.GetTask(ctx, resolveRef(ctx, s.store, ids.Task, ref))
	if err != nil {
		return nil, fmt.Errorf("task %s: %w", ref, err)
	}
	if protocol.IsTerminalTaskStatus(t.Status) {
		return nil, fmt.Errorf("%w: task %s already ended (%s); dispatch it again, or migrate it to carry its work to another machine", errRequeueRefused, t.SID, t.Status)
	}
	if t.Status != protocol.TaskStatusQueued && t.WorkerID != "" && s.hub.IsWorkerConnected(t.WorkerID) {
		// Requeueing only moves the row: the session would keep running there.
		return nil, fmt.Errorf("%w: task %s is %s on %s, which is connected; stop it (control) or migrate it instead", errRequeueRefused, t.SID, t.Status, s.hub.workerLabel(ctx, t.WorkerID))
	}
	cause := causeFrom(ctx)
	if isAutomatic(cause) {
		if hd, held := s.hub.holdBlocking(ctx, holdCheck{taskID: t.ID, chatID: t.ParentChatID, sessionOnly: true}); held {
			return nil, fmt.Errorf("%w: %w", errRequeueRefused, holdError(hd, s.hub.workerLabel(ctx, t.WorkerID)))
		}
	}
	ok, err := s.store.RequeueTask(ctx, t.ID, "", false, cause)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: task %s ended before it could be requeued", errRequeueRefused, t.SID)
	}
	s.hub.recordAudit(withCause(ctx, cause), store.AuditEvent{Action: AuditTaskRequeue, WorkerID: t.WorkerID, TaskID: t.ID,
		Message: fmt.Sprintf("Requeued task %s off %s", t.SID, s.hub.workerLabel(ctx, t.WorkerID))})
	s.hub.kickScheduler()
	return ActionResult{OK: true, TaskID: t.ID, TaskSID: t.SID, Status: protocol.TaskStatusQueued}, nil
}

// AuditTaskRequeue is the audit action of requeueing an ad-hoc task.
const AuditTaskRequeue = "task.requeue"

// handleRequeueTask serves POST /api/tasks/{id}/requeue.
func (s *Server) handleRequeueTask(w http.ResponseWriter, r *http.Request) {
	res, err := s.service.RequeueTask(r.Context(), r.PathValue("id"), "")
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, errRequeueRefused):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// --- manage_work: migrate ---------------------------------------------------------------

// MigrateSummary is the compact manage_work action=migrate result (the full
// MigrateResult, with the handoff note and file lists, is in POST /api/tasks/{id}/migrate
// and the task's timeline).
type MigrateSummary struct {
	TaskSID    string `json:"task_sid"`
	NewTaskID  string `json:"new_task_id,omitempty"`
	NewTaskSID string `json:"new_task_sid,omitempty"`
	// NewChatSID is the issue chat that carries on, for a migrated issue chat.
	NewChatSID string `json:"new_chat_sid,omitempty"`
	From       string `json:"from"`
	To         string `json:"to"`
	Status     string `json:"status,omitempty"`
	Attempt    int    `json:"attempt"`
	Branch     string `json:"branch,omitempty"`
	Repos      int    `json:"repos,omitzero"`
	// FromOffline: the old machine was offline; the work carried on from the hub's latest
	// stored turn.
	FromOffline bool   `json:"from_offline,omitzero"`
	ResumeNote  string `json:"resume_note,omitempty"`
}

func (s *FleetService) summarizeMigration(ctx context.Context, r MigrateResult) MigrateSummary {
	return MigrateSummary{
		TaskSID: r.TaskSID, NewTaskID: r.NewTaskID, NewTaskSID: r.NewTaskSID, NewChatSID: r.NewChatSID, Repos: len(r.Repos),
		From: s.hub.workerLabel(ctx, r.From), To: s.hub.workerLabel(ctx, r.To),
		Status: r.Status, Attempt: r.Attempt, Branch: r.Branch, FromOffline: r.FromOffline,
		ResumeNote: r.ResumeNote,
	}
}

// migrateItem runs manage_work action=migrate for one item: id (task, or an issue's
// latest task), machine (where to) and note (why).
func (s *FleetService) migrateItem(ctx context.Context, item WorkItemInput) (MigrateSummary, error) {
	ref, to := strings.TrimSpace(item.ID), strings.TrimSpace(item.Machine)
	if ref == "" {
		return MigrateSummary{}, errors.New("id (the task or issue) is required for migrate")
	}
	if to == "" {
		return MigrateSummary{}, errors.New("machine (where to move it) is required for migrate")
	}
	res, err := s.MigrateTask(ctx, ref, MigrateRequest{To: to, Reason: strings.TrimSpace(item.Note)})
	if err != nil {
		if res.Stage != "" {
			return MigrateSummary{}, fmt.Errorf("migration of %s failed at %s: %w; the old task is stopped, so migrate or requeue it again", cmpOr(res.TaskSID, ref), res.Stage, err)
		}
		return MigrateSummary{}, err
	}
	return s.summarizeMigration(ctx, res), nil
}

// --- manage_work: switch_machine --------------------------------------------------------

// SwitchSummary is the compact manage_work action=switch_machine result (the full
// SwitchResult is in POST /api/chats/{id}/switch-machine).
type SwitchSummary struct {
	ChatSID     string                 `json:"chat_sid"`
	From        string                 `json:"from"`
	To          string                 `json:"to"`
	Session     protocol.SwitchSession `json:"session"`
	Repos       int                    `json:"repos,omitzero"`
	FromOffline bool                   `json:"from_offline,omitzero"`
}

// switchItem runs manage_work action=switch_machine for one item: id (the chat) and
// machine (where to).
func (s *FleetService) switchItem(ctx context.Context, item WorkItemInput) (SwitchSummary, error) {
	ref, to := strings.TrimSpace(item.ID), strings.TrimSpace(item.Machine)
	if ref == "" || to == "" {
		return SwitchSummary{}, errors.New("switch_machine needs id (the chat) and machine (where to)")
	}
	res, err := s.hub.SwitchChatMachine(ctx, ref, SwitchRequest{WorkerID: to})
	if err != nil {
		return SwitchSummary{}, err
	}
	return SwitchSummary{ChatSID: res.ChatSID, From: s.hub.workerLabel(ctx, res.From), To: s.hub.workerLabel(ctx, res.To),
		Session: res.Session, Repos: len(res.Repos), FromOffline: res.FromOffline}, nil
}

// remoteSwitch is POST /api/chats/{id}/switch-machine.
func (c *RemoteFleetClient) remoteSwitch(ctx context.Context, item WorkItemInput) (any, error) {
	ref, to := strings.TrimSpace(item.ID), strings.TrimSpace(item.Machine)
	if ref == "" || to == "" {
		return nil, errors.New("switch_machine needs id (the chat) and machine (where to)")
	}
	var res SwitchResult
	if err := c.doJSON(ctx, http.MethodPost, "/api/chats/"+url.PathEscape(ref)+"/switch-machine", SwitchRequest{WorkerID: to}, &res); err != nil {
		return nil, err
	}
	return SwitchSummary{ChatSID: res.ChatSID, From: res.From, To: res.To, Session: res.Session, Repos: len(res.Repos), FromOffline: res.FromOffline}, nil
}

// migrationTask resolves a migrate target: a task, or an issue (its latest task).
func (s *FleetService) migrationTask(ctx context.Context, ref string) (store.Task, error) {
	t, err := s.store.GetTask(ctx, resolveRef(ctx, s.store, ids.Task, ref))
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return t, err
	}
	task, issueID, rErr := s.resolveInspectTarget(ctx, ref)
	if rErr != nil {
		return store.Task{}, err
	}
	if task.ID == "" {
		return store.Task{}, fmt.Errorf("%w: issue %s has no run to migrate", errMigrateRefused, issueID)
	}
	return task, nil
}

// migrationHold is the hold that refuses an automatic migration: a hold on the
// session (the user stopped or paused it) or on the machine it would move to.
func (h *Hub) migrationHold(ctx context.Context, t store.Task, to string) error {
	if !isAutomatic(causeFrom(ctx)) {
		return nil
	}
	if hd, held := h.holdBlocking(ctx, holdCheck{taskID: t.ID, chatID: t.ParentChatID, sessionOnly: true}); held {
		return fmt.Errorf("%w: %w", errMigrateRefused, holdError(hd, h.workerLabel(ctx, t.WorkerID)))
	}
	if hd, held := h.holdBlocking(ctx, holdCheck{workerID: to, text: t.Prompt, restart: true}); held {
		return fmt.Errorf("%w: %w", errMigrateRefused, holdError(hd, h.workerLabel(ctx, to)))
	}
	return nil
}

// --- inspect kind=attempts --------------------------------------------------------------

// AttemptHistory is the attempt lineage of an issue or task: every attempt of a Syre
// issue, or of an ad-hoc task together with the tasks it was migrated from (followed
// through prev_attempt_id), oldest first, with machine names.
type AttemptHistory struct {
	IssueID  string          `json:"issue_id,omitempty"`
	TaskID   string          `json:"task_id,omitempty"`
	Attempts []store.Attempt `json:"attempts"`
}

// errAttemptsTarget is inspect kind=attempts without a target.
var errAttemptsTarget = &inspectFailure{Status: http.StatusBadRequest, Msg: "target is required: an issue or task"}

// maxAttemptHops bounds how many migrations back an ad-hoc lineage is followed.
const maxAttemptHops = 16

// AttemptHistory lists the attempts of target (an issue or task ref).
func (s *FleetService) AttemptHistory(ctx context.Context, target string) (AttemptHistory, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return AttemptHistory{}, errAttemptsTarget
	}
	task, issueID, err := s.resolveInspectTarget(ctx, target)
	if err != nil {
		return AttemptHistory{}, err
	}
	out := AttemptHistory{TaskID: task.ID, Attempts: []store.Attempt{}}
	var rows []store.Attempt
	if s.hub.taskIsSyreIssue(ctx, issueID) {
		out.IssueID = issueID
		rows, err = s.store.ListAttempts(ctx, issueID, "")
	} else if task.ID != "" {
		rows, err = s.adHocLineage(ctx, task.ID)
	}
	if err != nil {
		return AttemptHistory{}, err
	}
	names := map[string]string{}
	for i := range rows {
		if id := rows[i].WorkerID; id != "" {
			if _, ok := names[id]; !ok {
				names[id] = s.hub.workerLabel(ctx, id)
			}
			rows[i].Machine = names[id]
		}
	}
	if rows != nil {
		out.Attempts = rows
	}
	return out, nil
}

// adHocLineage is taskID's attempts preceded by those of the tasks it was migrated
// from: each migration's attempt names the attempt it continues (on the old task).
func (s *FleetService) adHocLineage(ctx context.Context, taskID string) ([]store.Attempt, error) {
	rows, err := s.store.ListAttempts(ctx, "", taskID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{taskID: true}
	for hop := 0; hop < maxAttemptHops && len(rows) > 0; hop++ {
		prevID := ""
		for _, a := range rows {
			if a.PrevAttemptID != "" && a.TaskID == rows[0].TaskID {
				prevID = a.PrevAttemptID
				break
			}
		}
		if prevID == "" {
			break
		}
		prev, err := s.store.GetAttempt(ctx, prevID)
		if errors.Is(err, store.ErrNotFound) {
			break // the attempt it continues was pruned: the lineage starts here
		}
		if err != nil {
			return nil, err
		}
		if seen[prev.TaskID] || prev.IssueID != "" {
			break
		}
		seen[prev.TaskID] = true
		older, err := s.store.ListAttempts(ctx, "", prev.TaskID)
		if err != nil {
			return nil, err
		}
		rows = append(older, rows...)
	}
	return rows, nil
}

func (s *FleetService) inspectAttempts(ctx context.Context, req InspectRequest) (InspectResult, error) {
	h, err := s.AttemptHistory(ctx, req.Target)
	if err != nil {
		return InspectResult{}, err
	}
	res := InspectResult{Target: req.Target, Kind: req.Kind, TaskID: h.TaskID, IssueID: h.IssueID}
	text := "No attempts recorded yet."
	if len(h.Attempts) > 0 {
		b, err := json.Marshal(h, protocol.JSONOptions)
		if err != nil {
			return InspectResult{}, err
		}
		text = string(b)
	}
	applyPage(&res, protocol.PageText(text, req.MaxLines, req.Offset))
	return res, nil
}

// handleListTaskAttempts serves GET /api/tasks/{id}/attempts: the same lineage as
// inspect kind=attempts (an issue task lists its issue's attempts).
func (s *Server) handleListTaskAttempts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetTask(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	h, err := s.service.AttemptHistory(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

// --- inspect kind=rules -----------------------------------------------------------------

// PlacementRuleView is a placement rule with its machine's name.
type PlacementRuleView struct {
	store.PlacementRule `json:",inline"`
	TargetName          string `json:"target_name,omitempty"`
}

// PlacementRuleScope is the scope rules were matched against (inspect with a target).
type PlacementRuleScope struct {
	Project string `json:"project,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Branch  string `json:"branch,omitempty"`
	WorkKey string `json:"work_key,omitempty"`
}

// PlacementRules is the read-only rule listing: all active rules (all: ended and
// expired too), or the active rules that cover target's work.
type PlacementRules struct {
	Scope *PlacementRuleScope `json:"scope,omitzero"`
	Rules []PlacementRuleView `json:"rules"`
}

// PlacementRules lists placement rules. target is a task, issue or work key (it
// contains "/"); "" lists every rule. Rules are read through the store, whoever wrote
// them (the user, the Orchestrator over REST, or learned from migrations).
func (s *FleetService) PlacementRules(ctx context.Context, target string, all bool) (PlacementRules, error) {
	target = strings.TrimSpace(target)
	at := s.hub.directiveClock()
	if all && target == "" {
		at = time.Time{}
	}
	var (
		rules []store.PlacementRule
		out   PlacementRules
	)
	if target == "" {
		list, err := s.store.ListPlacementRules(ctx, at)
		if err != nil {
			return PlacementRules{}, err
		}
		rules = list
	} else {
		sc, err := s.ruleScopeOf(ctx, target)
		if err != nil {
			return PlacementRules{}, err
		}
		rules = s.hub.placementRulesFor(ctx, sc)
		out.Scope = &PlacementRuleScope{Project: cmpOr(sc.ProjectSID, sc.ProjectID), Repo: sc.Repo, Branch: sc.Branch, WorkKey: sc.WorkKey}
	}
	out.Rules = make([]PlacementRuleView, 0, len(rules))
	for _, r := range rules {
		v := PlacementRuleView{PlacementRule: r}
		if r.TargetKind == store.RuleTargetMachine {
			v.TargetName = s.hub.workerLabel(ctx, r.Target)
		}
		out.Rules = append(out.Rules, v)
	}
	return out, nil
}

// ruleScopeOf is the placement scope of a task, an issue (its latest task, else the
// issue itself) or a bare work key.
func (s *FleetService) ruleScopeOf(ctx context.Context, target string) (placementScope, error) {
	if strings.Contains(target, "/") {
		return placementScope{WorkKey: target}, nil
	}
	task, issueID, err := s.resolveInspectTarget(ctx, target)
	if err != nil {
		return placementScope{}, err
	}
	key := task.WorkKey
	if key == "" {
		key = s.hub.workKeyFor(ctx, store.Attempt{IssueID: issueID, TaskID: task.ID}, task)
	}
	if task.ID != "" {
		return s.hub.placementScopeOf(ctx, task.ProjectID, task.RepoID, task.Workdir, task.Branch, key), nil
	}
	tk, err := s.store.GetIssue(ctx, issueID)
	if err != nil {
		return placementScope{}, err
	}
	repoID, branch := "", ""
	if bs, bErr := s.store.ListIssueRepoBindings(ctx, tk.ID); bErr == nil && len(bs) > 0 {
		repoID, branch = bs[0].RepoID, cmpOr(bs[0].TargetBranch, bs[0].BaseBranch)
	}
	return s.hub.placementScopeOf(ctx, tk.ProjectID, repoID, "", branch, key), nil
}

func (s *FleetService) inspectRules(ctx context.Context, req InspectRequest) (InspectResult, error) {
	rules, err := s.PlacementRules(ctx, req.Target, false)
	if err != nil {
		return InspectResult{}, err
	}
	b, err := json.Marshal(rules, protocol.JSONOptions)
	if err != nil {
		return InspectResult{}, err
	}
	res := InspectResult{Target: req.Target, Kind: req.Kind}
	applyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
	return res, nil
}

// --- request_override on the external /mcp ----------------------------------------------

// OverrideBackend files break-glass requests from the external /mcp (and `syre mcp`).
// Orchestrator chats register their own request_override, tied to the chat.
type OverrideBackend interface {
	RequestOverride(ctx context.Context, in requestOverrideInput) (store.Override, error)
}

// RequestOverride files an override request with no chat: it always waits for the
// user (override_self_approve applies only to an Orchestrator chat's own requests).
func (s *FleetService) RequestOverride(ctx context.Context, in requestOverrideInput) (store.Override, error) {
	return s.hub.createOverride(ctx, "", in)
}

func (b serverControlPlane) RequestOverride(ctx context.Context, in requestOverrideInput) (store.Override, error) {
	return b.FleetService.RequestOverride(withDefaultAuditActor(ctx, auditSourceMCP, auditSourceMCP), in)
}

// RequestOverride is POST /api/overrides.
func (c *RemoteFleetClient) RequestOverride(ctx context.Context, in requestOverrideInput) (store.Override, error) {
	var o store.Override
	err := c.doJSON(ctx, http.MethodPost, "/api/overrides", in, &o)
	return o, err
}

// externalOverrideReply is the external request_override result: there is no chat to
// tell later, so it says where the decision shows.
func externalOverrideReply(o store.Override) map[string]any {
	return map[string]any{
		"override": o.SID, "status": o.Status, "consequences": o.Consequences,
		"message": "Waiting for the user in Syre (Needs you). Don't act as if it were approved; the decision shows in inspect kind=events.",
	}
}

func registerRequestOverrideTool(srv *mcp.Server, b OverrideBackend) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "request_override",
		Description: requestOverrideDesc,
		InputSchema: requestOverrideSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in requestOverrideInput) (*mcp.CallToolResult, any, error) {
		o, err := b.RequestOverride(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return jsonToolResult(externalOverrideReply(o))
	})
}

// --- RemoteFleetClient (syre mcp over REST) ---------------------------------------------

// remoteRequeue requeues an issue, else a task, over REST.
func (c *RemoteFleetClient) remoteRequeue(ctx context.Context, item WorkItemInput) (any, error) {
	ref := strings.TrimSpace(item.ID)
	if ref == "" {
		return nil, errors.New("id is required for requeue")
	}
	var res any
	err := c.doJSON(ctx, http.MethodPost, "/api/issues/"+url.PathEscape(ref)+"/requeue", map[string]string{"note": item.Note}, &res)
	var apiErr *APIError
	if err != nil && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		res = nil
		err = c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(ref)+"/requeue", nil, &res)
	}
	return res, err
}

// remoteMigrate is POST /api/tasks/{id}/migrate, summarized like manage_work's.
func (c *RemoteFleetClient) remoteMigrate(ctx context.Context, item WorkItemInput) (any, error) {
	ref, to := strings.TrimSpace(item.ID), strings.TrimSpace(item.Machine)
	if ref == "" {
		return nil, errors.New("id (the task or issue) is required for migrate")
	}
	if to == "" {
		return nil, errors.New("machine (where to move it) is required for migrate")
	}
	var res MigrateResult
	if err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(ref)+"/migrate", MigrateRequest{To: to, Reason: item.Note}, &res); err != nil {
		return nil, err
	}
	return MigrateSummary{TaskSID: res.TaskSID, NewTaskID: res.NewTaskID, NewTaskSID: res.NewTaskSID, From: res.From, To: res.To,
		Status: res.Status, Attempt: res.Attempt, Branch: res.Branch, NewChatSID: res.NewChatSID, Repos: len(res.Repos),
		FromOffline: res.FromOffline, ResumeNote: res.ResumeNote}, nil
}

// remoteExplain is POST /api/placement/explain.
func (c *RemoteFleetClient) remoteExplain(ctx context.Context, req DispatchRequest) (any, error) {
	var res DispatchResult
	if err := c.doJSON(ctx, http.MethodPost, "/api/placement/explain", req, &res); err != nil {
		return nil, err
	}
	if res.Placement != nil {
		return res.Placement, nil
	}
	return res, nil
}

// remoteRules is GET /api/placement/rules (inspect kind=rules with no target).
func (c *RemoteFleetClient) remoteRules(ctx context.Context, req InspectRequest) (InspectResult, error) {
	var rules PlacementRules
	if err := c.doJSON(ctx, http.MethodGet, "/api/placement/rules", nil, &rules); err != nil {
		return InspectResult{}, err
	}
	b, err := json.Marshal(rules, protocol.JSONOptions)
	if err != nil {
		return InspectResult{}, err
	}
	res := InspectResult{Target: req.Target, Kind: protocol.InspectKindRules}
	applyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
	return res, nil
}
