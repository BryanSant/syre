package broker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/transferkey"
)

// Transfer execution (SYR-M32P9, SYR-RQQSE, docs/design/transfer-channel.md): moving
// files that are not git's business (binaries, screenshots, logs; SYR-ZDB03) from
// machine A to machine B. Git state never takes this channel: it moves through the hub's
// shadow repos (docs/design/snapshots.md). Move has A prepare the tarball, then tries
// the paths in order:
//
//  1. direct: A runs ssh to B with its transfer key, forced to `syred receive`
//     (skipped automatically for same-host guests like Windows <-> WSL);
//  2. relay: A sends the encoded bytes over its worker link, the hub forwards them to
//     B's without decoding them (relay.go).
//
// Direct and relay share one grant: A falls back to the relay itself when the ssh
// connection fails before B accepted the grant. Every move is audited
// (transfer.complete or transfer.failed) with the path, bytes, duration and outcome.

// MoveRequest asks to move files from one machine to another: Files, relative paths
// under Dir on From.
type MoveRequest struct {
	From  string   `json:"from"` // worker ids or sids
	To    string   `json:"to"`
	Dir   string   `json:"dir"`
	Files []string `json:"files"`
	// Paths limits the paths tried, in the hub's order; empty tries both.
	Paths []protocol.TransferPath `json:"paths,omitempty"`
	// DirectTarget overrides the SSH target From uses to reach To.
	DirectTarget string `json:"direct_target,omitempty"`
}

// MoveAttempt is one path tried.
type MoveAttempt struct {
	Path       protocol.TransferPath `json:"path"`
	TransferID string                `json:"transfer_id,omitempty"`
	Error      string                `json:"error,omitempty"`
}

// MoveResult is a finished move.
type MoveResult struct {
	MoveID       string                    `json:"move_id"`
	TransferID   string                    `json:"transfer_id,omitempty"` // the grant that carried it
	Kind         protocol.TransferKind     `json:"kind"`
	Encoding     protocol.TransferEncoding `json:"encoding,omitempty"`
	Path         protocol.TransferPath     `json:"path,omitempty"`
	EncodedBytes int64                     `json:"encoded_bytes"`
	DecodedBytes int64                     `json:"decoded_bytes"`
	RelayedBytes int64                     `json:"relayed_bytes,omitzero"`
	SHA256       string                    `json:"sha256,omitempty"`
	Duration     time.Duration             `json:"-"`
	DurationMS   int64                     `json:"duration_ms"`
	StagedPath   string                    `json:"staged_path,omitempty"` // on To: the tarball
	Attempts     []MoveAttempt             `json:"attempts"`
}

// pathInput is what path selection knows about a move.
type pathInput struct {
	directTarget      string // how the sender reaches the receiver over ssh ("" unknown)
	directUnreachable bool   // the reachability cache says the pair did not connect
	sameHostGuest     bool   // same-host host<->guest pair (e.g. Windows <-> WSL): skip ssh, use local relay
	allowed           []protocol.TransferPath
}

// selectPaths is the ordered list of paths to try, with the reason each other path is
// skipped: direct SSH, then the hub relay (in.allowed limits them).
func selectPaths(in pathInput) ([]protocol.TransferPath, []MoveAttempt) {
	var plan []protocol.TransferPath
	var skipped []MoveAttempt
	allowed := func(p protocol.TransferPath) bool { return len(in.allowed) == 0 || slices.Contains(in.allowed, p) }
	skip := func(p protocol.TransferPath, why string) {
		if allowed(p) {
			skipped = append(skipped, MoveAttempt{Path: p, Error: "skipped: " + why})
		}
	}
	switch {
	case in.sameHostGuest && !slices.Contains(in.allowed, protocol.TransferPathDirect):
		skip(protocol.TransferPathDirect, "same-host guest uses local hub relay")
	case in.directTarget == "":
		skip(protocol.TransferPathDirect, "no ssh address for the receiver")
	case in.directUnreachable:
		skip(protocol.TransferPathDirect, "the receiver was unreachable over ssh recently")
	case allowed(protocol.TransferPathDirect):
		plan = append(plan, protocol.TransferPathDirect)
	}
	if allowed(protocol.TransferPathRelay) {
		plan = append(plan, protocol.TransferPathRelay)
	}
	return plan, skipped
}

