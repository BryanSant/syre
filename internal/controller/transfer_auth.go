package controller

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	transferenc "github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/transferkey"
)

// transferPart is the Hub state of transfers: the grant signer and the execution state.
type transferPart struct {
	// transferSigner signs transfer grants; transferSignerLoad, when set, loads it on
	// first use (nil: a key for this process only).
	transferMu         sync.Mutex
	transferSigner     ed25519.PrivateKey
	transferSignerLoad func() ed25519.PrivateKey
	// xfer holds transfer execution state: relay routes and the reachability cache
	// (transfer_exec.go).
	xfer hubTransfers
}

// transferRelayMessages are the relay's control messages (handleTransferRelay).
var transferRelayMessages = []string{
	protocol.MsgTransferRelayOpen, protocol.MsgTransferRelayClose, protocol.MsgTransferRelayAck,
	protocol.MsgTransferRelayDone, protocol.MsgTransferRelayAbort,
}

// init registers the relay's control messages.
func (*transferPart) init(h *Hub) {
	for _, t := range transferRelayMessages {
		h.dispatch.Handle(t, h.onConn(h.handleTransferRelay))
	}
}

// Fleet transfer channel keys and grants (SYR-DRQAZ, docs/design/transfer-channel.md).
//
// Every syred registers its daemon public key in worker.hello; the hub keeps one per
// machine and tells every connected daemon the current set (transfer.peers), so peer
// lines follow rotations and removals. A transfer between two machines needs a grant:
// AuthorizeTransfer signs one for one sender key, one receiver and at most 10 minutes;
// RedeemTransfer spends it once. The transfer itself (probe, direct or relay, streaming)
// is SYR-M32P9, which calls EnsurePeerLine, AuthorizeTransfer and RedeemTransfer.

// Audit actions of the transfer channel.
const (
	AuditTransferKeyRegister = "transfer.key.register"
	AuditTransferKeyRotate   = "transfer.key.rotate"
	AuditTransferKeyRevoke   = "transfer.key.revoke"
	AuditTransferAuthorize   = "transfer.authorize"
	AuditTransferRedeem      = "transfer.redeem"
	AuditTransferRefused     = "transfer.refused"
	AuditTransferPeerAdd     = "transfer.peer.add"
)

// TransferGrantKeyFileName is the hub's grant signing key, next to its database.
const TransferGrantKeyFileName = "syre-transfer-grant-key"

// DefaultTransferMaxBytes caps a grant that names no size.
const DefaultTransferMaxBytes int64 = 8 << 30

// transferKey returns the grant signing key, making a key for this process when none
// was set (a hub without a database directory: grants it signs die with it).
func (h *Hub) transferKey() ed25519.PrivateKey {
	h.transferMu.Lock()
	defer h.transferMu.Unlock()
	if h.transferSigner == nil && h.transferSignerLoad != nil {
		h.transferSigner = h.transferSignerLoad()
	}
	if h.transferSigner == nil {
		_, sk, err := ed25519.GenerateKey(nil)
		if err != nil {
			panic(err) // crypto/rand never fails
		}
		h.transferSigner = sk
	}
	return h.transferSigner
}

// TransferGrantKey is the public half daemons verify grants with.
func (h *Hub) TransferGrantKey() ed25519.PublicKey {
	return h.transferKey().Public().(ed25519.PublicKey)
}

// hubTransferID is the hub id grants and peer lines carry.
func (h *Hub) hubTransferID(ctx context.Context) (string, error) {
	id, err := h.hubID(ctx)
	if err == nil && !hubkey.ValidHubID(id) {
		err = errors.New("the hub has no id")
	}
	return id, err
}

func (h *Hub) workerSID(ctx context.Context, id string) string {
	if w, err := h.store.GetWorker(ctx, id); err == nil {
		return w.SID
	}
	return ""
}

