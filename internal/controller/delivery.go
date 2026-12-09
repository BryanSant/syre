package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Event delivery (PRD §5.8a): user actions, holds, requests and vetoes reach
//   - the orchestrator chat as fleet events: when its work is affected and it is idle, a
//     turn starts with a concise system note;
//   - every affected agent chat as a note prepended before its next prompt;
//   - any agent on demand through the recent_events MCP tool.
// Notes are cursor based (chat_sessions.notes_cursor = the last fleet event delivered),
// so nothing is lost across hub restarts and nothing is told twice.

// deliveryDebounce batches events that arrive together (a cancel, its status change and
// the hold it placed) into one orchestrator turn.
var deliveryDebounce = 1500 * time.Millisecond

// maxNoteLines bounds a note.
const maxNoteLines = 12

// eventNotePrefix marks Syre's notes in prompts.
const eventNotePrefix = "[Syre]"

type deliveryState struct {
	mu      sync.Mutex
	pending bool
	running bool // notifyOrchestrators is currently executing
	inBatch int  // compound operations currently recording related fleet events
	dirty   bool // a relevant event arrived while inBatch > 0 or running
}

// beginDeliveryBatch defers orchestrator event delivery until the returned finish function
// runs. Compound interventions (recording an action and then placing its hold or tracking
// a veto row) wrap their writes in a batch so notifyOrchestrators never builds a partial note.
func (h *Hub) beginDeliveryBatch() func() {
	h.delivery.mu.Lock()
	h.delivery.inBatch++
	h.delivery.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.delivery.mu.Lock()
			h.delivery.inBatch--
			kick := h.delivery.inBatch == 0 && h.delivery.dirty && !h.delivery.running
			if kick {
				h.delivery.dirty = false
			}
			h.delivery.mu.Unlock()
			if kick {
				h.scheduleDelivery()
			}
		})
	}
}

// deliverFleetEvent schedules delivery of a newly recorded event. It never blocks: the
// orchestrator check runs on a background goroutine after a short debounce.
func (h *Hub) deliverFleetEvent(e store.FleetEvent) {
	if e.Kind == store.EventKindPulse {
		h.schedulePulseDelivery()
		return
	}
	if !eventRelevant(e) {
		return
	}
	h.scheduleDelivery()
}

func (h *Hub) scheduleDelivery() {
	h.delivery.mu.Lock()
	if h.delivery.inBatch > 0 || h.delivery.running {
		h.delivery.dirty = true
		h.delivery.mu.Unlock()
		return
	}
	if h.delivery.pending {
		h.delivery.mu.Unlock()
		return
	}
	h.delivery.pending = true
	h.delivery.mu.Unlock()
	started := h.goBackground(func(ctx context.Context) {
		t := time.NewTimer(deliveryDebounce)
		defer t.Stop()
		select {
		case <-ctx.Done():
			h.delivery.mu.Lock()
			h.delivery.pending = false
			h.delivery.mu.Unlock()
			return
		case <-t.C:
		}
		h.delivery.mu.Lock()
		h.delivery.pending = false
		if h.delivery.inBatch > 0 || h.delivery.running {
			h.delivery.dirty = true
			h.delivery.mu.Unlock()
			return
		}
		h.delivery.running = true
		h.delivery.mu.Unlock()

		defer func() {
			h.delivery.mu.Lock()
			h.delivery.running = false
			kick := h.delivery.inBatch == 0 && h.delivery.dirty
			if kick {
				h.delivery.dirty = false
			}
			h.delivery.mu.Unlock()
			if kick {
				h.scheduleDelivery()
			}
		}()
		h.notifyOrchestrators(ctx)
	})
	if !started {
		h.delivery.mu.Lock()
		h.delivery.pending = false
		h.delivery.mu.Unlock()
	}
}

// eventRelevant reports whether an event is worth telling agents about: a user
// intervention, a hold, a request or a veto. Routine status transitions and commands
// that change nothing are not.
func eventRelevant(e store.FleetEvent) bool {
	switch e.Kind {
	case store.EventKindHold, store.EventKindRequest, store.EventKindVeto, store.EventKindPulse:
		return true
	case EventKindOverride:
		// The orchestrator hears the user's decision on its override request and when an
		// approved one expires.
		return e.Action == store.OverrideApproved || e.Action == store.OverrideDenied || e.Action == store.OverrideExpired
	case store.EventKindAction:
		if e.Action == "command" {
			return strings.Contains(e.MetaJSON, `"intervention":true`)
		}
		return isUserCause(e.Cause)
	}
	return false
}

