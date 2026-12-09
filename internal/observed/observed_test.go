package observed

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleet/fleettest"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// fakeStore holds tasks and settings; chats are not used by these tests.
type fakeStore struct {
	mu       sync.Mutex
	tasks    map[string]store.Task
	settings map[string]string
}

func (f *fakeStore) GetTask(_ context.Context, id string) (store.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[id]
	if !ok {
		return store.Task{}, store.ErrNotFound
	}
	return t, nil
}

func (f *fakeStore) GetExternalTask(context.Context, string, string) (store.Task, error) {
	return store.Task{}, store.ErrNotFound
}

func (f *fakeStore) GetChatSession(context.Context, string) (store.ChatSession, error) {
	return store.ChatSession{}, store.ErrNotFound
}

func (f *fakeStore) CreateChatSession(context.Context, store.ChatSession) error {
	return errors.New("not in these tests")
}

func (f *fakeStore) GetSetting(_ context.Context, key string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.settings[key]
	return v, ok, nil
}

func (f *fakeStore) NewSID(context.Context, ids.Kind) (string, error) { return "", nil }

// fakeBrowsers records the messages relayed to browsers.
type fakeBrowsers struct {
	mu   sync.Mutex
	json []protocol.ObservedEvents
}

func (b *fakeBrowsers) Broadcast(protocol.FleetKind, any) {}

func (b *fakeBrowsers) BroadcastJSON(_ string, payload any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := payload.(protocol.ObservedEvents); ok {
		b.json = append(b.json, p)
	}
}

// newTestService returns a service on fakes with one observed task, t1 (session e1 on
// machine w1).
func newTestService(t *testing.T) (*Service, *fleettest.Fleet, *fakeStore, *fakeBrowsers) {
	t.Helper()
	st := &fakeStore{
		tasks: map[string]store.Task{
			"t1": {ID: "t1", WorkerID: "w1", ExternalID: "e1", Origin: protocol.TaskOriginExternal},
			"tm": {ID: "tm", WorkerID: "w1"},
		},
		settings: map[string]string{},
	}
	f := fleettest.New()
	b := &fakeBrowsers{}
	return New(Deps{Store: st, Links: f, Browsers: b, Lifetime: t.Context()}), f, st, b
}

// answerTranscript makes the machine answer a transcript request with evs.
func answerTranscript(t *testing.T, f *fleettest.Fleet, evs ...protocol.AgentChatEvent) {
	t.Helper()
	f.Answer(func(s fleettest.Sent) (protocol.Envelope, error) {
		raw, err := protocol.NewEnvelope(s.Type, "", protocol.ObservedTranscript{ExternalID: "e1", Available: true, Events: evs})
		if err != nil {
			return protocol.Envelope{}, err
		}
		return protocol.DecodeEnvelope(raw)
	})
}

// eventsEnv is an observed.events message.
func eventsEnv(t *testing.T, p protocol.ObservedEvents) protocol.Envelope {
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

// A transcript is fetched once, then served from memory while fresh; live events are
// appended (by seq) and relayed with the task's id; a reset replaces them; a managed
// task has none; an entry not viewed for the TTL is purged.
func TestTranscriptFetchRelayResetPurge(t *testing.T) {
	t.Parallel()
	s, f, st, b := newTestService(t)
	ctx := context.Background()
	answerTranscript(t, f, protocol.AgentChatEvent{Seq: 1, Kind: protocol.EventMessage, Text: "a"})
	if res, err := s.Transcript(ctx, "t1"); err != nil || len(res.Events) != 1 {
		t.Fatalf("first view: %+v %v", res, err)
	}
	s.OnEvents(ctx, fleet.Link{Machine: "w1"}, eventsEnv(t, protocol.ObservedEvents{ExternalID: "e1", Events: []protocol.AgentChatEvent{
		{Seq: 1, Kind: protocol.EventMessage, Text: "dup"},
		{Seq: 2, Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "tc", FullInput: "x"}},
	}}))
	s.OnEvents(ctx, fleet.Link{Machine: "w2"}, eventsEnv(t, protocol.ObservedEvents{ExternalID: "e1", Events: []protocol.AgentChatEvent{{Seq: 9}}}))
	res, err := s.Transcript(ctx, "t1")
	if err != nil || len(res.Events) != 2 || res.Events[1].ToolCall.FullInput != "" || !res.Events[1].ToolCall.HasDetail {
		t.Fatalf("after live events: %+v %v", res, err)
	}
	if n := len(f.TakeType(protocol.MsgObservedTranscript)); n != 1 {
		t.Fatalf("machine asked %d times; want once", n)
	}
	if len(b.json) != 1 || b.json[0].TaskID != "t1" {
		t.Fatalf("relayed: %+v", b.json)
	}
	s.OnEvents(ctx, fleet.Link{Machine: "w1"}, eventsEnv(t, protocol.ObservedEvents{ExternalID: "e1", Reset: true, Events: []protocol.AgentChatEvent{{Seq: 1, Text: "new"}}}))
	if res, _ := s.Transcript(ctx, "t1"); len(res.Events) != 1 || res.Events[0].Text != "new" {
		t.Fatalf("after reset: %+v", res.Events)
	}
	if _, err := s.Transcript(ctx, "tm"); !errors.Is(err, ErrNotObserved) {
		t.Fatalf("managed task: %v", err)
	}
	st.settings[transcriptTTLSetting] = "5"
	if n := s.PurgeTranscripts(ctx, time.Now().Add(time.Minute)); n != 0 {
		t.Fatalf("purged %d within the TTL", n)
	}
	if n := s.PurgeTranscripts(ctx, time.Now().Add(6*time.Minute)); n != 1 {
		t.Fatalf("purged %d after the 5 minute TTL", n)
	}
}

