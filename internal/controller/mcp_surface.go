package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// --- Inputs & Outputs for the consolidated Orchestrator + /mcp surface ---

// applyWorkItemHints merges item.Hints and top-level Agent/Model/Machine convenience
// fields into dst. If top-level Agent changes the agent without a new Model, any
// stale model hint from the previous agent is cleared.
func applyWorkItemHints(dst *store.IssueHints, item fleetapi.WorkItemInput) {
	prevAgent := dst.Agent
	if item.Hints != nil {
		*dst = *item.Hints
	}
	if a := strings.TrimSpace(item.Agent); a != "" {
		if !strings.EqualFold(a, prevAgent) && strings.TrimSpace(item.Model) == "" && (item.Hints == nil || strings.TrimSpace(item.Hints.Model) == "") {
			dst.Model = ""
			dst.Effort = ""
		}
		dst.Agent = a
	}
	if m := strings.TrimSpace(item.Model); m != "" {
		dst.Model = m
	}
	if mach := strings.TrimSpace(item.Machine); mach != "" {
		dst.Machine = mach
	}
}

// --- FleetService implementation of SurfaceBackend ---

func formatDirectiveLine(d store.Directive) string {
	s := fmt.Sprintf("%s %s %s", d.SID, d.Kind, d.Target)
	if d.Params.MaxConcurrency != nil {
		s += fmt.Sprintf(" max=%d", *d.Params.MaxConcurrency)
	}
	if d.Params.Fallback != "" {
		s += " fallback=" + d.Params.Fallback
	}
	if d.Until != nil {
		s += " until " + d.Until.UTC().Format("15:04Z")
	}
	return s
}

func (s *FleetService) FleetStatusView(ctx context.Context, in fleetapi.FleetStatusInput) (any, error) {
	fs, err := s.FleetStatus(ctx)
	if err != nil {
		return nil, err
	}
	detail := strings.ToLower(strings.TrimSpace(in.Detail))
	machine := strings.TrimSpace(in.Machine)
	if detail == "" {
		if machine != "" {
			detail = "machines"
		} else {
			detail = "summary"
		}
	}
	switch detail {
	case "machines":
		out := make([]fleetapi.MachineDetailRow, 0, len(fs.Workers))
		for _, w := range fs.Workers {
			if machine != "" && w.ID != machine && w.SID != machine && !strings.EqualFold(w.Name, machine) {
				continue
			}
			out = append(out, fleetapi.MachineRow(w))
		}
		return map[string]any{"machines": out}, nil
	case "history":
		subjects, worker, err := fleetapi.HistorySubjects(in, fs.Workers)
		if err != nil {
			return nil, err
		}
		rng := cmp.Or(in.Range, "12h")
		span, ok := metricRanges[rng]
		if !ok || s.hub == nil {
			return nil, fmt.Errorf("range must be 1h, 12h, 24h, 3d or 1w")
		}
		series, err := s.hub.MetricHistory(ctx, subjects, worker, span)
		if err != nil {
			return nil, err
		}
		return map[string]any{"range": rng, "series": series}, nil
	case "summary":
		counts := map[string]int{}
		online := 0
		for _, w := range fs.Workers {
			if w.Status == store.WorkerOnline {
				online++
			}
			counts[fleetapi.WorkerCapabilityKey(w)]++
		}
		keys := make([]string, 0, len(counts))
		for k := range counts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		groups := make([]string, 0, len(keys))
		for _, k := range keys {
			groups = append(groups, fmt.Sprintf("%dx %s", counts[k], k))
		}

		res := fleetapi.FleetSummaryResult{
			Online:      online,
			Total:       len(fs.Workers),
			ActiveTasks: fs.ActiveTasksCount,
			Paused:      fs.Pause.Paused,
			Groups:      groups,
			Capacity:    fs.Capacity.Summary(),
		}
		if s.hub != nil {
			res.MachineGroups, res.Scope = s.hub.scopeSummary(ctx, fs.Workers)
			res.Autopilot = s.hub.AutopilotState(ctx).State
			now := s.hub.directiveClock()
			if dirs, err := s.store.ListDirectives(ctx, store.DirectiveFilter{ActiveOnly: true, Now: now, Limit: 20}); err == nil {
				for _, d := range dirs {
					if d.ActiveAt(now) {
						res.Directives = append(res.Directives, formatDirectiveLine(d))
					}
				}
			}
			if holds, err := s.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true, Limit: 20}); err == nil {
				for _, hd := range holds {
					if hd.Active() {
						res.Holds = append(res.Holds, fmt.Sprintf("%s %s: %s", hd.SID, s.hub.holdScopeLabel(ctx, hd), textutil.Clip(hd.Summary, 60)))
					}
				}
			}
			// Include exhausted usage windows as usage holds.
			if accts, err := s.hub.agentAccountViews(ctx); err == nil {
				for _, a := range accts {
					if u, exhausted := a.AgentAccount.ExhaustedWindow(now); exhausted {
						res.Holds = append(res.Holds, fmt.Sprintf("usage:%s/%s (%s) until %s", a.Agent, a.ID, u.Window, u.ResetsAt))
					}
				}
			}
		}
		return res, nil
	default:
		return nil, fmt.Errorf("invalid detail %q (want summary or machines)", in.Detail)
	}
}

