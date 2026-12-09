package sessionmove

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Switching an idle chat to another machine in place (docs/design/agent-chat.md
// "Switching machines"): the same chat, the same task and issue, carrying on on the new
// machine between two turns. Switch
//
//  1. refuses a chat that is working (or suspended, released, a side conversation);
//  2. brings each of the chat's repos into the hub's shadow repo (a capture of its
//     checkout on the old machine, or, when that machine is not linked, the chat's latest
//     stored turn) and restores it on the new one (snapshot.Place, prepared like any new
//     checkout), where the chat's bindings find it;
//  3. moves the agent's own session along when the agent resumes from a file (claude,
//     codex: agent.session.export / agent.session.import) and the old machine is linked;
//     otherwise clears the agent session, and the next prompt carries a deterministic
//     raw-tail replay of the chat's conversation (snapshot.History, newest turns within
//     the configured token budget; no model summarizes it);
//  4. updates the chat's machine, folder, account (a subscription usable there)
//     and model, its task's machine and checkouts, and the issue's lease;
//  5. records a machine_switched chat event and an attempt row (cause machine_switch).
//
// A failure before step 4 removes the checkouts made on the new machine and leaves the
// chat as it was, on the old one.

// SwitchRequest moves a chat to WorkerID (a machine id, sid or name), optionally on
// another subscription (AccountID, a subscription id) and model.
type SwitchRequest struct {
	WorkerID  string `json:"worker_id"`
	AccountID string `json:"account_id,omitempty"`
	Model     string `json:"model,omitempty"`
}

// SwitchResult is the chat as it now is.
type SwitchResult struct {
	ChatID    string                  `json:"chat_id"`
	ChatSID   string                  `json:"chat_sid"`
	From      string                  `json:"from"`
	To        string                  `json:"to"`
	Cwd       string                  `json:"cwd"`
	AccountID string                  `json:"account_id,omitempty"`
	Model     string                  `json:"model,omitempty"`
	Session   protocol.SwitchSession  `json:"session"`
	Repos     []snapshot.RestoredRepo `json:"repos"`
	// States are the repos' states that moved (a capture, or the stored turn).
	States      []snapshot.RepoState `json:"states"`
	FromOffline bool                 `json:"from_offline,omitzero"`
	// SessionNote says why the agent's own session did not move (a replay instead).
	SessionNote string `json:"session_note,omitempty"`
	// ReplayTurns, ReplayOmitted and ReplayTokens describe the replay the next prompt
	// carries.
	ReplayTurns   int    `json:"replay_turns,omitzero"`
	ReplayOmitted int    `json:"replay_omitted,omitzero"`
	ReplayTokens  int    `json:"replay_tokens,omitzero"`
	Attempt       int    `json:"attempt,omitzero"`
	AttemptID     string `json:"attempt_id,omitempty"`
}

// Switch moves an idle chat to another machine in place (see the top of this file). The
// error is ErrSwitchRefused or ErrSwitchConflict (wrapped) when nothing was done.
func (s *Service) Switch(ctx context.Context, chatRef string, req SwitchRequest) (SwitchResult, error) {
	d := s.d
	cs, err := d.Store.GetChatSession(ctx, ids.Resolve(ctx, d.Store, ids.Chat, strings.TrimSpace(chatRef)))
	if err != nil {
		return SwitchResult{}, fmt.Errorf("chat %s: %w", chatRef, err)
	}
	to := ""
	if ref := strings.TrimSpace(req.WorkerID); ref != "" {
		to = d.Machines.Resolve(ctx, ref)
	}
	snaps := s.snapshots()
	if err := s.admitSwitch(ctx, cs, req, to, snaps); err != nil {
		return SwitchResult{}, err
	}
	end, ok := s.BeginSwitch(cs.ID)
	if !ok {
		return SwitchResult{}, conflict("chat %s is being switched already", cs.SID)
	}
	defer end()
	sw := &chatSwitch{svc: s, snaps: snaps, cs: cs, req: req, from: cs.WorkerID, to: to, cause: cause.From(ctx),
		fromName: d.Links.Label(ctx, cs.WorkerID), toName: d.Links.Label(ctx, to)}
	sw.fromOnline = cs.WorkerID != "" && d.Links.Linked(cs.WorkerID)
	return sw.run(ctx)
}

// refused is an error wrapping ErrSwitchRefused.
func refused(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrSwitchRefused, fmt.Sprintf(format, a...))
}