// Move moves files from req.From to req.To and returns where they landed on To. Both
// machines must be connected. The tarball is staged on To and moved into place there
// only once its checksum matches the sender's.
func (s *Service) Move(ctx context.Context, req MoveRequest) (res MoveResult, _ error) {
	start := time.Now()
	ctx = audit.WithDefaultActor(ctx, "system", audit.SourceWS)
	res = MoveResult{MoveID: ids.UUID(), Kind: protocol.TransferKindFiles, Attempts: []MoveAttempt{}}
	from := s.resolve(ctx, req.From)
	to := s.resolve(ctx, req.To)
	var refusal error
	defer func() {
		res.Duration = time.Since(start)
		res.DurationMS = res.Duration.Milliseconds()
		s.auditMove(ctx, from, to, req, &res, refusal)
	}()
	fail := func(err error) (MoveResult, error) {
		refusal = err
		return res, err
	}
	if from == "" || to == "" || from == to {
		return fail(errors.New("a transfer needs two different machines"))
	}
	for _, id := range []string{from, to} {
		if !s.links.Linked(id) {
			return fail(fmt.Errorf("machine %s is not connected", id))
		}
	}
	senderKey, err := s.st.GetTransferKey(ctx, from)
	if err != nil {
		return fail(fmt.Errorf("machine %s has no registered transfer key", from))
	}

	// 1. The sender writes the data and says how big it is.
	prep, err := request[protocol.TransferPrepareResult](ctx, s, from, protocol.MsgTransferPrepare, protocol.TransferPreparePayload{
		TransferID: res.MoveID, Kind: protocol.TransferKindFiles, Dir: req.Dir, Paths: req.Files,
	}, 15*time.Minute)
	if err == nil && !prep.OK {
		err = errors.New(prep.Error)
	}
	if err != nil {
		return fail(fmt.Errorf("prepare on the sender: %w", err))
	}
	defer func() {
		_ = s.links.Send(from, protocol.MsgTransferDiscard, protocol.TransferDiscardPayload{TransferID: res.MoveID})
	}()
	res.DecodedBytes, res.SHA256 = prep.Bytes, prep.SHA256

	// 2. Which paths.
	in := pathInput{
		directTarget:  s.directTarget(ctx, to, req.DirectTarget),
		sameHostGuest: s.sameHostGuestPair(ctx, from, to),
		allowed:       req.Paths,
	}
	if e, ok := s.cachedProbe(from, to); ok && !e.ok {
		in.directUnreachable = true
	}
	plan, skipped := selectPaths(in)
	res.Attempts = append(res.Attempts, skipped...)

	if len(plan) == 0 {
		return fail(errors.New("no path to the receiver"))
	}
	m := &move{s: s, from: from, to: to, senderKey: senderKey, prep: prep, target: in.directTarget, res: &res,
		direct: slices.Contains(plan, protocol.TransferPathDirect), relay: slices.Contains(plan, protocol.TransferPathRelay)}
	if err := m.run(ctx); err != nil {
		return fail(err)
	}
	return res, nil
}

// move is one move's transfer once the sender prepared it: the direct path with the
// relay as its fallback (direct and relay say which the plan holds), then the commit on
// the receiver.
type move struct {
	s         *Service
	from, to  string
	senderKey store.TransferKey
	prep      protocol.TransferPrepareResult
	target    string // the direct path's ssh target
	direct    bool
	relay     bool
	res       *MoveResult

	sg    protocol.SignedTransferGrant
	g     protocol.TransferGrant
	route *relayRoute
}

