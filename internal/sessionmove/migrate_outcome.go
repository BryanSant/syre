package sessionmove

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// checkoutsOnTarget are the new task's checkouts on B.
func (m *migration) checkoutsOnTarget() []store.TaskCheckout {
	out := make([]store.TaskCheckout, 0, len(m.repos))
	for i, r := range m.repos {
		wt := store.TaskCheckout{RepoName: r.name, Branch: r.branch, BaseSHA: cmp.Or(r.base, r.state.Base)}
		if i < len(m.placed) {
			wt.SourcePath, wt.Path = m.placed[i].Source, m.placed[i].Path
		}
		out = append(out, wt)
	}
	return out
}

// newAttempt is the attempt row the migration opens for the new task.
func (m *migration) newAttempt(ctx context.Context, old store.Task, nt store.Task, chatID, accountID string) {
	d := m.svc.d
	now := time.Now().UTC()
	a := store.Attempt{
		TaskID: nt.ID, ChatID: chatID, Attempt: m.n, WorkerID: m.to, AccountID: accountID, Agent: nt.Agent, Model: nt.Model,
		QueuedAt: &now, StartedAt: &now,
		Cause: store.AttemptCauseMigration, PrevAttemptID: m.prev.ID,
		Detail: textutil.Clip(fmt.Sprintf("Migrated from %s (%s): %s", m.fromName, cmp.Or(old.SID, old.ID), m.reason), 500),
	}
	if d.Work.TaskIsIssue(ctx, old.IssueID) {
		a.IssueID, a.Attempt = old.IssueID, 0 // the issue's next number
	}
	if row, err := d.Store.UpsertAttempt(ctx, a); err == nil {
		m.res.Attempt, m.res.AttemptID = row.Attempt, row.ID
	} else {
		d.Logger.Warn("migration: recording the attempt failed", "task_id", nt.ID, "err", err)
	}
	m.taskEvent(ctx, nt.ID, fmt.Sprintf("Migrated from %s (task %s): %s", m.fromName, cmp.Or(old.SID, old.ID), m.reason))
}

// dispatchRequest is the dispatch that starts the task again on B: the old task's
// settings and start spec, in the new checkout (or the directory of several), with the
// handoff note as its prompt.
func (m *migration) dispatchRequest(ctx context.Context, old store.Task, note string) fleetapi.DispatchRequest {
	var orig protocol.TaskStartPayload
	if spec, err := m.svc.d.Store.GetTaskStartSpec(ctx, old.ID); err == nil && spec.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(spec.PayloadJSON), &orig, protocol.JSONOptions) //nolint:errcheck // a spec that does not parse keeps the defaults
	}
	useCheckout := false
	req := fleetapi.DispatchRequest{
		WorkerSelector: fleetapi.WorkerSelector{WorkerID: m.to},
		ProjectID:      old.ProjectID,
		RepoID:         old.RepoID,
		IssueID:        old.IssueID,
		SessionKind:    old.SessionKind,
		Title:          cmp.Or(old.Title, textutil.Clip(old.Prompt, 80)),
		Agent:          old.Agent,
		Model:          old.Model,
		RepoPath:       m.res.Workdir,
		Branch:         m.res.Branch,
		UseCheckout:    &useCheckout,
		Prompt:         note,
		Mode:           old.Mode,
		Origin:         old.Origin,
		PermissionMode: string(old.PermissionMode),
		OrphanPolicy:   old.OrphanPolicy,
		ApprovalMode:   orig.ApprovalMode,
		Effort:         orig.Effort,
		WorkKey:        old.WorkKey,
		Kind:           old.WorkKind,
		// The account is the old machine's; B uses its own default.
	}
	if orig.TimeoutSeconds > 0 {
		ts := orig.TimeoutSeconds
		req.TimeoutSeconds = &ts
	}
	return req
}

