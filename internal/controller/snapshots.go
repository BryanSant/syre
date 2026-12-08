package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store"
)

// The legacy core's side of turn snapshots (docs/design/snapshots.md): what a chat's open
// asks syred to snapshot, the turn number each prompt carries, a fork's history on its
// first prompt, and the adapters the snapshot domain declares (its chats, repos and
// machines). Everything else is the domain's (internal/snapshot).

// snapshotErr makes a store error the snapshot domain's.
func snapshotErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return domainErr{err: err, kind: snapshot.ErrNotFound}
	}
	return err
}

// chatSnapshots is the snapshot spec of an agent chat's open (nil: none): its managed
// checkouts (bindings), a fork's restored checkouts, or a person's own checkout of a repo
// that opted in.
func (h *Hub) chatSnapshots(ctx context.Context, cs store.ChatSession, bindings []protocol.TaskRepoBinding) *protocol.TurnSnapshotSpec {
	snaps := h.mods.snapshots
	if snaps == nil || cs.QuestionID != "" {
		return nil
	}
	t := snapshot.ChatTarget{ChatID: cs.ID, ChatSID: cs.SID}
	for _, b := range bindings {
		t.Managed = append(t.Managed, snapshot.RepoRef{ID: b.RepoID, Name: b.RepoName})
	}
	if len(bindings) == 0 && cs.WorkerID != "" && cs.Cwd != "" && cs.Cwd != "~" {
		if repo, ok := h.repoForPath(ctx, cs.WorkerID, cs.Cwd); ok {
			if root, ok := h.repoCheckoutPath(ctx, cs.WorkerID, repo); ok && gitutil.PathContains(root, cs.Cwd) {
				t.Direct, t.Dir = &snapshot.RepoRef{ID: repo.ID, Name: repo.Name}, root
			}
		}
	}
	spec, err := snaps.SpecFor(ctx, t)
	if err != nil {
		h.logger.Warn("resolve a chat's snapshots failed; its turns take none", "chat", cs.SID, "err", err)
		return nil
	}
	return spec
}

// beginSnapshotTurn numbers a prompt's turn for its snapshots (0: none).
func (h *Hub) beginSnapshotTurn(ctx context.Context, cs store.ChatSession, open protocol.AgentChatOpen) int {
	if open.Snapshots == nil || h.mods.snapshots == nil {
		return 0
	}
	seq, err := h.mods.snapshots.BeginTurn(ctx, snapshot.ChatTurn{ChatID: cs.ID, ChatSID: cs.SID, ProjectID: cs.ProjectID,
		IssueID: cs.IssueID, MachineID: cs.WorkerID})
	if err != nil {
		h.logger.Warn("number a turn for its snapshots failed; it takes none", "chat", cs.SID, "err", err)
		return 0
	}
	return seq
}

// forkPreamble is a forked chat's history, which its first prompt carries ("" for any
// other prompt).
func (h *Hub) forkPreamble(ctx context.Context, chatID string) string {
	if h.mods.snapshots == nil {
		return ""
	}
	p, err := h.mods.snapshots.TakePreamble(ctx, chatID)
	if err != nil {
		h.logger.Warn("read a fork's history failed", "chat_id", chatID, "err", err)
	}
	return p
}

// publishChatDeleted tells the domains a chat is gone (the snapshot domain reaps its
// turns).
func (h *Hub) publishChatDeleted(ctx context.Context, cs store.ChatSession) {
	if h.mods.bus == nil {
		return
	}
	if err := h.mods.bus.Publish(ctx, events.ChatDeleted{ChatID: cs.ID, ChatSID: cs.SID, ProjectID: cs.ProjectID}); err != nil {
		h.logger.Warn("publish a chat's deletion failed", "chat", cs.SID, "err", err)
	}
}

// --- adapters --------------------------------------------------------------------------

// coreSnapshotChats is snapshot.Chats over the hub's chats.
type coreSnapshotChats struct{ h *Hub }

func (c coreSnapshotChats) chat(ctx context.Context, ref string) (store.ChatSession, error) {
	id := resolveRef(ctx, c.h.store, ids.Chat, strings.TrimSpace(ref))
	cs, err := c.h.store.GetChatSession(ctx, id)
	if err != nil {
		return store.ChatSession{}, snapshotErr(fmt.Errorf("chat %s: %w", ref, err))
	}
	return cs, nil
}

