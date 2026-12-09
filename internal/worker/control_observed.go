package worker

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// attachObservedHandlers registers the observed-session messages: transcript and tool
// detail reads, adopting a session and releasing an adopted chat.
func (d *Daemon) attachObservedHandlers() {
	d.handlers.Handle(protocol.MsgObservedTranscript, d.recvObservedTranscript)
	d.handlers.Handle(protocol.MsgObservedToolDetail, d.recvObservedToolDetail)
	d.handlers.Handle(protocol.MsgObservedAdopt, d.recvObservedAdopt)
	d.handlers.Handle(protocol.MsgAgentChatRelease, d.recvAgentChatRelease)
}

// recvObservedTranscript answers with an observed session's transcript.
func (d *Daemon) recvObservedTranscript(_ context.Context, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.ObservedTranscriptRequest](env)
	if err != nil {
		return
	}
	reqID := env.ID
	go func() {
		res := protocol.ObservedTranscript{ExternalID: req.ExternalID, Reason: "this machine doesn't read observed sessions"}
		if d.discovery != nil && d.discovery.observed != nil {
			res = d.discovery.observed.Transcript(context.Background(), req)
		}
		d.sendJSONWithID(protocol.MsgObservedTranscript, reqID, res)
	}()
}

// recvObservedToolDetail answers with one tool call of an observed session.
func (d *Daemon) recvObservedToolDetail(_ context.Context, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.ObservedToolDetailRequest](env)
	if err != nil {
		return
	}
	reqID := env.ID
	go func() {
		res := protocol.ObservedToolDetail{Reason: "this machine doesn't read observed sessions"}
		if obs := d.observed(); obs != nil {
			res = obs.ToolDetail(context.Background(), req)
		}
		d.sendJSONWithID(protocol.MsgObservedToolDetail, reqID, res)
	}()
}

// recvObservedAdopt adopts an observed session as a chat and answers with the outcome.
func (d *Daemon) recvObservedAdopt(ctx context.Context, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.ObservedAdoptRequest](env)
	if err != nil {
		return
	}
	reqID := env.ID
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		res := d.handleObservedAdopt(ctx, req)
		d.sendJSONWithID(protocol.MsgObservedAdopt, reqID, res)
	}()
}

// recvAgentChatRelease hands an adopted chat back to its CLI and answers with resume
// hints.
func (d *Daemon) recvAgentChatRelease(ctx context.Context, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.AgentChatReleaseRequest](env)
	if err != nil {
		return
	}
	reqID := env.ID
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		res := d.handleChatRelease(ctx, req)
		d.sendJSONWithID(protocol.MsgAgentChatRelease, reqID, res)
	}()
}
