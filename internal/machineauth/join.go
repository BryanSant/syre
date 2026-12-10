package machineauth

import (
	"context"
	"errors"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/store"
	"github.com/google/uuid"
)

// JoinRequest is what `syred join` sends to trade a join code for a credential.
type JoinRequest struct {
	Code      string `json:"code"`
	WorkerID  string `json:"worker_id"`
	Name      string `json:"name"`
	HostGroup string `json:"host_group"`
	Hostname  string `json:"hostname"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
}

// JoinResponse carries the machine's new credential (the only time it is sent).
type JoinResponse struct {
	Credential string `json:"credential"`
	WorkerID   string `json:"worker_id"`
	WorkerSID  string `json:"worker_sid"`
	Name       string `json:"name"`
}

var (
	// ErrBadJoinCode: the code is malformed, unknown, used or expired. It counts as a
	// failed attempt.
	ErrBadJoinCode = errors.New("invalid or expired join code")
	// ErrBadWorkerID: the joining machine's id is not syred's UUID identity.
	ErrBadWorkerID = hubapi.NewError(hubapi.Invalid, "worker_id must be syred's UUID identity")
	// ErrInstalledMachine: the hub installed the machine (on itself, over SSH); it has
	// its credential from the hub, not from a join code.
	ErrInstalledMachine = hubapi.NewError(hubapi.Conflict, "the hub installed this machine; it does not join with a code")
	// ErrHasCredential: the machine holds an active credential; a join code cannot take
	// over an identity.
	ErrHasCredential = hubapi.NewError(hubapi.Conflict, "this machine already has a credential; revoke it in Fleet first")
)

// JoinThrottledError: too many joins failed, from the client or fleet-wide; the next
// may be tried after Wait.
type JoinThrottledError struct{ Wait time.Duration }

func (*JoinThrottledError) Error() string {
	return "too many failed join attempts; try again later"
}

// JoinAttempt is one join from a client: the rate-limiter slots it holds until End.
type JoinAttempt struct {
	s    *Service
	ip   string
	peer *auth.LoginAttempt
	all  *auth.LoginAttempt
}

// BeginJoin takes a join's slots in the per-client and fleet-wide limiters for the
// client at ip, or returns a *JoinThrottledError when either is locked out. A join is
// unauthenticated (the code is the credential), so failures are rate-limited per client
// and fleet-wide.
func (s *Service) BeginJoin(ip string) (*JoinAttempt, error) {
	peer, wait := s.joinIP.Begin(ip)
	var all *auth.LoginAttempt
	if peer != nil {
		if all, wait = s.joinAll.Begin("*"); all == nil {
			peer.End()
		}
	}
	if peer == nil || all == nil {
		return nil, &JoinThrottledError{Wait: wait}
	}
	return &JoinAttempt{s: s, ip: ip, peer: peer, all: all}, nil
}

// End releases the attempt's slots.
func (a *JoinAttempt) End() {
	a.peer.End()
	a.all.End()
}

// Join trades req's code for a credential for req's machine, recording a machine the
// hub did not know.
func (a *JoinAttempt) Join(ctx context.Context, req JoinRequest) (JoinResponse, error) {
	ctx = audit.WithActor(ctx, "syred join", audit.SourceREST)
	norm, ok := auth.NormalizeJoinCode(req.Code)
	if !ok {
		return JoinResponse{}, a.fail(ctx, req, "malformed code")
	}
	if u, err := uuid.Parse(req.WorkerID); err != nil || u.String() != req.WorkerID {
		return JoinResponse{}, ErrBadWorkerID
	}
	row, known, err := a.existing(ctx, req)
	if err != nil {
		return JoinResponse{}, err
	}
	sec, jc, cred, now, err := a.redeem(ctx, req, norm)
	if err != nil {
		return JoinResponse{}, err
	}
	a.peer.Succeed()
	return a.finish(ctx, req, row, known, sec, jc, cred, now)
}

// fail records a refused join as a failed attempt: it counts against both limiters, is
// logged and audited; it returns ErrBadJoinCode.
func (a *JoinAttempt) fail(ctx context.Context, req JoinRequest, why string) error {
	a.peer.Fail()
	a.all.Fail()
	a.s.logger.Warn("machine join refused", "ip", a.ip, "why", why)
	a.s.audit.Record(ctx, store.AuditEvent{
		Action: AuditJoinFailed, WorkerID: req.WorkerID,
		Message:  "Refused a machine join: " + why,
		MetaJSON: audit.Meta(map[string]any{"ip": a.ip, "name": req.Name}),
	})
	return ErrBadJoinCode
}

// existing loads the joining machine's record, if the hub knows it, and refuses a
// machine the hub installed.
func (a *JoinAttempt) existing(ctx context.Context, req JoinRequest) (row store.Worker, known bool, err error) {
	row, err = a.s.store.GetWorker(ctx, req.WorkerID)
	known = err == nil
	switch {
	case known && row.Launch != store.LaunchManual:
		return row, known, ErrInstalledMachine
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return row, known, err
	}
	return row, known, nil
}

// redeem redeems the code and mints the machine's credential. The check that the
// machine holds no active credential (a join code cannot take over an identity: revoke
// it first), the code's redemption and the mint are one transaction, so two joins
// cannot both pass the check and a failed mint leaves the code usable.
func (a *JoinAttempt) redeem(ctx context.Context, req JoinRequest, norm string) (auth.MachineSecret, store.MachineJoinCode, store.MachineCredential, time.Time, error) {
	sec, err := auth.NewMachineSecret()
	if err != nil {
		return sec, store.MachineJoinCode{}, store.MachineCredential{}, time.Time{}, err
	}
	now := a.s.clock()
	jc, cred, err := a.s.store.JoinMachine(ctx, auth.JoinCodeHash(norm), now,
		store.MachineCredential{WorkerID: req.WorkerID, Source: store.MachineCredJoin, CreatedAt: now}, sec.Hash)
	switch {
	case errors.Is(err, store.ErrMachineHasCredential):
		return sec, jc, cred, now, ErrHasCredential
	case errors.Is(err, store.ErrNotFound):
		return sec, jc, cred, now, a.fail(ctx, req, "unknown, used or expired code")
	case err != nil:
		return sec, jc, cred, now, err
	}
	return sec, jc, cred, now, nil
}

// finish records a machine the hub did not know, audits the join and returns the
// credential.
func (a *JoinAttempt) finish(ctx context.Context, req JoinRequest, row store.Worker, known bool, sec auth.MachineSecret, jc store.MachineJoinCode, cred store.MachineCredential, now time.Time) (JoinResponse, error) {
	s := a.s
	if !known {
		name := cleanLabel(req.Name, cleanLabel(req.Hostname, "machine"))
		var err error
		row, err = s.store.EnsureWorker(ctx, store.Worker{
			ID: req.WorkerID, Name: name, HostGroup: cleanLabel(req.HostGroup, name),
			OS: cleanLabel(req.OS, ""), Arch: cleanLabel(req.Arch, ""), Launch: store.LaunchManual,
		})
		if err != nil {
			// No machine to hold it: the credential must not stay active.
			_ = s.store.RevokeMachineCredential(context.WithoutCancel(ctx), cred.ID, "the machine could not be recorded", now)
			return JoinResponse{}, err
		}
	}
	s.Forget(ctx, row.ID)
	s.auditCredMint(ctx, row.ID, cred)
	tok := auth.FormatMachineCredential(cred.ID, sec.Secret)
	s.hub.MarkSetupCompleted(ctx)
	s.audit.Record(ctx, store.AuditEvent{
		Action: AuditJoin, WorkerID: row.ID, WorkerSID: row.SID,
		Message:  "Machine " + row.Name + " joined with a code",
		MetaJSON: audit.Meta(map[string]any{"ip": a.ip, "credential": cred.SID, "join_code_id": jc.ID}),
	})
	s.logger.Info("machine joined", "worker", row.SID, "name", row.Name)
	s.hub.BroadcastMachine(ctx, row.ID)
	return JoinResponse{Credential: tok, WorkerID: row.ID, WorkerSID: row.SID, Name: row.Name}, nil
}
