package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transferkey"
)

// Transfer execution (SYR-M32P9, SYR-RQQSE, docs/design/transfer-channel.md): moving
// repo state (or files) from machine A to machine B. MoveRepoState is the internal API
// (task migration, SYR-M7HZ5, calls it). It has A prepare the data, then tries the
// default paths in order without touching any git remote:
//
//  1. direct: A runs ssh to B with its transfer key, forced to `syred receive`
//     (skipped automatically for same-host guests like Windows <-> WSL);
//  2. relay: A sends the encoded bytes over its worker link, the hub forwards them to
//     B's without decoding them;
//  3. remote (opt-in only via MoveRequest.Paths): A pushes the refs to a remote B also
//     has a checkout of, B fetches them (bundles only).
//
// Direct and relay share one grant: A falls back to the relay itself when the ssh
// connection fails before B accepted the grant. Every move is audited
// (transfer.complete or transfer.failed) with the path, bytes, duration and outcome.

// Audit actions of transfer execution.
const (
	AuditTransferComplete = "transfer.complete"
	AuditTransferFailed   = "transfer.failed"
	AuditTransferProbe    = "transfer.probe"
)

// Reachability cache lifetimes: a pair that connected is trusted for longer than one
// that did not (a firewall or sshd may be fixed any time).
const (
	probeOKTTL   = 10 * time.Minute
	probeFailTTL = 2 * time.Minute
)

// relayForwardTimeout bounds how long the hub waits for room in the receiver's send
// queue for one relayed frame (flow control keeps it short in practice).
const relayForwardTimeout = 30 * time.Second

type hubTransfers struct {
	mu     sync.Mutex
	relays map[string]*relayRoute // grant transfer id
	probes map[[2]string]probeEntry
}

type relayRoute struct {
	id, from, to string
	open         bool
	closed       bool
	bytes        int64 // encoded bytes the hub forwarded
	chunks       uint64
	done         chan protocol.TransferReceipt
}

type probeEntry struct {
	ok     bool
	err    string
	millis int64
	at     time.Time
}

func (x *hubTransfers) route(id string) *relayRoute {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.relays[id]
}

// MoveRequest asks to move repo state from one machine to another.
type MoveRequest struct {
	From string `json:"from"` // worker ids or sids
	To   string `json:"to"`
	Kind string `json:"kind"` // protocol.TransferKindBundle | protocol.TransferKindWorktree | protocol.TransferKindFiles
	// Repo is the repository on From (bundle); Refs the refs to bundle (empty: its
	// checked-out branch). Dir is the base directory (worktree or files; empty: Repo).
	// Files lists relative paths under Dir when Kind is protocol.TransferKindFiles.
	Repo  string   `json:"repo,omitempty"`
	Refs  []string `json:"refs,omitempty"`
	Dir   string   `json:"dir,omitempty"`
	Files []string `json:"files,omitempty"`
	// Paths limits the paths tried (protocol.TransferPath*), in the hub's order;
	// empty tries all three.
	Paths []string `json:"paths,omitempty"`
	// DirectTarget overrides the SSH target From uses to reach To.
	DirectTarget string `json:"direct_target,omitempty"`
	// ReceiverRepo is To's checkout of the repo's remote for the shared-remote path
	// (default: the checkout To reported; task migration names one it just cloned).
	ReceiverRepo string `json:"receiver_repo,omitempty"`
}