func (s *FleetService) Backlog(ctx context.Context, in fleetapi.BacklogInput) (fleetapi.BacklogResult, error) {
	b := &backlogView{s: s, issueStatus: in.IssueStatus, priority: strings.TrimSpace(in.Priority), taskStatus: in.TaskStatus, limit: in.Limit}
	if b.limit <= 0 {
		b.limit = 50
	}
	if b.limit > 200 {
		b.limit = 200
	}
	if ref := strings.TrimSpace(in.Project); ref != "" {
		if p, err := s.hub.resolveProject(ctx, ref); err == nil {
			b.projID = p.ID
		} else {
			b.projID = ids.Resolve(ctx, s.store, ids.Project, ref)
		}
	}
	b.parentID = ids.Resolve(ctx, s.store, ids.Issue, strings.TrimSpace(in.Parent))

	out := fleetapi.BacklogResult{Issues: []fleetapi.BacklogIssueRow{}}
	out.Projects = b.projectRows(ctx)
	if err := b.addIssues(ctx, &out); err != nil {
		return fleetapi.BacklogResult{}, err
	}
	// Include ad-hoc tasks (no issue_id) when not filtering by a specific parent issue.
	if b.parentID == "" {
		if err := b.addAdHocTasks(ctx, &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// backlogView is one Backlog call: its filters, and the project and machine names and
// issue SIDs it has read.
type backlogView struct {
	s            *FleetService
	projID       string
	parentID     string
	issueStatus  store.IssueStatus
	priority     string
	taskStatus   protocol.TaskStatus
	limit        int
	projNames    map[string]string
	issueSIDByID map[string]string
	workerNames  map[string]string
}

// projectRows records every project's name and lists the projects the filter keeps,
// each with its repos.
func (b *backlogView) projectRows(ctx context.Context) []fleetapi.BacklogProjectRow {
	s := b.s
	projects, _ := s.store.ListProjects(ctx)
	b.projNames = map[string]string{}
	reposByProj := map[string][]string{}
	if repos, err := s.store.ListRepos(ctx, b.projID); err == nil {
		for _, r := range repos {
			for _, pid := range r.ProjectIDs {
				reposByProj[pid] = append(reposByProj[pid], r.SID+":"+r.Name)
			}
		}
	}
	var rows []fleetapi.BacklogProjectRow
	for _, p := range projects {
		b.projNames[p.ID] = p.Name
		if b.projID != "" && p.ID != b.projID {
			continue
		}
		rows = append(rows, fleetapi.BacklogProjectRow{
			SID:       p.SID,
			Name:      p.Name,
			Autopilot: p.Autopilot,
			Repos:     reposByProj[p.ID],
		})
	}
	return rows
}

// addIssues lists the issues the filter keeps, each with its parent's and blockers'
// SIDs and its lease.
func (b *backlogView) addIssues(ctx context.Context, out *fleetapi.BacklogResult) error {
	s := b.s
	issues, err := s.store.ListIssues(ctx, store.IssueFilter{
		ProjectID: b.projID,
		ParentID:  b.parentID,
		Status:    b.issueStatus,
		Priority:  b.priority,
		Limit:     b.limit,
	})
	if err != nil {
		return err
	}
	edges, _ := s.store.ListIssueEdgesByProject(ctx, b.projID)
	// SIDs of the listed issues and of the parents and blockers they name.
	b.issueSIDByID = map[string]string{}
	for _, tk := range issues {
		b.issueSIDByID[tk.ID] = tk.SID
	}
	shown := make(map[string]bool, len(issues))
	for _, tk := range issues {
		shown[tk.ID] = true
	}
	blockersByIssue := map[string][]string{}
	for _, e := range edges {
		if shown[e.IssueID] {
			blockersByIssue[e.IssueID] = append(blockersByIssue[e.IssueID], b.sidOf(ctx, e.BlockedByID))
		}
	}
	b.workerNames = map[string]string{}
	if workers, err := s.store.ListWorkers(ctx); err == nil {
		for _, w := range workers {
			b.workerNames[w.ID] = w.Name
		}
	}
	for _, tk := range issues {
		out.Issues = append(out.Issues, fleetapi.BacklogIssueRow{
			SID:      tk.SID,
			ID:       tk.ID,
			Project:  b.projNames[tk.ProjectID],
			Parent:   b.sidOf(ctx, tk.ParentID),
			Kind:     tk.Kind,
			Title:    tk.Title,
			Status:   tk.Status,
			Priority: tk.Priority,
			Blockers: blockersByIssue[tk.ID],
			Lease:    b.leaseOf(ctx, tk),
		})
	}
	return nil
}

// sidOf is the issue id's SID, read once ("" for no id; the id when it is unknown).
func (b *backlogView) sidOf(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	if sid, ok := b.issueSIDByID[id]; ok {
		return sid
	}
	sid := id
	if tk, err := b.s.store.GetIssue(ctx, id); err == nil {
		sid = tk.SID
	}
	b.issueSIDByID[id] = sid
	return sid
}

// leaseOf is the issue's lease as "machine/agent" (the leased task's agent, else the
// issue's hint), "" when it has none.
func (b *backlogView) leaseOf(ctx context.Context, tk store.Issue) string {
	if tk.Lease == nil {
		return ""
	}
	m := b.workerNames[tk.Lease.WorkerID]
	if m == "" {
		m = tk.Lease.WorkerID
	}
	agent := tk.Hints.Agent
	if tk.Lease.TaskID != "" {
		if t, err := b.s.store.GetTask(ctx, tk.Lease.TaskID); err == nil && t.Agent != "" {
			agent = t.Agent
		}
	}
	if agent != "" {
		return m + "/" + agent
	}
	return m
}

// addAdHocTasks lists the ad-hoc tasks (no issue) the filter keeps, each with its
// machine and latest milestone.
func (b *backlogView) addAdHocTasks(ctx context.Context, out *fleetapi.BacklogResult) error {
	s := b.s
	tasks, err := s.store.ListAdHocTasks(ctx, b.projID, b.taskStatus, b.limit)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		m := b.workerNames[t.WorkerID]
		if m == "" {
			m = t.WorkerID
		}
		out.Tasks = append(out.Tasks, fleetapi.BacklogTaskRow{
			SID:       t.SID,
			ID:        t.ID,
			Title:     cmp.Or(t.Title, textutil.Clip(t.Prompt, 60)),
			Status:    t.Status,
			Machine:   m,
			Agent:     t.Agent,
			Milestone: textutil.Clip(s.lastTaskMilestone(ctx, t.ID), 80),
		})
	}
	return nil
}

// lastTaskMilestone is the message of task taskID's latest event ("" when none).
func (s *FleetService) lastTaskMilestone(ctx context.Context, taskID string) string {
	const page = 500
	last := ""
	var after int64
	for {
		evs, err := s.store.ListEvents(ctx, taskID, after, page)
		if err != nil || len(evs) == 0 {
			return last
		}
		last = evs[len(evs)-1].Message
		if len(evs) < page {
			return last
		}
		after = evs[len(evs)-1].ID
	}
}

func (s *FleetService) resolveRepoInProject(ctx context.Context, projectID, ref string) (store.Repo, error) {
	return resolveRepoIn(ctx, s.store, projectID, ref)
}

// resolveReposInProject resolves repo refs within projectID to repo ids.
func (s *FleetService) resolveReposInProject(ctx context.Context, projectID string, refs []string) ([]string, error) {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		repo, err := s.resolveRepoInProject(ctx, projectID, ref)
		if err != nil {
			return nil, err
		}
		out = append(out, repo.ID)
	}
	return out, nil
}

// linkIssue adds an issue's blocked_by edges and repo bindings.
func (s *FleetService) linkIssue(ctx context.Context, issueID string, blockers, repoIDs []string) error {
	for _, b := range blockers {
		if err := s.store.AddIssueEdge(ctx, issueID, b); err != nil {
			return err
		}
	}
	for _, repoID := range repoIDs {
		if err := s.store.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: issueID, RepoID: repoID}); err != nil {
			return err
		}
	}
	return nil
}

