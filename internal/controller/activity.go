package controller

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/nowline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Session activity (SYR-NAYVC): syred derives it from engine streams and session logs
// and sends session.activity at a bounded rate; the hub keeps the latest per session in
// memory, fills in what only it knows (queued, suspended, observed sessions, hub-side
// errors), and fans it out to every browser as fleet.update kind "activity". The
// GET /api/fleet snapshot carries the current set. See docs/design/activity.md.

// maxActivityEntries bounds the in-memory activity map; the oldest finished sessions go
// first.
const maxActivityEntries = 2000

type activityState struct {
	mu      sync.Mutex
	entries map[string]protocol.SessionActivity
	// dirs caches each session's working directory (see activityDir).
	dirs map[string]string
}

// activityList returns every known session activity, newest first.
func (h *Hub) activityList() []protocol.SessionActivity {
	h.activity.mu.Lock()
	out := make([]protocol.SessionActivity, 0, len(h.activity.entries))
	for _, a := range h.activity.entries {
		out = append(out, a)
	}
	h.activity.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// sessionActivity returns the activity of key ("chat:<id>" / "task:<id>").
func (h *Hub) sessionActivity(key string) (protocol.SessionActivity, bool) {
	h.activity.mu.Lock()
	defer h.activity.mu.Unlock()
	a, ok := h.activity.entries[key]
	return a, ok
}

// setActivity records a and broadcasts it when it differs from what browsers show.
func (h *Hub) setActivity(a protocol.SessionActivity) {
	h.storeActivity(a, keepsDetail(a.Source))
}

// storeActivity is setActivity; keepDetail keeps the shells and jobs already known (a
// carries none of its own).
func (h *Hub) storeActivity(a protocol.SessionActivity, keepDetail bool) {
	if a.State == "" || (a.ChatID == "" && a.TaskID == "") {
		return
	}
	if a.At.IsZero() {
		a.At = time.Now().UTC()
	}
	a.Summary = ""
	if a.State == protocol.ActivityWorking && (a.Label != "" || a.Tool != "") {
		a.Summary = nowline.Summarize(a.Tool, a.Label, nowline.Context{Dir: h.activityDir(a)})
	}
	if a.State != protocol.ActivityDone {
		a.Settlement = ""
	} else if a.Settlement != "" {
		a.Settlement = protocol.ExtractLastParagraph(a.Settlement, protocol.MaxSettlementRunes)
	}
	if len(a.Nodes) > 0 {
		a.Nodes = summarizeNodes(a.Nodes, h.activityDir(a))
	}
	key := a.Key()
	h.activity.mu.Lock()
	if h.activity.entries == nil {
		h.activity.entries = map[string]protocol.SessionActivity{}
	}
	prev, had := h.activity.entries[key]
	if had {
		if a.WorkerID == "" {
			a.WorkerID = prev.WorkerID
		}
		if sameActivityClock(prev.Source, a.Source) && a.At.Before(prev.At) {
			h.activity.mu.Unlock()
			return // an older report (a re-send after reconnect)
		}
		if keepDetail {
			// The report knows the session's state, not its processes: the tree already
			// reported keeps showing. When the hub itself marks a session terminal
			// (completed/failed), its shells stay (they may outlive it) and the rest
			// clears; observed sessions (passive/hook) keep all of it because syred owns
			// their lifecycle.
			a.Nodes = prev.Nodes
			if a.Source == protocol.ActivitySourceHub && protocol.ActivityTerminal(a.State) {
				a.Nodes = shellNodes(prev.Nodes)
			}
		}
		if a.State == protocol.ActivityDone && prev.State == protocol.ActivityDone && a.Settlement == "" && prev.Settlement != "" {
			a.Settlement = prev.Settlement
		}
		if prev.State == a.State && prev.Tool == a.Tool && prev.Label == a.Label &&
			prev.Settlement == a.Settlement && prev.TokensPerSec == a.TokensPerSec && prev.Coarse == a.Coarse && prev.SameDetail(a) &&
			(a.Since.IsZero() || a.Since.Equal(prev.Since)) {
			h.activity.mu.Unlock()
			return
		}
		if a.Since.IsZero() && prev.State == a.State && prev.Tool == a.Tool && !prev.Since.IsZero() {
			a.Since = prev.Since
		}
	}
	prevHadAgents := had && prev.HasActiveAgents()
	nowHasAgents := a.HasActiveAgents()
	if a.Since.IsZero() {
		a.Since = a.At
	}
	h.activity.entries[key] = a
	if len(h.activity.entries) > maxActivityEntries {
		h.pruneActivityLocked()
	}
	h.activity.mu.Unlock()
	h.broadcastFleetUpdate(protocol.FleetKindActivity, a)
	if prevHadAgents != nowHasAgents && a.WorkerID != "" {
		// Sub-agents starting or ending change the machine's active sessions (slotUse).
		// Off this path: the count reads the store and the activity table again.
		workerID := a.WorkerID
		h.goBackground(func(ctx context.Context) { h.refreshWorkerActive(ctx, workerID) })
	}
}

// sameActivityClock reports whether two activity sources are stamped on the same host's
// clock (both hub-originated, or both worker-originated) so clock skew between hub and
// worker never drops a fresh report.
func sameActivityClock(a, b protocol.ActivitySource) bool {
	return (a == protocol.ActivitySourceHub) == (b == protocol.ActivitySourceHub)
}

// pruneActivityLocked drops the oldest finished sessions down to 3/4 of the cap.
func (h *Hub) pruneActivityLocked() {
	type kv struct {
		k  string
		at time.Time
	}
	var done []kv
	for k, a := range h.activity.entries {
		if protocol.ActivityTerminal(a.State) {
			done = append(done, kv{k, a.At})
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].at.Before(done[j].at) })
	for _, d := range done {
		if len(h.activity.entries) <= maxActivityEntries*3/4 {
			return
		}
		delete(h.activity.entries, d.k)
	}
}

