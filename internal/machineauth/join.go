package machineauth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/store"
	"github.com/google/uuid"
)

// JoinRequest is POST /api/machines/join, sent by `syred join`.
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

const errBadJoinCode = "invalid or expired join code"

// joinAttempt is one POST /api/machines/join: who sent it, the rate-limiter slots it
// holds, and what it asked for.
type joinAttempt struct {
	s    *Service
	w    http.ResponseWriter
	ctx  context.Context
	ip   string
	peer *auth.LoginAttempt
	all  *auth.LoginAttempt
	req  JoinRequest
	// now is when the code was redeemed.
	now time.Time
}

// HandleJoin trades a join code for a credential. It is unauthenticated (the code is
// the credential), so failures are rate-limited per client and fleet-wide.
func (s *Service) HandleJoin(w http.ResponseWriter, r *http.Request) {
	a, ok := s.beginJoin(w, r)
	if !ok {
		return
	}
	defer a.peer.End()
	defer a.all.End()
	if !hubapi.DecodeJSON(w, r, &a.req) {
		return
	}
	norm, ok := auth.NormalizeJoinCode(a.req.Code)
	if !ok {
		a.fail(http.StatusUnauthorized, errBadJoinCode, "malformed code")
		return
	}
	if u, err := uuid.Parse(a.req.WorkerID); err != nil || u.String() != a.req.WorkerID {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "worker_id must be syred's UUID identity"})
		return
	}
	row, known, ok := a.existing()
	if !ok {
		return
	}
	sec, jc, cred, ok := a.redeem(norm)
	if !ok {
		return
	}
	a.peer.Succeed()
	a.finish(row, known, sec, jc, cred)
}

// beginJoin takes a join's slots in the per-client and fleet-wide limiters, or
// answers 429 when either is locked out.
func (s *Service) beginJoin(w http.ResponseWriter, r *http.Request) (*joinAttempt, bool) {
	ctx := audit.WithActor(r.Context(), "syred join", audit.SourceREST)
	ip := auth.ClientIP(r)
	peer, wait := s.joinIP.Begin(ip)
	var all *auth.LoginAttempt
	if peer != nil {
		if all, wait = s.joinAll.Begin("*"); all == nil {
			peer.End()
		}
	}
	if peer == nil || all == nil {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		hubapi.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed join attempts; try again later"})
		return nil, false
	}
	return &joinAttempt{s: s, w: w, ctx: ctx, ip: ip, peer: peer, all: all}, true
}

// fail refuses the join as a failed attempt: it counts against both limiters, is
// logged and audited, and answers status with msg.
func (a *joinAttempt) fail(status int, msg, why string) {
	a.peer.Fail()
	a.all.Fail()
	a.s.logger.Warn("machine join refused", "ip", a.ip, "why", why)
	a.s.audit.Record(a.ctx, store.AuditEvent{
		Action: AuditJoinFailed, WorkerID: a.req.WorkerID,
		Message:  "Refused a machine join: " + why,
		MetaJSON: audit.Meta(map[string]any{"ip": a.ip, "name": a.req.Name}),
	})
	hubapi.WriteJSON(a.w, status, map[string]string{"error": msg})
}

// existing loads the joining machine's record, if the hub knows it, and refuses a
// machine the hub installed (on itself, over SSH): it has its credential from the hub,
// not from a join code.
func (a *joinAttempt) existing() (row store.Worker, known, ok bool) {
	row, err := a.s.store.GetWorker(a.ctx, a.req.WorkerID)
	known = err == nil
	switch {
	case known && row.Launch != store.LaunchManual:
		hubapi.WriteJSON(a.w, http.StatusConflict, map[string]string{"error": "the hub installed this machine; it does not join with a code"})
		return row, known, false
	case err != nil && !errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(a.w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return row, known, false
	}
	return row, known, true
}

// redeem redeems the code and mints the machine's credential. The check that the
// machine holds no active credential (a join code cannot take over an identity: revoke
// it first), the code's redemption and the mint are one transaction, so two joins
// cannot both pass the check and a failed mint leaves the code usable.
func (a *joinAttempt) redeem(norm string) (auth.MachineSecret, store.MachineJoinCode, store.MachineCredential, bool) {
	sec, err := auth.NewMachineSecret()
	if err != nil {
		hubapi.WriteJSON(a.w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return sec, store.MachineJoinCode{}, store.MachineCredential{}, false
	}
	a.now = a.s.clock()
	jc, cred, err := a.s.store.JoinMachine(a.ctx, auth.JoinCodeHash(norm), a.now,
		store.MachineCredential{WorkerID: a.req.WorkerID, Source: store.MachineCredJoin, CreatedAt: a.now}, sec.Hash)
	switch {
	case errors.Is(err, store.ErrMachineHasCredential):
		hubapi.WriteJSON(a.w, http.StatusConflict, map[string]string{"error": "this machine already has a credential; revoke it in Fleet first"})
		return sec, jc, cred, false
	case errors.Is(err, store.ErrNotFound):
		a.fail(http.StatusUnauthorized, errBadJoinCode, "unknown, used or expired code")
		return sec, jc, cred, false
	case err != nil:
		hubapi.WriteJSON(a.w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return sec, jc, cred, false
	}
	return sec, jc, cred, true
}

// finish records a machine the hub did not know, audits the join and answers with
// the credential.
func (a *joinAttempt) finish(row store.Worker, known bool, sec auth.MachineSecret, jc store.MachineJoinCode, cred store.MachineCredential) {
	s, ctx := a.s, a.ctx
	if !known {
		name := cleanLabel(a.req.Name, cleanLabel(a.req.Hostname, "machine"))
		var err error
		row, err = s.store.EnsureWorker(ctx, store.Worker{
			ID: a.req.WorkerID, Name: name, HostGroup: cleanLabel(a.req.HostGroup, name),
			OS: cleanLabel(a.req.OS, ""), Arch: cleanLabel(a.req.Arch, ""), Launch: store.LaunchManual,
		})
		if err != nil {
			// No machine to hold it: the credential must not stay active.
			_ = s.store.RevokeMachineCredential(context.WithoutCancel(ctx), cred.ID, "the machine could not be recorded", a.now)
			hubapi.WriteJSON(a.w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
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
	hubapi.WriteJSON(a.w, http.StatusOK, JoinResponse{Credential: tok, WorkerID: row.ID, WorkerSID: row.SID, Name: row.Name})
}
