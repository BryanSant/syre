// Package broker is the hub's side of the fleet transfer channel (SYR-DRQAZ, SYR-M32P9,
// docs/design/transfer-channel.md): the daemons' transfer keys and the hub's signed
// grants, the reachability probe, file moves between machines (direct ssh with the hub
// relay as the fallback) and the relay itself.
//
// It is a hub core package (docs/design/modules.md, "Core packages"): it reaches the
// machines through Links, the store through Store and the audit log through Audit, which
// the controller's wire_transfer.go provides. Its REST routes are brokerhttp.
package broker

import (
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Audit actions of the transfer channel.
const (
	AuditKeyRegister = "transfer.key.register"
	AuditKeyRotate   = "transfer.key.rotate"
	AuditKeyRevoke   = "transfer.key.revoke"
	AuditAuthorize   = "transfer.authorize"
	AuditRedeem      = "transfer.redeem"
	AuditRefused     = "transfer.refused"
	AuditPeerAdd     = "transfer.peer.add"
	AuditComplete    = "transfer.complete"
	AuditFailed      = "transfer.failed"
	AuditProbe       = "transfer.probe"
)

// GrantKeyFileName is the hub's grant signing key, next to its database.
const GrantKeyFileName = "syre-transfer-grant-key"

// Store is what the broker reads and writes: machines, their transfer keys and the
// grants. store.Store satisfies it.
type Store interface {
	ids.Resolver
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	SetTransferKey(ctx context.Context, k store.TransferKey) (*store.TransferKey, error)
	GetTransferKey(ctx context.Context, workerID string) (store.TransferKey, error)
	ListTransferKeys(ctx context.Context) ([]store.TransferKey, error)
	DeleteTransferKey(ctx context.Context, workerID string) error
	CreateTransferGrant(ctx context.Context, g store.TransferGrant) error
	GetTransferGrant(ctx context.Context, id string) (store.TransferGrant, error)
	RedeemTransferGrant(ctx context.Context, id, fromWorker, senderKey string, at time.Time) (store.TransferGrant, error)
	RevokeTransferGrants(ctx context.Context, workerID, reason string, at time.Time) (int, error)
}

// Links is the machines' links as the broker uses them.
type Links interface {
	fleet.Links
	// Send queues a message for machine's current link without waiting.
	Send(machine, msgType string, payload any) error
	// SendOn queues a message on link without waiting.
	SendOn(link fleet.Link, msgType string, payload any) error
	// Current lists the current link of every linked machine.
	Current() []fleet.Link
	// Forward queues a binary frame for machine's current link, waiting for room until
	// ctx ends.
	Forward(ctx context.Context, machine string, frame []byte) error
	// ForwardJSON queues a message for machine's current link, waiting for room until
	// ctx ends.
	ForwardJSON(ctx context.Context, machine, msgType string, payload any) error
	// Hostname is the hostname machine's current link reported in its hello ("" when it
	// has no link).
	Hostname(machine string) string
}

// Audit is the hub's audit log; the actor comes from ctx.
type Audit interface {
	Record(ctx context.Context, e store.AuditEvent)
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a tracked goroutine; false (fn not run) once the hub is stopping.
	Go(fn func(ctx context.Context)) bool
}

// Deps is what New needs.
type Deps struct {
	Store      Store
	Links      Links
	Audit      Audit
	Background Background
	// HubID is the hub's id, which grants and peer lines carry.
	HubID func(ctx context.Context) (string, error)
	// LoadSigner loads the grant signing key on first use; nil, or a nil key, makes a key
	// for this process only.
	LoadSigner func() ed25519.PrivateKey
	// KnownHosts is the host key lines the hub trusts for an ssh target (nil:
	// SystemKnownHosts).
	KnownHosts func(ctx context.Context, target string) []string
	Logger     *slog.Logger
}

// Service is the transfer broker: the grant signer and the execution state.
type Service struct {
	st         Store
	links      Links
	audit      Audit
	bg         Background
	hubIDFn    func(ctx context.Context) (string, error)
	knownHosts func(ctx context.Context, target string) []string
	logger     *slog.Logger

	// signer signs transfer grants; loadSigner, when set, loads it on first use.
	signerMu   sync.Mutex
	signer     ed25519.PrivateKey
	loadSigner func() ed25519.PrivateKey

	// mu guards relays and probes.
	mu     sync.Mutex
	relays map[string]*relayRoute // grant transfer id
	probes map[[2]string]probeEntry
}

// New returns the broker over deps.
func New(d Deps) *Service {
	s := &Service{st: d.Store, links: d.Links, audit: d.Audit, bg: d.Background, hubIDFn: d.HubID,
		knownHosts: d.KnownHosts, logger: d.Logger, loadSigner: d.LoadSigner}
	if s.knownHosts == nil {
		s.knownHosts = SystemKnownHosts
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	return s
}

// signingKey returns the grant signing key, making a key for this process when none
// was set (a hub without a database directory: grants it signs die with it).
func (s *Service) signingKey() ed25519.PrivateKey {
	s.signerMu.Lock()
	defer s.signerMu.Unlock()
	if s.signer == nil && s.loadSigner != nil {
		s.signer = s.loadSigner()
	}
	if s.signer == nil {
		_, sk, err := ed25519.GenerateKey(nil)
		if err != nil {
			panic(err) // crypto/rand never fails
		}
		s.signer = sk
	}
	return s.signer
}

// GrantKey is the public half daemons verify grants with.
func (s *Service) GrantKey() ed25519.PublicKey {
	return s.signingKey().Public().(ed25519.PublicKey)
}

// hubID is the hub id grants and peer lines carry.
func (s *Service) hubID(ctx context.Context) (string, error) {
	id, err := s.hubIDFn(ctx)
	if err == nil && !hubkey.ValidHubID(id) {
		err = errors.New("the hub has no id")
	}
	return id, err
}

// resolve is the machine id ref names (its id or sid).
func (s *Service) resolve(ctx context.Context, ref string) string {
	return ids.Resolve(ctx, s.st, ids.Machine, ref)
}

// sid is machine id's sid ("" when it has no record).
func (s *Service) sid(ctx context.Context, id string) string {
	if w, err := s.st.GetWorker(ctx, id); err == nil {
		return w.SID
	}
	return ""
}

// name is machine id as audit messages name it: its sid, else its id.
func (s *Service) name(ctx context.Context, id string) string {
	return machineName(s.sid(ctx, id), id)
}

// machineName is sid, else id.
func machineName(sid, id string) string {
	if sid != "" {
		return sid
	}
	return id
}

// request sends msgType to machine and decodes its answer as T, waiting at most timeout.
func request[T any](ctx context.Context, s *Service, machine, msgType string, payload any, timeout time.Duration) (T, error) {
	var zero T
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env, err := s.links.Request(rctx, machine, msgType, payload)
	if err != nil {
		return zero, err
	}
	return protocol.DecodePayload[T](env)
}