// forgetActivity drops a session (its chat was deleted).
func (h *Hub) forgetActivity(key string) {
	h.activity.mu.Lock()
	delete(h.activity.entries, key)
	delete(h.activity.dirs, key)
	h.activity.mu.Unlock()
}

// onSessionActivity handles session.activity from a worker: only for sessions it hosts.
func (h *Hub) onSessionActivity(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	a, err := protocol.DecodePayload[protocol.SessionActivity](env)
	if err != nil || a.State == "" || (a.ChatID == "" && a.TaskID == "") {
		return
	}
	if prev, ok := h.sessionActivity(a.Key()); !ok || prev.WorkerID != wc.id {
		// First report for this session (or from another worker): check the host.
		switch {
		case a.ChatID != "":
			cs, err := h.store.GetChatSession(ctx, a.ChatID)
			if err != nil || cs.WorkerID != wc.id {
				return
			}
		default:
			t, err := h.store.GetTask(ctx, a.TaskID)
			if err != nil || t.WorkerID != wc.id {
				return
			}
			if protocol.IsTerminalTaskStatus(t.Status) && !protocol.ActivityTerminal(a.State) {
				return // a late report for a task that already ended
			}
		}
	}
	a.WorkerID = wc.id
	if a.ChatID != "" && a.State == protocol.ActivityDone && h.questions.HasPending(ctx, a.ChatID) {
		return // parked waiting on an open question; keep ActivityAsking
	}
	a.Label = textutil.Clip(a.Label, maxActivityLabel(a.Label))
	h.setActivity(a)
}