// run carries the prepared data to the receiver and puts it into place there.
func (m *move) run(ctx context.Context) error {
	if err := m.peerLine(ctx); err != nil {
		return err
	}
	if err := m.grant(ctx); err != nil {
		return err
	}
	if m.relay {
		route, end := m.s.arrangeRelay(m.g.TransferID, m.from, m.to)
		defer end()
		m.route = route
	} else {
		m.route = &relayRoute{id: m.g.TransferID, from: m.from, to: m.to, done: make(chan protocol.TransferReceipt, 1)}
	}
	sent := m.send(ctx)
	m.noteAttempts(ctx, sent)
	m.res.Path, m.res.EncodedBytes = sent.Path, sent.EncodedBytes
	receipt := m.receipt(sent)
	if !sent.OK {
		_ = m.s.links.Send(m.to, protocol.MsgTransferDiscard, protocol.TransferDiscardPayload{Dest: m.g.Dest})
		if sent.Error == "" {
			sent.Error = "the transfer failed"
		}
		return errors.New(sent.Error)
	}
	if receipt != nil {
		m.res.EncodedBytes, m.res.DecodedBytes = receipt.EncodedBytes, receipt.DecodedBytes
	}
	return m.commit(ctx)
}

// peerLine adds the receiver's peer line for the direct path; when that fails the move
// goes by relay alone, or fails when the plan has no relay.
func (m *move) peerLine(ctx context.Context) error {
	if !m.direct {
		return nil
	}
	err := m.s.EnsurePeerLine(ctx, m.to, m.from)
	if err == nil {
		return nil
	}
	m.res.Attempts = append(m.res.Attempts, MoveAttempt{Path: protocol.TransferPathDirect, Error: "peer line: " + err.Error()})
	m.s.noteProbe(m.from, m.to, false, err.Error(), 0)
	m.direct = false
	if !m.relay {
		return err
	}
	return nil
}

// grant authorizes the transfer and hands the grant to the receiver.
func (m *move) grant(ctx context.Context) error {
	var enc protocol.TransferEncoding
	if m.prep.Incompressible {
		enc = protocol.TransferEncodingNone
	}
	sg, g, err := m.s.Authorize(ctx, GrantRequest{
		From: m.from, To: m.to, Kind: m.res.Kind, Encoding: enc, MaxBytes: max(m.prep.Bytes, 1),
	})
	if err != nil {
		return err
	}
	m.sg, m.g = sg, g
	m.res.TransferID, m.res.Encoding = g.TransferID, g.Encoding
	exp, err := request[protocol.TransferExpectResult](ctx, m.s, m.to, protocol.MsgTransferExpect,
		protocol.TransferExpectPayload{Grant: sg, SenderPubKey: m.senderKey.PublicKey}, time.Minute)
	if err == nil && !exp.OK {
		err = errors.New(exp.Error)
	}
	if err != nil {
		return fmt.Errorf("the receiver refused the transfer: %w", err)
	}
	return nil
}

// send has the sender send the data by the planned paths and waits for its result (a
// request error becomes the result's Error).
func (m *move) send(ctx context.Context) protocol.TransferSendResult {
	send := protocol.TransferSendPayload{PrepareID: m.res.MoveID, Grant: m.sg, Relay: m.relay}
	if m.direct {
		send.Direct = &protocol.TransferDirect{Target: m.target, KnownHosts: m.s.knownHosts(ctx, m.target)}
	}
	sent, err := request[protocol.TransferSendResult](ctx, m.s, m.from, protocol.MsgTransferSend, send, transferkey.MaxGrantTTL+2*time.Hour)
	if err != nil {
		sent.Error = err.Error()
	}
	return sent
}

