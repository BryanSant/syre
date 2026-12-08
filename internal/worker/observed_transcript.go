package worker

import (
	"context"
	"os"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
)

// Observed transcripts (SYR-XHAHC). When a browser opens an observed session's tab the
// hub asks for its transcript: the daemon reads the agent's own session file from the
// start (no copy is kept here) and, while the hub keeps renewing its watch, sends the
// session's new events as they are written.

const (
	// transcriptMaxEvents bounds a transcript reply: the latest events are kept.
	transcriptMaxEvents = 5000
	// knownSessionsMax bounds the sessions remembered for transcript requests.
	knownSessionsMax = 512
)

type transcriptWatch struct {
	s       observe.Session
	offset  int64
	seq     int64
	turn    string
	renewed time.Time
	// detail holds the tool calls whose full input was left out (SYR-3K9GB).
	detail map[string]bool
}

// remember keeps a session's location for transcript requests, also after it ends.
func (o *observedSessions) remember(s observe.Session) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.known == nil || len(o.known) >= knownSessionsMax {
		o.known = map[string]observe.Session{}
	}
	o.known[s.ID] = s
}

func (o *observedSessions) source(agent string) observe.Source {
	for _, src := range o.sources {
		if src.Agent() == agent {
			return src
		}
	}
	return nil
}

// readFrom reads s's transcript from offset to its end, numbering events after seq and
// giving each the turn of the prompt before it.
// A tool call's full input stays here (served by ToolDetail): its events are marked
// HasDetail, using and filling detail.
func (o *observedSessions) readFrom(ctx context.Context, s observe.Session, offset, seq int64, turn string, detail map[string]bool) ([]protocol.AgentChatEvent, int64, int64, string, error) {
	src := o.source(s.Agent)
	if src == nil {
		return nil, offset, seq, turn, os.ErrNotExist
	}
	info, err := os.Stat(s.Path)
	if err != nil {
		return nil, offset, seq, turn, err
	}
	s.Size = info.Size()
	var out []protocol.AgentChatEvent
	for offset < s.Size && ctx.Err() == nil {
		evs, next, err := src.Read(ctx, s, offset)
		if err != nil {
			return out, offset, seq, turn, err
		}
		for _, ev := range evs {
			if ev.Kind == protocol.EventJob || ev.Kind == protocol.EventContinued {
				continue // live activity (the jobs dock, the row), not transcript
			}
			seq++
			if ev.Kind == protocol.EventUserMessage {
				turn = ev.MessageID
			}
			ev.Seq, ev.TurnID = seq, turn
			stripToolDetail(&ev, detail)
			out = append(out, ev)
		}
		if next <= offset {
			break // a record still being written: the rest next time
		}
		offset = next
	}
	return out, offset, seq, turn, nil
}

// Transcript reads an observed session's transcript and, with watch, starts streaming
// its new events.
func (o *observedSessions) Transcript(ctx context.Context, req protocol.ObservedTranscriptRequest) protocol.ObservedTranscript {
	res := protocol.ObservedTranscript{ExternalID: req.ExternalID}
	o.mu.Lock()
	s, ok := o.conversationLocked(req.ExternalID)
	o.mu.Unlock()
	if !ok {
		res.Reason = "this machine doesn't know that session's transcript (it isn't a session syred reads, or syred restarted since it ended)"
		return res
	}
	detail := map[string]bool{}
	evs, offset, seq, turn, err := o.readFrom(ctx, s, 0, 0, "", detail)
	if err != nil && len(evs) == 0 {
		res.Reason = "the session's transcript can't be read: " + err.Error()
		return res
	}
	o.mu.Lock()
	if st := o.rowStateOf(req.ExternalID); st != nil && st.conv == s.ID && st.idle.inferred {
		// The turn syred ended for its agent (observed_idle.go), still the last.
		seq++
		evs = append(evs, inferredTurnEnd(seq, turn, st.idle.firedAt))
	}
	o.mu.Unlock()
	res.Available = true
	if len(evs) > transcriptMaxEvents {
		evs, res.Truncated = evs[len(evs)-transcriptMaxEvents:], true
	}
	res.Events = evs
	if req.Watch {
		o.mu.Lock()
		if o.watches == nil {
			o.watches = map[string]*transcriptWatch{}
		}
		o.watches[req.ExternalID] = &transcriptWatch{s: s, offset: offset, seq: seq, turn: turn, renewed: o.now(), detail: detail}
		o.mu.Unlock()
	}
	return res
}

