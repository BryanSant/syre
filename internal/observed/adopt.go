package observed

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Observed session Adopt & Chat Release (SYR-JN03G, SYR-HY0DX).
//
// Adopt transfers exclusive ownership of an observed CLI session into a managed Syre
// Agent Chat by resuming its AgentSessionID. Release cleanly closes Syre's headless
// engine, releases session locks, unmarks the session from observed ManagedSet, and
// returns generic + optional CLI resume hints so another client (CLI, IDE, desktop app)
// can resume it.

const (
	// AuditChatAdopt is the audit action of an adoption.
	AuditChatAdopt = "chat.adopt"
	// AuditChatRelease is the audit action of a release.
	AuditChatRelease = "chat.release"

	adoptRPCTimeout = 45 * time.Second
	// DefaultAdoptSettle is the default settle window of an armed "Adopt when idle"
	// (Deps.AdoptSettle).
	DefaultAdoptSettle = 1500 * time.Millisecond
)

// AdoptMode is how Adopt (and Readopt) take a session that may still be live. The zero
// value means AdoptAuto.
type AdoptMode string

const (
	// AdoptAuto adopts the session if it has exited, else answers 409 with its live state.
	AdoptAuto AdoptMode = "auto"
	// AdoptInterrupt stops a live standalone CLI and adopts.
	AdoptInterrupt AdoptMode = "interrupt"
	// AdoptWhenIdle arms a watch until the session is idle and settled (or exited), then
	// adopts. Readopt refuses it.
	AdoptWhenIdle AdoptMode = "when_idle"
)

// AdoptState is how an adoption stands (AdoptObservedResult.State).
type AdoptState string

const (
	// AdoptStateAdopted: the session is now a managed chat.
	AdoptStateAdopted AdoptState = "adopted"
	// AdoptStateWaiting: an "Adopt when idle" watch is armed.
	AdoptStateWaiting AdoptState = "waiting"
	// AdoptStateConflict: the session is live; stopping its CLI would let it be adopted.
	AdoptStateConflict AdoptState = "conflict"
	// AdoptStateCannotStop: the session is live in a host Syre cannot stop (an IDE, an
	// unknown process), or its agent cannot be adopted.
	AdoptStateCannotStop AdoptState = "cannot_stop"
)