// resolveRepoIn finds a repo by id, sid, or name within projectID.
func resolveRepoIn(ctx context.Context, st store.Store, projectID, ref string) (store.Repo, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.Repo{}, store.ErrNotFound
	}
	if id, err := st.ResolveID(ctx, ids.Repo, ref); err == nil {
		return st.GetRepo(ctx, id)
	}
	if r, err := st.GetRepo(ctx, ref); err == nil {
		return r, nil
	}
	repos, err := st.ListRepos(ctx, projectID)
	if err != nil {
		return store.Repo{}, err
	}
	for _, r := range repos {
		if strings.EqualFold(r.Name, ref) {
			return r, nil
		}
	}
	return store.Repo{}, fmt.Errorf("%w: repo %q", store.ErrNotFound, ref)
}

// workArm applies one manage_work action to one item and returns that item's result.
type workArm func(context.Context, fleetapi.WorkItemInput) (any, error)

// workBatch is one manage_work call: the action every item gets and the issues
// created earlier in the batch, so later items can name them in blocked_by or parent.
type workBatch struct {
	svc    *FleetService
	action fleetapi.WorkAction
	// byRef maps the SID and title of each issue created in this batch to its id.
	byRef map[string]string
}

// resolveBlocker resolves an issue ref, preferring issues created earlier in the batch.
func (b *workBatch) resolveBlocker(ctx context.Context, ref string) string {
	ref = strings.TrimSpace(ref)
	if id, ok := b.byRef[ref]; ok {
		return id
	}
	return ids.Resolve(ctx, b.svc.store, ids.Issue, ref)
}