// chatAffected reports whether event e concerns chat cs: for the orchestrator (fleet
// tools) every relevant event; for other agent chats, relevant events on their machine
// or about the chat itself. Events the chat caused itself are never echoed back.
func chatAffected(cs store.ChatSession, e store.FleetEvent) bool {
	if !eventRelevant(e) || e.Cause.ActorID == cs.ID {
		return false
	}
	if e.Kind == EventKindOverride || e.Kind == store.EventKindPulse {
		// Overrides and board pulses are the orchestrator's business only.
		return cs.FleetTools
	}
	if cs.FleetTools {
		// The requesting chat's own request stays with it; the orchestrator hears about
		// everyone else's.
		return true
	}
	if e.ChatID == cs.ID {
		return true
	}
	return e.WorkerID != "" && e.WorkerID == cs.WorkerID
}

// orchestratorWork is what an orchestrator chat is responsible for: the tasks it
// dispatched that are still live, their projects/issues, and the machines they run on.
type orchestratorWork struct {
	tasks    map[string]bool
	machines map[string]bool
	projects map[string]bool
	issues   map[string]bool
}

func (h *Hub) orchestratorWorkOf(ctx context.Context, chatID string) orchestratorWork {
	w := orchestratorWork{
		tasks:    map[string]bool{},
		machines: map[string]bool{},
		projects: map[string]bool{},
		issues:   map[string]bool{},
	}
	tasks, err := h.store.ListTasks(ctx, "", "", 500)
	if err != nil {
		return w
	}
	for _, t := range tasks {
		if t.ParentChatID != chatID {
			continue
		}
		w.tasks[t.ID] = true
		if t.ProjectID != "" {
			w.projects[t.ProjectID] = true
		}
		if t.IssueID != "" {
			w.issues[t.IssueID] = true
		}
		if !protocol.IsTerminalTaskStatus(t.Status) && t.WorkerID != "" {
			w.machines[t.WorkerID] = true
		}
	}
	return w
}

// pulseRouter resolves the single internal chat that should receive a board pulse event:
//   - explicit e.ChatID targets that chat;
//   - ProjectLevel and unscoped pulses route exclusively to the designated orchestrator chat;
//   - task- and issue-scoped pulses route to the spawning chat (Task.ParentChatID),
//     falling back to the designated orchestrator if none exists.
type pulseRouter struct {
	hub          *Hub
	designatedID string
	taskParent   map[string]string // taskID -> ParentChatID
	issueParent  map[string]string // issueID -> most recent task's ParentChatID
	validChat    map[string]bool   // memoized existence/eligibility check for spawning chats
}

func (h *Hub) newPulseRouter(ctx context.Context) *pulseRouter {
	r := &pulseRouter{
		hub:         h,
		taskParent:  map[string]string{},
		issueParent: map[string]string{},
		validChat:   map[string]bool{},
	}
	if cs, ok := h.orchestratorChat(ctx); ok {
		r.designatedID = cs.ID
		r.validChat[cs.ID] = true
	}
	tasks, err := h.store.ListTasks(ctx, "", "", 500)
	if err != nil {
		return r
	}
	// ListTasks returns newest first; keep the newest ParentChatID per issue.
	for _, t := range tasks {
		if t.ParentChatID == "" {
			continue
		}
		r.taskParent[t.ID] = t.ParentChatID
		if t.IssueID != "" && r.issueParent[t.IssueID] == "" {
			r.issueParent[t.IssueID] = t.ParentChatID
		}
	}
	return r
}

func (r *pulseRouter) resolveSpawningChat(ctx context.Context, chatID string) string {
	if chatID == "" {
		return ""
	}
	if ok, seen := r.validChat[chatID]; seen {
		if ok {
			return chatID
		}
		return ""
	}
	cs, err := r.hub.store.GetChatSession(ctx, chatID)
	ok := err == nil && cs.Backend == store.ChatBackendAgent && cs.FleetTools
	r.validChat[chatID] = ok
	if ok {
		return chatID
	}
	return ""
}