func (c coreSnapshotChats) Chat(ctx context.Context, ref string) (snapshot.ChatInfo, error) {
	cs, err := c.chat(ctx, ref)
	if err != nil {
		return snapshot.ChatInfo{}, err
	}
	info := snapshot.ChatInfo{ID: cs.ID, SID: cs.SID, Title: cs.Title, ProjectID: cs.ProjectID, IssueID: cs.IssueID,
		MachineID: cs.WorkerID, Busy: chatBusy(cs.Status)}
	if a, ok := c.h.lookupAccount(ctx, cs.WorkerID, cs.Agent, cs.AccountID); ok {
		info.NativeFork = a.Fork && cs.AgentSessionID != ""
	}
	return info, nil
}

// Transcript is the chat's conversation from its events: the user's prompts, the
// agent's messages, Syre's notes and each tool call's title once.
func (c coreSnapshotChats) Transcript(ctx context.Context, chatID string) ([]snapshot.TranscriptEntry, error) {
	var out []snapshot.TranscriptEntry
	seenTool := map[string]bool{}
	var after int64
	for {
		page, err := c.h.store.ListChatEvents(ctx, chatID, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, ce := range page {
			after = ce.Seq
			var ev protocol.AgentChatEvent
			if json.Unmarshal([]byte(ce.JSON), &ev) != nil || ev.ParentToolCallID != "" {
				continue
			}
			e := snapshot.TranscriptEntry{TurnID: ce.TurnID, At: ce.CreatedAt}
			switch ev.Kind {
			case protocol.EventUserMessage:
				e.Kind, e.Text = snapshot.TranscriptUser, ev.Text
			case protocol.EventMessage:
				e.Kind, e.Text = snapshot.TranscriptAssistant, ev.Text
			case protocol.EventSyreNote:
				e.Kind, e.Text = snapshot.TranscriptNote, ev.Text
			case protocol.EventToolCall:
				if ev.ToolCall == nil || seenTool[ev.ToolCall.ID] {
					continue
				}
				seenTool[ev.ToolCall.ID] = true
				e.Kind, e.Text = snapshot.TranscriptTool, strings.TrimSpace(ev.ToolCall.Title+" "+strings.Join(ev.ToolCall.Paths, " "))
			case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventThoughtDelta, protocol.EventPlan,
				protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
				protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
				protocol.EventMachineSwitched, protocol.EventContinued:
				continue
			}
			out = append(out, e)
		}
		if len(page) < 1000 {
			return out, nil
		}
	}
}

// Create makes a fork's chat: idle, the source's agent, account, model and settings, on
// the machine, in the restored checkout. A native fork forks the source's agent session.
func (c coreSnapshotChats) Create(ctx context.Context, n snapshot.NewChat) (snapshot.ChatInfo, error) {
	src, err := c.chat(ctx, n.From.ID)
	if err != nil {
		return snapshot.ChatInfo{}, err
	}
	now := time.Now().UTC()
	cs := store.ChatSession{
		ID: ids.UUID(), Title: n.Title, TitleSource: store.ChatTitleSourceUser, Provider: src.Provider, Model: src.Model, Backend: store.ChatBackendAgent,
		WorkerID: n.MachineID, Agent: src.Agent, AccountID: src.AccountID, Effort: src.Effort, ApprovalMode: src.ApprovalMode, Cwd: n.Cwd,
		Status: protocol.ChatStatusReady, ProjectID: src.ProjectID, Origin: store.ChatOriginDirect, CreatedAt: now, UpdatedAt: now,
	}
	if n.Native {
		cs.ForkOf = src.ID
	}
	c.h.initNotesCursor(ctx, &cs)
	if err := c.h.store.CreateChatSession(ctx, cs); err != nil {
		return snapshot.ChatInfo{}, err
	}
	created, err := c.h.store.GetChatSession(ctx, cs.ID)
	if err != nil {
		return snapshot.ChatInfo{}, err
	}
	c.h.setActivity(protocol.SessionActivity{ChatID: created.ID, WorkerID: created.WorkerID, State: protocol.ActivityDone,
		Label: protocol.ActivityReadyLabel, Source: protocol.ActivitySourceHub, At: created.CreatedAt})
	c.h.broadcastFleetUpdate(protocol.FleetKindChatSession, created)
	return snapshot.ChatInfo{ID: created.ID, SID: created.SID, Title: created.Title, ProjectID: created.ProjectID, MachineID: created.WorkerID}, nil
}

// coreSnapshotRepos is snapshot.Repos over the hub's repos and fleet.
type coreSnapshotRepos struct{ h *Hub }

// Source is where machine gets repoID's history: its checkout, else the repo's remote
// as that machine reaches it.
func (c coreSnapshotRepos) Source(ctx context.Context, repoID, machine string) (protocol.TaskRepoBinding, error) {
	repo, err := c.h.store.GetRepo(ctx, repoID)
	if err != nil {
		return protocol.TaskRepoBinding{}, snapshotErr(err)
	}
	b := protocol.TaskRepoBinding{RepoID: repo.ID, RepoName: repo.Name, Hosted: repo.Hosted(), RemoteURL: c.h.repoRemote(ctx, repo, machine)}
	b.CheckoutPath, _ = c.h.repoCheckoutPath(ctx, machine, repo)
	return b, nil
}

func (c coreSnapshotRepos) Machine(ctx context.Context, ref string) (string, error) {
	id := c.h.resolveMachine(ctx, strings.TrimSpace(ref))
	if _, err := c.h.store.GetWorker(ctx, id); err != nil {
		return "", domainErr{err: fmt.Errorf("no machine %s", ref), kind: snapshot.ErrNotFound}
	}
	return id, nil
}

func (c coreSnapshotRepos) RepoID(ctx context.Context, ref string) (string, error) {
	id := resolveRef(ctx, c.h.store, ids.Repo, ref)
	if _, err := c.h.store.GetRepo(ctx, id); err != nil {
		return "", snapshotErr(fmt.Errorf("repo %s: %w", ref, err))
	}
	return id, nil
}

// uploadScopes admits a machine's blob upload when any domain does: a pipeline run's
// artifact, a turn snapshot's bundle.
type uploadScopes []interface {
	AcceptsUpload(ctx context.Context, machine, scope string) bool
}

func (u uploadScopes) AcceptsUpload(ctx context.Context, machine, scope string) bool {
	for _, s := range u {
		if s.AcceptsUpload(ctx, machine, scope) {
			return true
		}
	}
	return false
}

// snapshotTargetMsg is the error of inspect kind=snapshot without a target.
const snapshotTargetMsg = "inspect kind=snapshot needs a target: a chat"

// inspectSnapshot answers inspect kind=snapshot: a chat's turns (target its id or sid),
// one line per turn and repo: its state, files changed, lines added and removed, and the
// files it skipped. Read from the hub, whatever the machine is doing.
func (s *FleetService) inspectSnapshot(ctx context.Context, req InspectRequest) (InspectResult, error) {
	snaps := s.hub.mods.snapshots
	if snaps == nil {
		return InspectResult{}, &inspectFailure{Status: http.StatusServiceUnavailable, Msg: "this hub keeps no snapshots"}
	}
	if req.Target == "" {
		return InspectResult{}, &inspectFailure{Status: http.StatusBadRequest, Msg: snapshotTargetMsg}
	}
	v, err := snaps.List(ctx, req.Target)
	if err != nil {
		if errors.Is(err, snapshot.ErrNotFound) {
			return InspectResult{}, &inspectFailure{Status: http.StatusNotFound, Msg: "no chat " + req.Target}
		}
		return InspectResult{}, err
	}
	res := InspectResult{Target: req.Target, Kind: req.Kind, Repo: req.Repo}
	var lines []string
	if v.Fork != nil {
		lines = append(lines, fmt.Sprintf("forked from turn %d of %s", v.Fork.FromSeq, v.Fork.FromChatID))
	}
	for _, t := range v.Turns {
		for _, r := range t.Repos {
			if req.Repo != "" && r.Repo != req.Repo {
				continue
			}
			line := fmt.Sprintf("#%d %s %s", t.Seq, r.Repo, r.State)
			if r.State == snapshot.StateStored {
				line += fmt.Sprintf(" %d files +%d -%d", r.Stats.FilesChanged, r.Stats.Insertions, r.Stats.Deletions)
			}
			if r.Error != "" {
				line += ": " + r.Error
			}
			for i, sk := range r.Skipped {
				if i == 3 {
					line += fmt.Sprintf(" (+%d more skipped)", len(r.Skipped)-3)
					break
				}
				line += fmt.Sprintf("; skipped %s (%s)", sk.Path, sk.Reason)
			}
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		res.MaxLines, res.Offset, res.Note = protocol.ClampInspectMaxLines(req.MaxLines), req.Offset, "no turn snapshots"
		return res, nil
	}
	applyPage(&res, protocol.PageText(strings.Join(lines, "\n"), req.MaxLines, req.Offset))
	return res, nil
}