// resolveBlockers resolves blocked_by refs to existing issues, before anything is written.
func (b *workBatch) resolveBlockers(ctx context.Context, refs []string) ([]string, error) {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		id := b.resolveBlocker(ctx, ref)
		if _, err := b.svc.store.GetIssue(ctx, id); err != nil {
			return nil, fmt.Errorf("blocked_by %q: %w", ref, err)
		}
		out = append(out, id)
	}
	return out, nil
}

// resolveProjID resolves a project ref to its id; an empty ref is the default project.
func (b *workBatch) resolveProjID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.DefaultProjectID, nil
	}
	p, err := b.svc.hub.resolveProject(ctx, ref)
	if err != nil {
		return "", err
	}
	return p.ID, nil
}

// arm is the method that applies the batch's action to one item; nil for an unknown action.
func (b *workBatch) arm() workArm {
	switch b.action {
	case fleetapi.WorkActionCreate:
		return b.create
	case fleetapi.WorkActionUpdate:
		return b.update
	case fleetapi.WorkActionCancel:
		return b.cancel
	case fleetapi.WorkActionRequeue:
		return b.requeue
	case fleetapi.WorkActionDispatch, fleetapi.WorkActionExplain:
		return b.dispatch
	case fleetapi.WorkActionApplyRunbook:
		return b.svc.runbookRequest
	case fleetapi.WorkActionPromote, fleetapi.WorkActionRollback:
		return b.deploy
	case fleetapi.WorkActionMigrate:
		return b.migrate
	case fleetapi.WorkActionSwitchMachine:
		return b.switchMachine
	case fleetapi.WorkActionLabel, fleetapi.WorkActionUnlabel:
		return b.label
	case fleetapi.WorkActionGroup:
		return b.group
	case fleetapi.WorkActionUngroup:
		return b.ungroup
	case fleetapi.WorkActionCreateProject:
		return b.createProject
	case fleetapi.WorkActionAddRepo:
		return b.addRepo
	default:
		return nil
	}
}

// ManageWork applies one action to every item of a manage_work call in order. It
// stops at the first failing item; Results then holds the items done before it.
func (s *FleetService) ManageWork(ctx context.Context, in fleetapi.ManageWorkInput) (fleetapi.ManageWorkResult, error) {
	action := fleetapi.WorkAction(strings.ToLower(strings.TrimSpace(string(in.Action))))
	if len(in.Items) == 0 {
		return fleetapi.ManageWorkResult{}, errors.New("items must be non-empty")
	}
	out := fleetapi.ManageWorkResult{Action: action, Results: make([]any, 0, len(in.Items))}
	if err := checkWorkItemFields(action, in.Items); err != nil {
		return out, err
	}
	b := &workBatch{svc: s, action: action, byRef: map[string]string{}}
	arm := b.arm()
	if arm == nil {
		return out, fmt.Errorf("invalid manage_work action %q", in.Action)
	}
	for _, item := range in.Items {
		res, err := arm(ctx, item)
		if err != nil {
			return out, err
		}
		out.Results = append(out.Results, res)
	}
	if action == fleetapi.WorkActionDispatch && in.BatchNotify == fleetapi.BatchNotifyOnAllDoneOrFailure && s.hub != nil {
		refs := make([]batchItemRef, 0, len(out.Results))
		for _, r := range out.Results {
			if dr, ok := r.(fleetapi.DispatchResult); ok && (dr.TaskID != "" || dr.IssueID != "") {
				refs = append(refs, batchItemRef{TaskID: dr.TaskID, IssueID: dr.IssueID})
			}
		}
		parentChatID := ""
		if origin, ok := cause.ChatOriginFrom(ctx); ok {
			parentChatID = origin.ID
		}
		out.BatchID = s.hub.batches.Register(parentChatID, refs)
	}
	return out, nil
}

func splitVetoReason(raw string) (reason, note string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "other", ""
	}
	if _, ok := vetoReasons[raw]; ok {
		return raw, ""
	}
	if head, tail, ok := strings.Cut(raw, ":"); ok {
		head = strings.TrimSpace(head)
		if _, known := vetoReasons[head]; known {
			return head, strings.TrimSpace(tail)
		}
	}
	return "other", raw
}

func (s *FleetService) Control(ctx context.Context, in fleetapi.ControlInput, confirm fleetapi.ConfirmFunc) (any, error) {
	c := &controlRun{
		s: s, in: in, confirm: confirm,
		action: strings.ToLower(strings.TrimSpace(in.Action)),
		target: strings.TrimSpace(in.Target),
	}
	switch strings.ToLower(strings.TrimSpace(in.Scope)) {
	case "fleet":
		return c.fleet(ctx)
	case "project":
		return c.project(ctx)
	case "machine":
		return c.machine(ctx)
	case "session":
		return c.session(ctx)
	case "issue":
		return c.issue(ctx)
	default:
		return nil, fmt.Errorf("invalid scope %q (want issue, session, machine, project, or fleet)", in.Scope)
	}
}