// AdoptObservedResult describes the outcome (or live conflict) of an Adopt call. State
// is "" when the call failed before the session's state was known.
type AdoptObservedResult struct {
	OK         bool                `json:"ok"`
	State      AdoptState          `json:"state"`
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

// --- Adopt (observed session -> managed Agent Chat) ------------------------------------

// Adopt adopts an observed external task into a managed Syre Agent Chat, taking a live
// session as mode says ("" is AdoptAuto). Returns (result, statusCode, err). When
// statusCode is 409, result carries the live conflict or cannot_stop details for the
// inline confirmation popover.
func (s *Service) Adopt(ctx context.Context, taskID string, mode AdoptMode) (AdoptObservedResult, int, error) {
	if mode == "" {
		mode = AdoptAuto
	}
	switch mode {
	case AdoptAuto, AdoptInterrupt, AdoptWhenIdle:
	default:
		return AdoptObservedResult{}, http.StatusBadRequest, fmt.Errorf("unknown adopt mode %q (want auto, interrupt, or when_idle)", mode)
	}
	t, refused, code, err := s.adoptableTask(ctx, taskID)
	if err != nil {
		return refused, code, err
	}

	switch mode {
	case AdoptAuto:
		return s.adoptAuto(ctx, t)
	case AdoptInterrupt:
		// Cancel any prior pending adopt when the caller switches to interrupt.
		s.clearPendingAdopt(t.ID, false, "")
		return s.adoptInterrupt(ctx, t)
	case AdoptWhenIdle:
		return s.adoptWhenIdle(ctx, t)
	}
	return AdoptObservedResult{}, http.StatusBadRequest, errors.New("invalid adopt mode")
}

// AdoptForReply adopts an observed external task so the caller can immediately deliver
// a reply to it (from a Decisions card):
//   - If exited: adopts immediately.
//   - If live and idle with no active background jobs (and stoppable): stops the idle
//     CLI and adopts immediately.
//   - If live and busy/active jobs (and stoppable): returns 409 Conflict unless
//     forceStop is true, in which case it stops the CLI and adopts.
//   - If live and not stoppable (IDE host / unknown PID): returns 409 cannot_stop.
//
// Unlike Adopt, AdoptForReply does not invoke Deps.OnAdopted because the caller binds
// and answers the originating question directly.
func (s *Service) AdoptForReply(ctx context.Context, taskID string, forceStop bool) (AdoptObservedResult, int, error) {
	t, refused, code, err := s.adoptableTask(ctx, taskID)
	if err != nil {
		return refused, code, err
	}
	res, err := s.requestAdopt(ctx, t, false)
	if err != nil {
		return AdoptObservedResult{}, http.StatusBadGateway, err
	}
	if res.OK {
		cs, err := s.finishAdopt(ctx, t, res, false)
		if err != nil {
			return AdoptObservedResult{}, http.StatusInternalServerError, err
		}
		s.clearPendingAdopt(t.ID, false, "")
		return adoptedResult(t.ID, cs, 0), http.StatusOK, nil
	}
	if !res.CanStop {
		return adoptConflictResult(t.ID, res), http.StatusConflict, nil
	}
	if !forceStop && !isAdoptIdle(res) {
		return adoptConflictResult(t.ID, res), http.StatusConflict, nil
	}
	stopRes, err := s.requestAdopt(ctx, t, true)
	if err != nil {
		return AdoptObservedResult{}, http.StatusBadGateway, err
	}
	if !stopRes.OK {
		code := http.StatusConflict
		if !stopRes.Live && !stopRes.LockHeld {
			code = http.StatusBadRequest
		}
		return adoptConflictResult(t.ID, stopRes), code, nil
	}
	cs, err := s.finishAdopt(ctx, t, stopRes, false)
	if err != nil {
		return AdoptObservedResult{}, http.StatusInternalServerError, err
	}
	s.clearPendingAdopt(t.ID, false, "")
	return adoptedResult(t.ID, cs, stopRes.StoppedPID), http.StatusOK, nil
}

// adoptableTask loads taskID and checks it can be adopted: an observed session of an
// adoptable agent on a connected machine. On refusal it returns the result, status and
// error Adopt answers with.
func (s *Service) adoptableTask(ctx context.Context, taskID string) (store.Task, AdoptObservedResult, int, error) {
	t, err := s.d.Store.GetTask(ctx, taskID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return t, AdoptObservedResult{}, http.StatusNotFound, err
		}
		return t, AdoptObservedResult{}, http.StatusInternalServerError, err
	}
	if t.Origin != protocol.TaskOriginExternal || t.ExternalID == "" {
		return t, AdoptObservedResult{}, http.StatusBadRequest, fmt.Errorf("task %s is not an observed external session", t.SID)
	}
	if ok, why := protocol.AdoptEligibleAgent(t.Agent); !ok {
		return t, AdoptObservedResult{TaskID: t.ID, State: AdoptStateCannotStop, Reason: why}, http.StatusBadRequest, errors.New(why)
	}
	if !s.d.Links.Linked(t.WorkerID) {
		return t, AdoptObservedResult{}, http.StatusConflict, fmt.Errorf("%s is not connected", s.d.Links.Label(ctx, t.WorkerID))
	}
	return t, AdoptObservedResult{}, 0, nil
}

// adoptAuto adopts t if its session has exited, and reports the live conflict if not.
func (s *Service) adoptAuto(ctx context.Context, t store.Task) (AdoptObservedResult, int, error) {
	res, err := s.requestAdopt(ctx, t, false)
	if err != nil {
		return AdoptObservedResult{}, http.StatusBadGateway, err
	}
	if !res.OK {
		return adoptConflictResult(t.ID, res), http.StatusConflict, nil
	}
	cs, err := s.finishAdopt(ctx, t, res, true)
	if err != nil {
		return AdoptObservedResult{}, http.StatusInternalServerError, err
	}
	s.clearPendingAdopt(t.ID, false, "")
	return adoptedResult(t.ID, cs, res.StoppedPID), http.StatusOK, nil
}

// adoptInterrupt stops t's live CLI and adopts it.
func (s *Service) adoptInterrupt(ctx context.Context, t store.Task) (AdoptObservedResult, int, error) {
	res, err := s.requestAdopt(ctx, t, true)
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
	cs, err := s.finishAdopt(ctx, t, res, true)
	if err != nil {
		return AdoptObservedResult{}, http.StatusInternalServerError, err
	}
	return adoptedResult(t.ID, cs, res.StoppedPID), http.StatusOK, nil
}

