package observed

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Observed transcripts (SYR-XHAHC, SYR-XAMF6). The transcript of a session started
// outside Syre stays in the agent's own files on its machine. When a browser opens the
// session's tab the hub fetches it from the daemon, keeps it in memory, and relays the
// daemon's live events to browsers while someone keeps viewing it. Nothing of it is
// written to the database: an entry not viewed for the TTL (30 minutes by default,
// setting observed_transcript_ttl_minutes) is purged.

const (
	transcriptTTLSetting = "observed_transcript_ttl_minutes"
	defaultTranscriptTTL = 30 * time.Minute
	// transcriptRenewEvery renews the daemon's watch while a tab stays open (well within
	// protocol.ObservedWatchTTL).
	transcriptRenewEvery   = 2 * time.Minute
	transcriptFetchTimeout = 15 * time.Second
	// eventsCap bounds a cached transcript in memory.
	eventsCap = 5000
)

type transcriptEntry struct {
	workerID, extID, taskID string
	res                     protocol.ObservedTranscript
	viewedAt, renewedAt     time.Time
}

type transcriptCache struct {
	mu     sync.Mutex
	byTask map[string]*transcriptEntry
}

// ErrNotObserved is Transcript's error for a task that is not an observed session.
var ErrNotObserved = errors.New("not an observed session: its transcript is the session's own view")

// Transcript returns an observed task's transcript, fetching it from its machine when
// not cached (or renewing the machine's watch while it is viewed).
func (s *Service) Transcript(ctx context.Context, taskID string) (protocol.ObservedTranscript, error) {
	t, err := s.d.Store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.ObservedTranscript{}, err
	}
	if t.Origin != protocol.TaskOriginExternal || t.ExternalID == "" {
		return protocol.ObservedTranscript{}, ErrNotObserved
	}
	now := time.Now()
	s.transcripts.mu.Lock()
	e := s.transcripts.byTask[t.ID]
	if e != nil {
		e.viewedAt = now
	}
	fresh := e != nil && e.res.Available && now.Sub(e.renewedAt) < transcriptRenewEvery
	var cached protocol.ObservedTranscript
	if e != nil {
		cached = e.res
	}
	s.transcripts.mu.Unlock()
	if fresh {
		return cached, nil
	}
	res, err := s.fetchTranscript(ctx, t, true)
	if err != nil {
		if e != nil && cached.Available {
			return cached, nil // keep showing what we have; the next view retries
		}
		return protocol.ObservedTranscript{ExternalID: t.ExternalID, Reason: err.Error()}, nil
	}
	s.transcripts.mu.Lock()
	if s.transcripts.byTask == nil {
		s.transcripts.byTask = map[string]*transcriptEntry{}
	}
	s.transcripts.byTask[t.ID] = &transcriptEntry{workerID: t.WorkerID, extID: t.ExternalID, taskID: t.ID, res: res, viewedAt: now, renewedAt: now}
	s.transcripts.mu.Unlock()
	return res, nil
}

// transcriptSnapshot is t's transcript as it stands, for a session about to be adopted:
// the cached copy while its watch is fresh, else read from its machine without starting
// a watch (and not cached), else a stale cached copy. ok is false when none is available.
func (s *Service) transcriptSnapshot(ctx context.Context, t store.Task) (protocol.ObservedTranscript, bool) {
	s.transcripts.mu.Lock()
	var cached protocol.ObservedTranscript
	fresh := false
	if e := s.transcripts.byTask[t.ID]; e != nil {
		cached = e.res
		fresh = time.Since(e.renewedAt) < transcriptRenewEvery
	}
	s.transcripts.mu.Unlock()
	if fresh && cached.Available {
		return cached, true
	}
	if res, err := s.fetchTranscript(ctx, t, false); err == nil && res.Available {
		return res, true
	}
	return cached, cached.Available
}

