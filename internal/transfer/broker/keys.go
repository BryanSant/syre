package broker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transferkey"
)

// Fleet transfer channel keys (SYR-DRQAZ, docs/design/transfer-channel.md).
//
// Every syred registers its daemon public key in worker.hello; the hub keeps one per
// machine and tells every connected daemon the current set (transfer.peers), so peer
// lines follow rotations and removals. A transfer between two machines needs a grant
// (grants.go); the first transfer between a pair adds the receiver's peer line
// (EnsurePeerLine).

// OnHello registers the key a daemon sent in worker.hello on link and sends it the
// fleet's keys. A new or rotated key is sent to every other connected daemon too.
func (s *Service) OnHello(ctx context.Context, link fleet.Link, pub string) {
	changed := false
	if strings.TrimSpace(pub) != "" {
		var err error
		changed, err = s.RegisterKey(ctx, link.Machine, pub)
		if err != nil {
			s.logger.Warn("transfer key not registered", "worker_id", link.Machine, "err", err)
		}
	}
	if changed {
		s.broadcastPeers(ctx)
		return
	}
	s.sendPeers(ctx, link)
}

// RegisterKey stores workerID's daemon key. It reports whether the key is new or
// changed: a rotation revokes the machine's unspent grants (they name the old key).
func (s *Service) RegisterKey(ctx context.Context, workerID, pub string) (bool, error) {
	norm, err := transferkey.NormalizePublicKey(pub)
	if err != nil {
		return false, err
	}
	fp := transferkey.Fingerprint(norm)
	now := time.Now().UTC()
	prev, err := s.st.SetTransferKey(ctx, store.TransferKey{WorkerID: workerID, PublicKey: norm, Fingerprint: fp, RegisteredAt: now})
	if err != nil {
		return false, err
	}
	if prev != nil && prev.Fingerprint == fp {
		return false, nil
	}
	sid := s.sid(ctx, workerID)
	actx := audit.WithDefaultActor(ctx, "system", audit.SourceWS)
	if prev == nil {
		s.audit.Record(actx, store.AuditEvent{
			Action: AuditKeyRegister, WorkerID: workerID, WorkerSID: sid,
			Message:  "Registered the transfer key of " + machineName(sid, workerID),
			MetaJSON: audit.Meta(map[string]any{"fingerprint": fp}),
		})
		return true, nil
	}
	n, _ := s.st.RevokeTransferGrants(ctx, workerID, "key rotated", now)
	s.audit.Record(actx, store.AuditEvent{
		Action: AuditKeyRotate, WorkerID: workerID, WorkerSID: sid,
		Message:  "Rotated the transfer key of " + machineName(sid, workerID),
		MetaJSON: audit.Meta(map[string]any{"fingerprint": fp, "previous": prev.Fingerprint, "revoked_grants": n}),
	})
	return true, nil
}

// Peers is the transfer.peers payload: the grant key and every machine's key.
func (s *Service) Peers(ctx context.Context) (protocol.TransferPeersPayload, error) {
	hubID, err := s.hubID(ctx)
	if err != nil {
		return protocol.TransferPeersPayload{}, err
	}
	keys, err := s.st.ListTransferKeys(ctx)
	if err != nil {
		return protocol.TransferPeersPayload{}, err
	}
	p := protocol.TransferPeersPayload{HubID: hubID, GrantKey: transferkey.EncodeHubKey(s.GrantKey()), Peers: []protocol.TransferPeer{}}
	for _, k := range keys {
		p.Peers = append(p.Peers, protocol.TransferPeer{WorkerID: k.WorkerID, PublicKey: k.PublicKey})
	}
	return p, nil
}

// sendPeers sends the fleet's keys on link.
func (s *Service) sendPeers(ctx context.Context, link fleet.Link) {
	p, err := s.Peers(ctx)
	if err != nil {
		s.logger.Warn("transfer peers not sent", "worker_id", link.Machine, "err", err)
		return
	}
	_ = s.links.SendOn(link, protocol.MsgTransferPeers, p)
}

// broadcastPeers sends the fleet's keys to every connected daemon.
func (s *Service) broadcastPeers(ctx context.Context) {
	p, err := s.Peers(ctx)
	if err != nil {
		s.logger.Warn("transfer peers not sent", "err", err)
		return
	}
	for _, link := range s.links.Current() {
		_ = s.links.SendOn(link, protocol.MsgTransferPeers, p)
	}
}

// Revoke forgets a removed machine's key, revokes every unspent grant from or to it,
// and tells the remaining daemons, which drop its peer lines.
func (s *Service) Revoke(ctx context.Context, workerID, sid string) {
	k, kerr := s.st.GetTransferKey(ctx, workerID)
	if err := s.st.DeleteTransferKey(ctx, workerID); err != nil {
		s.logger.Warn("delete transfer key failed", "worker_id", workerID, "err", err)
	}
	n, err := s.st.RevokeTransferGrants(ctx, workerID, "machine removed", time.Now().UTC())
	if err != nil {
		s.logger.Warn("revoke transfer grants failed", "worker_id", workerID, "err", err)
	}
	if kerr == nil || n > 0 {
		s.audit.Record(ctx, store.AuditEvent{
			Action: AuditKeyRevoke, WorkerID: workerID, WorkerSID: sid,
			Message:  "Revoked the transfer key of removed machine " + machineName(sid, workerID),
			MetaJSON: audit.Meta(map[string]any{"fingerprint": k.Fingerprint, "revoked_grants": n}),
		})
	}
	s.broadcastPeers(ctx)
}

// EnsurePeerLine asks to's syred to allow from's current daemon key to run
// `syred receive --from=<from>` (the first transfer between a pair adds the line).
func (s *Service) EnsurePeerLine(ctx context.Context, to, from string) error {
	key, err := s.st.GetTransferKey(ctx, from)
	if err != nil {
		return fmt.Errorf("machine %s has no registered transfer key: %w", from, err)
	}
	hubID, err := s.hubID(ctx)
	if err != nil {
		return err
	}
	env, err := s.links.Request(ctx, to, protocol.MsgTransferPeerAdd, protocol.TransferPeerAddPayload{
		HubID: hubID, GrantKey: transferkey.EncodeHubKey(s.GrantKey()),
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
		s.audit.Record(audit.WithDefaultActor(ctx, "system", audit.SourceWS), store.AuditEvent{
			Action: AuditPeerAdd, WorkerID: to, WorkerSID: s.sid(ctx, to),
			Message:  "Allowed " + s.name(ctx, from) + "'s transfer key to send here",
			MetaJSON: audit.Meta(map[string]any{"from": from, "fingerprint": key.Fingerprint}),
		})
	}
	return nil
}