// controlRun is one Control call: the input, its normalised action and target, and
// the confirmation the resuming actions ask for.
type controlRun struct {
	s       *FleetService
	in      fleetapi.ControlInput
	action  string
	target  string
	confirm fleetapi.ConfirmFunc
}

// needConfirm asks the user the question; errNeedsUI when the caller has no UI.
func (c *controlRun) needConfirm(ctx context.Context, question string) error {
	if c.confirm == nil {
		return errNeedsUI
	}
	return c.confirm(ctx, question)
}

// fleet runs a fleet-scope action: pause, stop, resume and the autopilot.
func (c *controlRun) fleet(ctx context.Context) (any, error) {
	h := c.s.hub
	switch c.action {
	case "pause":
		return h.PauseEverything(ctx)
	case "stop":
		return h.StopEverything(ctx, c.in.GraceS)
	case "resume":
		if err := c.needConfirm(ctx, "Resume everything (restart dispatching and resume what Pause everything suspended)?"); err != nil {
			return nil, err
		}
		return h.ResumeEverything(ctx)
	case "autopilot_play":
		return h.Autopilot(ctx, fleetapi.AutopilotInput{Action: "play"})
	case "autopilot_pause":
		return h.Autopilot(ctx, fleetapi.AutopilotInput{Action: "pause"})
	default:
		return nil, fmt.Errorf("unsupported action %q for scope fleet", c.in.Action)
	}
}

// project runs a project-scope action: the autopilot and stop.
func (c *controlRun) project(ctx context.Context) (any, error) {
	h := c.s.hub
	switch c.action {
	case "autopilot_play":
		return h.Autopilot(ctx, fleetapi.AutopilotInput{Project: c.target, Action: "play"})
	case "autopilot_pause", "pause":
		return h.Autopilot(ctx, fleetapi.AutopilotInput{Project: c.target, Action: "pause"})
	case "stop":
		if c.target == "" {
			return nil, errors.New("target (project id, sid or name) is required for scope project stop")
		}
		return h.StopProject(ctx, c.target, c.in.Reason, c.in.GraceS)
	default:
		return nil, fmt.Errorf("unsupported action %q for scope project", c.in.Action)
	}
}

// machine runs a machine-scope action: drain, undrain, suspend, resume and stop.
func (c *controlRun) machine(ctx context.Context) (any, error) {
	h := c.s.hub
	if c.target == "" {
		return nil, errors.New("target (machine id, sid or name) is required for scope machine")
	}
	workerID := h.resolveMachine(ctx, c.target)
	switch c.action {
	case "drain":
		return h.DrainWorker(ctx, workerID, true)
	case "undrain":
		if err := c.needConfirm(ctx, "Undrain "+c.target+" so it accepts new work again?"); err != nil {
			return nil, err
		}
		return h.DrainWorker(ctx, workerID, false)
	case "suspend", "pause":
		return h.SuspendAll(ctx, workerID)
	case "resume":
		if err := c.needConfirm(ctx, "Resume suspended sessions on "+c.target+"?"); err != nil {
			return nil, err
		}
		return h.ResumeAll(ctx, workerID)
	case "stop":
		return h.StopAllWithGrace(ctx, workerID, c.in.GraceS)
	default:
		return nil, fmt.Errorf("unsupported action %q for scope machine", c.in.Action)
	}
}

// session runs a session-scope action on the task the target names, else on the chat
// it names; allow_wait always acts on the chat.
func (c *controlRun) session(ctx context.Context) (any, error) {
	s := c.s
	if c.target == "" {
		return nil, errors.New("target (task or chat id/sid) is required for scope session")
	}
	taskID := ids.Resolve(ctx, s.store, ids.Task, c.target)
	if c.action == "allow_wait" {
		chatID := ids.Resolve(ctx, s.store, ids.Chat, c.target)
		if cs, err := s.store.GetChatSessionByTaskID(ctx, taskID); err == nil {
			chatID = cs.ID
		}
		return s.hub.stalls.AllowWait(ctx, chatID, c.in.Minutes, c.in.Reason)
	}
	if t, err := s.store.GetTask(ctx, taskID); err == nil {
		return c.task(ctx, t)
	}
	chatID := ids.Resolve(ctx, s.store, ids.Chat, c.target)
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil {
		return nil, fmt.Errorf("session %q not found", c.target)
	}
	return c.chat(ctx, cs)
}