// conflict is an error wrapping ErrSwitchConflict.
func conflict(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrSwitchConflict, fmt.Sprintf(format, a...))
}

// admitSwitch refuses a switch of cs to the machine to that cannot run: not an agent
// chat, a side conversation, no or the same machine, no shadow repos, a chat that is
// released, suspended or working, a machine that is not there, or no subscription there
// that can chat.
func (s *Service) admitSwitch(ctx context.Context, cs store.ChatSession, req SwitchRequest, to string, snaps Snapshots) error {
	d := s.d
	switch {
	case cs.Backend != store.ChatBackendAgent:
		return refused("chat %s is not an agent chat", cs.SID)
	case cs.QuestionID != "":
		return refused("chat %s is a side conversation", cs.SID)
	case to == "":
		return refused("name the machine to switch to (worker_id)")
	case to == cs.WorkerID:
		return refused("chat %s is on that machine already", cs.SID)
	case snaps == nil:
		return refused("this hub keeps no shadow repos, which a switch moves the checkouts through")
	case cs.Status == protocol.ChatStatusReleased:
		return conflict("chat %s was released to another client; re-adopt it first", cs.SID)
	case cs.Status == protocol.ChatStatusSuspended:
		return conflict("chat %s is suspended; resume or stop it first", cs.SID)
	case cs.Status.Busy() || !d.Chats.TurnIdle(cs):
		return conflict("chat %s is working; switch it once its turn ended", cs.SID)
	}
	if _, err := d.Store.GetWorker(ctx, to); err != nil {
		return refused("no machine %s", req.WorkerID)
	}
	if !d.Links.Linked(to) {
		return conflict("machine %s is not connected", d.Links.Label(ctx, to))
	}
	acct, ok := d.Accounts.Lookup(ctx, to, cs.Agent, "")
	if !ok || !acct.ChatUsable() {
		return refused("machine %s has no %s subscription that can chat", d.Links.Label(ctx, to), cs.Agent)
	}
	return nil
}

// chatSwitch is one Switch run.
type chatSwitch struct {
	svc              *Service
	snaps            Snapshots
	cs               store.ChatSession
	req              SwitchRequest
	from, to         string
	fromName, toName string
	fromOnline       bool
	cause            store.Cause
	task             *store.Task
	issue            *store.Issue
	res              SwitchResult
	capture          snapshot.Capture
	placed           []snapshot.RestoredRepo
}

// switchRepo is one repo of the chat: its checkout on the old machine and its branch.
type switchRepo struct {
	repoID, name, dir, branch string
}

// run carries the switch through its steps: the target account and model, the
// checkouts, the agent's conversation, then the chat, its task and its issue's lease.
func (sw *chatSwitch) run(ctx context.Context) (SwitchResult, error) {
	d, cs := sw.svc.d, sw.cs
	sw.res = SwitchResult{ChatID: cs.ID, ChatSID: cs.SID, From: sw.from, To: sw.to, FromOffline: !sw.fromOnline, Repos: []snapshot.RestoredRepo{},
		States: []snapshot.RepoState{}}
	if cs.TaskID != "" {
		if t, err := d.Store.GetTask(ctx, cs.TaskID); err == nil {
			sw.task = &t
		}
	}
	if cs.IssueID != "" {
		if tk, err := d.Store.GetIssue(ctx, cs.IssueID); err == nil {
			sw.issue = &tk
		}
	}
	account, model, err := sw.target(ctx)
	if err != nil {
		return SwitchResult{}, err
	}
	// A closure: the capture is only known once sw.states has run.
	defer func() { sw.snaps.Release(context.WithoutCancel(ctx), sw.capture) }()

	// The checkouts: each repo's state into the hub's shadow repo, then onto the new
	// machine.
	if err := sw.placeCheckouts(ctx); err != nil {
		return SwitchResult{}, err
	}
	cwd := sw.cwd()
	sw.res.Cwd = cwd

	// The agent's conversation: its own session, else a replay on the next prompt.
	session, note := sw.moveSession(ctx, cwd)
	sw.res.SessionNote = note
	if session == protocol.SwitchSessionReplay {
		if session, err = sw.replay(ctx); err != nil {
			sw.undo(ctx)
			return SwitchResult{}, err
		}
	}
	sw.res.Session = session

	// The chat, its task and its issue's lease move.
	d.Chats.Close(ctx, cs.ID) // the engine on the old machine (when linked)
	if err := sw.commit(ctx, account, model, cwd, session); err != nil {
		sw.undo(ctx)
		return SwitchResult{}, err
	}
	sw.record(ctx)
	return sw.res, nil
}

