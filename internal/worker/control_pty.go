package worker

import (
	"context"

	"github.com/BryanSant/syre/internal/protocol"
)

// attachPtyHandlers registers the terminal messages: subscribe, unsubscribe, resize and
// scrollback. A terminal is a task's or, failing that, a sign-in's.
func (d *Daemon) attachPtyHandlers() {
	d.handlers.Handle(protocol.MsgPtySubscribe, d.recvPtySubscribe)
	d.handlers.Handle(protocol.MsgPtyUnsubscribe, d.recvPtyUnsubscribe)
	d.handlers.Handle(protocol.MsgPtyResize, d.recvPtyResize)
	d.handlers.Handle(protocol.MsgPtyScrollback, d.recvPtyScrollback)
}

// recvPtySubscribe starts streaming a task's (else a sign-in's) terminal output.
func (d *Daemon) recvPtySubscribe(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PtySubscribePayload](env)
	if err != nil {
		return
	}
	if !d.runner.SubscribePty(p.TaskID) && d.login != nil {
		d.login.SubscribePty(p.TaskID)
	}
}

// recvPtyUnsubscribe stops streaming a terminal's output.
func (d *Daemon) recvPtyUnsubscribe(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PtyUnsubscribePayload](env)
	if err != nil {
		return
	}
	d.runner.UnsubscribePty(p.TaskID)
	if d.login != nil {
		d.login.UnsubscribePty(p.TaskID)
	}
}

// recvPtyResize resizes a task's (else a sign-in's) terminal.
func (d *Daemon) recvPtyResize(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PtyResizePayload](env)
	if err != nil {
		return
	}
	if err := d.runner.ResizePty(p.TaskID, p.Cols, p.Rows); err != nil && d.login != nil {
		_ = d.login.ResizePty(p.TaskID, p.Cols, p.Rows) // neither a task's nor a sign-in's: it already ended
	}
}

// recvPtyScrollback answers with a range of a task terminal's scrollback.
func (d *Daemon) recvPtyScrollback(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PtyScrollbackRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.PtyScrollbackRequest) {
		d.sendJSONWithID(protocol.MsgPtyScrollback, reqID, d.runner.ScrollbackRange(req))
	}(env.ID, p)
}