// taskStatusActivity derives what the hub knows about a task from its status: queued and
// suspended (the worker can't tell), and a fallback for workers that report nothing.
// Observed sessions get theirs from handleExternalSession.
func (h *Hub) taskStatusActivity(t store.Task) {
	if t.ID == "" || t.Origin == protocol.TaskOriginExternal {
		return
	}
	cur, had := h.sessionActivity("task:" + t.ID)
	a := protocol.SessionActivity{TaskID: t.ID, WorkerID: t.WorkerID, Source: protocol.ActivitySourceHub, At: time.Now().UTC()}
	switch t.Status {
	case protocol.TaskStatusQueued:
		a.State, a.Label = protocol.ActivityQueued, "Waiting for a machine"
	case protocol.TaskStatusAssigned:
		a.State, a.Label = protocol.ActivityQueued, "Starting"
	case protocol.TaskStatusSuspended:
		a.State, a.Label = protocol.ActivityBlocked, "Suspended"
		if t.SuspendedBy == "pause" {
			a.Label = "Paused (Pause everything)"
		}
	case protocol.TaskStatusWaitingInput:
		if had && (cur.State == protocol.ActivityAsking || cur.State == protocol.ActivityDone) {
			return
		}
		a.State, a.Label, a.Coarse = protocol.ActivityAsking, "Waiting for input", true
	case protocol.TaskStatusRunning:
		if had && cur.State != protocol.ActivityQueued && cur.State != protocol.ActivityBlocked && cur.State != protocol.ActivityAsking {
			return // the worker's report is better
		}
		a.State, a.Coarse = protocol.ActivityThinking, true
	case protocol.TaskStatusIdle, protocol.TaskStatusCompleted:
		a.State = protocol.ActivityDone
		if t.Summary != "" {
			a.Settlement = protocol.ExtractLastParagraph(t.Summary, protocol.MaxSettlementRunes)
		}
	case protocol.TaskStatusCanceled:
		a.State, a.Label = protocol.ActivityDone, "Cancelled"
		if t.Summary != "" {
			a.Settlement = protocol.ExtractLastParagraph(t.Summary, protocol.MaxSettlementRunes)
		}
	case protocol.TaskStatusFailed:
		a.State, a.Label = protocol.ActivityError, textutil.Clip(textutil.FirstNonBlank(textutil.EllipsizeBytes(textutil.FirstLine(t.Summary), 200), "Failed"), 160)
	default:
		return
	}
	h.setActivity(a)
}

// externalActivity is the coarse activity of an observed (user-started) session from a
// hook or process report.
// restingSince is since when an observed session between turns has rested: its
// transcript's last write, so a session idle for weeks is not "done just now" each time
// syred or the hub starts and reports it again. Zero when the report carries none.
func restingSince(p protocol.ExternalSessionPayload, now time.Time) time.Time {
	if p.LastWrite.IsZero() || p.LastWrite.After(now) {
		return time.Time{}
	}
	return p.LastWrite.UTC()
}

func externalActivity(taskID, workerID string, p protocol.ExternalSessionPayload) (protocol.SessionActivity, bool) {
	a := protocol.SessionActivity{TaskID: taskID, WorkerID: workerID, Coarse: true, At: time.Now().UTC()}
	a.Source = protocol.ActivitySourcePassive
	if p.Source == protocol.ObservedSourceHook {
		a.Source = protocol.ActivitySourceHook
	}
	switch p.Status {
	case protocol.ChatStatusWorking:
		switch {
		case p.Tool != "":
			a.State, a.Tool, a.Label = protocol.ActivityWorking, p.Tool, p.Summary
		case p.Source == protocol.ObservedSourceTranscript,
			strings.EqualFold(p.Event, "PostToolUse"),
			strings.EqualFold(p.Event, "UserPromptSubmit"):
			a.State = protocol.ActivityThinking // no tool running (or tool result / prompt went to the model)
		default:
			a.State, a.Label = protocol.ActivityWorking, p.Summary // process seen busy: we can't tell more
		}
	case protocol.ChatStatusAwaitingDecision:
		a.State, a.Label = protocol.ActivityAsking, p.Summary
		if p.Waiting != "" {
			a.Label = p.Waiting
		}
	case protocol.ChatStatusReady:
		a.State, a.Label = protocol.ActivityDone, protocol.ActivityReadyLabel
		a.Since = restingSince(p, a.At)
	case protocol.ChatStatusIdle, protocol.ChatStatusDone:
		a.State = protocol.ActivityDone
		a.Since = restingSince(p, a.At)
		a.Settlement = protocol.ExtractLastParagraph(textutil.FirstNonBlank(p.Settlement, p.Summary), protocol.MaxSettlementRunes)
	case protocol.ChatStatusFailed:
		a.State, a.Label = protocol.ActivityError, p.Summary
	case protocol.ChatStatusStarting, protocol.ChatStatusCanceled, protocol.ChatStatusSuspended,
		protocol.ChatStatusReleased, protocol.ChatStatusDormant, "":
		// Not reported for an observed session.
		return a, false
	default:
		return a, false
	}
	a.Label = textutil.Clip(a.Label, 160)
	return a, true
}