// noteAttempts records the paths sent tried: the direct one (and the pair's
// reachability it showed) and the relay.
func (m *move) noteAttempts(ctx context.Context, sent protocol.TransferSendResult) {
	if m.direct {
		switch {
		case sent.Path == protocol.TransferPathDirect && sent.Accepted:
			m.s.noteProbe(m.from, m.to, true, "", 0)
		case sent.DirectError != "":
			m.s.noteProbe(m.from, m.to, false, sent.DirectError, 0)
		}
		da := MoveAttempt{Path: protocol.TransferPathDirect, TransferID: m.g.TransferID, Error: sent.DirectError}
		if sent.Path == protocol.TransferPathDirect && !sent.OK {
			da.Error = sent.Error
		}
		m.res.Attempts = append(m.res.Attempts, da)
		if sent.Accepted {
			// B spent the grant itself; mark it used here too.
			_, _ = m.s.Redeem(ctx, m.g.TransferID, m.from, m.senderKey.Fingerprint)
		}
	}
	if sent.Path == protocol.TransferPathRelay || (m.relay && !sent.Accepted) {
		ra := MoveAttempt{Path: protocol.TransferPathRelay, TransferID: m.g.TransferID}
		if !sent.OK {
			ra.Error = sent.Error
		}
		m.res.Attempts = append(m.res.Attempts, ra)
	}
}

// receipt is the receiver's account of what arrived: for a relayed transfer B's own
// word when it gave one (and the bytes the hub relayed), else the sender's.
func (m *move) receipt(sent protocol.TransferSendResult) *protocol.TransferReceipt {
	receipt := sent.Receipt
	if sent.Path == protocol.TransferPathRelay {
		m.s.mu.Lock()
		m.res.RelayedBytes = m.route.bytes
		m.s.mu.Unlock()
		select {
		case r := <-m.route.done: // B's own word, not the sender's
			receipt = &r
		default:
		}
	}
	return receipt
}

// commit moves the staged data into place on the receiver, if what it staged is what
// the sender prepared.
func (m *move) commit(ctx context.Context) error {
	c, err := request[protocol.TransferCommitResult](ctx, m.s, m.to, protocol.MsgTransferCommit,
		protocol.TransferCommitPayload{TransferID: m.g.TransferID, Dest: m.g.Dest, SHA256: m.prep.SHA256}, time.Minute)
	if err == nil && !c.OK {
		err = errors.New(c.Error)
	}
	if err != nil {
		return fmt.Errorf("commit on the receiver: %w", err)
	}
	m.res.StagedPath = c.Path
	return nil
}

// auditMove records a finished move: who (the actor), what (kind, refs or dir), the
// path, the bytes encoded and decoded, the duration, and the outcome with the refusal.
func (s *Service) auditMove(ctx context.Context, from, to string, req MoveRequest, res *MoveResult, refusal error) {
	action, outcome := AuditComplete, "ok"
	if refusal != nil {
		action, outcome = AuditFailed, "failed"
	}
	fromName, toName := s.name(ctx, from), s.name(ctx, to)
	msg := fmt.Sprintf("Moved %d files from %s to %s over %s (%s)", len(req.Files), fromName, toName, res.Path, textutil.HumanBytes(res.DecodedBytes))
	if refusal != nil {
		msg = fmt.Sprintf("Moving files from %s to %s failed: %v", fromName, toName, refusal)
	}
	meta := map[string]any{
		"move_id": res.MoveID, "transfer_id": res.TransferID, "from": from, "to": to, "kind": res.Kind,
		"encoding": res.Encoding, "path": res.Path, "encoded_bytes": res.EncodedBytes, "decoded_bytes": res.DecodedBytes,
		"duration_ms": res.Duration.Milliseconds(), "outcome": outcome, "attempts": res.Attempts, "sha256": res.SHA256,
	}
	if res.RelayedBytes > 0 {
		meta["relayed_bytes"] = res.RelayedBytes
	}
	if refusal != nil {
		meta["refusal"] = refusal.Error()
	}
	if req.Dir != "" {
		meta["dir"] = req.Dir
	}
	if res.StagedPath != "" {
		meta["staged_path"] = res.StagedPath
	}
	s.audit.Record(ctx, store.AuditEvent{Action: action, WorkerID: from, WorkerSID: s.sid(ctx, from), Message: msg, MetaJSON: audit.Meta(meta)})
}