func (r *pulseRouter) targetChatID(ctx context.Context, e store.FleetEvent) string {
	if e.Kind != store.EventKindPulse {
		return ""
	}
	m, ok := parsePulseMeta(e)
	if !ok {
		return ""
	}
	if e.ChatID != "" {
		return e.ChatID
	}
	if m.ProjectLevel {
		return r.designatedID
	}
	if e.TaskID != "" {
		parentID := r.taskParent[e.TaskID]
		if parentID == "" {
			if t, err := r.hub.store.GetTask(ctx, e.TaskID); err == nil {
				parentID = t.ParentChatID
			}
		}
		if target := r.resolveSpawningChat(ctx, parentID); target != "" {
			return target
		}
		return r.designatedID
	}
	if m.IssueID != "" {
		parentID := r.issueParent[m.IssueID]
		if parentID == "" {
			if tasks, err := r.hub.store.ListTasksByIssue(ctx, m.IssueID); err == nil {
				for _, t := range tasks {
					if t.ParentChatID != "" {
						parentID = t.ParentChatID
						break
					}
				}
			}
		}
		if target := r.resolveSpawningChat(ctx, parentID); target != "" {
			return target
		}
		return r.designatedID
	}
	return r.designatedID
}

func (r *pulseRouter) targetsChat(ctx context.Context, chatID string, e store.FleetEvent) bool {
	return chatID != "" && r.targetChatID(ctx, e) == chatID
}

// candidateChatIDs returns the deduplicated set of chat IDs that could possibly be
// targeted by a pulse: the designated orchestrator, any chat that spawned a task, and any
// explicit e.ChatID on recent pulse events. Historical fleet_tools=1 chats with no
// spawned tasks are never included.
func (r *pulseRouter) candidateChatIDs(recentPulses []store.FleetEvent) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	add(r.designatedID)
	for _, e := range recentPulses {
		add(e.ChatID)
	}
	for _, parentID := range r.taskParent {
		add(parentID)
	}
	return out
}

// affectsWork reports whether an event touches an orchestrator's work (which starts a
// turn rather than waiting for its next prompt). Unscoped fleet events only wake
// the designated orchestrator chat.
func (w orchestratorWork) affects(chatID string, isDesignated bool, e store.FleetEvent) bool {
	if e.Kind == EventKindOverride {
		// A decision on (or the expiry of) its own override request.
		return e.ChatID == chatID
	}
	if e.ChatID == chatID && e.TaskID == "" {
		// The user acted on the orchestrator chat itself (stopped, suspended, vetoed it):
		// starting a turn would defy them. It hears about it before its next prompt.
		return false
	}
	switch {
	case e.ChatID == chatID, e.TaskID != "" && w.tasks[e.TaskID], e.WorkerID != "" && w.machines[e.WorkerID]:
		return true
	case e.Kind == store.EventKindRequest && e.Action == "created":
		return isDesignated
	case e.Kind == store.EventKindVeto:
		return isDesignated
	case e.Kind == store.EventKindAction && (e.Action == "pause" || e.Action == "unpause"):
		return isDesignated
	}
	return false
}

// orchestratorChats lists the agent chats with fleet tools.
func (h *Hub) orchestratorChats(ctx context.Context) []store.ChatSession {
	chats, err := h.store.ListChatSessions(ctx, 500)
	if err != nil {
		return nil
	}
	var out []store.ChatSession
	for _, cs := range chats {
		if cs.Backend == store.ChatBackendAgent && cs.FleetTools {
			out = append(out, cs)
		}
	}
	return out
}

// chatIdle reports whether a chat can take a new turn now. A dormant chat is not idle:
// the user detached it, so only their own next message revives it, never a delivery,
// pulse or answer note.
func chatIdle(status protocol.ChatStatus) bool {
	switch status {
	case "", protocol.ChatStatusReady, protocol.ChatStatusIdle, protocol.ChatStatusDone, protocol.ChatStatusFailed, protocol.ChatStatusCancelled:
		return true
	case protocol.ChatStatusStarting, protocol.ChatStatusWorking, protocol.ChatStatusAwaitingDecision,
		protocol.ChatStatusDormant, protocol.ChatStatusSuspended, protocol.ChatStatusReleased:
	}
	return false
}