// task runs a session-scope action on a task: suspend, resume, stop and veto.
func (c *controlRun) task(ctx context.Context, t store.Task) (any, error) {
	h := c.s.hub
	switch c.action {
	case "suspend", "pause":
		return h.suspendTask(ctx, t, store.SuspendedByUser)
	case "resume":
		if err := c.needConfirm(ctx, "Resume suspended session "+c.target+"?"); err != nil {
			return nil, err
		}
		return h.resumeTask(ctx, t)
	case "stop":
		return h.cancelTaskWithGrace(ctx, t.ID, c.in.Reason, c.in.GraceS)
	case "veto":
		reason, note := splitVetoReason(c.in.Reason)
		return h.VetoTask(ctx, t.ID, reason, note)
	default:
		return nil, fmt.Errorf("unsupported action %q for scope session", c.in.Action)
	}
}

// chat runs a session-scope action on an agent chat: suspend, resume, stop and veto.
func (c *controlRun) chat(ctx context.Context, cs store.ChatSession) (any, error) {
	h := c.s.hub
	switch c.action {
	case "suspend", "pause":
		updated, err := h.suspendChat(ctx, cs, store.SuspendedByUser)
		return chatActionResult(updated), err
	case "resume":
		if err := c.needConfirm(ctx, "Resume suspended session "+c.target+"?"); err != nil {
			return nil, err
		}
		updated, err := h.resumeChat(ctx, cs)
		return chatActionResult(updated), err
	case "stop":
		updated, err := h.StopChatWithGrace(ctx, cs.ID, c.in.GraceS)
		return chatActionResult(updated), err
	case "veto":
		reason, note := splitVetoReason(c.in.Reason)
		updated, err := h.VetoChat(ctx, cs.ID, reason, note)
		return chatActionResult(updated), err
	default:
		return nil, fmt.Errorf("unsupported action %q for scope session", c.in.Action)
	}
}

// issue runs an issue-scope action: allow_wait, stop, suspend, resume and veto, the
// session ones on the issue's leased task.
func (c *controlRun) issue(ctx context.Context) (any, error) {
	s, h := c.s, c.s.hub
	if c.target == "" {
		return nil, errors.New("target (issue id or sid) is required for scope issue")
	}
	tkID := ids.Resolve(ctx, s.store, ids.Issue, c.target)
	tk, err := s.store.GetIssue(ctx, tkID)
	if err != nil {
		return nil, err
	}
	switch c.action {
	case "allow_wait":
		if tk.Lease == nil || tk.Lease.TaskID == "" {
			return nil, fmt.Errorf("issue %s has no running session", tk.SID)
		}
		cs, err := s.store.GetChatSessionByTaskID(ctx, tk.Lease.TaskID)
		if err != nil {
			return nil, fmt.Errorf("issue %s runs no agent chat", tk.SID)
		}
		return h.stalls.AllowWait(ctx, cs.ID, c.in.Minutes, c.in.Reason)
	case "stop":
		return h.CancelIssueWithGrace(ctx, tk.ID, c.in.Reason, c.in.GraceS)
	case "pause", "suspend":
		if tk.Lease == nil || tk.Lease.TaskID == "" {
			return nil, fmt.Errorf("issue %s has no running session to suspend", tk.SID)
		}
		return h.SuspendTask(ctx, tk.Lease.TaskID)
	case "resume":
		if tk.Lease == nil || tk.Lease.TaskID == "" {
			return nil, fmt.Errorf("issue %s has no suspended session to resume", tk.SID)
		}
		if err := c.needConfirm(ctx, "Resume suspended issue "+tk.SID+"?"); err != nil {
			return nil, err
		}
		return h.ResumeTask(ctx, tk.Lease.TaskID)
	case "veto":
		reason, note := splitVetoReason(c.in.Reason)
		if tk.Lease != nil && tk.Lease.TaskID != "" {
			if _, err := h.VetoTask(ctx, tk.Lease.TaskID, reason, note); err != nil {
				return nil, err
			}
		}
		return h.CancelIssue(ctx, tk.ID, c.in.Reason)
	default:
		return nil, fmt.Errorf("unsupported action %q for scope issue", c.in.Action)
	}
}