// start dispatches the task again on B in the new checkout (or, for several repos, the
// directory that holds them), recording the attempt as soon as the task row exists.
func (m *migration) start(ctx context.Context, old store.Task, note string) error {
	d := m.svc.d
	onCreated := func(ctx context.Context, nt store.Task) {
		m.res.NewTaskID, m.res.NewTaskSID = nt.ID, nt.SID
		if len(m.repos) > 1 {
			if err := d.Store.UpdateTaskCheckouts(ctx, nt.ID, m.checkoutsOnTarget()); err != nil {
				d.Logger.Warn("migration: recording the new task's checkouts", "task_id", nt.ID, "err", err)
			}
		}
		m.newAttempt(ctx, old, nt, "", "")
	}
	res, err := d.Tasks.Dispatch(cause.With(ctx, m.cause), m.dispatchRequest(ctx, old, note), onCreated)
	if err != nil {
		if res.TaskID != "" || m.res.NewTaskID != "" {
			// The row exists but the start failed: it must not run later.
			id := cmp.Or(res.TaskID, m.res.NewTaskID)
			_, _ = d.Tasks.SetStatus(ctx, id, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), m.cause) //nolint:errcheck // the start's error is the one reported
			m.closeAttempt(ctx, id, err)
		}
		return err
	}
	m.res.NewTaskID, m.res.NewTaskSID, m.res.Status = res.TaskID, res.TaskSID, res.Status
	if res.WorkerID != m.to {
		// Pinned to B but not placed: it waits in B's queue; the checkout is ready.
		m.res.Status = cmp.Or(res.Status, protocol.TaskStatusQueued)
	}
	if old.IssueID != "" && d.Work.DirectIssueSession(old) {
		if err := d.Work.StartDirectIssue(ctx, res.TaskID, old.IssueID); err != nil {
			d.Logger.Warn("migration: moving the issue to running", "issue_id", old.IssueID, "err", err)
		}
	}
	return nil
}

// newChat is the chat of the issue that carries the migrated chat on on B: the old
// chat's settings, the machine's own account, and the issue's approval mode.
func (m *migration) newChat(ctx context.Context, now time.Time) store.ChatSession {
	d, tk, oldCS := m.svc.d, m.issue, m.chat
	cs := store.ChatSession{
		ID: m.newChatID, SID: m.newChatSID, Title: oldCS.Title, Backend: store.ChatBackendAgent, WorkerID: m.to,
		Agent: oldCS.Agent, Model: oldCS.Model, Effort: oldCS.Effort, FleetTools: oldCS.FleetTools,
		ProjectID: tk.ProjectID, TaskID: m.newTaskID, IssueID: tk.ID, Status: protocol.ChatStatusStarting, CreatedAt: now, UpdatedAt: now,
		// The account is the old machine's; B uses its own for the agent, in a new session.
	}
	d.Chats.ResolveTarget(ctx, &cs)
	if d.Work.ApprovalPolicy(ctx, tk.ID) != store.AutonomyApprovalAsk {
		var acct *protocol.AgentAccount
		if a, ok := d.Accounts.Lookup(ctx, m.to, cs.Agent, cs.AccountID); ok {
			acct = &a
		}
		sandboxed := false
		if w, err := d.Store.GetWorker(ctx, m.to); err == nil {
			sandboxed = w.PermissionMode == store.PermissionSandboxed
		}
		if mode := d.Work.ApprovalMode(cs.Agent, sandboxed, acct); mode != "" {
			cs.ApprovalMode = mode
		}
	}
	d.Chats.InitNotesCursor(ctx, &cs)
	return cs
}

// startChat opens the issue's chat again on B, in the moved checkouts, with the handoff
// note as its first message: a new task (the lease's, taken by takeLease) and a new chat
// of the issue, and the issue's next attempt (cause migration).
func (m *migration) startChat(ctx context.Context, old store.Task, note string) error {
	d, tk := m.svc.d, m.issue
	now := time.Now().UTC()
	cs := m.newChat(ctx, now)
	startedAt := now
	task := store.Task{
		ID: m.newTaskID, SID: m.newTaskSID, WorkerID: m.to, ProjectID: old.ProjectID, RepoID: old.RepoID,
		Agent: cs.Agent, Model: cs.Model, SessionKind: "chat", Branch: m.res.Branch, Mode: "chat", Origin: old.Origin,
		PermissionMode: old.PermissionMode, OrphanPolicy: old.OrphanPolicy, Prompt: note, Status: protocol.TaskStatusRunning,
		ParentChatID: cs.ID, Title: old.Title, IssueID: tk.ID, IssueTitle: old.IssueTitle, Cause: &m.cause,
		Workdir: m.res.Workdir, EffectiveDir: m.res.Workdir, WorkKey: old.WorkKey, WorkKind: old.WorkKind,
		CreatedAt: now, StartedAt: &startedAt,
	}
	if err := d.Store.CreateTask(ctx, task); err != nil {
		return fmt.Errorf("create the task on %s: %w", m.toName, err)
	}
	m.res.NewTaskID, m.res.NewTaskSID = task.ID, task.SID
	if err := d.Store.UpdateTaskCheckouts(ctx, task.ID, m.checkoutsOnTarget()); err != nil {
		d.Logger.Warn("migration: recording the new task's checkouts", "task_id", task.ID, "err", err)
	}
	if err := d.Store.CreateChatSession(ctx, cs); err != nil {
		_, _ = d.Tasks.SetStatus(ctx, task.ID, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), m.cause) //nolint:errcheck // the create's error is the one reported
		return fmt.Errorf("create the chat on %s: %w", m.toName, err)
	}
	m.res.NewChatID, m.res.NewChatSID = cs.ID, cs.SID
	d.Updates.Broadcast(protocol.FleetKindChatSession, cs)
	m.newAttempt(ctx, old, task, cs.ID, cs.AccountID)
	if err := d.Chats.Send(cause.With(ctx, m.cause), cs, hubchat.SendRequest{SessionID: cs.ID, Content: note}); err != nil {
		_, _ = d.Tasks.SetStatus(ctx, task.ID, protocol.TaskStatusCanceled, "migration failed: "+err.Error(), m.cause) //nolint:errcheck // the send's error is the one reported
		m.closeAttempt(ctx, task.ID, err)
		d.Chats.Close(ctx, cs.ID)
		return err
	}
	m.res.Status = protocol.TaskStatusRunning
	if nt, err := d.Store.GetTask(ctx, task.ID); err == nil {
		d.Tasks.RecordTransition(ctx, nt, "", m.cause, "migrated issue "+tk.SID+" to "+m.toName)
		d.Updates.Broadcast(protocol.FleetKindTask, nt)
	}
	if cur, err := d.Store.GetIssue(ctx, tk.ID); err == nil {
		d.Updates.Broadcast(protocol.FleetKindIssue, cur)
	}
	return nil
}

