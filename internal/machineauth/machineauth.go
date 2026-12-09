// Package machineauth is the hub's per-machine credentials (SYR-RK9YD), their rotation
// (SYR-W1YRP), the join codes a manual machine trades for one, and the uninstall of
// removed machines (SYR-AV0YT).
//
// Every syred authenticates /ws/worker with its own credential, bound to its machine:
// the hub maps the credential to a worker id and refuses a worker.hello for any other
// identity, so one machine cannot impersonate another. Credentials reach machines
// without anyone copying them:
//
//   - a manual machine trades a short-lived, single-use join code for one
//     (`syred join <hub> <code>`, POST /api/machines/join);
//   - machines the hub installs itself (its own machine, or over SSH) need none: the
//     hub attaches to them over their local socket, directly or over SSH, and SSH is
//     the auth (SYR-K1B60; see the controller's transport.go).
//
// Revoking a machine's credential, or rotating (which revokes manual machines'
// credentials so they re-join with a new code), disconnects it immediately.
// The credential check lives in one place, Service.AuthenticateToken.
//
// Only SHA-256 hashes of credential secrets and join codes are stored.
//
// It is a core package (docs/design/modules.md, "Core packages"): the controller
// builds it with New and bridges it to the hub in wire_machineauth.go.
package machineauth

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// Audit actions for machine credentials and removals.
const (
	AuditJoinCode   = "machine.join_code"
	AuditJoin       = "machine.join"
	AuditJoinFailed = "machine.join_failed"
	AuditCredMint   = "machine.credential_mint"
	AuditCredRevoke = "machine.credential_revoke"
	AuditCredRotate = "machine.credential_rotate"
	// AuditUninstall records the outcome of uninstalling syred from a removed
	// machine.
	AuditUninstall = "worker.uninstall"
)

const (
	// JoinCodeTTL is how long a join code can be redeemed.
	JoinCodeTTL = 15 * time.Minute
	// MaxActiveJoinCodes caps outstanding (unused, unexpired) join codes.
	MaxActiveJoinCodes = 20
)

// Store is what the package reads and writes in the hub's database; store.Store
// satisfies it.
type Store interface {
	ResolveID(ctx context.Context, kind ids.Kind, ref string) (string, error)
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	ListWorkers(ctx context.Context) ([]store.Worker, error)
	EnsureWorker(ctx context.Context, w store.Worker) (store.Worker, error)
	CreateMachineCredential(ctx context.Context, c store.MachineCredential, secretHash string) (store.MachineCredential, error)
	GetMachineCredential(ctx context.Context, id string) (store.MachineCredential, string, error)
	ListMachineCredentials(ctx context.Context, workerID string) ([]store.MachineCredential, error)
	TouchMachineCredential(ctx context.Context, id string, at time.Time) error
	RevokeMachineCredentials(ctx context.Context, workerID, exceptID, reason string, at time.Time) (int, error)
	RevokeMachineCredential(ctx context.Context, id, reason string, at time.Time) error
	CreateMachineJoinCode(ctx context.Context, c store.MachineJoinCode, codeHash string) (store.MachineJoinCode, error)
	GetMachineJoinCode(ctx context.Context, id string) (store.MachineJoinCode, error)
	JoinMachine(ctx context.Context, codeHash string, at time.Time, c store.MachineCredential, secretHash string) (store.MachineJoinCode, store.MachineCredential, error)
	CountActiveMachineJoinCodes(ctx context.Context, at time.Time) (int, error)
	GetSetting(ctx context.Context, key string) (value string, ok bool, err error)
	SetSettings(ctx context.Context, kv map[string]string) error
}

// Links is the machines' links: whether one is up, and closing one with a code.
type Links interface {
	Linked(machine string) bool
	// DisconnectWith closes machine's link with the WebSocket close code and reason.
	DisconnectWith(machine string, code int, reason string)
}

// Audit is the hub's audit log; the actor comes from ctx.
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Hub is what the package asks of the hub beyond links and the audit log.
type Hub interface {
	// NoAuth reports whether the hub runs with --no-auth.
	NoAuth() bool
	// PublicURL is the configured public URL ("" when unset).
	PublicURL() string
	// ListenAddr is the address the hub listens on.
	ListenAddr() string
	// MachineSID is the m- sid of machine id ("" when unknown).
	MachineSID(ctx context.Context, id string) string
	// BroadcastMachine sends the browsers machine id's current view.
	BroadcastMachine(ctx context.Context, id string)
	// MarkSetupCompleted records that first-run setup is done.
	MarkSetupCompleted(ctx context.Context)
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine tracked by the hub; false once the hub is stopping.
	Go(fn func(ctx context.Context)) bool
}

// Uninstaller runs `syred uninstall --worker <id>` on a removed hub-installed machine.
type Uninstaller interface {
	// UninstallSSH runs it over the user's SSH on target.
	UninstallSSH(ctx context.Context, target, workerID string) (string, error)
	// UninstallLocal runs it on the hub's own machine.
	UninstallLocal(ctx context.Context, workerID string) (string, error)
}

// Deps is what New needs.
type Deps struct {
	Store       Store
	Links       Links
	Audit       Audit
	Hub         Hub
	Background  Background
	Uninstaller Uninstaller
	// Now is the clock (time.Now when nil).
	Now    func() time.Time
	Logger *slog.Logger
}

// Service is the hub's machine credentials, join codes and pending removals.
type Service struct {
	store       Store
	links       Links
	audit       Audit
	hub         Hub
	background  Background
	uninstaller Uninstaller
	now         func() time.Time
	logger      *slog.Logger

	// joinIP throttles failed joins per client IP; joinAll across all clients, so a
	// distributed guess at the 40-bit codes is throttled too.
	joinIP  *auth.LoginLimiter
	joinAll *auth.LoginLimiter

	// removalMu guards the pending removals (removal.go).
	removalMu sync.Mutex
}

// New builds the Service.
func New(d Deps) *Service {
	s := &Service{
		store: d.Store, links: d.Links, audit: d.Audit, hub: d.Hub, background: d.Background,
		uninstaller: d.Uninstaller, now: d.Now, logger: d.Logger,
	}
	if s.now == nil {
		s.now = time.Now
	}
	clock := func() time.Time { return s.now() }
	s.joinIP = auth.NewLoginLimiter()
	s.joinIP.Now = clock
	s.joinAll = auth.NewLoginLimiter()
	s.joinAll.FreeAttempts = 50
	s.joinAll.MaxDelay = time.Minute
	s.joinAll.Now = clock
	return s
}

// clock is the current time in UTC.
func (s *Service) clock() time.Time { return s.now().UTC() }