// placeCheckouts brings each of the chat's repos into its shadow repo and restores them
// all on the new machine (a chat with no repo has none).
func (sw *chatSwitch) placeCheckouts(ctx context.Context) error {
	repos := sw.repos(ctx)
	if len(repos) == 0 {
		return nil
	}
	states, err := sw.states(ctx, repos)
	if err != nil {
		return err
	}
	place := snapshot.PlaceRequest{Machine: sw.to, Dir: sw.checkoutDir()}
	for i, st := range states {
		place.Repos = append(place.Repos, snapshot.PlaceRepo{RepoID: st.RepoID, Repo: st.Repo, Target: st.Commit, Base: st.Base,
			Branch: cmp.Or(st.Branch, repos[i].branch)})
	}
	if sw.placed, err = sw.snaps.Place(ctx, place); err != nil {
		return fmt.Errorf("restore the checkouts on %s: %w", sw.toName, err)
	}
	sw.res.Repos, sw.res.States = sw.placed, states
	return nil
}

// target is the account and model the chat runs on there: the request's, else the
// chat's own subscription while it is usable, else one the hub picks.
func (sw *chatSwitch) target(ctx context.Context) (string, string, error) {
	d, cs := sw.svc.d, sw.cs
	account := strings.TrimSpace(sw.req.AccountID)
	if account == "" {
		if _, err := d.Subscriptions.ChatLease(ctx, cs.Agent, cs.AccountID); err == nil {
			account = cs.AccountID
		}
	}
	lease, err := d.Subscriptions.ChatLease(ctx, cs.Agent, account)
	if err != nil {
		return "", "", fmt.Errorf("%w: no %s subscription for %s: %w", ErrSwitchRefused, cs.Agent, sw.toName, err)
	}
	account = lease.SubscriptionID
	model := cmp.Or(strings.TrimSpace(sw.req.Model), cs.Model)
	if a, ok := d.Accounts.Lookup(ctx, sw.to, cs.Agent, ""); ok && sw.req.Model != "" && len(a.Models) > 0 &&
		!slices.ContainsFunc(a.Models, func(m protocol.AgentModel) bool { return m.ID == sw.req.Model }) {
		return "", "", fmt.Errorf("%w: %s on %s has no model %s", ErrSwitchRefused, cs.Agent, sw.toName, sw.req.Model)
	}
	return account, model, nil
}

