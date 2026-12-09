package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/shellquote"
	"github.com/BryanSant/syre/internal/store"
)

// observedPart is the Hub state of observed sessions: transcripts being viewed (memory
// only), pending adoptions and the machines' listening ports.
type observedPart struct {
	transcripts   transcriptCache
	pendingAdopts pendingAdoptState
	ports         portsCache
}

// init registers the observed part's machine messages and its disconnect hook: a
// machine's pending adoptions end with its link.
func (*observedPart) init(h *Hub) {
	h.dispatch.Handle(protocol.MsgWorkerPorts, h.onConn(func(_ context.Context, wc *workerConn, env protocol.Envelope) {
		h.onWorkerPorts(wc, env)
	}))
	h.dispatch.Handle(protocol.MsgObservedEvents, h.onConn(func(_ context.Context, wc *workerConn, env protocol.Envelope) {
		h.onObservedEvents(wc, env)
	}))
	h.dispatch.watchAs(partObserved, "", fleet.Watcher{
		Disconnected: func(_ context.Context, machine string) { h.cancelWorkerPendingAdopts(machine, "Machine disconnected") },
	})
}

// Observed session Adopt & Chat Release (SYR-JN03G, SYR-HY0DX).
//
// Adopt transfers exclusive ownership of an observed CLI session into a managed Syre
// Agent Chat by resuming its AgentSessionID. Release cleanly closes Syre's headless
// engine, releases session locks, unmarks the session from observed ManagedSet, and
// returns generic + optional CLI resume hints so another client (CLI, IDE, desktop app)
// can resume it.

const (
	AuditChatAdopt   = "chat.adopt"
	AuditChatRelease = "chat.release"

	adoptRPCTimeout    = 45 * time.Second
	releaseRPCTimeout  = 60 * time.Second
	defaultAdoptSettle = 1500 * time.Millisecond
)

// adoptSettleDelay is how long an armed "Adopt when idle" session must stay idle with
// no active background jobs before stopping/adopting (overridden in tests).
var adoptSettleDelay = defaultAdoptSettle

// AdoptObservedRequest asks to adopt an observed task.
type AdoptObservedRequest struct {
	// Mode:
	//   "" / "auto": adopt immediately if exited; otherwise return 409 Conflict with live state.
	//   "interrupt": terminate a live standalone CLI PID immediately and adopt.
	//   "when_idle": arm a background watch until idle+settled (or exited), then adopt.
	Mode string `json:"mode,omitempty"`
}

// AdoptObservedResult describes the outcome (or live conflict) of an Adopt call.
type AdoptObservedResult struct {
	OK         bool                `json:"ok"`
	State      string              `json:"state"` // "adopted" | "waiting" | "conflict" | "cannot_stop"
	TaskID     string              `json:"task_id,omitempty"`
	ChatID     string              `json:"chat_id,omitempty"`
	ChatSID    string              `json:"chat_sid,omitempty"`
	Live       bool                `json:"live,omitzero"`
	PID        int                 `json:"pid,omitzero"`
	Status     protocol.ChatStatus `json:"status,omitempty"`
	ActiveJobs int                 `json:"active_jobs,omitzero"`
	LockHeld   bool                `json:"lock_held,omitzero"`
	CanStop    bool                `json:"can_stop,omitzero"`
	StoppedPID int                 `json:"stopped_pid,omitzero"`
	Reason     string              `json:"reason,omitempty"`
}