// closeAttempt marks the new task's attempt failed (its start failed).
func (m *migration) closeAttempt(ctx context.Context, taskID string, causedBy error) {
	d := m.svc.d
	if m.res.AttemptID == "" {
		return
	}
	now := time.Now().UTC()
	a := store.Attempt{TaskID: taskID, Attempt: m.res.Attempt, Status: store.AttemptFailed,
		FailureCategory: protocol.ErrKindMigration, EndedAt: &now,
		Detail: textutil.Clip("Migration to "+m.toName+" failed to start: "+causedBy.Error(), 500)}
	if d.Work.TaskIsIssue(ctx, m.task.IssueID) {
		a.IssueID = m.task.IssueID
	}
	if _, err := d.Store.UpsertAttempt(ctx, a); err != nil {
		d.Logger.Warn("migration: closing the failed start's attempt", "task_id", taskID, "err", err)
	}
}

// taskEvent notes msg on the task's timeline (kind migration).
func (m *migration) taskEvent(ctx context.Context, taskID, msg string) {
	d := m.svc.d
	ev := store.TaskEvent{TaskID: taskID, Kind: "migration", Message: msg, CreatedAt: time.Now().UTC()}
	if id, err := d.Store.AppendEvent(ctx, ev); err == nil {
		ev.ID = id
	}
	d.Updates.Broadcast(protocol.FleetKindEvent, ev)
}

// meta is the audit and timeline detail of the migration.
func (m *migration) meta() map[string]any {
	repos := make([]map[string]any, 0, len(m.res.Repos))
	committed, uncommitted := 0, 0
	for _, r := range m.repos {
		committed += len(r.committed)
		uncommitted += len(r.uncommitted)
	}
	for _, r := range m.res.Repos {
		repos = append(repos, map[string]any{"repo": r.Repo, "branch": r.Branch, "head": r.Head, "commit": r.Commit,
			"source": r.Source, "seq": r.Seq, "checkout": r.Checkout, "reused": r.Reused, "stashed": r.Stashed})
	}
	meta := map[string]any{
		"task_id": m.res.TaskID, "from": m.from, "to": m.to, "new_task_id": m.res.NewTaskID,
		"attempt": m.res.Attempt, "attempt_id": m.res.AttemptID, "prev_attempt_id": m.res.PrevAttemptID,
		"reason": m.reason, "failure_category": m.category, "branch": m.res.Branch, "head": m.res.Head,
		"checkout": m.res.Checkout, "workdir": m.res.Workdir, "committed_files": committed,
		"uncommitted_files": uncommitted, "from_offline": m.res.FromOffline, "repos": repos,
	}
	if m.res.Note != "" {
		meta["note"] = m.res.Note
	}
	if m.chat != nil {
		meta["chat_id"], meta["new_chat_id"], meta["issue_id"] = m.chat.ID, m.res.NewChatID, m.issue.ID
	}
	if m.res.Error != "" {
		meta["stage"], meta["error"] = m.res.Stage, m.res.Error
		if m.res.Repo != "" {
			meta["repo"] = m.res.Repo
		}
	}
	return meta
}

