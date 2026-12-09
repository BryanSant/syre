package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Switching an idle chat to another machine in place (docs/design/agent-chat.md
// "Switching machines"): the same chat, the same task and issue, carrying on on the new
// machine between two turns. SwitchChatMachine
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

// errSwitchRefused marks a switch refused before anything happened; errSwitchConflict
// one the chat's state does not allow now.
var (
	errSwitchRefused  = errors.New("switch refused")
	errSwitchConflict = errors.New("switch not possible now")
)

// handleSwitchChatMachine is POST /api/chats/{id}/switch-machine.
func (s *Server) handleSwitchChatMachine(w http.ResponseWriter, r *http.Request) {
	var req SwitchRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := s.hub.SwitchChatMachine(r.Context(), r.PathValue("id"), req)
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
	case errors.Is(err, errSwitchRefused):
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	case errors.Is(err, errSwitchConflict):
		hubapi.WriteJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusOK, res)
	}
}

// chatSwitches guards against two switches of one chat at once.
type chatSwitches struct {
	mu     sync.Mutex
	active map[string]bool
}

func (c *chatSwitches) begin(chatID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		c.active = map[string]bool{}
	}
	if c.active[chatID] {
		return false
	}
	c.active[chatID] = true
	return true
}

func (c *chatSwitches) end(chatID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.active, chatID)
}

// switching reports whether the chat is being switched (its prompts wait).
func (c *chatSwitches) switching(chatID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active[chatID]
}

// SwitchChatMachine moves an idle chat to another machine in place (see the top of
// this file).
func (h *Hub) SwitchChatMachine(ctx context.Context, chatRef string, req SwitchRequest) (SwitchResult, error) {
	cs, err := h.store.GetChatSession(ctx, ids.Resolve(ctx, h.store, ids.Chat, strings.TrimSpace(chatRef)))
	if err != nil {
		return SwitchResult{}, fmt.Errorf("chat %s: %w", chatRef, err)
	}
	to := ""
	if ref := strings.TrimSpace(req.WorkerID); ref != "" {
		to = h.resolveMachine(ctx, ref)
	}
	refused := func(format string, a ...any) (SwitchResult, error) {
		return SwitchResult{}, fmt.Errorf("%w: %s", errSwitchRefused, fmt.Sprintf(format, a...))
	}
	conflict := func(format string, a ...any) (SwitchResult, error) {
		return SwitchResult{}, fmt.Errorf("%w: %s", errSwitchConflict, fmt.Sprintf(format, a...))
	}
	switch {
	case cs.Backend != store.ChatBackendAgent:
		return refused("chat %s is not an agent chat", cs.SID)
	case cs.QuestionID != "":
		return refused("chat %s is a side conversation", cs.SID)
	case to == "":
		return refused("name the machine to switch to (worker_id)")
	case to == cs.WorkerID:
		return refused("chat %s is on that machine already", cs.SID)
	case h.mods.snapshots == nil:
		return refused("this hub keeps no shadow repos, which a switch moves the checkouts through")
	case cs.Status == protocol.ChatStatusReleased:
		return conflict("chat %s was released to another client; re-adopt it first", cs.SID)
	case cs.Status == protocol.ChatStatusSuspended:
		return conflict("chat %s is suspended; resume or stop it first", cs.SID)
	case cs.Status.Busy() || !h.chatTurnIdle(cs):
		return conflict("chat %s is working; switch it once its turn ended", cs.SID)
	}
	if _, err := h.store.GetWorker(ctx, to); err != nil {
		return refused("no machine %s", req.WorkerID)
	}
	if !h.IsWorkerConnected(to) {
		return conflict("machine %s is not connected", h.workerLabel(ctx, to))
	}
	acct, ok := h.lookupAccount(ctx, to, cs.Agent, "")
	if !ok || !accountChatUsable(acct) {
		return refused("machine %s has no %s subscription that can chat", h.workerLabel(ctx, to), cs.Agent)
	}
	if !h.switches.begin(cs.ID) {
		return conflict("chat %s is being switched already", cs.SID)
	}
	defer h.switches.end(cs.ID)
	sw := &chatSwitch{h: h, cs: cs, req: req, from: cs.WorkerID, to: to, cause: cause.From(ctx),
		fromName: h.workerLabel(ctx, cs.WorkerID), toName: h.workerLabel(ctx, to)}
	sw.fromOnline = cs.WorkerID != "" && h.IsWorkerConnected(cs.WorkerID)
	return sw.run(ctx)
}