// ObservedAdoptUpdate is broadcast over fleet.update (kind: "observed_adopt") when an
// armed "Adopt when idle" changes state.
type ObservedAdoptUpdate struct {
	TaskID  string `json:"task_id"`
	State   string `json:"state"` // "waiting" | "adopted" | "canceled" | "failed"
	ChatID  string `json:"chat_id,omitempty"`
	ChatSID string `json:"chat_sid,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// ReleaseChatRequest asks to release a managed Agent Chat.
type ReleaseChatRequest struct {
	// Force stops an in-flight turn before releasing. When false, releasing a busy chat
	// returns 409 Conflict so the UI can ask for inline confirmation.
	Force bool `json:"force,omitzero"`
}

// ReleaseChatResult reports the released session's details and optional CLI hint.
type ReleaseChatResult struct {
	OK         bool                `json:"ok"`
	ChatID     string              `json:"chat_id"`
	ChatSID    string              `json:"chat_sid,omitempty"`
	Status     protocol.ChatStatus `json:"status,omitempty"`
	SessionID  string              `json:"session_id,omitempty"`
	Cwd        string              `json:"cwd,omitempty"`
	Agent      string              `json:"agent,omitempty"`
	CLICommand string              `json:"cli_command,omitempty"`
	Env        map[string]string   `json:"env,omitempty"`
	Conflict   bool                `json:"conflict,omitzero"`
	Reason     string              `json:"reason,omitempty"`
}

// pendingAdoptState holds hub-side in-memory "Adopt when idle" watches.
type pendingAdoptState struct {
	mu    sync.Mutex
	items map[string]*pendingAdopt // by taskID
}

type pendingAdopt struct {
	taskID     string
	externalID string
	workerID   string
	cause      store.Cause
	cancel     context.CancelFunc
	idleSince  time.Time
	running    bool // adoption RPC in flight
}

// --- Adopt (observed session -> managed Agent Chat) ------------------------------------

// AdoptObservedTask adopts an observed external task into a managed Syre Agent Chat.
// Returns (result, statusCode, err). When statusCode is 409, result carries the live
// conflict or cannot_stop details for the inline confirmation popover.
func (h *Hub) AdoptObservedTask(ctx context.Context, taskID, mode string) (AdoptObservedResult, int, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "interrupt", "when_idle":
	default:
		return AdoptObservedResult{}, http.StatusBadRequest, fmt.Errorf("unknown adopt mode %q (want auto, interrupt, or when_idle)", mode)
	}

	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return AdoptObservedResult{}, http.StatusNotFound, err
		}
		return AdoptObservedResult{}, http.StatusInternalServerError, err
	}
	if t.Origin != protocol.TaskOriginExternal || t.ExternalID == "" {
		return AdoptObservedResult{}, http.StatusBadRequest, fmt.Errorf("task %s is not an observed external session", t.SID)
	}
	if ok, why := protocol.AdoptEligibleAgent(t.Agent); !ok {
		return AdoptObservedResult{TaskID: t.ID, State: "cannot_stop", Reason: why}, http.StatusBadRequest, errors.New(why)
	}
	if !h.IsWorkerConnected(t.WorkerID) {
		return AdoptObservedResult{}, http.StatusConflict, fmt.Errorf("%s is not connected", h.workerLabel(ctx, t.WorkerID))
	}

	// Cancel any prior pending adopt if caller switches to interrupt.
	if mode == "interrupt" {
		h.clearPendingAdopt(t.ID, false, "")
	}

	switch mode {
	case "auto":
		res, err := h.requestObservedAdopt(ctx, t, false)
		if err != nil {
			return AdoptObservedResult{}, http.StatusBadGateway, err
		}
		if !res.OK {
			return adoptConflictResult(t.ID, res), http.StatusConflict, nil
		}
		cs, err := h.finishAdopt(ctx, t, res)
		if err != nil {
			return AdoptObservedResult{}, http.StatusInternalServerError, err
		}
		h.clearPendingAdopt(t.ID, false, "")
		return AdoptObservedResult{
			OK: true, State: "adopted", TaskID: t.ID, ChatID: cs.ID, ChatSID: cs.SID, StoppedPID: res.StoppedPID,
		}, http.StatusOK, nil

	case "interrupt":
		res, err := h.requestObservedAdopt(ctx, t, true)
		if err != nil {
			return AdoptObservedResult{}, http.StatusBadGateway, err
		}
		if !res.OK {
			code := http.StatusConflict
			if !res.Live && !res.LockHeld {
				code = http.StatusBadRequest
			}
			return adoptConflictResult(t.ID, res), code, nil
		}
		cs, err := h.finishAdopt(ctx, t, res)
		if err != nil {
			return AdoptObservedResult{}, http.StatusInternalServerError, err
		}
		return AdoptObservedResult{
			OK: true, State: "adopted", TaskID: t.ID, ChatID: cs.ID, ChatSID: cs.SID, StoppedPID: res.StoppedPID,
		}, http.StatusOK, nil

	case "when_idle":
		res, err := h.requestObservedAdopt(ctx, t, false)
		if err != nil {
			return AdoptObservedResult{}, http.StatusBadGateway, err
		}
		if res.OK {
			// Already exited: adopt right away.
			cs, err := h.finishAdopt(ctx, t, res)
			if err != nil {
				return AdoptObservedResult{}, http.StatusInternalServerError, err
			}
			return AdoptObservedResult{
				OK: true, State: "adopted", TaskID: t.ID, ChatID: cs.ID, ChatSID: cs.SID,
			}, http.StatusOK, nil
		}
		if !res.CanStop {
			return adoptConflictResult(t.ID, res), http.StatusConflict, nil
		}
		if isAdoptIdle(res) {
			// Already idle with no active background jobs: stop idle CLI & adopt now.
			stopRes, err := h.requestObservedAdopt(ctx, t, true)
			if err != nil {
				return AdoptObservedResult{}, http.StatusBadGateway, err
			}
			if !stopRes.OK {
				return adoptConflictResult(t.ID, stopRes), http.StatusConflict, nil
			}
			cs, err := h.finishAdopt(ctx, t, stopRes)
			if err != nil {
				return AdoptObservedResult{}, http.StatusInternalServerError, err
			}
			return AdoptObservedResult{
				OK: true, State: "adopted", TaskID: t.ID, ChatID: cs.ID, ChatSID: cs.SID, StoppedPID: stopRes.StoppedPID,
			}, http.StatusOK, nil
		}
		h.armPendingAdopt(t, cause.From(ctx))
		return AdoptObservedResult{
			OK: true, State: "waiting", TaskID: t.ID, Live: res.Live, PID: res.PID, Status: res.Status, ActiveJobs: res.ActiveJobs, CanStop: res.CanStop,
		}, http.StatusAccepted, nil
	}
	return AdoptObservedResult{}, http.StatusBadRequest, errors.New("invalid adopt mode")
}

func adoptConflictResult(taskID string, res protocol.ObservedAdoptResult) AdoptObservedResult {
	state := "conflict"
	if (res.Live || res.LockHeld) && !res.CanStop {
		state = "cannot_stop"
	}
	return AdoptObservedResult{
		OK:         false,
		State:      state,
		TaskID:     taskID,
		Live:       res.Live,
		PID:        res.PID,
		Status:     res.Status,
		ActiveJobs: res.ActiveJobs,
		LockHeld:   res.LockHeld,
		CanStop:    res.CanStop,
		Reason:     res.Reason,
	}
}

func isAdoptIdle(res protocol.ObservedAdoptResult) bool {
	if res.ActiveJobs > 0 {
		return false
	}
	return res.Status == protocol.ChatStatusIdle || res.Status == protocol.ChatStatusDone || res.Status == ""
}

func (h *Hub) requestObservedAdopt(ctx context.Context, t store.Task, forceStop bool) (protocol.ObservedAdoptResult, error) {
	rctx, cancel := context.WithTimeout(ctx, adoptRPCTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, t.WorkerID, protocol.MsgObservedAdopt, protocol.ObservedAdoptRequest{
		ExternalID: t.ExternalID,
		Agent:      t.Agent,
		ForceStop:  forceStop,
	})
	if err != nil {
		return protocol.ObservedAdoptResult{}, err
	}
	return protocol.DecodePayload[protocol.ObservedAdoptResult](env)
}

// finishAdopt creates the managed Agent Chat, seeds its prior observed transcript (if
// available), sends agent.chat.open to resume AgentSessionID, and retires the observed task.
func (h *Hub) finishAdopt(ctx context.Context, t store.Task, res protocol.ObservedAdoptResult) (store.ChatSession, error) {
	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)
	now := time.Now().UTC()

	// Snapshot any prior observed transcript before retiring the external task so the
	// adopted chat opens with full conversation context instead of a blank screen.
	var priorEvents []protocol.AgentChatEvent
	if tr, err := h.ObservedTranscript(ctx, t.ID); err == nil && tr.Available {
		priorEvents = tr.Events
	}

	sid, err := h.store.NewSID(ctx, ids.Chat)
	if err != nil {
		return store.ChatSession{}, err
	}
	agent := cmp.Or(res.Agent, t.Agent)
	cwd := cmp.Or(res.Cwd, t.Workdir, "~")
	title := cmp.Or(strings.TrimSpace(t.Title), "Adopted "+agent+" session")
	acctID := strings.TrimSpace(res.Account)
	if acctID != "" {
		if a, ok := h.lookupAccount(ctx, t.WorkerID, agent, acctID); ok {
			acctID = a.ID
		}
	}
	cs := store.ChatSession{
		ID:             ids.UUID(),
		SID:            sid,
		Title:          title,
		Backend:        store.ChatBackendAgent,
		WorkerID:       t.WorkerID,
		Agent:          agent,
		AccountID:      acctID,
		Model:          cmp.Or(res.Model, t.Model),
		Cwd:            cwd,
		AgentSessionID: res.SessionID,
		Status:         protocol.ChatStatusIdle,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	h.resolveChatTarget(ctx, &cs)
	// Preserve observed Cwd/Model/AgentSessionID if resolveChatTarget didn't override them.
	if cwd != "" && cwd != "~" {
		cs.Cwd = cwd
	}
	if m := cmp.Or(res.Model, t.Model); m != "" {
		cs.Model = m
	}
	cs.AgentSessionID = res.SessionID
	if projID, err := h.resolveChatProjectID(ctx, "", t.IssueID, t.ID, "", t.RepoID, cs.WorkerID, cs.Cwd); err == nil {
		cs.ProjectID = projID
	} else {
		cs.ProjectID = store.DefaultProjectID
	}
	h.initNotesCursor(ctx, &cs)
	if err := h.store.CreateChatSession(ctx, cs); err != nil {
		return store.ChatSession{}, err
	}

	// Copy observed transcript events into the adopted chat's history.
	for _, ev := range priorEvents {
		switch ev.Kind {
		case protocol.EventUserMessage, protocol.EventMessage, protocol.EventThoughtDelta,
			protocol.EventToolCall, protocol.EventPlan, protocol.EventTurnEnd, protocol.EventError:
			ev.ChatID = cs.ID
			ev.Seq = 0
			h.emitChatEvent(ctx, cs.ID, ev, hubchat.EmitOpts{})
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
			protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
			protocol.EventSubagent, protocol.EventJob, protocol.EventTitle, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	notice := "Adopted into Syre."
	if res.StoppedPID > 0 {
		notice = fmt.Sprintf("Adopted into Syre (stopped CLI PID %d).", res.StoppedPID)
	}
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: notice}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(s *store.ChatSession) {
			s.Status = protocol.ChatStatusIdle
			s.AgentSessionID = res.SessionID
		},
	})

	if fresh, err := h.store.GetChatSession(ctx, cs.ID); err == nil {
		cs = fresh
	}
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)

	// Open the resumed engine on the worker immediately so it connects in the background.
	if wc := h.workerConnFor(cs.WorkerID); wc != nil {
		if open, err := h.buildChatOpen(ctx, cs); err == nil {
			h.sendWorkerJSON(wc, protocol.MsgAgentChatOpen, open)
		}
	}

	// Retire the observed external task so there is no duplicate in Command/Work/Fleet.
	_, _ = h.setTaskStatus(ctx, t.ID, protocol.TaskStatusCompleted, "adopted into chat "+cs.SID, "", nil, causedBy)
	h.transcripts.mu.Lock()
	delete(h.transcripts.byTask, t.ID)
	h.transcripts.mu.Unlock()

	h.recordAudit(ctx, store.AuditEvent{
		Action:   AuditChatAdopt,
		WorkerID: cs.WorkerID,
		TaskID:   t.ID,
		Message:  fmt.Sprintf("Adopted observed session %s into chat %s (%s)", t.SID, cs.SID, cs.Agent),
		MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID, "external_id": t.ExternalID, "stopped_pid": res.StoppedPID}),
	})
	return cs, nil
}

// --- Pending "Adopt when idle" watches -------------------------------------------------

func (h *Hub) armPendingAdopt(t store.Task, causedBy store.Cause) {
	h.pendingAdopts.mu.Lock()
	if h.pendingAdopts.items == nil {
		h.pendingAdopts.items = map[string]*pendingAdopt{}
	}
	if prev := h.pendingAdopts.items[t.ID]; prev != nil {
		prev.cancel()
	}
	wctx, cancel := context.WithCancel(h.ctx)
	pa := &pendingAdopt{
		taskID:     t.ID,
		externalID: t.ExternalID,
		workerID:   t.WorkerID,
		cause:      causedBy,
		cancel:     cancel,
	}
	h.pendingAdopts.items[t.ID] = pa
	h.pendingAdopts.mu.Unlock()

	h.broadcastFleetUpdate(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{TaskID: t.ID, State: "waiting"})
	h.goBackground(func(context.Context) { h.runPendingAdoptLoop(wctx, pa) })
}

func (h *Hub) clearPendingAdopt(taskID string, broadcastCancel bool, reason string) bool {
	h.pendingAdopts.mu.Lock()
	pa := h.pendingAdopts.items[taskID]
	if pa != nil {
		delete(h.pendingAdopts.items, taskID)
		pa.cancel()
	}
	h.pendingAdopts.mu.Unlock()
	if pa != nil && broadcastCancel {
		h.broadcastFleetUpdate(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
			TaskID: taskID, State: "canceled", Reason: reason,
		})
	}
	return pa != nil
}

// CancelPendingAdopt cancels an armed "Adopt when idle" for taskID.
func (h *Hub) CancelPendingAdopt(taskID string) bool {
	return h.clearPendingAdopt(taskID, true, "Canceled by user")
}

// ListPendingAdopts returns task IDs currently armed with "Adopt when idle".
func (h *Hub) ListPendingAdopts() []string {
	h.pendingAdopts.mu.Lock()
	defer h.pendingAdopts.mu.Unlock()
	out := make([]string, 0, len(h.pendingAdopts.items))
	for id := range h.pendingAdopts.items {
		out = append(out, id)
	}
	return out
}

// cancelWorkerPendingAdopts cancels all armed adopts for a worker that disconnected so
// they never fire unexpectedly hours later on reconnect.
func (h *Hub) cancelWorkerPendingAdopts(workerID, reason string) {
	h.pendingAdopts.mu.Lock()
	var ids []string
	for id, pa := range h.pendingAdopts.items {
		if pa.workerID == workerID {
			ids = append(ids, id)
			delete(h.pendingAdopts.items, id)
			pa.cancel()
		}
	}
	h.pendingAdopts.mu.Unlock()
	for _, id := range ids {
		h.broadcastFleetUpdate(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
			TaskID: id, State: "canceled", Reason: reason,
		})
	}
}

// onExternalSessionAdoptCheck is called whenever an observed task updates status: if an
// armed "Adopt when idle" sees the session exit (completed), it triggers immediately.
func (h *Hub) onExternalSessionAdoptCheck(taskID, status string) {
	h.pendingAdopts.mu.Lock()
	pa := h.pendingAdopts.items[taskID]
	if pa == nil {
		h.pendingAdopts.mu.Unlock()
		return
	}
	if status == protocol.TaskStatusRunning || status == protocol.TaskStatusWaitingInput {
		pa.idleSince = time.Time{}
		h.pendingAdopts.mu.Unlock()
		return
	}
	if status == protocol.TaskStatusCompleted && !pa.running {
		pa.running = true
		h.pendingAdopts.mu.Unlock()
		h.goBackground(func(ctx context.Context) { h.tryCompletePendingAdopt(ctx, pa, false) })
		return
	}
	h.pendingAdopts.mu.Unlock()
}

// runPendingAdoptLoop polls the daemon while an "Adopt when idle" is armed, enforcing a
// brief settle window (~1.5s) once idle with 0 active jobs before stopping/adopting.
func (h *Hub) runPendingAdoptLoop(ctx context.Context, pa *pendingAdopt) {
	poll := max(adoptSettleDelay/2, 50*time.Millisecond)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.pendingAdopts.mu.Lock()
			cur := h.pendingAdopts.items[pa.taskID]
			busy := cur != pa || pa.running
			h.pendingAdopts.mu.Unlock()
			if busy {
				if cur != pa {
					return
				}
				continue
			}
			t, err := h.store.GetTask(ctx, pa.taskID)
			if err != nil {
				h.clearPendingAdopt(pa.taskID, true, "Session no longer exists")
				return
			}
			res, err := h.requestObservedAdopt(ctx, t, false)
			if err != nil {
				continue // transient; disconnect handler cancels if worker drops
			}
			if res.OK {
				// External process already exited: adopt right away (no settle wait).
				h.pendingAdopts.mu.Lock()
				if h.pendingAdopts.items[pa.taskID] != pa || pa.running {
					h.pendingAdopts.mu.Unlock()
					return
				}
				pa.running = true
				h.pendingAdopts.mu.Unlock()
				h.completePendingAdoptWithResult(ctx, pa, t, res)
				return
			}
			if !res.CanStop {
				h.clearPendingAdopt(pa.taskID, true, cmp.Or(res.Reason, "Close the session in its app first"))
				return
			}
			if !isAdoptIdle(res) {
				h.pendingAdopts.mu.Lock()
				pa.idleSince = time.Time{}
				h.pendingAdopts.mu.Unlock()
				continue
			}
			now := time.Now()
			h.pendingAdopts.mu.Lock()
			if h.pendingAdopts.items[pa.taskID] != pa {
				h.pendingAdopts.mu.Unlock()
				return
			}
			if pa.idleSince.IsZero() {
				pa.idleSince = now
				h.pendingAdopts.mu.Unlock()
				continue
			}
			settled := now.Sub(pa.idleSince) >= adoptSettleDelay
			if !settled || pa.running {
				h.pendingAdopts.mu.Unlock()
				continue
			}
			pa.running = true
			h.pendingAdopts.mu.Unlock()
			h.tryCompletePendingAdopt(ctx, pa, true)
		}
	}
}

func (h *Hub) tryCompletePendingAdopt(ctx context.Context, pa *pendingAdopt, stopIfLive bool) {
	t, err := h.store.GetTask(ctx, pa.taskID)
	if err != nil {
		h.clearPendingAdopt(pa.taskID, true, "Session no longer exists")
		return
	}
	res, err := h.requestObservedAdopt(ctx, t, stopIfLive)
	if err != nil {
		h.pendingAdopts.mu.Lock()
		pa.running = false
		pa.idleSince = time.Time{}
		h.pendingAdopts.mu.Unlock()
		return
	}
	if !res.OK {
		// If it became busy again or failed to stop, keep waiting only if still stoppable.
		if !res.CanStop && (res.Live || res.LockHeld) {
			h.clearPendingAdopt(pa.taskID, true, res.Reason)
			return
		}
		h.pendingAdopts.mu.Lock()
		pa.running = false
		pa.idleSince = time.Time{}
		h.pendingAdopts.mu.Unlock()
		return
	}
	h.completePendingAdoptWithResult(ctx, pa, t, res)
}

func (h *Hub) completePendingAdoptWithResult(ctx context.Context, pa *pendingAdopt, t store.Task, res protocol.ObservedAdoptResult) {
	cs, err := h.finishAdopt(cause.With(ctx, pa.cause), t, res)
	h.clearPendingAdopt(pa.taskID, false, "")
	if err != nil {
		h.broadcastFleetUpdate(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
			TaskID: pa.taskID, State: "failed", Reason: err.Error(),
		})
		return
	}
	h.broadcastFleetUpdate(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
		TaskID: pa.taskID, State: "adopted", ChatID: cs.ID, ChatSID: cs.SID,
	})
}

// --- Release & Re-adopt (managed Agent Chat) -------------------------------------------

// ReleaseChat closes a managed Agent Chat's engine, unmarks its AgentSessionID from the
// worker's observed ManagedSet, marks the chat released, and returns generic + optional
// CLI resume hints.
func (h *Hub) ReleaseChat(ctx context.Context, chatID string, force bool) (ReleaseChatResult, int, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ReleaseChatResult{}, http.StatusNotFound, err
		}
		return ReleaseChatResult{}, http.StatusInternalServerError, err
	}
	if cs.Backend != store.ChatBackendAgent {
		return ReleaseChatResult{}, http.StatusBadRequest, errors.New("only agent chats can be released")
	}
	if cs.AgentSessionID == "" {
		return ReleaseChatResult{}, http.StatusBadRequest, errors.New("this chat has no agent session to release yet")
	}
	if cs.Status == protocol.ChatStatusReleased {
		res, err := h.ChatReleaseHint(ctx, cs.ID)
		if err != nil {
			return ReleaseChatResult{}, http.StatusInternalServerError, err
		}
		return res, http.StatusOK, nil
	}
	busy := cs.Status.Busy() || cs.Status == protocol.ChatStatusSuspended
	if busy && !force {
		return ReleaseChatResult{
			OK:       false,
			ChatID:   cs.ID,
			ChatSID:  cs.SID,
			Status:   cs.Status,
			Conflict: true,
			Reason:   "A turn is still in progress. Stop it and release this session?",
		}, http.StatusConflict, nil
	}

	var workerRes protocol.AgentChatReleaseResult
	if h.IsWorkerConnected(cs.WorkerID) {
		rctx, cancel := context.WithTimeout(ctx, releaseRPCTimeout)
		defer cancel()
		env, err := h.RequestWorker(rctx, cs.WorkerID, protocol.MsgAgentChatRelease, protocol.AgentChatReleaseRequest{
			ChatID:         cs.ID,
			Agent:          cs.Agent,
			AccountID:      cs.AccountID,
			AgentSessionID: cs.AgentSessionID,
			Cwd:            cs.Cwd,
			CancelTurn:     busy,
			GraceS:         protocol.DefaultStopGraceS,
		})
		if err != nil {
			return ReleaseChatResult{}, http.StatusBadGateway, err
		}
		workerRes, err = protocol.DecodePayload[protocol.AgentChatReleaseResult](env)
		if err != nil {
			return ReleaseChatResult{}, http.StatusBadGateway, err
		}
		if !workerRes.OK {
			return ReleaseChatResult{}, http.StatusBadGateway, errors.New(cmp.Or(workerRes.Error, "worker failed to release chat"))
		}
	} else {
		workerRes.CLICommand = fallbackCLIResumeHint(cs.Agent, cs.AgentSessionID, cs.Cwd)
	}

	causedBy := cause.From(ctx)
	h.resolveAsks(cs.ID, "chat released", true)
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{
		Kind: protocol.EventNotice,
		Text: "Released from Syre — another client can now resume this session.",
	}, hubchat.EmitOpts{Cause: &causedBy})
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventStatus,
		Status: protocol.ChatStatusReleased,
		Text:   "Released by " + cause.DescribeActor(causedBy),
	}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(s *store.ChatSession) {
			s.Status = protocol.ChatStatusReleased
			s.SuspendedBy, s.SuspendedPrev = "", ""
		},
	})

	h.recordAudit(ctx, store.AuditEvent{
		Action:   AuditChatRelease,
		WorkerID: cs.WorkerID,
		Message:  fmt.Sprintf("Released chat %s (%s) from Syre", cs.SID, cs.Agent),
		MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID, "agent_session_id": cs.AgentSessionID}),
	})

	return ReleaseChatResult{
		OK:         true,
		ChatID:     cs.ID,
		ChatSID:    cs.SID,
		Status:     protocol.ChatStatusReleased,
		SessionID:  cs.AgentSessionID,
		Cwd:        cs.Cwd,
		Agent:      cs.Agent,
		CLICommand: cmp.Or(workerRes.CLICommand, fallbackCLIResumeHint(cs.Agent, cs.AgentSessionID, cs.Cwd)),
		Env:        workerRes.Env,
	}, http.StatusOK, nil
}

// ChatReleaseHint returns the generic session metadata and optional CLI resume hint for
// a released (or releasable) chat without closing any running engine.
func (h *Hub) ChatReleaseHint(ctx context.Context, chatID string) (ReleaseChatResult, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return ReleaseChatResult{}, err
	}
	res := ReleaseChatResult{
		OK:        true,
		ChatID:    cs.ID,
		ChatSID:   cs.SID,
		Status:    cs.Status,
		SessionID: cs.AgentSessionID,
		Cwd:       cs.Cwd,
		Agent:     cs.Agent,
	}
	if cs.AgentSessionID == "" {
		return res, nil
	}
	if h.IsWorkerConnected(cs.WorkerID) {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if env, err := h.RequestWorker(rctx, cs.WorkerID, protocol.MsgAgentChatRelease, protocol.AgentChatReleaseRequest{
			ChatID:         cs.ID,
			Agent:          cs.Agent,
			AccountID:      cs.AccountID,
			AgentSessionID: cs.AgentSessionID,
			Cwd:            cs.Cwd,
			HintOnly:       true,
		}); err == nil {
			if wr, derr := protocol.DecodePayload[protocol.AgentChatReleaseResult](env); derr == nil && wr.OK {
				res.CLICommand = wr.CLICommand
				res.Env = wr.Env
				return res, nil
			}
		}
	}
	res.CLICommand = fallbackCLIResumeHint(cs.Agent, cs.AgentSessionID, cs.Cwd)
	return res, nil
}

// ReadoptChat brings a previously released Syre Agent Chat back under Syre's management.
// If another client opened the underlying session meanwhile, it follows the same live-PID
// conflict / interrupt rules as AdoptObservedTask.
func (h *Hub) ReadoptChat(ctx context.Context, chatID, mode string) (AdoptObservedResult, int, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "interrupt" {
		return AdoptObservedResult{}, http.StatusBadRequest, fmt.Errorf("unknown readopt mode %q (want auto or interrupt)", mode)
	}
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return AdoptObservedResult{}, http.StatusNotFound, err
		}
		return AdoptObservedResult{}, http.StatusInternalServerError, err
	}
	if cs.Backend != store.ChatBackendAgent || cs.AgentSessionID == "" {
		return AdoptObservedResult{}, http.StatusBadRequest, errors.New("chat has no agent session to re-adopt")
	}
	if cs.Status != protocol.ChatStatusReleased {
		return AdoptObservedResult{OK: true, State: "adopted", ChatID: cs.ID, ChatSID: cs.SID}, http.StatusOK, nil
	}
	if !h.IsWorkerConnected(cs.WorkerID) {
		return AdoptObservedResult{}, http.StatusConflict, fmt.Errorf("%s is not connected", h.workerLabel(ctx, cs.WorkerID))
	}
	rctx, cancel := context.WithTimeout(ctx, adoptRPCTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, cs.WorkerID, protocol.MsgObservedAdopt, protocol.ObservedAdoptRequest{
		ExternalID: cs.AgentSessionID,
		Agent:      cs.Agent,
		ForceStop:  mode == "interrupt",
	})
	if err != nil {
		return AdoptObservedResult{}, http.StatusBadGateway, err
	}
	res, err := protocol.DecodePayload[protocol.ObservedAdoptResult](env)
	if err != nil {
		return AdoptObservedResult{}, http.StatusBadGateway, err
	}
	if !res.OK {
		out := adoptConflictResult("", res)
		out.ChatID, out.ChatSID = cs.ID, cs.SID
		return out, http.StatusConflict, nil
	}

	causedBy := cause.From(ctx)
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{
		Kind: protocol.EventNotice,
		Text: "Re-adopted into Syre.",
	}, hubchat.EmitOpts{Cause: &causedBy})
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventStatus,
		Status: protocol.ChatStatusIdle,
		Text:   "Re-adopted by " + cause.DescribeActor(causedBy),
	}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(s *store.ChatSession) {
			s.Status = protocol.ChatStatusIdle
		},
	})
	if wc := h.workerConnFor(cs.WorkerID); wc != nil {
		if open, err := h.buildChatOpen(ctx, cs); err == nil {
			h.sendWorkerJSON(wc, protocol.MsgAgentChatOpen, open)
		}
	}
	// If observe had picked it back up as an external task while released, retire it.
	if ext, err := h.store.GetExternalTask(ctx, cs.WorkerID, cs.AgentSessionID); err == nil && !protocol.IsTerminalTaskStatus(ext.Status) {
		_, _ = h.setTaskStatus(ctx, ext.ID, protocol.TaskStatusCompleted, "re-adopted into chat "+cs.SID, "", nil, causedBy)
	}
	return AdoptObservedResult{OK: true, State: "adopted", ChatID: cs.ID, ChatSID: cs.SID, StoppedPID: res.StoppedPID}, http.StatusOK, nil
}

func fallbackCLIResumeHint(agent, sessionID, cwd string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	var cmd string
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "claude":
		cmd = "claude --resume " + shellquote.POSIXWord(sessionID)
	case "codex":
		cmd = "codex resume " + shellquote.POSIXWord(sessionID)
	case "grok":
		cmd = "grok -r " + shellquote.POSIXWord(sessionID)
	case "agy":
		cmd = "agy -c " + shellquote.POSIXWord(sessionID)
	case "copilot":
		cmd = "copilot --resume " + shellquote.POSIXWord(sessionID)
	default:
		return ""
	}
	if dir := strings.TrimSpace(cwd); dir != "" {
		return "cd " + shellquote.POSIXWord(dir) + " && " + cmd
	}
	return cmd
}

// --- HTTP handlers ---------------------------------------------------------------------

func (s *Server) handleAdoptObservedTask(w http.ResponseWriter, r *http.Request) {
	var body AdoptObservedRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, code, err := s.hub.AdoptObservedTask(r.Context(), r.PathValue("id"), body.Mode)
	if err != nil {
		if code == 0 {
			code = http.StatusBadRequest
		}
		hubapi.WriteJSON(w, code, map[string]any{"error": err.Error(), "state": res.State})
		return
	}
	hubapi.WriteJSON(w, code, res)
}

func (s *Server) handleCancelPendingAdopt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	canceled := s.hub.CancelPendingAdopt(id)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "task_id": id, "canceled": canceled})
}

func (s *Server) handleListPendingAdopts(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"task_ids": s.hub.ListPendingAdopts()})
}

func (s *Server) handleReleaseChat(w http.ResponseWriter, r *http.Request) {
	var body ReleaseChatRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, code, err := s.hub.ReleaseChat(r.Context(), r.PathValue("id"), body.Force)
	if err != nil {
		if code == 0 {
			code = http.StatusBadRequest
		}
		hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, code, res)
}

func (s *Server) handleChatReleaseHint(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.ChatReleaseHint(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "chat not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleReadoptChat(w http.ResponseWriter, r *http.Request) {
	var body AdoptObservedRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, code, err := s.hub.ReadoptChat(r.Context(), r.PathValue("id"), body.Mode)
	if err != nil {
		if code == 0 {
			code = http.StatusBadRequest
		}
		hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, code, res)
}

// registerObservedRoutes registers the observed session routes: adopt, release, readopt, transcripts and ports.
func (s *Server) registerObservedRoutes() {
	s.mux.Handle("GET /api/workers/{id}/ports", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetWorkerPorts)))
	s.mux.Handle("GET /api/tasks/{id}/transcript", s.requireBrowserAuth(s.byRef(ids.Task, s.handleObservedTranscript)))
	s.mux.Handle("POST /api/tasks/{id}/adopt", s.requireBrowserAuth(s.byRef(ids.Task, s.handleAdoptObservedTask)))
	s.mux.Handle("DELETE /api/tasks/{id}/adopt", s.requireBrowserAuth(s.byRef(ids.Task, s.handleCancelPendingAdopt)))
	s.mux.Handle("GET /api/observed/adopts", s.requireBrowserAuth(s.handleListPendingAdopts))
	s.mux.Handle("POST /api/chats/{id}/release", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleReleaseChat)))
	s.mux.Handle("GET /api/chats/{id}/release-hint", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatReleaseHint)))
	s.mux.Handle("POST /api/chats/{id}/readopt", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleReadoptChat)))
}