// repos are the chat's repos: the ones its turns snapshotted, its task's checkouts, its
// issue's bound repos, or the repo of its folder.
func (sw *chatSwitch) repos(ctx context.Context) []switchRepo {
	d, cs := sw.svc.d, sw.cs
	var out []switchRepo
	have := map[string]bool{}
	add := func(r switchRepo) {
		if r.repoID != "" && !have[r.repoID] {
			have[r.repoID] = true
			out = append(out, r)
		}
	}
	if rows, err := sw.snaps.Rows(ctx, cs.ID); err == nil {
		for i := len(rows) - 1; i >= 0; i-- { // the newest turn names the checkout in use
			r := rows[i]
			if !have[r.RepoID] && r.Checkout != "" {
				add(switchRepo{repoID: r.RepoID, name: r.Repo, dir: r.Checkout})
			}
		}
	}
	if sw.task != nil {
		for _, wt := range sw.task.Checkouts {
			if repo, ok := sw.svc.workRepo(ctx, *sw.task, wt.RepoName, wt.SourcePath, wt.Path); ok {
				for i := range out {
					if out[i].repoID == repo.ID {
						out[i].dir, out[i].branch = cmp.Or(wt.Path, out[i].dir), cmp.Or(wt.Branch, out[i].branch)
					}
				}
				add(switchRepo{repoID: repo.ID, name: repo.Name, dir: wt.Path, branch: wt.Branch})
			}
		}
	}
	if len(out) == 0 && cs.Cwd != "" && cs.Cwd != "~" && cs.WorkerID != "" {
		if repo, ok := d.Work.RepoForPath(ctx, cs.WorkerID, cs.Cwd); ok {
			root, _ := d.Work.CheckoutPath(ctx, cs.WorkerID, repo)
			if root == "" || !gitutil.PathContains(root, cs.Cwd) {
				root = cs.Cwd
			}
			add(switchRepo{repoID: repo.ID, name: repo.Name, dir: root})
		}
	}
	if sw.issue != nil {
		branch := d.Work.IssueBranch(ctx, *sw.issue)
		for i := range out {
			out[i].branch = cmp.Or(out[i].branch, branch)
		}
	}
	for i := range out {
		out[i].branch = cmp.Or(out[i].branch, "syre/"+cs.SID)
	}
	return out
}

// states brings each repo's state into its shadow repo: a capture when the old machine
// is linked, else the chat's latest stored turn.
func (sw *chatSwitch) states(ctx context.Context, repos []switchRepo) ([]snapshot.RepoState, error) {
	byRepo := map[string]snapshot.RepoState{}
	if sw.fromOnline {
		req := snapshot.CaptureRequest{Machine: sw.from}
		for _, r := range repos {
			if r.dir == "" {
				return nil, fmt.Errorf("%w: no checkout of %s is known on %s", ErrSwitchConflict, r.name, sw.fromName)
			}
			req.Repos = append(req.Repos, snapshot.CaptureRepo{RepoID: r.repoID, Repo: r.name, Dir: r.dir})
		}
		c, err := sw.snaps.Capture(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("capture the checkouts on %s: %w", sw.fromName, err)
		}
		sw.capture = c
		for _, st := range c.Repos {
			byRepo[st.RepoID] = st
		}
	} else {
		got, _, err := sw.snaps.Latest(ctx, []string{sw.cs.ID})
		if err != nil {
			return nil, err
		}
		for _, st := range got {
			byRepo[st.RepoID] = st
		}
	}
	out := make([]snapshot.RepoState, 0, len(repos))
	for _, r := range repos {
		st, ok := byRepo[r.repoID]
		if !ok {
			return nil, fmt.Errorf("%w: %s is offline and the hub has no snapshot of %s", ErrSwitchConflict, sw.fromName, r.name)
		}
		st.Repo, st.Branch = r.name, cmp.Or(st.Branch, r.branch)
		out = append(out, st)
	}
	return out, nil
}

// checkoutDir names the folder of the chat's checkouts on the new machine, where its
// bindings look for them: its issue's sid, the chat's id for a dispatched chat with a
// repo (syred names those by the chat), else the chat's sid.
func (sw *chatSwitch) checkoutDir() string {
	switch {
	case sw.issue != nil:
		return sw.issue.SID
	case sw.task != nil && sw.task.RepoID != "":
		return sw.cs.ID
	}
	return sw.cs.SID
}

// cwd is where the chat works on the new machine: its checkout, the folder of several;
// "~" for a chat with no repo.
func (sw *chatSwitch) cwd() string {
	if len(sw.placed) == 0 {
		return "~"
	}
	if sw.issue != nil {
		return pathutil.ParentOf(sw.placed[0].Path) // the issue's folder, as its bindings make it
	}
	return snapshot.CheckoutsCwd(sw.placed)
}

// sessionExportTimeout bounds one session file's move each way.
const sessionExportTimeout = 5 * time.Minute

