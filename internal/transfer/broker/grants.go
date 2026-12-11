package broker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	transferenc "github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/transferkey"
)

// Transfer grants (SYR-DRQAZ): a transfer between two machines needs one. Authorize
// signs one for one sender key, one receiver and at most 10 minutes; Redeem spends it
// once.

// DefaultMaxBytes caps a grant that names no size.
const DefaultMaxBytes int64 = 8 << 30

// GrantRequest asks for one transfer's grant.
type GrantRequest struct {
	From, To string // worker ids (or sids)
	Kind     protocol.TransferKind
	Encoding protocol.TransferEncoding // empty: encoding.ForKind(Kind)
	Dest     string                    // staging name on the receiver ("" derives one from the transfer id)
	MaxBytes int64                     // 0: DefaultMaxBytes
	TTL      time.Duration
}

// Authorize records and signs a grant letting From's current daemon key send one
// transfer to To, valid for req.TTL (at most, and by default, 10 minutes) and spendable
// once. The grant goes to both ends (transfer.expect, SYR-M32P9).
func (s *Service) Authorize(ctx context.Context, req GrantRequest) (protocol.SignedTransferGrant, protocol.TransferGrant, error) {
	var none protocol.SignedTransferGrant
	from := s.resolve(ctx, req.From)
	to := s.resolve(ctx, req.To)
	if from == "" || to == "" || from == to {
		return none, protocol.TransferGrant{}, errors.New("a transfer needs two different machines")
	}
	if _, err := s.st.GetWorker(ctx, to); err != nil {
		return none, protocol.TransferGrant{}, fmt.Errorf("receiving machine %s: %w", req.To, err)
	}
	key, err := s.st.GetTransferKey(ctx, from)
	if err != nil {
		return none, protocol.TransferGrant{}, fmt.Errorf("sending machine %s has no registered transfer key: %w", req.From, err)
	}
	hubID, err := s.hubID(ctx)
	if err != nil {
		return none, protocol.TransferGrant{}, err
	}
	g := newGrant(req, hubID, from, to, key.Fingerprint)
	sg, err := transferkey.Sign(s.signingKey(), g)
	if err != nil {
		return none, g, err
	}
	if err := s.st.CreateTransferGrant(ctx, store.TransferGrant{
		TransferID: g.TransferID, FromWorker: from, ToWorker: to, SenderKey: g.SenderKey,
		Kind: g.Kind, Dest: g.Dest, MaxBytes: g.MaxBytes, IssuedAt: g.IssuedAt, NotAfter: g.NotAfter,
	}); err != nil {
		return none, g, err
	}
	s.audit.Record(ctx, store.AuditEvent{
		Action: AuditAuthorize, WorkerID: from, WorkerSID: s.sid(ctx, from),
		Message: fmt.Sprintf("Authorized a %s transfer from %s to %s", g.Kind, s.name(ctx, from), s.name(ctx, to)),
		MetaJSON: audit.Meta(map[string]any{
			"transfer_id": g.TransferID, "to": to, "sender_key": g.SenderKey, "kind": g.Kind,
			"encoding": g.Encoding, "dest": g.Dest, "max_bytes": g.MaxBytes, "not_after": g.NotAfter,
		}),
	})
	return sg, g, nil
}

// newGrant is the unsigned grant req asks for, from from's key senderKey to to, with
// the TTL and size capped and a staging name derived when req names none.
func newGrant(req GrantRequest, hubID, from, to, senderKey string) protocol.TransferGrant {
	ttl := req.TTL
	if ttl <= 0 || ttl > transferkey.MaxGrantTTL {
		ttl = transferkey.MaxGrantTTL
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	enc := req.Encoding
	if !transferenc.Valid(enc) {
		enc = transferenc.ForKind(req.Kind)
	}
	now := time.Now().UTC()
	g := protocol.TransferGrant{
		TransferID: ids.UUID(), HubID: hubID, From: from, To: to, SenderKey: senderKey,
		Kind: req.Kind, Encoding: enc, Dest: req.Dest, MaxBytes: maxBytes,
		IssuedAt: now, NotAfter: now.Add(ttl),
	}
	if g.Dest == "" {
		g.Dest = string(g.Kind) + "-" + g.TransferID
	}
	return g
}

// Redeem spends grant transferID for sender from presenting key fingerprint senderKey:
// it succeeds once, before expiry, for that sender's key only, and never for a revoked
// grant. Refusals are audited with their reason.
func (s *Service) Redeem(ctx context.Context, transferID, from, senderKey string) (store.TransferGrant, error) {
	now := time.Now().UTC()
	g, err := s.st.RedeemTransferGrant(ctx, transferID, from, senderKey, now)
	if err == nil {
		s.audit.Record(ctx, store.AuditEvent{
			Action: AuditRedeem, WorkerID: from, WorkerSID: s.sid(ctx, from),
			Message:  "Transfer grant used",
			MetaJSON: audit.Meta(map[string]any{"transfer_id": transferID, "to": g.ToWorker}),
		})
		return g, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return g, err
	}
	reason := s.refusal(ctx, transferID, from, senderKey, now)
	s.audit.Record(ctx, store.AuditEvent{
		Action: AuditRefused, WorkerID: from, WorkerSID: s.sid(ctx, from),
		Message:  "Transfer grant refused: " + reason.Error(),
		MetaJSON: audit.Meta(map[string]any{"transfer_id": transferID, "sender_key": senderKey}),
	})
	return store.TransferGrant{}, reason
}

// refusal is why grant transferID could not be spent by from with senderKey at now.
func (s *Service) refusal(ctx context.Context, transferID, from, senderKey string, now time.Time) error {
	reason := errors.New("no such transfer grant")
	if rec, gerr := s.st.GetTransferGrant(ctx, transferID); gerr == nil {
		switch {
		case rec.RevokedAt != nil:
			reason = fmt.Errorf("the grant was revoked (%s)", rec.RevokedReason)
		case rec.UsedAt != nil:
			reason = transferkey.ErrUsed
		case !now.Before(rec.NotAfter):
			reason = transferkey.ErrExpired
		case rec.FromWorker != from:
			reason = transferkey.ErrWrongSender
		case rec.SenderKey != senderKey:
			reason = transferkey.ErrWrongKey
		}
	}
	return reason
}