// adoptWhenIdle adopts t now if it has exited or is idle and stoppable, and otherwise
// arms an "Adopt when idle" watch.
func (s *Service) adoptWhenIdle(ctx context.Context, t store.Task) (AdoptObservedResult, int, error) {
	res, err := s.requestAdopt(ctx, t, false)
	if err != nil {
		return AdoptObservedResult{}, http.StatusBadGateway, err
	}
	if res.OK {
		// Already exited: adopt right away.
		cs, err := s.finishAdopt(ctx, t, res, true)
		if err != nil {
			return AdoptObservedResult{}, http.StatusInternalServerError, err
		}
		return adoptedResult(t.ID, cs, 0), http.StatusOK, nil
	}
	if !res.CanStop {
		return adoptConflictResult(t.ID, res), http.StatusConflict, nil
	}
	if isAdoptIdle(res) {
		// Already idle with no active background jobs: stop idle CLI & adopt now.
		stopRes, err := s.requestAdopt(ctx, t, true)
		if err != nil {
			return AdoptObservedResult{}, http.StatusBadGateway, err
		}
		if !stopRes.OK {
			return adoptConflictResult(t.ID, stopRes), http.StatusConflict, nil
		}
		cs, err := s.finishAdopt(ctx, t, stopRes, true)
		if err != nil {
			return AdoptObservedResult{}, http.StatusInternalServerError, err
		}
		return adoptedResult(t.ID, cs, stopRes.StoppedPID), http.StatusOK, nil
	}
	if !s.armPendingAdopt(t, cause.From(ctx)) {
		return AdoptObservedResult{}, http.StatusServiceUnavailable, errShuttingDown
	}
	return AdoptObservedResult{
		OK: true, State: AdoptStateWaiting, TaskID: t.ID, Live: res.Live, PID: res.PID, Status: res.Status, ActiveJobs: res.ActiveJobs, CanStop: res.CanStop,
	}, http.StatusAccepted, nil
}

// adoptedResult is the result of a done adoption of taskID into cs.
func adoptedResult(taskID string, cs store.ChatSession, stoppedPID int) AdoptObservedResult {
	return AdoptObservedResult{
		OK: true, State: AdoptStateAdopted, TaskID: taskID, ChatID: cs.ID, ChatSID: cs.SID, StoppedPID: stoppedPID,
	}
}

// adoptConflictResult is the result of an adoption the machine refused: a live
// conflict, or cannot_stop when the session is live and cannot be stopped.
func adoptConflictResult(taskID string, res protocol.ObservedAdoptResult) AdoptObservedResult {
	state := AdoptStateConflict
	if (res.Live || res.LockHeld) && !res.CanStop {
		state = AdoptStateCannotStop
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

// isAdoptIdle reports whether a live session is idle with no active background jobs.
func isAdoptIdle(res protocol.ObservedAdoptResult) bool {
	if res.ActiveJobs > 0 {
		return false
	}
	return res.Status == protocol.ChatStatusIdle || res.Status == protocol.ChatStatusDone || res.Status == ""
}

// requestAdopt asks t's machine to hand over its session (stopping a live CLI when
// forceStop).
func (s *Service) requestAdopt(ctx context.Context, t store.Task, forceStop bool) (protocol.ObservedAdoptResult, error) {
	return s.requestAdoptSession(ctx, t.WorkerID, t.ExternalID, t.Agent, forceStop)
}

// requestAdoptSession sends observed.adopt for externalID to machine and decodes the
// reply.
func (s *Service) requestAdoptSession(ctx context.Context, machine, externalID, agent string, forceStop bool) (protocol.ObservedAdoptResult, error) {
	rctx, cancel := context.WithTimeout(ctx, adoptRPCTimeout)
	defer cancel()
	env, err := s.d.Links.Request(rctx, machine, protocol.MsgObservedAdopt, protocol.ObservedAdoptRequest{
		ExternalID: externalID,
		Agent:      agent,
		ForceStop:  forceStop,
	})
	if err != nil {
		return protocol.ObservedAdoptResult{}, err
	}
	return protocol.DecodePayload[protocol.ObservedAdoptResult](env)
}

// finishAdopt creates the managed Agent Chat, seeds its prior observed transcript (if
// available), sends agent.chat.open to resume AgentSessionID, and retires the observed task.
func (s *Service) finishAdopt(ctx context.Context, t store.Task, res protocol.ObservedAdoptResult, notifyAdopted bool) (store.ChatSession, error) {
	ctx = context.WithoutCancel(ctx)
	causedBy := cause.From(ctx)

	// Snapshot any prior observed transcript before retiring the external task so the
	// adopted chat opens with full conversation context instead of a blank screen.
	var priorEvents []protocol.AgentChatEvent
	if tr, ok := s.transcriptSnapshot(ctx, t); ok {
		priorEvents = tr.Events
	}

	cs, err := s.adoptedChat(ctx, t, res)
	if err != nil {
		return store.ChatSession{}, err
	}
	if err := s.d.Store.CreateChatSession(ctx, cs); err != nil {
		return store.ChatSession{}, err
	}
	s.seedAdoptedChat(ctx, cs.ID, priorEvents, res, causedBy)

	if fresh, err := s.d.Store.GetChatSession(ctx, cs.ID); err == nil {
		cs = fresh
	}
	s.d.Browsers.Broadcast(protocol.FleetKindChatSession, cs)

	// Open the resumed engine on the worker immediately so it connects in the background.
	s.openOnMachine(ctx, cs)

	// Retire the observed external task so there is no duplicate in Command/Work/Fleet.
	_, _ = s.d.Tasks.SetStatus(ctx, t.ID, protocol.TaskStatusCompleted, "adopted into chat "+cs.SID, causedBy)
	s.forgetTranscript(t.ID)
	if notifyAdopted && s.d.OnAdopted != nil {
		s.d.OnAdopted(ctx, t.ID, cs)
	}

	s.d.Audit.Record(ctx, store.AuditEvent{
		Action:   AuditChatAdopt,
		WorkerID: cs.WorkerID,
		TaskID:   t.ID,
		Message:  fmt.Sprintf("Adopted observed session %s into chat %s (%s)", t.SID, cs.SID, cs.Agent),
		MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID, "external_id": t.ExternalID, "stopped_pid": res.StoppedPID}),
	})
	return cs, nil
}