// notifyOrchestrators starts a turn in the designated orchestrator chat (and any idle
// spawning chat whose own work is affected) for events it hasn't been told about yet.
func (h *Hub) notifyOrchestrators(ctx context.Context) {
	designated, hasDesignated := h.orchestratorChat(ctx)
	designatedID := ""
	if hasDesignated {
		designatedID = designated.ID
	}
	for _, cs := range h.orchestratorChats(ctx) {
		if !chatIdle(cs.Status) || cs.WorkerID == "" || h.workerConnFor(cs.WorkerID) == nil {
			continue
		}
		events := h.undeliveredEvents(ctx, cs)
		if len(events) == 0 {
			continue
		}
		isDesignated := cs.ID == designatedID
		work := h.orchestratorWorkOf(ctx, cs.ID)
		affected := false
		for _, e := range events {
			if e.Kind == store.EventKindPulse {
				continue // board pulses use pulse_debounce_seconds (deliverPulses)
			}
			if work.affects(cs.ID, isDesignated, e) {
				affected = true
				break
			}
		}
		if !affected {
			continue // told before its next prompt instead
		}
		dctx := withCause(ctx, store.Cause{Actor: store.ActorSystem, Source: "delivery", Confidence: store.ConfidenceCertain})
		note := h.prepareNote(dctx, cs.ID)
		if note.text == "" {
			continue
		}
		content := note.text + "\nThe user is in charge: don't undo or work around their actions. If this affects work you started, tell the user what is paused or blocked and ask (ask_user) whether to restart, wait or change plans."
		if err := h.sendAgentChat(dctx, cs, chatSendRequest{SessionID: cs.ID, Content: content, TurnID: ids.UUID(), note: &note}); err != nil {
			h.logger.Warn("orchestrator notification failed", "chat_id", cs.ID, "err", err)
			continue
		}
		h.recordFleetEvent(dctx, store.FleetEvent{
			Kind: store.EventKindNotice, Action: "orchestrator_turn", ChatID: cs.ID, WorkerID: cs.WorkerID,
			Summary: fmt.Sprintf("Syre told the orchestrator (chat %s) about %d event(s) and started a turn", cs.SID, len(events)),
		})
	}
}

// undeliveredEvents returns the relevant events chat cs has not been told about, oldest
// first (at most 50).
func (h *Hub) undeliveredEvents(ctx context.Context, cs store.ChatSession) []store.FleetEvent {
	f := store.FleetEventFilter{AfterID: cs.NotesCursor, Notable: true, Limit: 200}
	if cs.NotesCursor == 0 {
		f.Since = cs.CreatedAt
	}
	evs, err := h.store.ListFleetEvents(ctx, f)
	if err != nil {
		return nil
	}
	var out []store.FleetEvent
	for i := len(evs) - 1; i >= 0; i-- {
		if chatAffected(cs, evs[i]) {
			out = append(out, evs[i])
		}
	}
	if len(out) > 50 {
		out = out[len(out)-50:]
	}
	return out
}

// eventNote is the note of fleet events a chat's next turn carries, built but not told
// yet: commitNote records it as told only as the turn's prompt goes out, so a send that
// is refused leaves the events (and the vetoes in them) to the next turn.
type eventNote struct {
	text string
	// cursor is the chat's notes cursor once the note is told.
	cursor int64
	// vetoes are the veto events in the note, delivered with the turn.
	vetoes []store.FleetEvent
}

// prepareNote builds the note for chat chatID's next turn from the events it hasn't been
// told about. Its text is "" when there is nothing to tell (its cursor may still move
// past events the chat need not hear of).
func (h *Hub) prepareNote(ctx context.Context, chatID string) eventNote {
	ctx = context.WithoutCancel(ctx)
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return eventNote{}
	}
	// Snapshot MaxFleetEventID BEFORE querying undeliveredEvents so a fleet event
	// committed concurrently after the query can never be skipped by advancing the cursor
	// past it.
	maxID, _ := h.store.MaxFleetEventID(ctx)
	events := h.undeliveredEvents(ctx, cs)
	n := eventNote{cursor: maxID}
	if len(events) > 0 && events[len(events)-1].ID > n.cursor {
		n.cursor = events[len(events)-1].ID
	}
	if len(events) == 0 {
		return n
	}
	var otherEvents, pulseEvents []store.FleetEvent
	var router *pulseRouter
	for _, e := range events {
		if e.Kind == store.EventKindPulse {
			if !cs.FleetTools {
				continue
			}
			if router == nil {
				router = h.newPulseRouter(ctx)
			}
			if router.targetsChat(ctx, cs.ID, e) {
				pulseEvents = append(pulseEvents, e)
			}
			continue
		}
		otherEvents = append(otherEvents, e)
	}
	var parts []string
	if len(otherEvents) > 0 {
		n.vetoes = otherEvents[max(0, len(otherEvents)-maxNoteLines):]
		parts = append(parts, h.formatNote(ctx, otherEvents))
	}
	if len(pulseEvents) > 0 {
		parts = append(parts, h.buildBoardPulse(ctx, pulseEvents).Text())
	}
	n.text = strings.Join(parts, "\n\n")
	return n
}