// onTransferHello registers the key a daemon sent in worker.hello and sends it the
// fleet's keys. A new or rotated key is sent to every other connected daemon too.
func (h *Hub) onTransferHello(ctx context.Context, wc *workerConn, pub string) {
	changed := false
	if strings.TrimSpace(pub) != "" {
		var err error
		changed, err = h.registerTransferKey(ctx, wc.id, pub)
		if err != nil {
			h.logger.Warn("transfer key not registered", "worker_id", wc.id, "err", err)
		}
	}
	if changed {
		h.broadcastTransferPeers(ctx)
		return
	}
	h.sendTransferPeers(ctx, wc)
}

// registerTransferKey stores workerID's daemon key. It reports whether the key is new
// or changed: a rotation revokes the machine's unspent grants (they name the old key).
func (h *Hub) registerTransferKey(ctx context.Context, workerID, pub string) (bool, error) {
	norm, err := transferkey.NormalizePublicKey(pub)
	if err != nil {
		return false, err
	}
	fp := transferkey.Fingerprint(norm)
	now := time.Now().UTC()
	prev, err := h.store.SetTransferKey(ctx, store.TransferKey{WorkerID: workerID, PublicKey: norm, Fingerprint: fp, RegisteredAt: now})
	if err != nil {
		return false, err
	}
	if prev != nil && prev.Fingerprint == fp {
		return false, nil
	}
	sid := h.workerSID(ctx, workerID)
	actx := audit.WithDefaultActor(ctx, "system", audit.SourceWS)
	if prev == nil {
		h.recordAudit(actx, store.AuditEvent{
			Action: AuditTransferKeyRegister, WorkerID: workerID, WorkerSID: sid,
			Message:  "Registered the transfer key of " + machineName(sid, workerID),
			MetaJSON: audit.Meta(map[string]any{"fingerprint": fp}),
		})
		return true, nil
	}
	n, _ := h.store.RevokeTransferGrants(ctx, workerID, "key rotated", now)
	h.recordAudit(actx, store.AuditEvent{
		Action: AuditTransferKeyRotate, WorkerID: workerID, WorkerSID: sid,
		Message:  "Rotated the transfer key of " + machineName(sid, workerID),
		MetaJSON: audit.Meta(map[string]any{"fingerprint": fp, "previous": prev.Fingerprint, "revoked_grants": n}),
	})
	return true, nil
}

func machineName(sid, id string) string {
	if sid != "" {
		return sid
	}
	return id
}

// transferPeers is the transfer.peers payload: the grant key and every machine's key.
func (h *Hub) transferPeers(ctx context.Context) (protocol.TransferPeersPayload, error) {
	hubID, err := h.hubTransferID(ctx)
	if err != nil {
		return protocol.TransferPeersPayload{}, err
	}
	keys, err := h.store.ListTransferKeys(ctx)
	if err != nil {
		return protocol.TransferPeersPayload{}, err
	}
	p := protocol.TransferPeersPayload{HubID: hubID, GrantKey: transferkey.EncodeHubKey(h.TransferGrantKey()), Peers: []protocol.TransferPeer{}}
	for _, k := range keys {
		p.Peers = append(p.Peers, protocol.TransferPeer{WorkerID: k.WorkerID, PublicKey: k.PublicKey})
	}
	return p, nil
}

func (h *Hub) sendTransferPeers(ctx context.Context, wc *workerConn) {
	p, err := h.transferPeers(ctx)
	if err != nil {
		h.logger.Warn("transfer peers not sent", "worker_id", wc.id, "err", err)
		return
	}
	h.sendWorkerJSON(wc, protocol.MsgTransferPeers, p)
}

// broadcastTransferPeers sends the fleet's keys to every connected daemon.
func (h *Hub) broadcastTransferPeers(ctx context.Context) {
	p, err := h.transferPeers(ctx)
	if err != nil {
		h.logger.Warn("transfer peers not sent", "err", err)
		return
	}
	h.mu.RLock()
	conns := make([]*workerConn, 0, len(h.workers))
	for _, wc := range h.workers {
		conns = append(conns, wc)
	}
	h.mu.RUnlock()
	for _, wc := range conns {
		h.sendWorkerJSON(wc, protocol.MsgTransferPeers, p)
	}
}