func (s *FleetService) Reply(ctx context.Context, in fleetapi.ReplyInput, confirm fleetapi.ConfirmFunc) (any, error) {
	target := strings.TrimSpace(in.Target)
	msg := in.Message
	if target == "" {
		return nil, errors.New("target is required")
	}
	if strings.TrimSpace(msg) == "" {
		return nil, errors.New("message is required")
	}

	// 1. Question target: enforce answer_question delegation rules.
	qID := ids.Resolve(ctx, s.store, ids.Question, target)
	if q, err := s.store.GetQuestion(ctx, qID); err == nil {
		return s.replyToQuestion(ctx, q, msg)
	}

	// 2. Task target (direct or via issue).
	taskID := ids.Resolve(ctx, s.store, ids.Task, target)
	if t, err := s.store.GetTask(ctx, taskID); err == nil {
		return s.replyToTask(ctx, t, msg, in.Resume, confirm)
	}
	tkID := ids.Resolve(ctx, s.store, ids.Issue, target)
	if tk, err := s.store.GetIssue(ctx, tkID); err == nil {
		if tk.Lease != nil && tk.Lease.TaskID != "" {
			if t, tErr := s.store.GetTask(ctx, tk.Lease.TaskID); tErr == nil {
				return s.replyToTask(ctx, t, msg, in.Resume, confirm)
			}
		}
		return nil, fmt.Errorf("issue %s has no active task to reply to", tk.SID)
	}

	// 3. Chat target: check for pending question first, then resume if requested.
	chatID := ids.Resolve(ctx, s.store, ids.Chat, target)
	if cs, err := s.store.GetChatSession(ctx, chatID); err == nil {
		if qs, qErr := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}, Limit: 50}); qErr == nil {
			for _, q := range qs {
				if q.ChatID == cs.ID {
					return s.replyToQuestion(ctx, q, msg)
				}
			}
		}
		if cs.Status == protocol.ChatStatusSuspended && in.Resume {
			if confirm == nil {
				return nil, errNeedsUI
			}
			if err := confirm(ctx, "Resume suspended chat "+cs.SID+"?"); err != nil {
				return nil, err
			}
			// Send with the session as resumed, not the suspended copy read above.
			if cs, err = s.hub.resumeChat(ctx, cs); err != nil {
				return nil, err
			}
		}
		if err := s.hub.sendAgentChat(ctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: msg}); err != nil {
			return nil, err
		}
		return chatActionResult(cs), nil
	}

	return nil, fmt.Errorf("target %q not found", target)
}

func (s *FleetService) replyToQuestion(ctx context.Context, q store.Question, msg string) (any, error) {
	o, ok := cause.ChatOriginFrom(ctx)
	if !ok || !o.Orchestrator || o.ID == "" {
		return nil, fmt.Errorf("question %s can only be answered by the user (or by the Orchestrator chat when delegated via 'Let the orchestrator decide')", q.SID)
	}
	in := question.DecideInput{
		Question:  q.ID,
		Rationale: "Decided via reply: " + textutil.Clip(msg, 160),
	}
	trimmed := strings.TrimSpace(msg)
	matchedOpt := false
	for i, opt := range q.Options {
		if strings.EqualFold(opt.Label, trimmed) || trimmed == strconv.Itoa(i+1) || strings.EqualFold(opt.ID, trimmed) {
			in.Option = trimmed
			matchedOpt = true
			break
		}
	}
	if !matchedOpt {
		in.Text = trimmed
	}
	out, err := s.hub.questions.DecideDelegated(ctx, o.ID, in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "question": q.SID, "message": out}, nil
}

func (s *FleetService) replyToTask(ctx context.Context, t store.Task, msg string, resume bool, confirm fleetapi.ConfirmFunc) (fleetapi.ActionResult, error) {
	if t.Status == protocol.TaskStatusSuspended && resume {
		if confirm == nil {
			return fleetapi.ActionResult{}, errNeedsUI
		}
		if err := confirm(ctx, "Resume suspended task "+t.SID+"?"); err != nil {
			return fleetapi.ActionResult{}, err
		}
		if _, err := s.hub.resumeTask(ctx, t); err != nil {
			return fleetapi.ActionResult{}, err
		}
	}
	return s.SteerTask(ctx, t.ID, msg, true)
}

func (s *FleetService) Memory(ctx context.Context, in fleetapi.MemoryInput) (any, error) {
	switch strings.ToLower(strings.TrimSpace(in.Action)) {
	case "save":
		key := strings.TrimSpace(in.Key)
		summary := strings.TrimSpace(in.Summary)
		if key == "" || summary == "" {
			return nil, errors.New("key and summary are required for memory save")
		}
		scope := strings.TrimSpace(in.Scope)
		if scope == "" {
			scope = "fleet"
		}
		if err := s.SaveMemory(ctx, scope, key, summary); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "scope": scope, "key": key}, nil
	case "recall":
		entries, err := s.RecallMemory(ctx, strings.TrimSpace(in.Scope), in.Limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"entries": entries}, nil
	default:
		return nil, fmt.Errorf("invalid memory action %q (want save or recall)", in.Action)
	}
}

// --- serverControlPlane audit-actor wrappers ---

func (b serverControlPlane) FleetStatusView(ctx context.Context, in fleetapi.FleetStatusInput) (any, error) {
	return b.FleetService.FleetStatusView(ctx, in)
}

func (b serverControlPlane) Backlog(ctx context.Context, in fleetapi.BacklogInput) (fleetapi.BacklogResult, error) {
	return b.FleetService.Backlog(ctx, in)
}

func (b serverControlPlane) ManageWork(ctx context.Context, in fleetapi.ManageWorkInput) (fleetapi.ManageWorkResult, error) {
	return b.FleetService.ManageWork(audit.WithDefaultActor(ctx, string(audit.SourceMCP), audit.SourceMCP), in)
}