// adoptedChat builds the chat row an adoption of t creates: the session the machine
// handed over, the hub's target defaults, and the task's project.
func (s *Service) adoptedChat(ctx context.Context, t store.Task, res protocol.ObservedAdoptResult) (store.ChatSession, error) {
	now := time.Now().UTC()
	sid, err := s.d.Store.NewSID(ctx, ids.Chat)
	if err != nil {
		return store.ChatSession{}, err
	}
	agent := cmp.Or(res.Agent, t.Agent)
	cwd := cmp.Or(res.Cwd, t.Workdir, "~")
	title := cmp.Or(strings.TrimSpace(t.Title), "Adopted "+agent+" session")
	acctID := strings.TrimSpace(res.Account)
	if acctID != "" {
		if a, ok := s.d.Accounts.Lookup(ctx, t.WorkerID, agent, acctID); ok {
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
	s.d.Chats.ResolveTarget(ctx, &cs)
	// Preserve observed Cwd/Model/AgentSessionID if ResolveTarget didn't override them.
	if cwd != "" && cwd != "~" {
		cs.Cwd = cwd
	}
	if m := cmp.Or(res.Model, t.Model); m != "" {
		cs.Model = m
	}
	cs.AgentSessionID = res.SessionID
	if projID, err := s.d.Chats.ProjectOf(ctx, t, cs); err == nil {
		cs.ProjectID = projID
	} else {
		cs.ProjectID = store.DefaultProjectID
	}
	s.d.Chats.InitNotesCursor(ctx, &cs)
	return cs, nil
}

// seedAdoptedChat copies the observed transcript's conversation events into the adopted
// chat's history and adds the "Adopted into Syre" notice, which leaves it idle on the
// handed-over session.
func (s *Service) seedAdoptedChat(ctx context.Context, chatID string, prior []protocol.AgentChatEvent, res protocol.ObservedAdoptResult, causedBy store.Cause) {
	for _, ev := range prior {
		switch ev.Kind {
		case protocol.EventUserMessage, protocol.EventMessage, protocol.EventThoughtDelta,
			protocol.EventToolCall, protocol.EventPlan, protocol.EventTurnEnd, protocol.EventError:
			ev.ChatID = chatID
			ev.Seq = 0
			s.d.Chats.Emit(ctx, chatID, ev, hubchat.EmitOpts{})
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
	s.d.Chats.Emit(ctx, chatID, protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: notice}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(cs *store.ChatSession) {
			cs.Status = protocol.ChatStatusIdle
			cs.AgentSessionID = res.SessionID
		},
	})
}

// openOnMachine sends agent.chat.open for cs to its machine when it is connected.
func (s *Service) openOnMachine(ctx context.Context, cs store.ChatSession) {
	if !s.d.Links.Linked(cs.WorkerID) {
		return
	}
	if open, err := s.d.Chats.BuildOpen(ctx, cs); err == nil {
		_ = s.d.Links.Send(cs.WorkerID, protocol.MsgAgentChatOpen, open) // best effort: a dropped open was never reported
	}
}
