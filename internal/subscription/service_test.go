package subscription

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/fleet/fleettest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// rig is a Service on a real SQLite store and fakes of the hub.
type rig struct {
	s     *Service
	st    store.Store
	fleet *fleettest.Fleet
	m     *fakeMachines
}

// newRig builds a Service with a secret box over a fresh database.
func newRig(t *testing.T) *rig {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	box, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{st: st, fleet: fleettest.New(), m: &fakeMachines{}}
	r.s = New(Deps{
		Store:               st,
		Box:                 func() *secrets.Box { return box },
		Links:               r.fleet,
		Machines:            r.m,
		Updates:             nopUpdates{},
		Audit:               nopAudit{},
		Timeline:            nopTimeline{},
		Background:          nopBackground{},
		Policy:              nopPolicy{},
		Push:                nopPush{},
		OnAccountsChanged:   func(context.Context) {},
		OnSubscriptionAdded: func(context.Context) {},
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	r.s.Register(r.fleet)
	return r
}

// fakeMachines is the connected machines' open chats as a test sets them.
type fakeMachines struct {
	mu   sync.Mutex
	open map[string][]string
}

func (*fakeMachines) AnyLinked() string                 { return "" }
func (*fakeMachines) ChatAgents(string) map[string]bool { return nil }
func (*fakeMachines) HubMachine() func(store.Worker) bool {
	return func(store.Worker) bool { return false }
}
func (*fakeMachines) Resolve(_ context.Context, ref string) string { return ref }
func (m *fakeMachines) OpenChats() map[string][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.open
}

type nopUpdates struct{}

func (nopUpdates) Broadcast(protocol.FleetKind, any) {}

type nopAudit struct{}

func (nopAudit) Record(context.Context, store.AuditEvent) {}

type nopTimeline struct{}

func (nopTimeline) Record(_ context.Context, e store.FleetEvent) store.FleetEvent { return e }

// nopBackground runs nothing: the tests assign keepers themselves.
type nopBackground struct{}

func (nopBackground) Go(func(context.Context)) bool { return false }

type nopPolicy struct{}

func (nopPolicy) WritesConfirm(context.Context) bool            { return false }
func (nopPolicy) OrchestratorCause(context.Context) store.Cause { return store.Cause{} }

type nopPush struct{}

func (nopPush) CredentialExpired(string, string, string, string) {}
