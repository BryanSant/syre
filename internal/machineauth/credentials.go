package machineauth

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Bound is the machine a worker connection belongs to: the one its /ws/worker
// credential was issued to, or the one the hub attached to (via ssh or local).
type Bound struct {
	WorkerID string
	CredID   string
	CredSID  string
	Via      string
	// Removed is set for a credential of a machine removed while offline: the
	// connection only gets 4001 (removal.go).
	Removed *PendingRemoval
}

type boundKey struct{}

// WithBound returns ctx carrying b.
func WithBound(ctx context.Context, b Bound) context.Context {
	return context.WithValue(ctx, boundKey{}, b)
}

// BoundFrom is the machine ctx's connection is bound to, if any.
func BoundFrom(ctx context.Context) (Bound, bool) {
	b, ok := ctx.Value(boundKey{}).(Bound)
	return b, ok
}

// Authenticate checks a /ws/worker upgrade's credential. With --no-auth every
// connection is accepted unbound; otherwise the bearer must be an active credential,
// and the connection is bound to its machine.
func (s *Service) Authenticate(r *http.Request) (Bound, bool) {
	if s.hub.NoAuth() {
		return Bound{}, true
	}
	return s.AuthenticateToken(r.Context(), auth.BearerToken(r))
}

// AuthenticateToken checks a machine credential (the bearer of /ws/worker, the
// password of a git request).
func (s *Service) AuthenticateToken(ctx context.Context, tok string) (Bound, bool) {
	credID, secret, ok := auth.ParseMachineCredential(tok)
	if !ok {
		return Bound{}, false
	}
	cred, hash, err := s.store.GetMachineCredential(ctx, credID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.logger.Warn("machine credential lookup failed", "err", err)
			return Bound{}, false
		}
		if rec, ok := s.removedMachineCred(ctx, credID, secret); ok {
			return Bound{WorkerID: rec.WorkerID, Removed: &rec}, true
		}
		return Bound{}, false
	}
	if !auth.VerifyMachineSecret(secret, hash) || cred.RevokedAt != nil {
		return Bound{}, false
	}
	if err := s.store.TouchMachineCredential(ctx, cred.ID, s.clock()); err != nil {
		s.logger.Warn("record credential use failed", "credential", cred.SID, "err", err)
	}
	return Bound{WorkerID: cred.WorkerID, CredID: cred.ID, CredSID: cred.SID}, true
}

// Mint creates a credential for workerID and returns the bearer string to hand to
// that machine (it is never stored or logged).
func (s *Service) Mint(ctx context.Context, workerID, source string) (string, store.MachineCredential, error) {
	sec, err := auth.NewMachineSecret()
	if err != nil {
		return "", store.MachineCredential{}, err
	}
	cred, err := s.store.CreateMachineCredential(ctx, store.MachineCredential{
		WorkerID: workerID, Source: source, CreatedAt: s.clock(),
	}, sec.Hash)
	if err != nil {
		return "", store.MachineCredential{}, err
	}
	s.auditCredMint(ctx, workerID, cred)
	return auth.FormatMachineCredential(cred.ID, sec.Secret), cred, nil
}

// Revoke revokes the credential id for reason, as of now.
func (s *Service) Revoke(ctx context.Context, id, reason string) error {
	return s.store.RevokeMachineCredential(ctx, id, reason, s.clock())
}

// auditCredMint records that cred was issued to workerID.
func (s *Service) auditCredMint(ctx context.Context, workerID string, cred store.MachineCredential) {
	s.audit.Record(ctx, store.AuditEvent{
		Action: AuditCredMint, WorkerID: workerID, WorkerSID: s.hub.MachineSID(ctx, workerID),
		Message:  "Issued machine credential " + cred.SID + " (" + cred.Source + ")",
		MetaJSON: audit.Meta(map[string]any{"credential": cred.SID, "source": cred.Source}),
	})
}

// RevokeAndDisconnect revokes every credential of workerID and closes its connection
// with WSCloseCredentialRevoked, so it stays out until it re-joins.
func (s *Service) RevokeAndDisconnect(ctx context.Context, workerID, reason string) (int, error) {
	n, err := s.store.RevokeMachineCredentials(ctx, workerID, "", reason, s.clock())
	if err != nil {
		return 0, err
	}
	s.links.DisconnectWith(workerID, protocol.WSCloseCredentialRevoked, "machine credential revoked")
	return n, nil
}

// rotateMachine retires the credentials of a machine that joined by hand: they are
// revoked, it is disconnected, and it needs a new join code. Machines the hub installs
// itself (launch local/ssh) are skipped, as are machines with no credential that are
// not connected (ok false).
func (s *Service) rotateMachine(ctx context.Context, w store.Worker) (fleetapi.CredentialRotation, bool) {
	if w.Launch == store.LaunchLocal || w.Launch == store.LaunchSSH {
		return fleetapi.CredentialRotation{}, false
	}
	res := fleetapi.CredentialRotation{WorkerID: w.ID, WorkerSID: w.SID, Name: w.Name, Action: fleetapi.RotationRevoked, NeedsJoin: true}
	creds, err := s.store.ListMachineCredentials(ctx, w.ID)
	if err != nil {
		res.Action, res.NeedsJoin, res.Error = fleetapi.RotationFailed, false, err.Error()
		return res, true
	}
	active := slices.ContainsFunc(creds, func(c store.MachineCredential) bool { return c.RevokedAt == nil })
	if !active && !s.links.Linked(w.ID) {
		return fleetapi.CredentialRotation{}, false
	}
	if _, err := s.RevokeAndDisconnect(ctx, w.ID, "rotated"); err != nil {
		res.Action, res.NeedsJoin, res.Error = fleetapi.RotationFailed, false, err.Error()
	}
	return res, true
}

// rotateMachines rotates the credentials of every manually joined machine (or only of
// workerID).
func (s *Service) rotateMachines(ctx context.Context, workerID string) (fleetapi.RotationResponse, error) {
	var workers []store.Worker
	if workerID != "" {
		w, err := s.store.GetWorker(ctx, workerID)
		if err != nil {
			return fleetapi.RotationResponse{}, err
		}
		workers = []store.Worker{w}
	} else {
		all, err := s.store.ListWorkers(ctx)
		if err != nil {
			return fleetapi.RotationResponse{}, err
		}
		workers = all
	}
	out := fleetapi.RotationResponse{Results: []fleetapi.CredentialRotation{}}
	for _, w := range workers {
		res, ok := s.rotateMachine(ctx, w)
		if !ok {
			continue
		}
		s.audit.Record(ctx, store.AuditEvent{
			Action: AuditCredRotate, WorkerID: w.ID, WorkerSID: w.SID,
			Message:  rotationMessage(res),
			MetaJSON: audit.Meta(map[string]any{"action": res.Action, "error": res.Error}),
		})
		out.Results = append(out.Results, res)
		if res.Action == fleetapi.RotationFailed {
			out.Failed++
		} else {
			out.NeedsJoin++
		}
	}
	slices.SortFunc(out.Results, func(a, b fleetapi.CredentialRotation) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out, nil
}

// rotationMessage is the audit message of one machine's rotation.
func rotationMessage(r fleetapi.CredentialRotation) string {
	name := cmp.Or(r.Name, r.WorkerID)
	switch r.Action {
	case fleetapi.RotationRevoked:
		return "Revoked the credential of " + name + "; it needs a new join code"
	case fleetapi.RotationFailed:
		return "Rotating the credential of " + name + " failed: " + r.Error
	}
	return "Rotated the credential of " + name
}
