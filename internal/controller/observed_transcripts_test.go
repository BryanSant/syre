package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestObservedTranscriptFetchRelayAndPurge(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	// An observed session the daemon reported.
	fw.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{ExternalID: "sess-1", Agent: "claude", Cwd: "/work", Status: "working", Source: protocol.ObservedSourceTranscript})
	var taskID string
	waitFor(t, 3*time.Second, "observed task", func() bool {
		ts, _ := cs.st.ListTasks(ctx, "", "w1", 10)
		for _, tk := range ts {
			if tk.ExternalID == "sess-1" {
				taskID = tk.ID
			}
		}
		return taskID != ""
	})

	served := make(chan struct{})
	go func() {
		defer close(served)
		env := fw.expect(protocol.MsgObservedTranscript, 3*time.Second)
		req, _ := protocol.DecodePayload[protocol.ObservedTranscriptRequest](env)
		if req.ExternalID != "sess-1" || !req.Watch {
			return
		}
		fw.sendWithID(protocol.MsgObservedTranscript, env.ID, protocol.ObservedTranscript{ExternalID: "sess-1", Available: true, Events: []protocol.AgentChatEvent{
			{Seq: 1, Kind: protocol.EventUserMessage, TurnID: "u1", MessageID: "u1", Text: "fix the build"},
			{Seq: 2, Kind: protocol.EventMessage, TurnID: "u1", MessageID: "a1", Text: "On it."},
		}})
	}()
	code, raw := cs.api(t, http.MethodGet, "/api/tasks/"+taskID+"/transcript", nil)
	<-served
	var res protocol.ObservedTranscript
	if code != http.StatusOK || json.Unmarshal(raw, &res) != nil || !res.Available || len(res.Events) != 2 {
		t.Fatalf("transcript: %d %s", code, raw)
	}

	// Live events from the daemon are appended (duplicates by seq dropped).
	fw.send(protocol.MsgObservedEvents, protocol.ObservedEvents{ExternalID: "sess-1", Events: []protocol.AgentChatEvent{
		{Seq: 2, Kind: protocol.EventMessage, Text: "dup"},
		{Seq: 3, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "t1", Name: "Bash", Status: "running"}},
	}})
	waitFor(t, 3*time.Second, "live event cached", func() bool {
		cs.h.transcripts.mu.Lock()
		defer cs.h.transcripts.mu.Unlock()
		e := cs.h.transcripts.byTask[taskID]
		return e != nil && len(e.res.Events) == 3
	})
	// Served from memory while fresh: no second request to the machine.
	code, raw = cs.api(t, http.MethodGet, "/api/tasks/"+taskID+"/transcript", nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"seq":3`) {
		t.Fatalf("cached: %d %s", code, raw)
	}
	if got := fw.drain(protocol.MsgObservedTranscript, 200*time.Millisecond); len(got) != 0 {
		t.Fatal("refetched while fresh")
	}

	// Not viewed for the TTL: purged. Nothing of it was ever stored.
	if n := cs.h.purgeTranscripts(ctx, time.Now().Add(defaultObservedTranscriptTTL+time.Minute)); n != 1 {
		t.Fatalf("purged %d", n)
	}
	evs, _ := cs.st.ListEvents(ctx, taskID, 0, 100)
	for _, ev := range evs {
		if strings.Contains(ev.Message, "fix the build") || strings.Contains(ev.Message, "On it.") {
			t.Fatalf("transcript content stored: %+v", ev)
		}
	}
	chatEvs, _ := cs.st.ListChatEvents(ctx, taskID, 0, 100)
	if len(chatEvs) != 0 {
		t.Fatalf("chat events stored: %d", len(chatEvs))
	}

	// A managed (non-observed) task has no observed transcript.
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-managed", Agent: "mock", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/tasks/t-managed/transcript", nil); code != http.StatusBadRequest {
		t.Fatalf("managed: %d", code)
	}
}

// observedEnv is an observed.events message from a machine.
func observedEnv(t *testing.T, p protocol.ObservedEvents) protocol.Envelope {
	t.Helper()
	raw, err := protocol.NewEnvelope(protocol.MsgObservedEvents, "", p)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// cachedTexts lists a cached transcript's event texts, by seq.
func cachedTexts(h *Hub, taskID string) ([]string, bool) {
	h.transcripts.mu.Lock()
	defer h.transcripts.mu.Unlock()
	e := h.transcripts.byTask[taskID]
	if e == nil {
		return nil, false
	}
	var out []string
	for _, ev := range e.res.Events {
		out = append(out, strconv.FormatInt(ev.Seq, 10)+":"+ev.Text)
	}
	return out, e.res.Truncated
}

// /clear: the reset arrives in the transcript's own stream with the new conversation's
// first events, which replace the old ones (and the cut mark) in one step; the row's own
// report of the switch, landing after it, leaves them alone.
func TestObservedTranscriptResetComesWithItsEvents(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "agy-1", Agent: "agy", Cwd: "/w", Status: protocol.ChatStatusWorking, Title: "Old work",
		Source: protocol.ObservedSourceTranscript,
	})
	task, err := th.st.GetExternalTask(ctx, "w-obs", "agy-1")
	if err != nil {
		t.Fatal(err)
	}
	th.h.transcripts.mu.Lock()
	th.h.transcripts.byTask = map[string]*transcriptEntry{task.ID: {workerID: "w-obs", extID: "agy-1", taskID: task.ID,
		res: protocol.ObservedTranscript{ExternalID: "agy-1", Available: true, Truncated: true, Events: []protocol.AgentChatEvent{
			{Seq: 40, Kind: protocol.EventUserMessage, Text: "old prompt"},
			{Seq: 41, Kind: protocol.EventMessage, Text: "old reply"},
		}}, viewedAt: time.Now(), renewedAt: time.Now()}}
	th.h.transcripts.mu.Unlock()
	wc := &workerConn{id: "w-obs"}

	th.h.onObservedEvents(wc, observedEnv(t, protocol.ObservedEvents{ExternalID: "agy-1", Reset: true, Events: []protocol.AgentChatEvent{
		{Seq: 1, Kind: protocol.EventUserMessage, Text: "new prompt"},
	}}))
	if got, cut := cachedTexts(th.h, task.ID); strings.Join(got, "|") != "1:new prompt" || cut {
		t.Fatalf("after the reset: %v (cut %v); want only the new conversation's event", got, cut)
	}
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "agy-1", Agent: "agy", Cwd: "/w", Status: protocol.ChatStatusWorking, Reset: true,
		Activity: protocol.ActivityNew, Source: protocol.ObservedSourceTranscript,
	})
	th.h.onObservedEvents(wc, observedEnv(t, protocol.ObservedEvents{ExternalID: "agy-1", Events: []protocol.AgentChatEvent{
		{Seq: 1, Kind: protocol.EventUserMessage, Text: "dup"},
		{Seq: 2, Kind: protocol.EventMessage, Text: "new reply"},
	}}))
	if got, _ := cachedTexts(th.h, task.ID); strings.Join(got, "|") != "1:new prompt|2:new reply" {
		t.Fatalf("after the row's report and the next events: %v", got)
	}
	if cleared, _ := th.st.GetExternalTask(ctx, "w-obs", "agy-1"); cleared.Title != "" {
		t.Fatalf("the row's title after /clear = %q", cleared.Title)
	}
}

// Appends, resets, views and purges of one cached transcript run at once (run with -race).
func TestObservedTranscriptCacheConcurrent(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.transcripts.mu.Lock()
	th.h.transcripts.byTask = map[string]*transcriptEntry{"t1": {workerID: "w1", extID: "e1", taskID: "t1",
		res: protocol.ObservedTranscript{ExternalID: "e1", Available: true}, viewedAt: time.Now(), renewedAt: time.Now()}}
	th.h.transcripts.mu.Unlock()
	wc := &workerConn{id: "w1"}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 200 {
				p := protocol.ObservedEvents{ExternalID: "e1", Reset: g == 0 && i%50 == 0,
					Events: []protocol.AgentChatEvent{{Seq: int64(i + 1), Kind: protocol.EventMessage, Text: "x"}}}
				th.h.onObservedEvents(wc, observedEnv(t, p))
			}
		})
	}
	wg.Go(func() {
		for range 200 {
			cachedTexts(th.h, "t1")
			th.h.purgeTranscripts(context.Background(), time.Now())
		}
	})
	wg.Wait()
	th.h.transcripts.mu.Lock()
	defer th.h.transcripts.mu.Unlock()
	evs := th.h.transcripts.byTask["t1"].res.Events
	for i := 1; i < len(evs); i++ {
		if evs[i].Seq <= evs[i-1].Seq {
			t.Fatalf("cached seqs out of order at %d: %d after %d", i, evs[i].Seq, evs[i-1].Seq)
		}
	}
}