// moveSession moves the agent's own session file to the new machine. It returns
// SwitchSessionNative when the chat resumes it there, else SwitchSessionReplay and why.
func (sw *chatSwitch) moveSession(ctx context.Context, cwd string) (protocol.SwitchSession, string) {
	d, cs, files := sw.svc.d, sw.cs, &sw.svc.files
	switch {
	case cs.AgentSessionID == "":
		return protocol.SwitchSessionReplay, "the chat had no agent session yet"
	case !sw.fromOnline:
		return protocol.SwitchSessionReplay, sw.fromName + " is offline, and its agent's session file with it"
	}
	opID := ids.UUID()
	files.begin(opID, sw.from, sw.to)
	defer files.end(opID)
	exp, err := request[protocol.AgentSessionExportResult](ctx, d.Links, sw.from, protocol.MsgAgentSessionExport, protocol.AgentSessionExport{
		OpID: opID, ChatID: cs.ID, Agent: cs.Agent, SessionID: cs.AgentSessionID, HostSpecific: sw.hostSpecific(ctx, sw.from),
	}, sessionExportTimeout)
	switch {
	case err != nil:
		return protocol.SwitchSessionReplay, "the session file did not come from " + sw.fromName + ": " + err.Error()
	case exp.Unsupported:
		return protocol.SwitchSessionReplay, cs.Agent + " does not resume from a session file"
	case !exp.OK || exp.File == nil:
		return protocol.SwitchSessionReplay, "the session file did not come from " + sw.fromName + ": " + exp.Error
	}
	files.allow(opID, exp.File.Digest)
	imp, err := request[protocol.AgentSessionImportResult](ctx, d.Links, sw.to, protocol.MsgAgentSessionImport, protocol.AgentSessionImport{
		OpID: opID, ChatID: cs.ID, Agent: cs.Agent, SessionID: cs.AgentSessionID, Cwd: cwd, HostSpecific: sw.hostSpecific(ctx, sw.to),
		File: *exp.File,
	}, sessionExportTimeout)
	switch {
	case err != nil:
		return protocol.SwitchSessionReplay, "the session file did not reach " + sw.toName + ": " + err.Error()
	case !imp.OK:
		return protocol.SwitchSessionReplay, "the session file did not reach " + sw.toName + ": " + imp.Error
	}
	return protocol.SwitchSessionNative, ""
}

// hostSpecific reports whether the chat's agent keeps its files in the user's own config
// folder on machine (an account set up host-specific), not in the chat's slot.
func (sw *chatSwitch) hostSpecific(ctx context.Context, machine string) bool {
	setup, err := sw.svc.d.Subscriptions.ResolveAgentSetup(ctx, sw.cs.IssueID, sw.cs.ProjectID, machine, nil)
	return err == nil && setup != nil && setup.Mode == protocol.SetupHostSpecific
}

// replay keeps the chat's conversation for its next prompt (SwitchSessionNone when it
// has none).
func (sw *chatSwitch) replay(ctx context.Context) (protocol.SwitchSession, error) {
	hist, err := sw.snaps.History(ctx, snapshot.ChatInfo{ID: sw.cs.ID, SID: sw.cs.SID}, nil, 0, 0)
	if err != nil {
		return "", err
	}
	if len(hist.Turns) == 0 {
		return protocol.SwitchSessionNone, nil
	}
	intro := fmt.Sprintf("This chat moved from machine %s to %s; its checkouts are as they were there. ", sw.fromName, sw.toName)
	if err := sw.snaps.PutPreamble(ctx, sw.cs.ID, hist.Preamble(intro)); err != nil {
		return "", err
	}
	sw.res.ReplayTurns, sw.res.ReplayOmitted, sw.res.ReplayTokens = len(hist.Turns), hist.Omitted, hist.Tokens
	return protocol.SwitchSessionReplay, nil
}