// fetchTranscript asks t's machine for its transcript; watch starts (or renews) its watch.
func (s *Service) fetchTranscript(ctx context.Context, t store.Task, watch bool) (protocol.ObservedTranscript, error) {
	if !s.d.Links.Linked(t.WorkerID) {
		return protocol.ObservedTranscript{}, errors.New(s.d.Links.Label(ctx, t.WorkerID) + " isn't connected, so its sessions' transcripts can't be read now")
	}
	rctx, cancel := context.WithTimeout(ctx, transcriptFetchTimeout)
	defer cancel()
	env, err := s.d.Links.Request(rctx, t.WorkerID, protocol.MsgObservedTranscript, protocol.ObservedTranscriptRequest{ExternalID: t.ExternalID, Watch: watch})
	if err != nil {
		return protocol.ObservedTranscript{}, err
	}
	res, err := protocol.DecodePayload[protocol.ObservedTranscript](env)
	StripDetail(res.Events)
	return res, err
}

// forgetTranscript drops taskID's cached transcript.
func (s *Service) forgetTranscript(taskID string) {
	s.transcripts.mu.Lock()
	delete(s.transcripts.byTask, taskID)
	s.transcripts.mu.Unlock()
}

// StripDetail keeps tool call detail out of relayed observed events (the daemon already
// leaves it out; this guards browsers against one that doesn't).
func StripDetail(evs []protocol.AgentChatEvent) {
	for i := range evs {
		if evs[i].ToolCall != nil {
			if tc, had := evs[i].ToolCall.StripDetail(); had {
				tc.HasDetail = true
				evs[i].ToolCall = tc
			}
		}
		if el := evs[i].Elicitation; el != nil && el.ToolCall != nil {
			if tc, had := el.ToolCall.StripDetail(); had {
				cp := *el
				cp.ToolCall = tc
				evs[i].Elicitation = &cp
			}
		}
	}
}

// OnEvents handles observed.events: it relays a watched session's new events to
// browsers and appends them to the cached transcript. A reset (the row moved to another
// conversation: /clear, /resume) replaces the cached events with the new conversation's,
// which come in the same message: the transcript is reset only here, in order with its
// events, never by the session's own report, which could land after them and drop them.
func (s *Service) OnEvents(_ context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ObservedEvents](env)
	if err != nil || (!p.Reset && len(p.Events) == 0) {
		return
	}
	StripDetail(p.Events)
	s.transcripts.mu.Lock()
	var taskID string
	for _, e := range s.transcripts.byTask {
		if e.workerID != from.Machine || e.extID != p.ExternalID {
			continue
		}
		taskID = e.taskID
		e.appendEvents(p)
	}
	s.transcripts.mu.Unlock()
	if taskID == "" {
		return // nobody views it (any more)
	}
	p.TaskID = taskID
	s.d.Browsers.BroadcastJSON(protocol.MsgObservedEvents, p)
}

// appendEvents applies p to the cached transcript: a reset first, then the events newer
// than the last one cached, then the cap.
func (e *transcriptEntry) appendEvents(p protocol.ObservedEvents) {
	if p.Reset {
		e.res.Events = nil
		e.res.Truncated = false
	}
	last := int64(0)
	if n := len(e.res.Events); n > 0 {
		last = e.res.Events[n-1].Seq
	}
	for _, ev := range p.Events {
		if ev.Seq > last {
			e.res.Events = append(e.res.Events, ev)
		}
	}
	if n := len(e.res.Events); n > 2*eventsCap {
		e.res.Events, e.res.Truncated = e.res.Events[n-eventsCap:], true
	}
}

// PurgeTranscripts forgets transcripts not viewed within the TTL and returns how many.
func (s *Service) PurgeTranscripts(ctx context.Context, now time.Time) int {
	ttl := defaultTranscriptTTL
	if raw, _, err := s.d.Store.GetSetting(ctx, transcriptTTLSetting); err == nil {
		if m, err := strconv.Atoi(raw); err == nil && m >= 1 && m <= 24*60 {
			ttl = time.Duration(m) * time.Minute
		}
	}
	s.transcripts.mu.Lock()
	defer s.transcripts.mu.Unlock()
	n := 0
	for id, e := range s.transcripts.byTask {
		if now.Sub(e.viewedAt) > ttl {
			delete(s.transcripts.byTask, id)
			n++
		}
	}
	return n
}