func (b serverControlPlane) Control(ctx context.Context, in fleetapi.ControlInput, confirm fleetapi.ConfirmFunc) (any, error) {
	return b.FleetService.Control(audit.WithDefaultActor(ctx, string(audit.SourceMCP), audit.SourceMCP), in, confirm)
}

func (b serverControlPlane) Reply(ctx context.Context, in fleetapi.ReplyInput, confirm fleetapi.ConfirmFunc) (any, error) {
	return b.FleetService.Reply(audit.WithDefaultActor(ctx, string(audit.SourceMCP), audit.SourceMCP), in, confirm)
}

func (b serverControlPlane) Memory(ctx context.Context, in fleetapi.MemoryInput) (any, error) {
	return b.FleetService.Memory(ctx, in)
}

// --- REST endpoints behind fleetapi.RemoteFleetClient's SurfaceBackend + InspectBackend ---

// handleSurfaceManageWork serves POST /api/surface/manage_work for RemoteFleetClient.
func (s *Server) handleSurfaceManageWork(w http.ResponseWriter, r *http.Request) {
	var in fleetapi.ManageWorkInput
	if !hubapi.DecodeJSON(w, r, &in) {
		return
	}
	out, err := s.service.ManageWork(r.Context(), in)
	writeSurfaceResult(w, out, err)
}

// handleSurfaceControl serves POST /api/surface/control for RemoteFleetClient.
func (s *Server) handleSurfaceControl(w http.ResponseWriter, r *http.Request) {
	var in fleetapi.ControlInput
	if !hubapi.DecodeJSON(w, r, &in) {
		return
	}
	out, err := s.service.Control(r.Context(), in, nil)
	writeSurfaceResult(w, out, err)
}

// handleSurfaceReply serves POST /api/surface/reply for RemoteFleetClient.
func (s *Server) handleSurfaceReply(w http.ResponseWriter, r *http.Request) {
	var in fleetapi.ReplyInput
	if !hubapi.DecodeJSON(w, r, &in) {
		return
	}
	out, err := s.service.Reply(r.Context(), in, nil)
	writeSurfaceResult(w, out, err)
}

func writeSurfaceResult(w http.ResponseWriter, out any, err error) {
	switch {
	case err == nil:
		hubapi.WriteJSON(w, http.StatusOK, out)
	case errors.Is(err, errNeedsUI):
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
	default:
		writeWorkError(w, err)
	}
}

// --- MCP Registration ---

// checkWorkItemFields refuses fields an action would otherwise drop without a word: an
// issue create or update that sets repo (issues bind repos through repos, a list;
// repo is for dispatch, explain and add_repo), and verify_cmd on create_project or
// add_repo (only an issue has one; a repo's gate is its pipeline).
func checkWorkItemFields(action fleetapi.WorkAction, items []fleetapi.WorkItemInput) error {
	if action == fleetapi.WorkActionCreateProject || action == fleetapi.WorkActionAddRepo {
		for _, item := range items {
			if strings.TrimSpace(item.VerifyCmd) != "" {
				return fmt.Errorf("%w: verify_cmd belongs to an issue; a repo's gate is its .syre/pipeline.toml (docs/design/factory.md)", store.ErrInvalidWork)
			}
		}
		return nil
	}
	if action != fleetapi.WorkActionCreate && action != fleetapi.WorkActionUpdate {
		return nil
	}
	for _, item := range items {
		if strings.TrimSpace(item.Repo) != "" {
			return fmt.Errorf("%w: %s takes repos (a list) for an issue's repo bindings, not repo", store.ErrInvalidWork, action)
		}
	}
	return nil
}

// registerSurfaceRoutes registers the REST face of the MCP surface: manage_work, control, reply, inspect, requeue, attempts, terminal close and recent events.
func (s *Server) registerSurfaceRoutes() {
	s.mux.Handle("POST /api/surface/manage_work", s.requireBrowserAuth(s.handleSurfaceManageWork))
	s.mux.Handle("POST /api/surface/control", s.requireBrowserAuth(s.handleSurfaceControl))
	s.mux.Handle("POST /api/surface/reply", s.requireBrowserAuth(s.handleSurfaceReply))
	s.mux.Handle("GET /api/issues/{id}/inspect", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssueInspect)))
	s.mux.Handle("POST /api/tasks/{id}/requeue", s.requireBrowserAuth(s.byRef(ids.Task, s.handleRequeueTask)))
	s.mux.Handle("GET /api/tasks/{id}/attempts", s.requireBrowserAuth(s.byRef(ids.Task, s.handleListTaskAttempts)))
	s.mux.Handle("POST /api/tasks/{id}/close", s.requireBrowserAuth(s.byRef(ids.Task, s.handleCloseTerminal)))
	s.mux.Handle("GET /api/events/recent", s.requireBrowserAuth(s.handleRecentEvents))
}