// commit moves the chat, its task and its issue's lease to the new machine.
func (sw *chatSwitch) commit(ctx context.Context, account, model, cwd string, session protocol.SwitchSession) error {
	d := sw.svc.d
	cs, err := d.Store.GetChatSession(ctx, sw.cs.ID)
	if err != nil {
		return err
	}
	if cs.Status.Busy() {
		return fmt.Errorf("%w: chat %s started working meanwhile", ErrSwitchConflict, cs.SID)
	}
	cs.WorkerID, cs.Cwd, cs.AccountID, cs.Model = sw.to, cwd, account, model
	if session != protocol.SwitchSessionNative {
		cs.AgentSessionID = ""
	}
	if err := d.Store.UpdateChatSession(ctx, cs); err != nil {
		return err
	}
	sw.cs = cs
	sw.res.AccountID, sw.res.Model = account, model
	d.Updates.Broadcast(protocol.FleetKindChatSession, cs)
	workID := cs.ID
	if sw.issue != nil {
		workID = sw.issue.ID
	} else if sw.task != nil {
		workID = sw.task.ID
	}
	for _, p := range sw.placed {
		sw.svc.placed.set(sw.to, workID, p.Repo, p.Source)
	}
	if sw.task != nil {
		sw.moveTask(ctx, cwd)
	}
	sw.moveLease(ctx)
	if sw.issue == nil && (sw.task == nil || sw.task.RepoID == "") && len(sw.placed) > 0 {
		// A chat with no managed checkouts snapshots the ones restored for it from now on.
		c := snapshot.Chat{ID: cs.ID, SID: cs.SID, ProjectID: cs.ProjectID, IssueID: cs.IssueID, MachineID: sw.to}
		if err := sw.snaps.Moved(ctx, c, sw.placed); err != nil {
			d.Logger.Warn("switch: recording the chat's checkouts", "chat", cs.SID, "err", err)
		}
	}
	if session == protocol.SwitchSessionNative {
		if err := sw.snaps.DropPreamble(ctx, cs.ID); err != nil {
			d.Logger.Warn("switch: dropping a stale history", "chat", cs.SID, "err", err)
		}
	}
	return nil
}

// moveTask moves the chat's task to the new machine and folder, and its checkouts to the
// ones restored there.
func (sw *chatSwitch) moveTask(ctx context.Context, cwd string) {
	d, t := sw.svc.d, *sw.task
	if err := d.Store.UpdateTaskAssignment(ctx, t.ID, sw.to, cwd); err != nil {
		d.Logger.Warn("switch: moving the chat's task", "task_id", t.ID, "err", err)
	}
	if len(t.Checkouts) > 0 {
		var wts []store.TaskCheckout
		for _, p := range sw.placed {
			wt := store.TaskCheckout{RepoName: p.Repo, SourcePath: p.Source, Path: p.Path}
			for _, old := range t.Checkouts {
				if old.RepoName == p.Repo {
					wt.Branch, wt.BaseSHA, wt.Prep = old.Branch, old.BaseSHA, old.Prep
				}
			}
			wts = append(wts, wt)
		}
		if err := d.Store.UpdateTaskCheckouts(ctx, t.ID, wts); err != nil {
			d.Logger.Warn("switch: moving the chat's task checkouts", "task_id", t.ID, "err", err)
		}
	}
	if nt, err := d.Store.GetTask(ctx, t.ID); err == nil {
		d.Updates.Broadcast(protocol.FleetKindTask, nt)
	}
}

// moveLease moves the issue's lease to the new machine when the chat's task holds it.
func (sw *chatSwitch) moveLease(ctx context.Context) {
	d := sw.svc.d
	if sw.issue == nil || sw.task == nil || sw.issue.Lease == nil || sw.issue.Lease.TaskID != sw.task.ID {
		return
	}
	updated, ok, err := d.Store.MoveIssueLease(ctx, sw.issue.ID, sw.task.ID, sw.to, sw.task.ID, sw.issue.Status, time.Now(), d.Work.LeaseTTL(ctx))
	if err != nil || !ok {
		d.Logger.Warn("switch: moving the issue's lease", "issue_id", sw.issue.ID, "ok", ok, "err", err)
	} else {
		d.Updates.Broadcast(protocol.FleetKindIssue, updated)
	}
}