// hubChatActivity covers chat events the hub generates itself (no worker derived them:
// a lost connection, an engine that could not be reached).
func (h *Hub) hubChatActivity(cs store.ChatSession, ev protocol.AgentChatEvent) {
	a := protocol.SessionActivity{ChatID: cs.ID, WorkerID: cs.WorkerID, Source: protocol.ActivitySourceHub, At: time.Now().UTC()}
	switch ev.Kind {
	case protocol.EventError:
		a.State, a.Label = protocol.ActivityError, "Failed"
		if ev.Error != nil && ev.Error.Message != "" {
			a.Label = textutil.Clip(ev.Error.Message, 160)
		}
	case protocol.EventTurnEnd:
		if cs.Status == protocol.ChatStatusAwaitingDecision {
			return // parked waiting on an open question; keep ActivityAsking
		}
		a.State = protocol.ActivityDone
		if ev.StopReason == protocol.StopCanceled {
			a.Label = "Cancelled"
		}
		if ev.Text != "" {
			a.Settlement = protocol.ExtractLastParagraph(ev.Text, protocol.MaxSettlementRunes)
		}
	case protocol.EventElicitationOK:
		if cs.Status == protocol.ChatStatusDone {
			a.State = protocol.ActivityDone
		} else {
			return
		}
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
		protocol.EventUserMessage, protocol.EventTitle, protocol.EventSyreNote, protocol.EventNotice,
		protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
		return
	}
	h.setActivity(a)
}

// maxActivityLabel caps a reported label (runes): one line, or a few joined lines of
// tool calls running at once (nowline.Separator).
func maxActivityLabel(label string) int {
	if strings.Contains(label, nowline.Separator) {
		return 600
	}
	return 160
}

// activityDir is the session's working directory, for shortening paths in its now line:
// a task's checkout (effective dir, else workdir) or a chat's cwd. Cached per session.
func (h *Hub) activityDir(a protocol.SessionActivity) string {
	if h.store == nil {
		return ""
	}
	key := a.Key()
	h.activity.mu.Lock()
	dir, ok := h.activity.dirs[key]
	h.activity.mu.Unlock()
	if ok {
		return dir
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if a.ChatID != "" {
		if cs, err := h.store.GetChatSession(ctx, a.ChatID); err == nil {
			dir = cs.Cwd
		}
	} else if t, err := h.store.GetTask(ctx, a.TaskID); err == nil {
		dir = textutil.FirstNonBlank(t.EffectiveDir, t.Workdir)
	}
	if dir != "" {
		h.activity.mu.Lock()
		if h.activity.dirs == nil {
			h.activity.dirs = map[string]string{}
		}
		if len(h.activity.dirs) > maxActivityEntries {
			clear(h.activity.dirs)
		}
		h.activity.dirs[key] = dir
		h.activity.mu.Unlock()
	}
	return dir
}