// revokeMachineTransfer forgets a removed machine's key, revokes every unspent grant
// from or to it, and tells the remaining daemons, which drop its peer lines.
func (h *Hub) revokeMachineTransfer(ctx context.Context, workerID, sid string) {
	k, kerr := h.store.GetTransferKey(ctx, workerID)
	if err := h.store.DeleteTransferKey(ctx, workerID); err != nil {
		h.logger.Warn("delete transfer key failed", "worker_id", workerID, "err", err)
	}
	n, err := h.store.RevokeTransferGrants(ctx, workerID, "machine removed", time.Now().UTC())
	if err != nil {
		h.logger.Warn("revoke transfer grants failed", "worker_id", workerID, "err", err)
	}
	if kerr == nil || n > 0 {
		h.recordAudit(ctx, store.AuditEvent{
			Action: AuditTransferKeyRevoke, WorkerID: workerID, WorkerSID: sid,
			Message:  "Revoked the transfer key of removed machine " + machineName(sid, workerID),
			MetaJSON: audit.Meta(map[string]any{"fingerprint": k.Fingerprint, "revoked_grants": n}),
		})
	}
	h.broadcastTransferPeers(ctx)
}

// TransferRequest asks for one transfer's grant.
type TransferRequest struct {
	From, To string // worker ids (or sids)
	Kind     protocol.TransferKind
	Dest     string // staging name on the receiver ("" derives one from the transfer id)
	MaxBytes int64  // 0: DefaultTransferMaxBytes
	TTL      time.Duration
}

// AuthorizeTransfer records and signs a grant letting From's current daemon key send
// one transfer to To, valid for req.TTL (at most, and by default, 10 minutes) and
// spendable once. The grant goes to both ends (transfer.expect, SYR-M32P9).
func (h *Hub) AuthorizeTransfer(ctx context.Context, req TransferRequest) (protocol.SignedTransferGrant, protocol.TransferGrant, error) {
	var none protocol.SignedTransferGrant
	from := ids.Resolve(ctx, h.store, ids.Machine, req.From)
	to := ids.Resolve(ctx, h.store, ids.Machine, req.To)
	if from == "" || to == "" || from == to {
		return none, protocol.TransferGrant{}, errors.New("a transfer needs two different machines")
	}
	if _, err := h.store.GetWorker(ctx, to); err != nil {
		return none, protocol.TransferGrant{}, fmt.Errorf("receiving machine %s: %w", req.To, err)
	}
	key, err := h.store.GetTransferKey(ctx, from)
	if err != nil {
		return none, protocol.TransferGrant{}, fmt.Errorf("sending machine %s has no registered transfer key: %w", req.From, err)
	}
	hubID, err := h.hubTransferID(ctx)
	if err != nil {
		return none, protocol.TransferGrant{}, err
	}
	ttl := req.TTL
	if ttl <= 0 || ttl > transferkey.MaxGrantTTL {
		ttl = transferkey.MaxGrantTTL
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultTransferMaxBytes
	}
	now := time.Now().UTC()
	g := protocol.TransferGrant{
		TransferID: ids.UUID(), HubID: hubID, From: from, To: to, SenderKey: key.Fingerprint,
		Kind: req.Kind, Encoding: transferenc.ForKind(req.Kind), Dest: req.Dest, MaxBytes: maxBytes,
		IssuedAt: now, NotAfter: now.Add(ttl),
	}
	if g.Dest == "" {
		g.Dest = string(g.Kind) + "-" + g.TransferID
	}
	sg, err := transferkey.Sign(h.transferKey(), g)
	if err != nil {
		return none, g, err
	}
	if err := h.store.CreateTransferGrant(ctx, store.TransferGrant{
		TransferID: g.TransferID, FromWorker: from, ToWorker: to, SenderKey: g.SenderKey,
		Kind: g.Kind, Dest: g.Dest, MaxBytes: g.MaxBytes, IssuedAt: g.IssuedAt, NotAfter: g.NotAfter,
	}); err != nil {
		return none, g, err
	}
	h.recordAudit(ctx, store.AuditEvent{
		Action: AuditTransferAuthorize, WorkerID: from, WorkerSID: h.workerSID(ctx, from),
		Message: fmt.Sprintf("Authorized a %s transfer from %s to %s", g.Kind, machineName(h.workerSID(ctx, from), from), machineName(h.workerSID(ctx, to), to)),
		MetaJSON: audit.Meta(map[string]any{
			"transfer_id": g.TransferID, "to": to, "sender_key": g.SenderKey, "kind": g.Kind,
			"encoding": g.Encoding, "dest": g.Dest, "max_bytes": g.MaxBytes, "not_after": g.NotAfter,
		}),
	})
	return sg, g, nil
}