// record notes the switch: a machine_switched chat event, an attempt row (cause
// machine_switch, closed at once: it records the move, the next turn is a run of its
// own) and the audit log.
func (sw *chatSwitch) record(ctx context.Context) {
	d, cs := sw.svc.d, sw.cs
	repos := make([]string, 0, len(sw.placed))
	for _, p := range sw.placed {
		repos = append(repos, p.Repo)
	}
	how := map[protocol.SwitchSession]string{
		protocol.SwitchSessionNative: "its " + cs.Agent + " session came along",
		protocol.SwitchSessionReplay: fmt.Sprintf("a new %s session, the next prompt replays %d turns", cs.Agent, sw.res.ReplayTurns),
		protocol.SwitchSessionNone:   "no conversation to carry",
	}[sw.res.Session]
	text := fmt.Sprintf("Moved from %s to %s by %s: %s", sw.fromName, sw.toName, cause.DescribeActor(sw.cause), how)
	if sw.res.FromOffline {
		text += "; " + sw.fromName + " was offline, so the checkouts are the hub's latest stored turn's"
	}
	d.Chats.Emit(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventMachineSwitched, Text: text, Switch: &protocol.MachineSwitch{
		From: sw.from, To: sw.to, FromName: sw.fromName, ToName: sw.toName, Session: sw.res.Session, Cwd: sw.res.Cwd,
		AccountID: sw.res.AccountID, Model: sw.res.Model, FromOffline: sw.res.FromOffline, Repos: repos,
		ReplayTurns: sw.res.ReplayTurns, ReplayOmitted: sw.res.ReplayOmitted,
	}}, hubchat.EmitOpts{Cause: &sw.cause})
	if sw.task != nil {
		sw.recordAttempt(ctx, text)
	}
	meta := audit.Meta(map[string]any{"chat_id": cs.ID, "from": sw.from, "to": sw.to, "session": sw.res.Session,
		"from_offline": sw.res.FromOffline, "repos": repos, "cwd": sw.res.Cwd, "account_id": sw.res.AccountID,
		"model": sw.res.Model, "replay_turns": sw.res.ReplayTurns, "replay_omitted": sw.res.ReplayOmitted,
		"session_note": sw.res.SessionNote, "attempt_id": sw.res.AttemptID})
	d.Timeline.Record(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "switch_machine", Cause: sw.cause, WorkerID: sw.to,
		TaskID: cs.TaskID, Summary: textutil.Clip(text, 500), MetaJSON: meta})
	d.Audit.Record(ctx, store.AuditEvent{Action: AuditChatSwitchMachine, WorkerID: sw.to, WorkerSID: sw.svc.machineSID(ctx, sw.to),
		TaskID: cs.TaskID, Message: textutil.Clip(text, 500), MetaJSON: meta, Cause: &sw.cause})
}

// recordAttempt records the switch as an attempt of the chat's task (its issue's next,
// for an issue task), opened and closed at once.
func (sw *chatSwitch) recordAttempt(ctx context.Context, text string) {
	d, cs := sw.svc.d, sw.cs
	prev, _ := sw.svc.attemptNumber(ctx, *sw.task)
	now := time.Now().UTC()
	a := store.Attempt{TaskID: sw.task.ID, ChatID: cs.ID, WorkerID: sw.to, AccountID: sw.res.AccountID, Agent: cs.Agent,
		Model: sw.res.Model, QueuedAt: &now, StartedAt: &now, EndedAt: &now, Status: store.AttemptCompleted,
		Cause: store.AttemptCauseMachineSwitch, PrevAttemptID: prev.ID, Detail: textutil.Clip(text, 500)}
	if d.Work.TaskIsIssue(ctx, sw.task.IssueID) {
		a.IssueID = sw.task.IssueID
	} else {
		a.Attempt = max(prev.Attempt, 0) + 1
	}
	if row, err := d.Store.UpsertAttempt(ctx, a); err == nil {
		sw.res.Attempt, sw.res.AttemptID = row.Attempt, row.ID
	} else {
		d.Logger.Warn("switch: recording the attempt", "chat", cs.SID, "err", err)
	}
}

// undo removes the checkouts a failed switch made on the new machine.
func (sw *chatSwitch) undo(ctx context.Context) {
	d := sw.svc.d
	ctx = context.WithoutCancel(ctx)
	if err := sw.snaps.Unplace(ctx, sw.to, sw.placed); err != nil {
		d.Logger.Warn("switch: removing the checkouts on the target", "to", sw.to, "err", err)
	}
	if err := sw.snaps.DropPreamble(ctx, sw.cs.ID); err != nil {
		d.Logger.Warn("switch: dropping the history", "chat", sw.cs.SID, "err", err)
	}
}