// A machine that is not linked has no transcript to give; the reason says why.
func TestTranscriptOfflineMachine(t *testing.T) {
	t.Parallel()
	s, f, _, _ := newTestService(t)
	f.SetOffline("w1", true)
	res, err := s.Transcript(context.Background(), "t1")
	if err != nil || res.Available || res.Reason != "box-w1 isn't connected, so its sessions' transcripts can't be read now" {
		t.Fatalf("offline: %+v %v", res, err)
	}
}

// Appends, resets, views and purges of one cached transcript run at once (run with -race).
func TestTranscriptCacheConcurrent(t *testing.T) {
	t.Parallel()
	s, _, _, _ := newTestService(t)
	s.transcripts.byTask = map[string]*transcriptEntry{"t1": {workerID: "w1", extID: "e1", taskID: "t1",
		res: protocol.ObservedTranscript{ExternalID: "e1", Available: true}, viewedAt: time.Now(), renewedAt: time.Now()}}
	link := fleet.Link{Machine: "w1"}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 200 {
				p := protocol.ObservedEvents{ExternalID: "e1", Reset: g == 0 && i%50 == 0,
					Events: []protocol.AgentChatEvent{{Seq: int64(i + 1), Kind: protocol.EventMessage, Text: "x"}}}
				s.OnEvents(context.Background(), link, eventsEnv(t, p))
			}
		})
	}
	wg.Go(func() {
		for range 200 {
			_, _ = s.Transcript(context.Background(), "t1")
			s.PurgeTranscripts(context.Background(), time.Now())
		}
	})
	wg.Wait()
	s.transcripts.mu.Lock()
	defer s.transcripts.mu.Unlock()
	evs := s.transcripts.byTask["t1"].res.Events
	for i := 1; i < len(evs); i++ {
		if evs[i].Seq <= evs[i-1].Seq {
			t.Fatalf("cached seqs out of order at %d: %d after %d", i, evs[i].Seq, evs[i-1].Seq)
		}
	}
}

// Ports come fresh from the machine and are cached; when it cannot answer, the last
// list it sent (unsolicited or asked for) answers; forgetting a machine drops it.
func TestPortsFreshThenCached(t *testing.T) {
	t.Parallel()
	s, f, _, _ := newTestService(t)
	ctx := context.Background()
	f.Answer(func(sent fleettest.Sent) (protocol.Envelope, error) {
		raw, err := protocol.NewEnvelope(protocol.MsgWorkerPorts, "", protocol.WorkerPortsPayload{Ports: []protocol.ListeningPort{{Port: 5173}}})
		if err != nil {
			return protocol.Envelope{}, err
		}
		return protocol.DecodeEnvelope(raw)
	})
	if p, fresh, err := s.Ports(ctx, "w1"); err != nil || !fresh || len(p.Ports) != 1 || p.Ports[0].Port != 5173 {
		t.Fatalf("fresh: %+v %v %v", p, fresh, err)
	}
	s.OnPorts(ctx, fleet.Link{Machine: "w1"}, func() protocol.Envelope {
		raw, _ := protocol.NewEnvelope(protocol.MsgWorkerPorts, "", protocol.WorkerPortsPayload{Ports: []protocol.ListeningPort{{Port: 8080}}})
		env, _ := protocol.DecodeEnvelope(raw)
		return env
	}())
	f.Answer(func(fleettest.Sent) (protocol.Envelope, error) { return protocol.Envelope{}, fleet.ErrNoLink })
	if p, fresh, err := s.Ports(ctx, "w1"); err != nil || fresh || len(p.Ports) != 1 || p.Ports[0].Port != 8080 {
		t.Fatalf("cached: %+v %v %v", p, fresh, err)
	}
	s.ForgetPorts("w1")
	if _, _, err := s.Ports(ctx, "w1"); !errors.Is(err, fleet.ErrNoLink) {
		t.Fatalf("forgotten: %v", err)
	}
}

func TestFallbackCLIResumeHint(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ agent, sid, cwd, want string }{
		{"claude", "s1", "/w d", "cd '/w d' && claude --resume s1"},
		{"Codex", "s1", "", "codex resume s1"},
		{"pi", "s1", "/w", ""},
		{"claude", " ", "/w", ""},
	} {
		if got := fallbackCLIResumeHint(c.agent, c.sid, c.cwd); got != c.want {
			t.Errorf("fallbackCLIResumeHint(%q, %q, %q) = %q, want %q", c.agent, c.sid, c.cwd, got, c.want)
		}
	}
}