// commitNote records n as told to chat chatID in its turn turnID, whose prompt is about
// to go out (after every check that could refuse it, so the turn's end can't come before
// it): the chat's cursor moves past its events (so each is told once) and its vetoes are
// marked delivered in that turn (its normal end acknowledges them). It returns the cursor
// it moved from, for uncommitNote.
func (h *Hub) commitNote(ctx context.Context, chatID, turnID string, n eventNote) int64 {
	ctx = context.WithoutCancel(ctx)
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	prev := n.cursor
	if cs, err := h.store.GetChatSession(ctx, chatID); err == nil {
		prev = cs.NotesCursor
		if n.cursor > cs.NotesCursor {
			cs.NotesCursor = n.cursor
			if err := h.store.UpdateChatSession(ctx, cs); err != nil {
				h.logger.Warn("advance notes cursor failed", "chat_id", chatID, "err", err)
			}
		}
	}
	rt.mu.Unlock()
	h.markVetoesDelivered(ctx, n.vetoes, chatID, turnID)
	return prev
}

// uncommitNote takes back commitNote when the prompt could not be sent after all: the
// cursor goes back to prev (unless another turn moved it since), so the events go with
// the next turn, which marks the vetoes delivered in it again.
func (h *Hub) uncommitNote(ctx context.Context, chatID string, n eventNote, prev int64) {
	if n.cursor <= prev {
		return
	}
	ctx = context.WithoutCancel(ctx)
	rt := h.chatRT(chatID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if cs, err := h.store.GetChatSession(ctx, chatID); err == nil && cs.NotesCursor == n.cursor {
		cs.NotesCursor = prev
		if err := h.store.UpdateChatSession(ctx, cs); err != nil {
			h.logger.Warn("restore notes cursor failed", "chat_id", chatID, "err", err)
		}
	}
}

// formatNote renders events as a concise note for an agent.
func (h *Hub) formatNote(ctx context.Context, events []store.FleetEvent) string {
	var b strings.Builder
	b.WriteString(eventNotePrefix + " Since your last turn:\n")
	start := 0
	if len(events) > maxNoteLines {
		start = len(events) - maxNoteLines
		fmt.Fprintf(&b, "- (%d earlier events omitted; call recent_events for all)\n", start)
	}
	for _, e := range events[start:] {
		fmt.Fprintf(&b, "- %s %s\n", e.CreatedAt.Local().Format("15:04"), h.eventLine(ctx, e))
	}
	b.WriteString("These were deliberate actions by the user (or Syre on their behalf), not failures: don't investigate them; if something you depend on is affected, stop and ask the user before acting.")
	return b.String()
}

// eventLine renders one event for agents, with attribution and correlation.
func (h *Hub) eventLine(_ context.Context, e store.FleetEvent) string {
	line := e.Summary
	var tags []string
	if e.Cause.Confidence != "" && e.Cause.Confidence != store.ConfidenceCertain {
		tags = append(tags, "confidence "+e.Cause.Confidence)
	}
	if line == "" {
		line = e.Kind + " " + e.Action
	}
	if len(tags) > 0 {
		line += " (" + strings.Join(tags, ", ") + ")"
	}
	return line
}

// initNotesCursor starts a new chat's note cursor at the newest event: a new chat is
// not told about the past (recent_events has it).
func (h *Hub) initNotesCursor(ctx context.Context, cs *store.ChatSession) {
	if id, err := h.store.MaxFleetEventID(ctx); err == nil {
		cs.NotesCursor = id
	}
}

// --- recent_events ----------------------------------------------------------------------

// RecentEventsInput is the recent_events MCP tool input.
type RecentEventsInput struct {
	Machine      string `json:"machine,omitempty" jsonschema:"Only events on this machine (id, sid m… or name)"`
	TaskID       string `json:"task_id,omitempty" jsonschema:"Only events about this task (id or sid t…)"`
	SinceMinutes int    `json:"since_minutes,omitzero" jsonschema:"How far back to look (default 120)"`
	Limit        int    `json:"limit,omitzero" jsonschema:"Maximum events (default 25, max 200)"`
	All          bool   `json:"all,omitzero" jsonschema:"Include routine status changes (default: only user actions, holds, requests, vetoes and failures)"`
}

// RecentEventsResult is the recent_events MCP tool output.
type RecentEventsResult struct {
	Events []RecentEvent `json:"events"`
	// ActiveHolds lists holds in effect on the selected scope.
	ActiveHolds []string `json:"active_holds,omitempty"`
	// OpenRequests lists requests still waiting for the user.
	OpenRequests []string `json:"open_requests,omitempty"`
	Paused       bool     `json:"paused,omitzero"`
}

// RecentEvent is one event as agents see it.
type RecentEvent struct {
	ID         int64  `json:"id"`
	At         string `json:"at"`
	Kind       string `json:"kind"`
	Action     string `json:"action,omitempty"`
	Actor      string `json:"actor"`
	Source     string `json:"source,omitempty"`
	Confidence string `json:"confidence"`
	Machine    string `json:"machine,omitempty"`
	Task       string `json:"task,omitempty"`
	Chat       string `json:"chat,omitempty"`
	Summary    string `json:"summary"`
	RequestID  string `json:"request_id,omitempty"`
	CommandID  string `json:"command_id,omitempty"`
	HoldID     string `json:"hold_id,omitempty"`
}

// RecentEvents answers recent_events. forChat, when set, restricts the default view to
// events that concern that chat (its machine, itself, or everything for the orchestrator).
func (h *Hub) RecentEvents(ctx context.Context, in RecentEventsInput, forChat *store.ChatSession) (RecentEventsResult, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 25
	}
	limit = min(limit, 200)
	since := in.SinceMinutes
	if since <= 0 {
		since = 120
	}
	f := store.FleetEventFilter{
		Notable: !in.All,
		Since:   time.Now().UTC().Add(-time.Duration(since) * time.Minute),
		Limit:   500,
	}
	if m := strings.TrimSpace(in.Machine); m != "" {
		f.WorkerID = h.resolveMachine(ctx, m)
	}
	if t := strings.TrimSpace(in.TaskID); t != "" {
		f.TaskID = resolveRef(ctx, h.store, ids.Task, t)
	}
	evs, err := h.store.ListFleetEvents(ctx, f)
	if err != nil {
		return RecentEventsResult{}, err
	}
	names := map[string]string{}
	if ws, err := h.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			names[w.ID] = w.Name
		}
	}
	out := RecentEventsResult{Events: []RecentEvent{}, Paused: h.fleetPaused(ctx)}
	for _, e := range evs {
		if forChat != nil && f.WorkerID == "" && f.TaskID == "" && !in.All {
			if !forChat.FleetTools && e.ChatID != forChat.ID && e.WorkerID != forChat.WorkerID {
				continue
			}
		}
		out.Events = append(out.Events, RecentEvent{
			ID: e.ID, At: e.CreatedAt.Local().Format(time.RFC3339), Kind: e.Kind, Action: e.Action,
			Actor: e.Cause.Actor, Source: e.Cause.Source, Confidence: e.Cause.Confidence,
			Machine: names[e.WorkerID], Task: e.TaskID, Chat: e.ChatID, Summary: e.Summary,
			RequestID: e.Cause.RequestID, CommandID: e.Cause.CommandID, HoldID: e.Cause.HoldID,
		})
		if len(out.Events) >= limit {
			break
		}
	}
	scopeWorker := f.WorkerID
	if scopeWorker == "" && forChat != nil && !forChat.FleetTools {
		scopeWorker = forChat.WorkerID
	}
	if holds, err := h.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true, WorkerID: scopeWorker}); err == nil {
		for _, hd := range holds {
			out.ActiveHolds = append(out.ActiveHolds, fmt.Sprintf("%s on %s since %s: %s", hd.SID, h.holdScopeLabel(ctx, hd), hd.CreatedAt.Local().Format("15:04"), hd.Summary))
		}
	}
	if reqs, err := h.store.ListUserRequests(ctx, store.UserRequestFilter{Status: store.RequestOpen, WorkerID: scopeWorker}); err == nil {
		for _, r := range reqs {
			out.OpenRequests = append(out.OpenRequests, fmt.Sprintf("%s on %s: %s", r.SID, names[r.WorkerID], r.Description))
		}
	}
	return out, nil
}

// resolveMachine resolves a machine reference: id, sid or name.
func (h *Hub) resolveMachine(ctx context.Context, ref string) string {
	if id := resolveRef(ctx, h.store, ids.Machine, ref); id != ref {
		return id
	}
	if ws, err := h.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			if w.ID == ref || strings.EqualFold(w.Name, ref) || strings.EqualFold(w.HostGroup, ref) {
				return w.ID
			}
		}
	}
	return ref
}