// pollWatches sends the new events of watched sessions and drops lapsed watches.
func (o *observedSessions) pollWatches(ctx context.Context, send func(protocol.ObservedEvents)) {
	now := o.now()
	o.mu.Lock()
	var list []*transcriptWatch
	var ids []string
	var switched []bool
	for id, w := range o.watches {
		if now.Sub(w.renewed) > protocol.ObservedWatchTTL {
			delete(o.watches, id)
			continue
		}
		var sw bool
		if s, ok := o.conversationLocked(id); ok && s.ID != w.s.ID {
			// The row shows another conversation now (/clear, /resume): start fresh from
			// the new conversation so old messages are cleared in any open tab.
			w.s, w.offset, w.seq, w.turn, w.detail = s, 0, 0, "", map[string]bool{}
			sw = true
		}
		list = append(list, w)
		ids = append(ids, id)
		switched = append(switched, sw)
	}
	o.mu.Unlock()
	for i, w := range list {
		evs, offset, seq, turn, _ := o.readFrom(ctx, w.s, w.offset, w.seq, w.turn, w.detail)
		o.mu.Lock()
		w.offset, w.seq, w.turn = offset, seq, turn
		o.mu.Unlock()
		if (len(evs) > 0 || switched[i]) && send != nil {
			send(protocol.ObservedEvents{ExternalID: ids[i], Events: evs, Reset: switched[i]})
		}
	}
}

// stripToolDetail leaves a tool call's full input and snapshots out of a relayed event,
// marking the calls that had a full input (in detail, so their later events are marked
// too).
func stripToolDetail(ev *protocol.AgentChatEvent, detail map[string]bool) {
	if ev.Elicitation != nil && ev.Elicitation.ToolCall != nil {
		if tc, ok := ev.Elicitation.ToolCall.StripDetail(); ok {
			el := *ev.Elicitation
			el.ToolCall = tc
			ev.Elicitation = &el
		}
	}
	if ev.ToolCall == nil {
		return
	}
	full := ev.ToolCall.FullInput != ""
	tc, _ := ev.ToolCall.StripDetail()
	if full && detail != nil {
		detail[tc.ID] = true
	}
	if full || detail[tc.ID] {
		if tc == ev.ToolCall {
			cp := *tc
			tc = &cp
		}
		tc.HasDetail = true
	}
	ev.ToolCall = tc
}

// ToolDetail reads one tool call's full input from an observed session's own file.
func (o *observedSessions) ToolDetail(ctx context.Context, req protocol.ObservedToolDetailRequest) protocol.ObservedToolDetail {
	o.mu.Lock()
	s, ok := o.conversationLocked(req.ExternalID)
	o.mu.Unlock()
	if !ok {
		return protocol.ObservedToolDetail{Reason: "this machine doesn't know that session (it isn't a session syred reads, or syred restarted since it ended)"}
	}
	src := o.source(s.Agent)
	if src == nil || req.CallID == "" {
		return protocol.ObservedToolDetail{Reason: "no such tool call"}
	}
	info, err := os.Stat(s.Path)
	if err != nil {
		return protocol.ObservedToolDetail{Reason: "the session's file can't be read: " + err.Error()}
	}
	s.Size = info.Size()
	for offset := int64(0); offset < s.Size && ctx.Err() == nil; {
		evs, next, err := src.Read(ctx, s, offset)
		if err != nil {
			break
		}
		for _, ev := range evs {
			if tc := ev.ToolCall; tc != nil && tc.ID == req.CallID && tc.FullInput != "" {
				return protocol.ObservedToolDetail{Found: true, Input: tc.FullInput, InputTruncated: tc.FullInputTruncated}
			}
		}
		if next <= offset {
			break
		}
		offset = next
	}
	return protocol.ObservedToolDetail{Reason: "no full input for that tool call"}
}
