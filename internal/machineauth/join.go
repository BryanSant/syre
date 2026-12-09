package machineauth

import (
	"context"
	"errors"
	"net/http"
	"strconv"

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

// HandleJoin trades a join code for a credential. It is unauthenticated (the code is
// the credential), so failures are rate-limited per client and fleet-wide.
func (s *Service) HandleJoin(w http.ResponseWriter, r *http.Request) {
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
		return
	}
	defer peer.End()
	defer all.End()
	var req JoinRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	fail := func(status int, msg, why string) {
		peer.Fail()
		all.Fail()
		s.logger.Warn("machine join refused", "ip", ip, "why", why)
		s.audit.Record(ctx, store.AuditEvent{
			Action: AuditJoinFailed, WorkerID: req.WorkerID,
			Message:  "Refused a machine join: " + why,
			MetaJSON: audit.Meta(map[string]any{"ip": ip, "name": req.Name}),
		})
		hubapi.WriteJSON(w, status, map[string]string{"error": msg})
	}
	norm, ok := auth.NormalizeJoinCode(req.Code)
	if !ok {
		fail(http.StatusUnauthorized, errBadJoinCode, "malformed code")
		return
	}
	if u, err := uuid.Parse(req.WorkerID); err != nil || u.String() != req.WorkerID {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "worker_id must be syred's UUID identity"})
		return
	}
	name := cleanLabel(req.Name, cleanLabel(req.Hostname, "machine"))
	hostGroup := cleanLabel(req.HostGroup, name)

	// A machine the hub installed (on itself, over SSH) has its credential from the hub,
	// not from a join code.
	row, err := s.store.GetWorker(ctx, req.WorkerID)
	known := err == nil
	switch {
	case known && row.Launch != store.LaunchManual:
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "the hub installed this machine; it does not join with a code"})
		return
	case err != nil && !errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// The check that the machine holds no active credential (a join code cannot take
	// over an identity: revoke it first), the code's redemption and the mint are one
	// transaction, so two joins cannot both pass the check and a failed mint leaves the
	// code usable.
	sec, err := auth.NewMachineSecret()
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	now := s.clock()
	jc, cred, err := s.store.JoinMachine(ctx, auth.JoinCodeHash(norm), now,
		store.MachineCredential{WorkerID: req.WorkerID, Source: store.MachineCredJoin, CreatedAt: now}, sec.Hash)
	switch {
	case errors.Is(err, store.ErrMachineHasCredential):
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "this machine already has a credential; revoke it in Fleet first"})
		return
	case errors.Is(err, store.ErrNotFound):
		fail(http.StatusUnauthorized, errBadJoinCode, "unknown, used or expired code")
		return
	case err != nil:
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	peer.Succeed()

	if !known {
		row, err = s.store.EnsureWorker(ctx, store.Worker{
			ID: req.WorkerID, Name: name, HostGroup: hostGroup,
			OS: cleanLabel(req.OS, ""), Arch: cleanLabel(req.Arch, ""), Launch: store.LaunchManual,
		})
		if err != nil {
			// No machine to hold it: the credential must not stay active.
			_ = s.store.RevokeMachineCredential(context.WithoutCancel(ctx), cred.ID, "the machine could not be recorded", now)
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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
		MetaJSON: audit.Meta(map[string]any{"ip": ip, "credential": cred.SID, "join_code_id": jc.ID}),
	})
	s.logger.Info("machine joined", "worker", row.SID, "name", row.Name)
	s.hub.BroadcastMachine(ctx, row.ID)
	hubapi.WriteJSON(w, http.StatusOK, JoinResponse{Credential: tok, WorkerID: row.ID, WorkerSID: row.SID, Name: row.Name})
}