// chatSwitch is one SwitchChatMachine run.
type chatSwitch struct {
	h                *Hub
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

func (sw *chatSwitch) run(ctx context.Context) (SwitchResult, error) {
	h, cs := sw.h, sw.cs
	snaps := h.mods.snapshots
	sw.res = SwitchResult{ChatID: cs.ID, ChatSID: cs.SID, From: sw.from, To: sw.to, FromOffline: !sw.fromOnline, Repos: []snapshot.RestoredRepo{},
		States: []snapshot.RepoState{}}
	if cs.TaskID != "" {
		if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil {
			sw.task = &t
		}
	}
	if cs.IssueID != "" {
		if tk, err := h.store.GetIssue(ctx, cs.IssueID); err == nil {
			sw.issue = &tk
		}
	}
	account, model, err := sw.target(ctx)
	if err != nil {
		return SwitchResult{}, err
	}
	// A closure: the capture is only known once sw.states has run.
	defer func() { snaps.Release(context.WithoutCancel(ctx), sw.capture) }()

	// The checkouts: each repo's state into the hub's shadow repo, then onto the new
	// machine.
	repos := sw.repos(ctx)
	var states []snapshot.RepoState
	if len(repos) > 0 {
		if states, err = sw.states(ctx, repos); err != nil {
			return SwitchResult{}, err
		}
		place := snapshot.PlaceRequest{Machine: sw.to, Dir: sw.checkoutDir()}
		for i, st := range states {
			place.Repos = append(place.Repos, snapshot.PlaceRepo{RepoID: st.RepoID, Repo: st.Repo, Target: st.Commit, Base: st.Base,
				Branch: cmp.Or(st.Branch, repos[i].branch)})
		}
		if sw.placed, err = snaps.Place(ctx, place); err != nil {
			return SwitchResult{}, fmt.Errorf("restore the checkouts on %s: %w", sw.toName, err)
		}
		sw.res.Repos, sw.res.States = sw.placed, states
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
	h.closeChat(ctx, cs.ID) // the engine on the old machine (when linked)
	if err := sw.commit(ctx, account, model, cwd, session); err != nil {
		sw.undo(ctx)
		return SwitchResult{}, err
	}
	sw.record(ctx)
	return sw.res, nil
}

// target is the account and model the chat runs on there: the request's, else the
// chat's own subscription while it is usable, else one the hub picks.
func (sw *chatSwitch) target(ctx context.Context) (string, string, error) {
	h, cs := sw.h, sw.cs
	account := strings.TrimSpace(sw.req.AccountID)
	if account == "" {
		if _, err := h.subscriptions.ChatLease(ctx, cs.Agent, cs.AccountID); err == nil {
			account = cs.AccountID
		}
	}
	lease, err := h.subscriptions.ChatLease(ctx, cs.Agent, account)
	if err != nil {
		return "", "", fmt.Errorf("%w: no %s subscription for %s: %w", errSwitchRefused, cs.Agent, sw.toName, err)
	}
	account = lease.SubscriptionID
	model := cmp.Or(strings.TrimSpace(sw.req.Model), cs.Model)
	if a, ok := h.lookupAccount(ctx, sw.to, cs.Agent, ""); ok && sw.req.Model != "" && len(a.Models) > 0 &&
		!slices.ContainsFunc(a.Models, func(m protocol.AgentModel) bool { return m.ID == sw.req.Model }) {
		return "", "", fmt.Errorf("%w: %s on %s has no model %s", errSwitchRefused, cs.Agent, sw.toName, sw.req.Model)
	}
	return account, model, nil
}

// repos are the chat's repos: the ones its turns snapshotted, its task's checkouts, its
// issue's bound repos, or the repo of its folder.
func (sw *chatSwitch) repos(ctx context.Context) []switchRepo {
	h, cs := sw.h, sw.cs
	var out []switchRepo
	have := map[string]bool{}
	add := func(r switchRepo) {
		if r.repoID != "" && !have[r.repoID] {
			have[r.repoID] = true
			out = append(out, r)
		}
	}
	if rows, err := h.mods.snapshots.Rows(ctx, cs.ID); err == nil {
		for i := len(rows) - 1; i >= 0; i-- { // the newest turn names the checkout in use
			r := rows[i]
			if !have[r.RepoID] && r.Checkout != "" {
				add(switchRepo{repoID: r.RepoID, name: r.Repo, dir: r.Checkout})
			}
		}
	}
	if sw.task != nil {
		for _, wt := range sw.task.Checkouts {
			if repo, ok := h.workRepo(ctx, *sw.task, wt.RepoName, wt.SourcePath, wt.Path); ok {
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
		if repo, ok := h.repoForPath(ctx, cs.WorkerID, cs.Cwd); ok {
			root, _ := h.repoCheckoutPath(ctx, cs.WorkerID, repo)
			if root == "" || !gitutil.PathContains(root, cs.Cwd) {
				root = cs.Cwd
			}
			add(switchRepo{repoID: repo.ID, name: repo.Name, dir: root})
		}
	}
	if sw.issue != nil {
		branch := h.issueBranch(ctx, *sw.issue)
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
	snaps := sw.h.mods.snapshots
	byRepo := map[string]snapshot.RepoState{}
	if sw.fromOnline {
		req := snapshot.CaptureRequest{Machine: sw.from}
		for _, r := range repos {
			if r.dir == "" {
				return nil, fmt.Errorf("%w: no checkout of %s is known on %s", errSwitchConflict, r.name, sw.fromName)
			}
			req.Repos = append(req.Repos, snapshot.CaptureRepo{RepoID: r.repoID, Repo: r.name, Dir: r.dir})
		}
		c, err := snaps.Capture(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("capture the checkouts on %s: %w", sw.fromName, err)
		}
		sw.capture = c
		for _, st := range c.Repos {
			byRepo[st.RepoID] = st
		}
	} else {
		got, _, err := snaps.Latest(ctx, []string{sw.cs.ID})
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
			return nil, fmt.Errorf("%w: %s is offline and the hub has no snapshot of %s", errSwitchConflict, sw.fromName, r.name)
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
		return parentDirOf(sw.placed[0].Path) // the issue's folder, as its bindings make it
	}
	return snapshot.CheckoutsCwd(sw.placed)
}

// sessionExportTimeout bounds one session file's move each way.
const sessionExportTimeout = 5 * time.Minute

// moveSession moves the agent's own session file to the new machine. It returns
// SwitchSessionNative when the chat resumes it there, else SwitchSessionReplay and why.
func (sw *chatSwitch) moveSession(ctx context.Context, cwd string) (protocol.SwitchSession, string) {
	h, cs := sw.h, sw.cs
	switch {
	case cs.AgentSessionID == "":
		return protocol.SwitchSessionReplay, "the chat had no agent session yet"
	case !sw.fromOnline:
		return protocol.SwitchSessionReplay, sw.fromName + " is offline, and its agent's session file with it"
	}
	opID := ids.UUID()
	h.sessionMoves.begin(opID, sw.from, sw.to)
	defer h.sessionMoves.end(opID)
	exp, err := requestAs[protocol.AgentSessionExportResult](ctx, h, sw.from, protocol.MsgAgentSessionExport, protocol.AgentSessionExport{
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
	h.sessionMoves.allow(opID, exp.File.Digest)
	imp, err := requestAs[protocol.AgentSessionImportResult](ctx, h, sw.to, protocol.MsgAgentSessionImport, protocol.AgentSessionImport{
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
	setup, err := sw.h.subscriptions.ResolveAgentSetup(ctx, sw.cs.IssueID, sw.cs.ProjectID, machine, nil)
	return err == nil && setup != nil && setup.Mode == protocol.SetupHostSpecific
}

// replay keeps the chat's conversation for its next prompt (SwitchSessionNone when it
// has none).
func (sw *chatSwitch) replay(ctx context.Context) (protocol.SwitchSession, error) {
	snaps := sw.h.mods.snapshots
	hist, err := snaps.History(ctx, snapshot.ChatInfo{ID: sw.cs.ID, SID: sw.cs.SID}, nil, 0, 0)
	if err != nil {
		return "", err
	}
	if len(hist.Turns) == 0 {
		return protocol.SwitchSessionNone, nil
	}
	intro := fmt.Sprintf("This chat moved from machine %s to %s; its checkouts are as they were there. ", sw.fromName, sw.toName)
	if err := snaps.PutPreamble(ctx, sw.cs.ID, hist.Preamble(intro)); err != nil {
		return "", err
	}
	sw.res.ReplayTurns, sw.res.ReplayOmitted, sw.res.ReplayTokens = len(hist.Turns), hist.Omitted, hist.Tokens
	return protocol.SwitchSessionReplay, nil
}

// commit moves the chat, its task and its issue's lease to the new machine.
func (sw *chatSwitch) commit(ctx context.Context, account, model, cwd string, session protocol.SwitchSession) error {
	h := sw.h
	cs, err := h.store.GetChatSession(ctx, sw.cs.ID)
	if err != nil {
		return err
	}
	if cs.Status.Busy() {
		return fmt.Errorf("%w: chat %s started working meanwhile", errSwitchConflict, cs.SID)
	}
	cs.WorkerID, cs.Cwd, cs.AccountID, cs.Model = sw.to, cwd, account, model
	if session != protocol.SwitchSessionNative {
		cs.AgentSessionID = ""
	}
	if err := h.store.UpdateChatSession(ctx, cs); err != nil {
		return err
	}
	sw.cs = cs
	sw.res.AccountID, sw.res.Model = account, model
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
	workID := cs.ID
	if sw.issue != nil {
		workID = sw.issue.ID
	} else if sw.task != nil {
		workID = sw.task.ID
	}
	for _, p := range sw.placed {
		h.placed.set(sw.to, workID, p.Repo, p.Source)
	}
	if sw.task != nil {
		t := *sw.task
		if err := h.store.UpdateTaskAssignment(ctx, t.ID, sw.to, cwd); err != nil {
			h.logger.Warn("switch: moving the chat's task", "task_id", t.ID, "err", err)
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
			if err := h.store.UpdateTaskCheckouts(ctx, t.ID, wts); err != nil {
				h.logger.Warn("switch: moving the chat's task checkouts", "task_id", t.ID, "err", err)
			}
		}
		if nt, err := h.store.GetTask(ctx, t.ID); err == nil {
			h.broadcastFleetUpdate(protocol.FleetKindTask, nt)
		}
	}
	if sw.issue != nil && sw.task != nil && sw.issue.Lease != nil && sw.issue.Lease.TaskID == sw.task.ID {
		updated, ok, err := h.store.MoveIssueLease(ctx, sw.issue.ID, sw.task.ID, sw.to, sw.task.ID, sw.issue.Status, time.Now(), h.issueLeaseTTL(ctx))
		if err != nil || !ok {
			h.logger.Warn("switch: moving the issue's lease", "issue_id", sw.issue.ID, "ok", ok, "err", err)
		} else {
			h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		}
	}
	if sw.issue == nil && (sw.task == nil || sw.task.RepoID == "") && len(sw.placed) > 0 {
		// A chat with no managed checkouts snapshots the ones restored for it from now on.
		c := snapshot.Chat{ID: cs.ID, SID: cs.SID, ProjectID: cs.ProjectID, IssueID: cs.IssueID, MachineID: sw.to}
		if err := h.mods.snapshots.Moved(ctx, c, sw.placed); err != nil {
			h.logger.Warn("switch: recording the chat's checkouts", "chat", cs.SID, "err", err)
		}
	}
	if session == protocol.SwitchSessionNative {
		if err := h.mods.snapshots.DropPreamble(ctx, cs.ID); err != nil {
			h.logger.Warn("switch: dropping a stale history", "chat", cs.SID, "err", err)
		}
	}
	return nil
}

// record notes the switch: a machine_switched chat event, an attempt row (cause
// machine_switch, closed at once: it records the move, the next turn is a run of its
// own) and the audit log.
func (sw *chatSwitch) record(ctx context.Context) {
	h, cs := sw.h, sw.cs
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
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventMachineSwitched, Text: text, Switch: &protocol.MachineSwitch{
		From: sw.from, To: sw.to, FromName: sw.fromName, ToName: sw.toName, Session: sw.res.Session, Cwd: sw.res.Cwd,
		AccountID: sw.res.AccountID, Model: sw.res.Model, FromOffline: sw.res.FromOffline, Repos: repos,
		ReplayTurns: sw.res.ReplayTurns, ReplayOmitted: sw.res.ReplayOmitted,
	}}, hubchat.EmitOpts{Cause: &sw.cause})
	if sw.task != nil {
		prev, _ := h.migrationAttemptNumber(ctx, *sw.task)
		now := time.Now().UTC()
		a := store.Attempt{TaskID: sw.task.ID, ChatID: cs.ID, WorkerID: sw.to, AccountID: sw.res.AccountID, Agent: cs.Agent,
			Model: sw.res.Model, QueuedAt: &now, StartedAt: &now, EndedAt: &now, Status: store.AttemptCompleted,
			Cause: store.AttemptCauseMachineSwitch, PrevAttemptID: prev.ID, Detail: textutil.Clip(text, 500)}
		if h.taskIsSyreIssue(ctx, sw.task.IssueID) {
			a.IssueID = sw.task.IssueID
		} else {
			a.Attempt = max(prev.Attempt, 0) + 1
		}
		if row, err := h.store.UpsertAttempt(ctx, a); err == nil {
			sw.res.Attempt, sw.res.AttemptID = row.Attempt, row.ID
		} else {
			h.logger.Warn("switch: recording the attempt", "chat", cs.SID, "err", err)
		}
	}
	meta := audit.Meta(map[string]any{"chat_id": cs.ID, "from": sw.from, "to": sw.to, "session": sw.res.Session,
		"from_offline": sw.res.FromOffline, "repos": repos, "cwd": sw.res.Cwd, "account_id": sw.res.AccountID,
		"model": sw.res.Model, "replay_turns": sw.res.ReplayTurns, "replay_omitted": sw.res.ReplayOmitted,
		"session_note": sw.res.SessionNote, "attempt_id": sw.res.AttemptID})
	h.recordFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: "switch_machine", Cause: sw.cause, WorkerID: sw.to,
		TaskID: cs.TaskID, Summary: textutil.Clip(text, 500), MetaJSON: meta})
	h.recordAudit(ctx, store.AuditEvent{Action: AuditChatSwitchMachine, WorkerID: sw.to, WorkerSID: h.workerSID(ctx, sw.to),
		TaskID: cs.TaskID, Message: textutil.Clip(text, 500), MetaJSON: meta, Cause: &sw.cause})
}

// AuditChatSwitchMachine is the audit action of a machine switch.
const AuditChatSwitchMachine = "chat.switch_machine"

// undo removes the checkouts a failed switch made on the new machine.
func (sw *chatSwitch) undo(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	if err := sw.h.mods.snapshots.Unplace(ctx, sw.to, sw.placed); err != nil {
		sw.h.logger.Warn("switch: removing the checkouts on the target", "to", sw.to, "err", err)
	}
	if err := sw.h.mods.snapshots.DropPreamble(ctx, sw.cs.ID); err != nil {
		sw.h.logger.Warn("switch: dropping the history", "chat", sw.cs.SID, "err", err)
	}
}

// sessionMoves are the agent session files in transit (a machine switch's): the old
// machine's upload and the new machine's download of each, scoped to the move's op id.
type sessionMoves struct {
	mu  sync.Mutex
	ops map[string]*sessionMove
}

type sessionMove struct {
	from, to string
	digest   string
}

func (s *sessionMoves) begin(opID, from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ops == nil {
		s.ops = map[string]*sessionMove{}
	}
	s.ops[opID] = &sessionMove{from: from, to: to}
}

func (s *sessionMoves) allow(opID, digest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op := s.ops[opID]; op != nil {
		op.digest = digest
	}
}

func (s *sessionMoves) end(opID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ops, opID)
}

// AcceptsUpload admits the old machine's upload of a session file (blob.UploadScope).
func (s *sessionMoves) AcceptsUpload(_ context.Context, machine, scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.ops[scope]
	return op != nil && op.from == machine
}

// AcceptsDownload admits the new machine's download of it (blob.DownloadScope).
func (s *sessionMoves) AcceptsDownload(_ context.Context, machine, scope string, d blob.Digest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.ops[scope]
	return op != nil && op.to == machine && op.digest != "" && op.digest == string(d)
}

// ReferencedDigests keeps the files in transit from the blob collector (blob.Referrer).
func (s *sessionMoves) ReferencedDigests(context.Context) ([]blob.Digest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []blob.Digest
	for _, op := range s.ops {
		if op.digest != "" {
			out = append(out, blob.Digest(op.digest))
		}
	}
	return out, nil
}
