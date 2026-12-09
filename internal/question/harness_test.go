package question

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// newTestService is a Service on a real store with no machines, chats that take no turns
// and browsers that hear nothing: enough for what reads and writes questions only.
func newTestService(t *testing.T) (*Service, *sqlite.SQLiteStore) {
	t.Helper()
	st, err := sqlitetest.Open(t.Context(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := New(Deps{
		Store: st, Links: noLinks{}, Chats: &fakeChats{}, Timeline: nopTimeline{}, Updates: nopUpdates{},
		Activity: nopActivity{}, Accounts: noAccounts{}, Work: nopWork{}, Orchestrators: noOrchestrators{},
		Background: syncBackground{}, Lifetime: t.Context(),
	})
	t.Cleanup(s.Close)
	return s, st
}

// newTestChat stores an agent chat titled title.
func newTestChat(t *testing.T, st *sqlite.SQLiteStore, title string) store.ChatSession {
	t.Helper()
	sid, err := st.NewSID(t.Context(), ids.Chat)
	if err != nil {
		t.Fatal(err)
	}
	cs := store.ChatSession{ID: ids.UUID(), SID: sid, Title: title, Backend: store.ChatBackendAgent,
		Status: protocol.ChatStatusIdle, ProjectID: store.DefaultProjectID}
	if err := st.CreateChatSession(t.Context(), cs); err != nil {
		t.Fatal(err)
	}
	return cs
}

type noLinks struct{}

func (noLinks) Linked(string) bool { return false }
func (noLinks) Request(context.Context, string, string, any) (protocol.Envelope, error) {
	return protocol.Envelope{}, fleet.ErrNoLink
}
func (noLinks) Label(_ context.Context, machine string) string { return machine }
func (noLinks) Send(string, string, any) error                 { return fleet.ErrNoLink }

type fakeChats struct {
	mu  sync.Mutex
	rts map[string]*fakeRuntime
}

func (*fakeChats) Send(context.Context, store.ChatSession, hubchat.SendRequest) error {
	return fleet.ErrNoLink
}
func (*fakeChats) Emit(_ context.Context, _ string, ev protocol.AgentChatEvent, _ hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	return ev, true
}
func (*fakeChats) TurnIdle(store.ChatSession) bool                   { return false }
func (*fakeChats) ResolveTarget(context.Context, *store.ChatSession) {}
func (*fakeChats) RecordTransition(context.Context, store.ChatSession, protocol.ChatStatus, store.Cause) {
}
func (c *fakeChats) Runtime(chatID string) Runtime {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rts == nil {
		c.rts = map[string]*fakeRuntime{}
	}
	rt := c.rts[chatID]
	if rt == nil {
		rt = &fakeRuntime{asks: map[string]*PendingAsk{}}
		c.rts[chatID] = rt
	}
	return rt
}
func (*fakeChats) Forget(string) {}

type fakeRuntime struct {
	mu   sync.Mutex
	asks map[string]*PendingAsk
}

func (r *fakeRuntime) Locked(fn func(RuntimeState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(RuntimeState{Asks: r.asks})
}

type nopTimeline struct{}

func (nopTimeline) Record(_ context.Context, e store.FleetEvent) store.FleetEvent { return e }

type nopUpdates struct{}

func (nopUpdates) Broadcast(protocol.FleetKind, any) {}

type nopActivity struct{}

func (nopActivity) Set(protocol.SessionActivity) {}

type noAccounts struct{}

func (noAccounts) Lookup(context.Context, string, string, string) (protocol.AgentAccount, bool) {
	return protocol.AgentAccount{}, false
}
func (noAccounts) Fleet(context.Context) []protocol.AgentAccount { return nil }

type nopWork struct{}

func (nopWork) ChatIssueID(context.Context, store.ChatSession) string { return "" }
func (nopWork) InitNotesCursor(context.Context, *store.ChatSession)   {}
func (nopWork) FlushDecompositionChecks(context.Context, string)      {}

type noOrchestrators struct{}

func (noOrchestrators) Current(context.Context) (store.ChatSession, bool) {
	return store.ChatSession{}, false
}
func (noOrchestrators) All(context.Context) []store.ChatSession { return nil }
func (noOrchestrators) Start(context.Context) (store.ChatSession, error) {
	return store.ChatSession{}, ErrNoOrchestratorStarter
}

// syncBackground runs background work inline.
type syncBackground struct{}

func (syncBackground) Go(fn func(ctx context.Context)) bool {
	fn(context.Background())
	return true
}