// succeeded marks the result OK and notes the migration on both tasks' timelines, the
// fleet timeline and the audit log.
func (m *migration) succeeded(ctx context.Context) {
	d := m.svc.d
	m.res.OK = true
	label := cmp.Or(m.task.SID, m.task.ID)
	what := "task " + label
	if m.chat != nil {
		what = "issue " + m.issue.SID + "'s chat (task " + label + ")"
	}
	via := "a capture through the hub"
	if m.res.FromOffline {
		via = "the hub's latest stored turn"
	}
	summary := fmt.Sprintf("%s migrated %s from %s to %s as %s (%s)", textutil.Capitalize(cause.DescribeActor(m.cause)), what,
		m.fromName, m.toName, cmp.Or(m.res.NewTaskSID, m.res.NewTaskID), via)
	m.taskEvent(ctx, m.task.ID, fmt.Sprintf("Migrated to %s as task %s: %s", m.toName, cmp.Or(m.res.NewTaskSID, m.res.NewTaskID), m.reason))
	meta := audit.Meta(m.meta())
	for _, id := range []string{m.task.ID, m.res.NewTaskID} {
		d.Timeline.Record(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "migrate", Cause: m.cause,
			WorkerID: m.to, TaskID: id, Summary: summary, MetaJSON: meta})
	}
	d.Audit.Record(ctx, store.AuditEvent{Action: AuditTaskMigrate, WorkerID: m.from, WorkerSID: m.svc.machineSID(ctx, m.from),
		TaskID: m.task.ID, TaskSID: m.task.SID, Message: summary, MetaJSON: meta, Cause: &m.cause})
}

// fail undoes what was set up on B, records the attempt as failed with the reason, and
// notes it on the task, the timeline and the audit log. A's checkouts are untouched.
func (m *migration) fail(ctx context.Context, stage MigrateStage, repo string, causedBy error) error {
	d := m.svc.d
	ctx = context.WithoutCancel(ctx)
	if err := m.snaps.Unplace(ctx, m.to, m.placed); err != nil {
		d.Logger.Warn("migration: removing the checkouts on the target", "to", m.to, "err", err)
	}
	m.giveBackLease(ctx)
	m.res.OK, m.res.Stage, m.res.Repo, m.res.Error = false, string(stage), repo, causedBy.Error()
	if m.n == 0 {
		m.numberAttempt(ctx)
	}
	if m.reason == "" {
		m.reason, m.category = m.why(m.task)
	}
	label := cmp.Or(m.task.SID, m.task.ID)
	at := string(stage)
	if repo != "" && len(m.repos) > 1 {
		at += " (" + repo + ")"
	}
	detail := textutil.Clip(fmt.Sprintf("Migration to %s failed at %s: %v", m.toName, at, causedBy), 500)
	if m.res.AttemptID == "" {
		m.failedAttempt(ctx, detail)
	}
	m.taskEvent(ctx, m.task.ID, detail+"; the work is still on "+m.fromName)
	summary := fmt.Sprintf("Migrating task %s from %s to %s failed at %s: %v", label, m.fromName, m.toName, at, causedBy)
	meta := audit.Meta(m.meta())
	d.Timeline.Record(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "migrate", Cause: m.cause,
		WorkerID: m.from, TaskID: m.task.ID, Summary: textutil.Clip(summary, 500), MetaJSON: meta})
	d.Audit.Record(ctx, store.AuditEvent{Action: AuditTaskMigrateFailed, WorkerID: m.from, WorkerSID: m.svc.machineSID(ctx, m.from),
		TaskID: m.task.ID, TaskSID: m.task.SID, Message: textutil.Clip(summary, 500), MetaJSON: meta, Cause: &m.cause})
	return fmt.Errorf("migrating task %s failed at %s: %w", label, at, causedBy)
}

// failedAttempt records the failed migration as an attempt of the old task (its issue's
// next, for an issue task), opened and closed at once.
func (m *migration) failedAttempt(ctx context.Context, detail string) {
	d := m.svc.d
	now := time.Now().UTC()
	a := store.Attempt{TaskID: m.task.ID, Attempt: m.n, WorkerID: m.to, Agent: m.task.Agent, Model: m.task.Model,
		QueuedAt: &now, StartedAt: &now, EndedAt: &now, Status: store.AttemptFailed, FailureCategory: protocol.ErrKindMigration,
		Cause: store.AttemptCauseMigration, PrevAttemptID: m.prev.ID, Detail: detail}
	if d.Work.TaskIsIssue(ctx, m.task.IssueID) {
		a.IssueID, a.Attempt = m.task.IssueID, 0
	}
	if row, err := d.Store.UpsertAttempt(ctx, a); err == nil {
		m.res.Attempt, m.res.AttemptID = row.Attempt, row.ID
	} else {
		d.Logger.Warn("migration: recording the failed attempt", "task_id", m.task.ID, "err", err)
	}
}
