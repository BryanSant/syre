package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A direct session on a ticket (SYR-80X5C): one the user starts on a ticket from the
// New session dialog (a new task or an existing ticket), outside autopilot. Starting it
// moves the ticket to running and remembers on the task where the ticket was; ending it
// moves the ticket on. Leased (autopilot) tickets are never touched here: their chat
// events move them (ticket_leases.go).

// directTicketFrom lists the statuses a direct session moves to running when it starts
// on the ticket; the task remembers which one it was. A running ticket is already being
// worked on, and a done or canceled one is closed.
var directTicketFrom = map[string]bool{
	store.TicketStatusBacklog:  true,
	store.TicketStatusReady:    true,
	store.TicketStatusReview:   true,
	store.TicketStatusAwaitingDecision: true,
	store.TicketStatusFailed:   true,
}

// startDirectTicket moves the ticket of a direct session that just started to running,
// unless it is leased or not in a status a session takes over, and records on the task
// the status it came from. It returns the ticket as it now is.
func (h *Hub) startDirectTicket(ctx context.Context, taskID, ticketID string) (store.Ticket, error) {
	tk, err := h.store.GetTicket(ctx, ticketID)
	if err != nil {
		return store.Ticket{}, err
	}
	if tk.Lease != nil || !directTicketFrom[tk.Status] {
		return tk, nil
	}
	from := tk.Status
	if err := h.store.SetTaskTicketFrom(ctx, taskID, from); err != nil {
		return tk, err
	}
	tk.Status = store.TicketStatusRunning
	updated, err := h.store.UpdateTicket(ctx, tk)
	if err != nil {
		return tk, err
	}
	h.broadcastFleetUpdate("ticket", updated)
	return updated, nil
}

// endDirectTicketSession moves on the ticket of a direct session that just ended, once
// no other direct session is live on it: to review when the sessions since the one that
// moved it to running left changes; else to awaiting_decision when this one failed (an
// interactive exit code is not a verdict on the ticket, so never failed); else back to
// the status it came from (backlog when unknown). A ticket that holds a lease, or that
// is no longer running or awaiting_decision (the user or autopilot moved it), is left alone.
func (h *Hub) endDirectTicketSession(ctx context.Context, t store.Task) {
	if t.TicketID == "" || !isDirectTicketSession(t) {
		return
	}
	tk, err := h.store.GetTicket(ctx, t.TicketID)
	if err != nil || tk.Lease != nil {
		return
	}
	if tk.Status != store.TicketStatusRunning && tk.Status != store.TicketStatusAwaitingDecision {
		return
	}
	tasks, err := h.store.ListTasksByTicket(ctx, tk.ID)
	if err != nil {
		return
	}
	for _, o := range tasks {
		if o.ID != t.ID && isDirectTicketSession(o) && !protocol.IsTerminalTaskStatus(o.Status) {
			return // another session is still on it: its end moves the ticket
		}
	}
	// This run of the ticket: the direct sessions since the one that moved it to
	// running (the list is newest first, so down to that one), this one included.
	changes, from := false, ""
	for _, o := range tasks {
		if o.ID == t.ID {
			o = t
		}
		if !isDirectTicketSession(o) {
			continue
		}
		changes = changes || taskHasGitChanges(o)
		if o.TicketFrom != "" {
			from = o.TicketFrom
			break
		}
	}
	if !directTicketFrom[from] {
		from = store.TicketStatusBacklog
	}

	next, why, pulseKind := from, "without changes", ""
	switch {
	case changes:
		next, why = store.TicketStatusReview, "with changes to review"
	case t.Status == protocol.TaskStatusFailed:
		next, pulseKind = store.TicketStatusAwaitingDecision, protocol.ErrKindAgentError
	}
	updated, ok := h.setUnleasedTicketStatus(ctx, tk, next, &t, nil, pulseKind)
	if !ok {
		return
	}
	body := fmt.Sprintf("Session %s (%s) %s %s: moved to %s.", t.SID, t.Agent, directSessionEnd(t), why, updated.Status)
	_, _ = h.store.CreateTicketComment(ctx, store.TicketComment{TicketID: tk.ID, Author: "syre", Body: body, CreatedAt: time.Now().UTC()})
	h.logger.Info("direct session ended; ticket moved", "ticket_sid", tk.SID, "task_sid", t.SID, "task_status", t.Status, "ticket_status", updated.Status)
}

// isDirectTicketSession reports whether t is a direct session on its ticket: one the
// user started, or one that moved its ticket to running.
func isDirectTicketSession(t store.Task) bool {
	return t.Origin == protocol.TaskOriginDirect || t.TicketFrom != ""
}

// directSessionEnd says how a session ended, for the ticket comment.
func directSessionEnd(t store.Task) string {
	switch t.Status {
	case protocol.TaskStatusFailed:
		if t.ExitCode != nil {
			return fmt.Sprintf("failed (exit %d)", *t.ExitCode)
		}
		return "failed"
	case protocol.TaskStatusCanceled:
		return "was stopped"
	default:
		return "ended"
	}
}
