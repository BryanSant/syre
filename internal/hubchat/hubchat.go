// Package hubchat holds the types of the hub's agent chat runtime that the hub's core
// packages pass to it: a turn to send a chat (SendRequest, also the browser's chat.send)
// and the options of an event emitted into a chat (EmitOpts). It has types only; the
// hub's kernel adapters take them (internal/controller/kernel.go).
package hubchat

import (
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/store"
)

// SendRequest is one turn sent to an agent chat.
type SendRequest struct {
	SessionID   string   `json:"session_id"`
	Content     string   `json:"content"`
	Attachments []string `json:"attachments,omitempty"`
	// TurnID is the client's id for this turn (it shows the prompt optimistically and
	// replaces it when the recorded user_message with the same turn id arrives).
	TurnID string `json:"turn_id,omitempty"`
}

// EmitOpts are the options of an event emitted into a chat.
type EmitOpts struct {
	// FromWorker is the link the event arrived on (the zero Link: the hub made it). The
	// hub de-duplicates by the event's worker seq on that link and maps its times onto
	// the hub's clock.
	FromWorker fleet.Link
	// Update mutates the session alongside the event's own state changes.
	Update func(*store.ChatSession)
	// Cause attributes a status change the event makes (default: derived from the event).
	Cause *store.Cause
}

// NotePrefix starts a note Syre adds to an agent's prompt: the hub's event notes, a
// question's answer, a stall nudge and an update's interrupt note all carry it, and the
// sessions and the mock engine look for it.
const NotePrefix = "[Syre]"

// FromMachine reports whether the event arrived from a machine.
func (o EmitOpts) FromMachine() bool { return o.FromWorker != fleet.Link{} }