// RedeemTransfer spends grant transferID for sender from presenting key fingerprint
// senderKey: it succeeds once, before expiry, for that sender's key only, and never for
// a revoked grant. Refusals are audited with their reason.
func (h *Hub) RedeemTransfer(ctx context.Context, transferID, from, senderKey string) (store.TransferGrant, error) {
	now := time.Now().UTC()
	g, err := h.store.RedeemTransferGrant(ctx, transferID, from, senderKey, now)
	if err == nil {
		h.recordAudit(ctx, store.AuditEvent{
			Action: AuditTransferRedeem, WorkerID: from, WorkerSID: h.workerSID(ctx, from),
			Message:  "Transfer grant used",
			MetaJSON: audit.Meta(map[string]any{"transfer_id": transferID, "to": g.ToWorker}),
		})
		return g, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return g, err
	}
	reason := errors.New("no such transfer grant")
	if rec, gerr := h.store.GetTransferGrant(ctx, transferID); gerr == nil {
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
	h.recordAudit(ctx, store.AuditEvent{
		Action: AuditTransferRefused, WorkerID: from, WorkerSID: h.workerSID(ctx, from),
		Message:  "Transfer grant refused: " + reason.Error(),
		MetaJSON: audit.Meta(map[string]any{"transfer_id": transferID, "sender_key": senderKey}),
	})
	return store.TransferGrant{}, reason
}

// EnsurePeerLine asks to's syred to allow from's current daemon key to run
// `syred receive --from=<from>` (the first transfer between a pair adds the line).
func (h *Hub) EnsurePeerLine(ctx context.Context, to, from string) error {
	key, err := h.store.GetTransferKey(ctx, from)
	if err != nil {
		return fmt.Errorf("machine %s has no registered transfer key: %w", from, err)
	}
	hubID, err := h.hubTransferID(ctx)
	if err != nil {
		return err
	}
	env, err := h.RequestWorker(ctx, to, protocol.MsgTransferPeerAdd, protocol.TransferPeerAddPayload{
		HubID: hubID, GrantKey: transferkey.EncodeHubKey(h.TransferGrantKey()),
		Peer: protocol.TransferPeer{WorkerID: from, PublicKey: key.PublicKey},
	})
	if err != nil {
		return err
	}
	res, err := protocol.DecodePayload[protocol.TransferPeerAddResult](env)
	if err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("machine %s refused the peer line: %s", to, res.Error)
	}
	if res.Changed {
		h.recordAudit(audit.WithDefaultActor(ctx, "system", audit.SourceWS), store.AuditEvent{
			Action: AuditTransferPeerAdd, WorkerID: to, WorkerSID: h.workerSID(ctx, to),
			Message:  "Allowed " + machineName(h.workerSID(ctx, from), from) + "'s transfer key to send here",
			MetaJSON: audit.Meta(map[string]any{"from": from, "fingerprint": key.Fingerprint}),
		})
	}
	return nil
}