// handleMoveRepoState is POST /api/transfers: one move for an operator or tooling
// (task migration calls MoveRepoState directly). The audit log records it either way.
func (s *Server) handleMoveRepoState(w http.ResponseWriter, r *http.Request) {
	var req MoveRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.hub.MoveRepoState(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleProbeTransfer is POST /api/transfers/probe.
func (s *Server) handleProbeTransfer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		From         string `json:"from"`
		To           string `json:"to"`
		DirectTarget string `json:"direct_target,omitempty"`
		Fresh        bool   `json:"fresh,omitzero"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	p, err := s.hub.ProbeTransfer(r.Context(), req.From, req.To, req.DirectTarget, req.Fresh)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// TransferAttempt is one path tried.
type TransferAttempt struct {
	Path       string `json:"path"`
	TransferID string `json:"transfer_id,omitempty"`
	Error      string `json:"error,omitempty"`
}

// MoveResult is a finished move.
type MoveResult struct {
	MoveID       string            `json:"move_id"`
	TransferID   string            `json:"transfer_id,omitempty"` // the grant that carried it
	Kind         string            `json:"kind"`
	Encoding     string            `json:"encoding,omitempty"`
	Path         string            `json:"path,omitempty"`
	EncodedBytes int64             `json:"encoded_bytes"`
	DecodedBytes int64             `json:"decoded_bytes"`
	RelayedBytes int64             `json:"relayed_bytes,omitzero"`
	SHA256       string            `json:"sha256,omitempty"`
	Duration     time.Duration     `json:"-"`
	DurationMS   int64             `json:"duration_ms"`
	StagedPath   string            `json:"staged_path,omitempty"` // on To: the bundle or tarball
	Repo         string            `json:"repo,omitempty"`        // on To: the checkout (remote path)
	Refs         map[string]string `json:"refs,omitempty"`        // bundled or fetched refs
	Attempts     []TransferAttempt `json:"attempts"`
}

// pathInput is what path selection knows about a move.
type pathInput struct {
	kind              string
	remoteURL         string // the sender's repo remote ("" none)
	receiverCheckout  string // the receiver's checkout of that remote ("" none)
	directTarget      string // how the sender reaches the receiver over ssh ("" unknown)
	directUnreachable bool   // the reachability cache says the pair did not connect
	sameHostGuest     bool   // same-host host<->guest pair (e.g. Windows <-> WSL): skip ssh, use local relay
	allowed           []string
}

// selectPaths is the ordered list of paths to try, with the reason each other path is
// skipped. By default (in.allowed empty), Syre tries direct SSH then hub relay and
// never pushes temporary refs to a git remote; shared remote is opt-in via in.allowed.
func selectPaths(in pathInput) ([]string, []TransferAttempt) {
	var plan []string
	var skipped []TransferAttempt
	allowed := func(p string) bool { return len(in.allowed) == 0 || slices.Contains(in.allowed, p) }
	remoteOptIn := slices.Contains(in.allowed, protocol.TransferPathRemote)
	skip := func(p, why string) {
		if allowed(p) {
			skipped = append(skipped, TransferAttempt{Path: p, Error: "skipped: " + why})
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
	if remoteOptIn {
		switch {
		case in.kind != protocol.TransferKindBundle:
			skip(protocol.TransferPathRemote, "only git bundles can go through a remote")
		case in.remoteURL == "":
			skip(protocol.TransferPathRemote, "the repo has no remote")
		case in.receiverCheckout == "":
			skip(protocol.TransferPathRemote, "the receiver has no checkout of "+in.remoteURL)
		default:
			plan = append(plan, protocol.TransferPathRemote)
		}
	}
	return plan, skipped
}

// request sends msgType to a worker and decodes its answer as T.
func requestAs[T any](ctx context.Context, h *Hub, workerID, msgType string, payload any, timeout time.Duration) (T, error) {
	var zero T
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, workerID, msgType, payload)
	if err != nil {
		return zero, err
	}
	return protocol.DecodePayload[T](env)
}

// knownHostsFor is the host key lines the hub's own known_hosts has for target (A
// trusts them on top of its own, so a pair needs no prior ssh between them).
var knownHostsFor = func(ctx context.Context, target string) []string {
	t, err := sshutil.ParseTarget(target)
	if err != nil {
		return nil
	}
	host := t.Host
	if t.Port != "" && t.Port != "22" {
		host = "[" + host + "]:" + t.Port
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := executil.CommandContext(cctx, "ssh-keygen", "-F", host).Output()
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	return lines
}

// directTargetFor is how from should reach to over ssh: the override, the SSH target
// the hub installed to over, else the hostname to's daemon reported. Host-proxied
// guests (e.g. WSL) without an explicit SSHTarget do not fall back to hostname because
// their hostname is typically the parent host's.
func (h *Hub) directTargetFor(ctx context.Context, to, override string) string {
	if override != "" {
		return override
	}
	if w, err := h.store.GetWorker(ctx, to); err == nil {
		if w.SSHTarget != "" {
			return w.SSHTarget
		}
		if w.GuestKind != "" {
			return ""
		}
	}
	h.mu.RLock()
	wc := h.workers[to]
	h.mu.RUnlock()
	if wc != nil {
		if _, err := sshutil.ParseTarget(wc.hostname); err == nil {
			return wc.hostname
		}
	}
	return ""
}

// isSameHostGuestPair reports whether from and to are a host and its local guest (or
// sibling guests on the same host), where the hub relay is already local loopback/stdio.
func (h *Hub) isSameHostGuestPair(ctx context.Context, from, to string) bool {
	wf, errF := h.store.GetWorker(ctx, from)
	wt, errT := h.store.GetWorker(ctx, to)
	if errF != nil || errT != nil {
		return false
	}
	if wf.ParentWorkerID == wt.ID || wt.ParentWorkerID == wf.ID {
		return true
	}
	if wf.HostGroup != "" && wf.HostGroup == wt.HostGroup && (wf.GuestKind != "" || wt.GuestKind != "") {
		return true
	}
	return false
}

func (h *Hub) cachedProbe(from, to string) (probeEntry, bool) {
	h.xfer.mu.Lock()
	defer h.xfer.mu.Unlock()
	e, ok := h.xfer.probes[[2]string{from, to}]
	if !ok {
		return e, false
	}
	ttl := probeFailTTL
	if e.ok {
		ttl = probeOKTTL
	}
	if time.Since(e.at) > ttl {
		delete(h.xfer.probes, [2]string{from, to})
		return e, false
	}
	return e, true
}

func (h *Hub) noteProbe(from, to string, ok bool, errText string, millis int64) {
	h.xfer.mu.Lock()
	defer h.xfer.mu.Unlock()
	if h.xfer.probes == nil {
		h.xfer.probes = map[[2]string]probeEntry{}
	}
	h.xfer.probes[[2]string{from, to}] = probeEntry{ok: ok, err: errText, millis: millis, at: time.Now()}
}

// TransferProbe is whether one machine can reach another's syred receive over ssh.
type TransferProbe struct {
	From      string    `json:"from"`
	To        string    `json:"to"`
	Target    string    `json:"target,omitempty"`
	Reachable bool      `json:"reachable"`
	Error     string    `json:"error,omitempty"`
	Millis    int64     `json:"millis"`
	At        time.Time `json:"at"`
	Cached    bool      `json:"cached"`
}

// ProbeTransfer reports whether from can ssh to to with its transfer key (adding the
// peer line first), from the cache when fresh. fresh skips the cache.
func (h *Hub) ProbeTransfer(ctx context.Context, fromRef, toRef, directTarget string, fresh bool) (TransferProbe, error) {
	from := resolveRef(ctx, h.store, ids.Machine, fromRef)
	to := resolveRef(ctx, h.store, ids.Machine, toRef)
	if from == "" || to == "" || from == to {
		return TransferProbe{}, errors.New("a probe needs two different machines")
	}
	p := TransferProbe{From: from, To: to, Target: h.directTargetFor(ctx, to, directTarget)}
	if !fresh {
		if e, ok := h.cachedProbe(from, to); ok {
			p.Reachable, p.Error, p.Millis, p.At, p.Cached = e.ok, e.err, e.millis, e.at, true
			return p, nil
		}
	}
	p.At = time.Now().UTC()
	if p.Target == "" {
		p.Error = "no ssh address for the receiver"
		return p, nil
	}
	if err := h.EnsurePeerLine(ctx, to, from); err != nil {
		p.Error = "peer line: " + err.Error()
	} else {
		res, err := requestAs[protocol.TransferProbeResult](ctx, h, from, protocol.MsgTransferProbe,
			protocol.TransferProbePayload{To: to, Direct: protocol.TransferDirect{Target: p.Target, KnownHosts: knownHostsFor(ctx, p.Target)}}, time.Minute)
		switch {
		case err != nil:
			p.Error = err.Error()
		case !res.OK:
			p.Error, p.Millis = res.Error, res.Millis
		default:
			p.Reachable, p.Millis = true, res.Millis
		}
	}
	h.noteProbe(from, to, p.Reachable, p.Error, p.Millis)
	h.recordAudit(withDefaultAuditActor(ctx, "system", auditSourceWS), store.AuditEvent{
		Action: AuditTransferProbe, WorkerID: from, WorkerSID: h.workerSID(ctx, from),
		Message: fmt.Sprintf("Probed ssh from %s to %s: %s", machineName(h.workerSID(ctx, from), from),
			machineName(h.workerSID(ctx, to), to), map[bool]string{true: "reachable", false: "unreachable"}[p.Reachable]),
		MetaJSON: auditMeta(map[string]any{"to": to, "target": p.Target, "reachable": p.Reachable, "error": p.Error, "millis": p.Millis}),
	})
	return p, nil
}

// MoveRepoState moves repo state (a bundle of refs, or a work tree's files) from
// req.From to req.To and returns where it landed on To. Both machines must be
// connected. The data is staged on To and moved into place there only once its
// checksum matches the sender's.
func (h *Hub) MoveRepoState(ctx context.Context, req MoveRequest) (res MoveResult, _ error) {
	start := time.Now()
	ctx = withDefaultAuditActor(ctx, "system", auditSourceWS)
	res = MoveResult{MoveID: ids.UUID(), Kind: req.Kind, Attempts: []TransferAttempt{}}
	from := resolveRef(ctx, h.store, ids.Machine, req.From)
	to := resolveRef(ctx, h.store, ids.Machine, req.To)
	var refusal error
	defer func() {
		res.Duration = time.Since(start)
		res.DurationMS = res.Duration.Milliseconds()
		h.auditMove(ctx, from, to, req, &res, refusal)
	}()
	fail := func(err error) (MoveResult, error) {
		refusal = err
		return res, err
	}
	if from == "" || to == "" || from == to {
		return fail(errors.New("a transfer needs two different machines"))
	}
	if req.Kind != protocol.TransferKindBundle && req.Kind != protocol.TransferKindWorktree && req.Kind != protocol.TransferKindFiles {
		return fail(fmt.Errorf("unknown transfer kind %q", req.Kind))
	}
	for _, id := range []string{from, to} {
		if !h.IsWorkerConnected(id) {
			return fail(fmt.Errorf("machine %s is not connected", id))
		}
	}
	senderKey, err := h.store.GetTransferKey(ctx, from)
	if err != nil {
		return fail(fmt.Errorf("machine %s has no registered transfer key", from))
	}

	// 1. The sender writes the data and says how big it is.
	prep, err := requestAs[protocol.TransferPrepareResult](ctx, h, from, protocol.MsgTransferPrepare, protocol.TransferPreparePayload{
		TransferID: res.MoveID, Kind: req.Kind, Repo: req.Repo, Refs: req.Refs, Dir: req.Dir, Paths: req.Files,
	}, 15*time.Minute)
	if err == nil && !prep.OK {
		err = errors.New(prep.Error)
	}
	if err != nil {
		return fail(fmt.Errorf("prepare on the sender: %w", err))
	}
	defer h.sendWorkerJSONTo(from, protocol.MsgTransferDiscard, protocol.TransferDiscardPayload{TransferID: res.MoveID})
	res.DecodedBytes, res.SHA256, res.Refs = prep.Bytes, prep.SHA256, prep.Refs

	// 2. Which paths.
	in := pathInput{
		kind:          req.Kind,
		remoteURL:     prep.RemoteURL,
		directTarget:  h.directTargetFor(ctx, to, req.DirectTarget),
		sameHostGuest: h.isSameHostGuestPair(ctx, from, to),
		allowed:       req.Paths,
	}
	if prep.RemoteURL != "" {
		in.receiverCheckout, _ = h.WorkerCheckoutPath(ctx, to, prep.RemoteURL)
		if req.ReceiverRepo != "" {
			in.receiverCheckout = req.ReceiverRepo
		}
	}
	if e, ok := h.cachedProbe(from, to); ok && !e.ok {
		in.directUnreachable = true
	}
	plan, skipped := selectPaths(in)
	res.Attempts = append(res.Attempts, skipped...)

	var grantPlan []string
	tryRemote := false
	for _, p := range plan {
		if p == protocol.TransferPathRemote {
			tryRemote = true
		} else {
			grantPlan = append(grantPlan, p)
		}
	}
	if len(grantPlan) == 0 && !tryRemote {
		return fail(errors.New("no path to the receiver"))
	}
	if len(grantPlan) > 0 {
		err := h.moveViaGrant(ctx, from, to, senderKey, prep, in.directTarget, grantPlan, &res)
		if err == nil {
			return res, nil
		}
		if !tryRemote {
			return fail(err)
		}
		h.logger.Info("transfer: grant paths failed, trying opted-in shared remote", "move_id", res.MoveID, "err", err)
	}
	if tryRemote {
		a, err := h.moveViaRemote(ctx, from, to, senderKey, prep, in.receiverCheckout, &res)
		res.Attempts = append(res.Attempts, a)
		if err == nil {
			res.Path = protocol.TransferPathRemote
			return res, nil
		}
		return fail(err)
	}
	return fail(errors.New("no path to the receiver"))
}

// sendWorkerJSONTo queues a message for a connected worker (dropped if it is gone).
func (h *Hub) sendWorkerJSONTo(workerID, msgType string, payload any) {
	h.mu.RLock()
	wc := h.workers[workerID]
	h.mu.RUnlock()
	if wc != nil {
		h.sendWorkerJSON(wc, msgType, payload)
	}
}

// grantFor authorizes one attempt of a move.
func (h *Hub) grantFor(ctx context.Context, from, to, kind string, prep protocol.TransferPrepareResult) (protocol.SignedTransferGrant, protocol.TransferGrant, error) {
	return h.AuthorizeTransfer(ctx, TransferRequest{From: from, To: to, Kind: kind, MaxBytes: max(prep.Bytes, 1)})
}

// moveViaRemote is the shared-remote path: push from the sender, fetch on the
// receiver, then delete the pushed refs from the remote.
func (h *Hub) moveViaRemote(ctx context.Context, from, to string, senderKey store.TransferKey, prep protocol.TransferPrepareResult, checkout string, res *MoveResult) (TransferAttempt, error) {
	a := TransferAttempt{Path: protocol.TransferPathRemote}
	failed := func(err error) (TransferAttempt, error) {
		a.Error = err.Error()
		return a, err
	}
	sg, g, err := h.grantFor(ctx, from, to, protocol.TransferKindBundle, prep)
	if err != nil {
		return failed(err)
	}
	a.TransferID = g.TransferID
	push := protocol.TransferRemotePushPayload{TransferID: res.MoveID, Repo: prep.Repo, RemoteURL: prep.RemoteURL}
	pushed, err := requestAs[protocol.TransferRemoteResult](ctx, h, from, protocol.MsgTransferRemotePush, push, 6*time.Minute)
	if err == nil && !pushed.OK {
		err = errors.New(pushed.Error)
	}
	if err != nil {
		return failed(fmt.Errorf("push: %w", err))
	}
	defer h.sendWorkerJSONTo(from, protocol.MsgTransferRemoteCleanup, push)
	if _, err := h.RedeemTransfer(ctx, g.TransferID, from, senderKey.Fingerprint); err != nil {
		return failed(err)
	}
	fetched, err := requestAs[protocol.TransferRemoteResult](ctx, h, to, protocol.MsgTransferRemoteFetch, protocol.TransferRemoteFetchPayload{
		Grant: sg, SenderPubKey: senderKey.PublicKey, Repo: checkout, RemoteURL: prep.RemoteURL, Refs: pushed.Refs,
	}, 6*time.Minute)
	if err == nil && !fetched.OK {
		err = errors.New(fetched.Error)
	}
	if err != nil {
		return failed(fmt.Errorf("fetch on the receiver: %w", err))
	}
	res.TransferID, res.Encoding, res.Repo, res.Refs = g.TransferID, g.Encoding, checkout, fetched.Refs
	res.EncodedBytes = 0 // git's own transport carried it; only the bundle size is known
	return a, nil
}

// moveViaGrant is the direct path with the relay as its fallback (plan holds one or
// both), then the commit on the receiver.
func (h *Hub) moveViaGrant(ctx context.Context, from, to string, senderKey store.TransferKey, prep protocol.TransferPrepareResult, target string, plan []string, res *MoveResult) error {
	direct := slices.Contains(plan, protocol.TransferPathDirect)
	relay := slices.Contains(plan, protocol.TransferPathRelay)
	if direct {
		if err := h.EnsurePeerLine(ctx, to, from); err != nil {
			res.Attempts = append(res.Attempts, TransferAttempt{Path: protocol.TransferPathDirect, Error: "peer line: " + err.Error()})
			h.noteProbe(from, to, false, err.Error(), 0)
			direct = false
			if !relay {
				return err
			}
		}
	}
	sg, g, err := h.grantFor(ctx, from, to, res.Kind, prep)
	if err != nil {
		return err
	}
	res.TransferID, res.Encoding = g.TransferID, g.Encoding
	exp, err := requestAs[protocol.TransferExpectResult](ctx, h, to, protocol.MsgTransferExpect,
		protocol.TransferExpectPayload{Grant: sg, SenderPubKey: senderKey.PublicKey}, time.Minute)
	if err == nil && !exp.OK {
		err = errors.New(exp.Error)
	}
	if err != nil {
		return fmt.Errorf("the receiver refused the transfer: %w", err)
	}

	route := &relayRoute{id: g.TransferID, from: from, to: to, done: make(chan protocol.TransferReceipt, 1)}
	if relay {
		h.xfer.mu.Lock()
		if h.xfer.relays == nil {
			h.xfer.relays = map[string]*relayRoute{}
		}
		h.xfer.relays[route.id] = route
		h.xfer.mu.Unlock()
		defer func() {
			h.xfer.mu.Lock()
			delete(h.xfer.relays, route.id)
			h.xfer.mu.Unlock()
		}()
	}
	send := protocol.TransferSendPayload{PrepareID: res.MoveID, Grant: sg, Relay: relay}
	if direct {
		send.Direct = &protocol.TransferDirect{Target: target, KnownHosts: knownHostsFor(ctx, target)}
	}
	sent, err := requestAs[protocol.TransferSendResult](ctx, h, from, protocol.MsgTransferSend, send, transferkey.MaxGrantTTL+2*time.Hour)
	if err != nil {
		sent.Error = err.Error()
	}
	if direct {
		switch {
		case sent.Path == protocol.TransferPathDirect && sent.Accepted:
			h.noteProbe(from, to, true, "", 0)
		case sent.DirectError != "":
			h.noteProbe(from, to, false, sent.DirectError, 0)
		}
		da := TransferAttempt{Path: protocol.TransferPathDirect, TransferID: g.TransferID, Error: sent.DirectError}
		if sent.Path == protocol.TransferPathDirect && !sent.OK {
			da.Error = sent.Error
		}
		res.Attempts = append(res.Attempts, da)
		if sent.Accepted {
			// B spent the grant itself; mark it used here too.
			_, _ = h.RedeemTransfer(ctx, g.TransferID, from, senderKey.Fingerprint)
		}
	}
	if sent.Path == protocol.TransferPathRelay || (relay && !sent.Accepted) {
		ra := TransferAttempt{Path: protocol.TransferPathRelay, TransferID: g.TransferID}
		if !sent.OK {
			ra.Error = sent.Error
		}
		res.Attempts = append(res.Attempts, ra)
	}
	res.Path, res.EncodedBytes = sent.Path, sent.EncodedBytes
	receipt := sent.Receipt
	if sent.Path == protocol.TransferPathRelay {
		h.xfer.mu.Lock()
		res.RelayedBytes = route.bytes
		h.xfer.mu.Unlock()
		select {
		case r := <-route.done: // B's own word, not the sender's
			receipt = &r
		default:
		}
	}
	if !sent.OK {
		h.sendWorkerJSONTo(to, protocol.MsgTransferDiscard, protocol.TransferDiscardPayload{Dest: g.Dest})
		if sent.Error == "" {
			sent.Error = "the transfer failed"
		}
		return errors.New(sent.Error)
	}
	if receipt != nil {
		res.EncodedBytes, res.DecodedBytes = receipt.EncodedBytes, receipt.DecodedBytes
	}

	// 4. Into place on the receiver, if what it staged is what the sender prepared.
	c, err := requestAs[protocol.TransferCommitResult](ctx, h, to, protocol.MsgTransferCommit,
		protocol.TransferCommitPayload{TransferID: g.TransferID, Dest: g.Dest, SHA256: prep.SHA256}, time.Minute)
	if err == nil && !c.OK {
		err = errors.New(c.Error)
	}
	if err != nil {
		return fmt.Errorf("commit on the receiver: %w", err)
	}
	res.StagedPath = c.Path
	return nil
}

// auditMove records a finished move: who (the actor), what (kind, refs or dir), the
// path, the bytes encoded and decoded, the duration, and the outcome with the refusal.
func (h *Hub) auditMove(ctx context.Context, from, to string, req MoveRequest, res *MoveResult, refusal error) {
	action, outcome := AuditTransferComplete, "ok"
	if refusal != nil {
		action, outcome = AuditTransferFailed, "failed"
	}
	fromName, toName := machineName(h.workerSID(ctx, from), from), machineName(h.workerSID(ctx, to), to)
	msg := fmt.Sprintf("Moved a %s from %s to %s over %s (%s)", res.Kind, fromName, toName, res.Path, humanBytes(res.DecodedBytes))
	if refusal != nil {
		msg = fmt.Sprintf("Moving a %s from %s to %s failed: %v", res.Kind, fromName, toName, refusal)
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
	if req.Repo != "" {
		meta["repo"] = req.Repo
	}
	if req.Dir != "" {
		meta["dir"] = req.Dir
	}
	if len(res.Refs) > 0 {
		meta["refs"] = res.Refs
	}
	if res.StagedPath != "" {
		meta["staged_path"] = res.StagedPath
	}
	if res.Repo != "" {
		meta["receiver_repo"] = res.Repo
	}
	h.recordAudit(ctx, store.AuditEvent{Action: action, WorkerID: from, WorkerSID: h.workerSID(ctx, from), Message: msg, MetaJSON: auditMeta(meta)})
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// --- the relay ---------------------------------------------------------------------

// forwardFrame queues f for workerID, waiting for room (bounded).
func (h *Hub) forwardFrame(ctx context.Context, workerID string, f wsFrame) bool {
	h.mu.RLock()
	wc := h.workers[workerID]
	h.mu.RUnlock()
	if wc == nil {
		return false
	}
	t := time.NewTimer(relayForwardTimeout)
	defer t.Stop()
	select {
	case wc.sendCh <- f:
		return true
	case <-t.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (h *Hub) forwardJSON(ctx context.Context, workerID, msgType string, payload any) bool {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return false
	}
	return h.forwardFrame(ctx, workerID, wsFrame{msgType: websocket.MessageText, data: raw})
}

// onTransferChunk forwards one relay chunk from its sender to its receiver as it is:
// the hub checks only the route (an open relay from this connection's machine).
func (h *Hub) onTransferChunk(ctx context.Context, wc *workerConn, raw []byte) {
	id, _, data, err := protocol.DecodeTransferChunk(raw)
	if err != nil {
		return
	}
	h.xfer.mu.Lock()
	r := h.xfer.relays[id]
	ok := r != nil && r.open && !r.closed && r.from == wc.id
	if ok {
		r.bytes += int64(len(data))
		r.chunks++
	}
	h.xfer.mu.Unlock()
	if !ok {
		return
	}
	if !h.forwardFrame(ctx, r.to, wsFrame{msgType: websocket.MessageBinary, data: raw}) {
		h.abortRelay(ctx, r, "the receiver's link is not taking the relay")
	}
}

func (h *Hub) abortRelay(ctx context.Context, r *relayRoute, why string) {
	h.xfer.mu.Lock()
	already := r.closed
	r.closed = true
	h.xfer.mu.Unlock()
	if already {
		return
	}
	p := protocol.TransferRelayPayload{TransferID: r.id, Error: why}
	h.forwardJSON(ctx, r.from, protocol.MsgTransferRelayAbort, p)
	h.forwardJSON(ctx, r.to, protocol.MsgTransferRelayAbort, p)
	select {
	case r.done <- protocol.TransferReceipt{TransferID: r.id, Error: why}:
	default:
	}
}

// handleTransferRelay handles the relay's control messages; it reports whether env
// was one. Open runs in the background (it waits on the receiver); the others are
// forwarded inline so they keep their order with the chunks.
func (h *Hub) handleTransferRelay(ctx context.Context, wc *workerConn, env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgTransferRelayOpen:
		p, err := protocol.DecodePayload[protocol.TransferRelayPayload](env)
		if err != nil {
			return true
		}
		go h.openRelay(ctx, wc, p.TransferID)
	case protocol.MsgTransferRelayClose:
		p, err := protocol.DecodePayload[protocol.TransferRelayClose](env)
		if r := h.xfer.route(p.TransferID); err == nil && r != nil && r.from == wc.id && r.open {
			h.forwardJSON(ctx, r.to, protocol.MsgTransferRelayClose, p)
		}
	case protocol.MsgTransferRelayAck:
		p, err := protocol.DecodePayload[protocol.TransferRelayAck](env)
		if r := h.xfer.route(p.TransferID); err == nil && r != nil && r.to == wc.id {
			h.forwardJSON(ctx, r.from, protocol.MsgTransferRelayAck, p)
		}
	case protocol.MsgTransferRelayDone:
		p, err := protocol.DecodePayload[protocol.TransferReceipt](env)
		if r := h.xfer.route(p.TransferID); err == nil && r != nil && r.to == wc.id {
			h.xfer.mu.Lock()
			r.closed = true
			h.xfer.mu.Unlock()
			select {
			case r.done <- p:
			default:
			}
			h.forwardJSON(ctx, r.from, protocol.MsgTransferRelayDone, p)
		}
	case protocol.MsgTransferRelayAbort:
		p, err := protocol.DecodePayload[protocol.TransferRelayPayload](env)
		if r := h.xfer.route(p.TransferID); err == nil && r != nil && (r.from == wc.id || r.to == wc.id) {
			h.abortRelay(ctx, r, p.Error)
		}
	default:
		return false
	}
	return true
}

// openRelay spends the grant for the sender on this connection (its registered key),
// asks the receiver to open its sink, and answers the sender.
func (h *Hub) openRelay(ctx context.Context, wc *workerConn, id string) {
	answer := func(err error) {
		p := protocol.TransferRelayPayload{TransferID: id, OK: err == nil}
		if err != nil {
			p.Error = err.Error()
		}
		h.sendWorkerJSON(wc, protocol.MsgTransferRelayOpened, p)
	}
	r := h.xfer.route(id)
	if r == nil || r.from != wc.id {
		answer(errors.New("no relay is arranged for this transfer"))
		return
	}
	key, err := h.store.GetTransferKey(ctx, wc.id)
	if err != nil {
		answer(errors.New("this machine has no registered transfer key"))
		return
	}
	if _, err := h.RedeemTransfer(ctx, id, wc.id, key.Fingerprint); err != nil {
		answer(err)
		return
	}
	opened, err := requestAs[protocol.TransferRelayPayload](ctx, h, r.to, protocol.MsgTransferRelayOpen, protocol.TransferRelayPayload{TransferID: id}, 30*time.Second)
	if err == nil && !opened.OK {
		err = errors.New(opened.Error)
	}
	if err != nil {
		answer(fmt.Errorf("the receiver did not open the relay: %w", err))
		return
	}
	h.xfer.mu.Lock()
	r.open = true
	h.xfer.mu.Unlock()
	answer(nil)
}
