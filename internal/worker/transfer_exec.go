package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"

	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/transfer/payload"
	"github.com/BryanSant/syre/internal/transfer/stage"
	"github.com/BryanSant/syre/internal/transferkey"
)

// Transfer execution on the daemon (SYR-M32P9, docs/design/transfer-channel.md; the
// message flow is in internal/protocol/transfer_exec.go). As sender this daemon
// prepares a bundle or tarball, then streams it, encoded with the grant's encoding, to
// the receiver's syred receive over ssh or as relay chunks through the hub. As
// receiver it checks expected grants, runs the relay sink into its staging dir and
// moves staged data into place when the hub commits it.

const (
	// relayChunk is the encoded bytes per relay frame; relayWindow chunks may be in
	// flight unacknowledged, and the sink acks every relayAckEvery chunks.
	relayChunk    = 128 << 10
	relayWindow   = 16
	relayAckEvery = 4
	// relayStall fails a relay whose receiver stops acknowledging.
	relayStall = 60 * time.Second
	// directHandshake bounds the wait for syred receive's first answer: the ssh
	// connection, authentication and the grant check.
	directHandshake = 20 * time.Second
	// outboxKeep and stagingKeep prune abandoned outbox and staging entries.
	outboxKeep  = 2 * time.Hour
	stagingKeep = 24 * time.Hour
)

// outboxDir holds prepared payloads, one file per transfer.
func outboxDir(stateDir string) string { return filepath.Join(stateDir, "transfer-outbox") }

type transferExec struct {
	mu       sync.Mutex
	outbox   map[string]payload.Prepared // prepare id -> payload
	expected map[string]expectedTransfer // transfer id -> grant (receiver)
	sinks    map[string]*relaySink       // transfer id (receiver)
	sources  map[string]*relaySource     // transfer id (sender)
}

type expectedTransfer struct {
	signed    protocol.SignedTransferGrant
	grant     protocol.TransferGrant
	senderKey string
}

func (x *transferExec) init() {
	if x.outbox == nil {
		x.outbox = map[string]payload.Prepared{}
		x.expected = map[string]expectedTransfer{}
		x.sinks = map[string]*relaySink{}
		x.sources = map[string]*relaySource{}
	}
}

// handleTransferMessage handles the transfer messages; it reports whether env was one.
// Relay stream messages are handled inline so they stay in order with the chunk frames.
func (d *Daemon) handleTransferMessage(ctx context.Context, env protocol.Envelope) bool {
	reply := func(msgType string, v any) { d.sendJSONWithID(msgType, env.ID, v) }
	switch env.Type {
	case protocol.MsgTransferPrepare:
		p, err := protocol.DecodePayload[protocol.TransferPreparePayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgTransferPrepareResult, protocol.TransferPrepareResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgTransferPrepareResult, d.transferPrepare(ctx, p))
		}()
	case protocol.MsgTransferExpect:
		p, err := protocol.DecodePayload[protocol.TransferExpectPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgTransferExpectResult, protocol.TransferExpectResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgTransferExpectResult, d.transferExpect(p))
		}()
	case protocol.MsgTransferSend:
		p, err := protocol.DecodePayload[protocol.TransferSendPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgTransferSendResult, protocol.TransferSendResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgTransferSendResult, d.transferSend(ctx, p))
		}()
	case protocol.MsgTransferProbe:
		p, err := protocol.DecodePayload[protocol.TransferProbePayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgTransferProbeResult, protocol.TransferProbeResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgTransferProbeResult, d.transferProbe(ctx, p))
		}()
	case protocol.MsgTransferCommit:
		p, err := protocol.DecodePayload[protocol.TransferCommitPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgTransferCommitResult, protocol.TransferCommitResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgTransferCommitResult, d.transferCommit(p))
		}()
	case protocol.MsgTransferDiscard:
		if p, err := protocol.DecodePayload[protocol.TransferDiscardPayload](env); err == nil {
			go d.transferDiscard(p)
		}
	case protocol.MsgTransferRemotePush:
		p, err := protocol.DecodePayload[protocol.TransferRemotePushPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgTransferRemotePushRes, protocol.TransferRemoteResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgTransferRemotePushRes, d.transferRemotePush(ctx, p))
		}()
	case protocol.MsgTransferRemoteCleanup:
		if p, err := protocol.DecodePayload[protocol.TransferRemotePushPayload](env); err == nil {
			// Read the outbox now: a transfer.discard right behind this may drop it.
			if prep, ok := d.outboxEntry(p.TransferID); ok {
				go d.transferRemoteCleanup(ctx, p, prep)
			}
		}
	case protocol.MsgTransferRemoteFetch:
		p, err := protocol.DecodePayload[protocol.TransferRemoteFetchPayload](env)
		go func() {
			if err != nil {
				reply(protocol.MsgTransferRemoteFetchRes, protocol.TransferRemoteResult{Error: err.Error()})
				return
			}
			reply(protocol.MsgTransferRemoteFetchRes, d.transferRemoteFetch(ctx, p))
		}()

	// The relay: the receiver's side.
	case protocol.MsgTransferRelayOpen:
		p, err := protocol.DecodePayload[protocol.TransferRelayPayload](env)
		res := protocol.TransferRelayPayload{TransferID: p.TransferID}
		if err == nil {
			err = d.openRelaySink(ctx, p.TransferID)
		}
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
		}
		reply(protocol.MsgTransferRelayOpened, res)
	case protocol.MsgTransferRelayClose:
		if p, err := protocol.DecodePayload[protocol.TransferRelayClose](env); err == nil {
			if s := d.relaySinkFor(p.TransferID); s != nil {
				s.push(relayItem{close: &p})
			}
		}

	// The relay: the sender's side, and aborts for either.
	case protocol.MsgTransferRelayOpened:
		if p, err := protocol.DecodePayload[protocol.TransferRelayPayload](env); err == nil {
			if s := d.relaySourceFor(p.TransferID); s != nil {
				select {
				case s.opened <- p:
				default:
				}
			}
		}
	case protocol.MsgTransferRelayAck:
		if p, err := protocol.DecodePayload[protocol.TransferRelayAck](env); err == nil {
			if s := d.relaySourceFor(p.TransferID); s != nil {
				s.ack(p.Seq)
			}
		}
	case protocol.MsgTransferRelayDone:
		if p, err := protocol.DecodePayload[protocol.TransferReceipt](env); err == nil {
			if s := d.relaySourceFor(p.TransferID); s != nil {
				select {
				case s.done <- p:
				default:
				}
			}
		}
	case protocol.MsgTransferRelayAbort:
		if p, err := protocol.DecodePayload[protocol.TransferRelayPayload](env); err == nil {
			if s := d.relaySourceFor(p.TransferID); s != nil {
				s.fail(errors.New(p.Error))
			}
			if s := d.relaySinkFor(p.TransferID); s != nil {
				s.push(relayItem{abort: errors.New(p.Error)})
			}
		}
	default:
		return false
	}
	return true
}

// handleTransferChunk takes one relay chunk frame from the hub (receiver side).
func (d *Daemon) handleTransferChunk(raw []byte) {
	id, seq, data, err := protocol.DecodeTransferChunk(raw)
	if err != nil {
		d.logger.Warn("transfer: invalid chunk frame", "err", err)
		return
	}
	s := d.relaySinkFor(id)
	if s == nil {
		return
	}
	buf := make([]byte, len(data))
	copy(buf, data)
	s.push(relayItem{seq: seq, data: buf})
}

// --- the sender ------------------------------------------------------------------

func (d *Daemon) transferPrepare(ctx context.Context, p protocol.TransferPreparePayload) protocol.TransferPrepareResult {
	fail := func(err error) protocol.TransferPrepareResult {
		return protocol.TransferPrepareResult{Error: err.Error()}
	}
	if !hubkey.ValidWorkerID(p.TransferID) {
		return fail(transferkey.ErrMalformed)
	}
	dir := outboxDir(d.stateDir())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err)
	}
	pruneDir(dir, outboxKeep)
	out := filepath.Join(dir, p.TransferID)
	var prep payload.Prepared
	var err error
	switch p.Kind {
	case protocol.TransferKindBundle:
		repo, verr := gitutil.ValidateWorkdir(p.Repo, d.cfg.AllowedRoots)
		if verr != nil {
			return fail(verr)
		}
		prep, err = payload.Bundle(ctx, repo, p.Refs, out)
	case protocol.TransferKindWorktree:
		src := p.Dir
		if src == "" {
			src = p.Repo
		}
		wt, verr := gitutil.ValidateWorkdir(src, d.cfg.AllowedRoots)
		if verr != nil {
			return fail(verr)
		}
		prep, err = payload.Tarball(ctx, wt, out)
	case protocol.TransferKindFiles:
		src := p.Dir
		if src == "" {
			src = p.Repo
		}
		base, verr := gitutil.ValidateWorkdir(src, d.cfg.AllowedRoots)
		if verr != nil {
			return fail(verr)
		}
		prep, err = payload.Files(ctx, base, p.Paths, out)
	default:
		return fail(fmt.Errorf("%w: kind %q", transferkey.ErrMalformed, p.Kind))
	}
	if err != nil {
		_ = os.Remove(out)
		return fail(err)
	}
	d.xfer.mu.Lock()
	d.xfer.init()
	d.xfer.outbox[p.TransferID] = prep
	d.xfer.mu.Unlock()
	return protocol.TransferPrepareResult{OK: true, Bytes: prep.Bytes, SHA256: prep.SHA256, Files: prep.Files,
		Refs: prep.Refs, RemoteURL: prep.RemoteURL, Repo: prep.Repo}
}

func (d *Daemon) outboxEntry(id string) (payload.Prepared, bool) {
	d.xfer.mu.Lock()
	defer d.xfer.mu.Unlock()
	d.xfer.init()
	p, ok := d.xfer.outbox[id]
	return p, ok
}

// grantPayload reads a signed grant's fields (the sender trusts its hub link; the
// receiver is the one that verifies the signature).
func grantPayload(sg protocol.SignedTransferGrant) (protocol.TransferGrant, error) {
	var g protocol.TransferGrant
	raw, err := base64.StdEncoding.DecodeString(sg.Payload)
	if err != nil || json.Unmarshal(raw, &g) != nil {
		return g, transferkey.ErrMalformed
	}
	return g, transferkey.Check(g)
}

func (d *Daemon) transferSend(ctx context.Context, p protocol.TransferSendPayload) protocol.TransferSendResult {
	g, err := grantPayload(p.Grant)
	if err != nil {
		return protocol.TransferSendResult{Error: err.Error()}
	}
	if g.From != d.cfg.WorkerID {
		return protocol.TransferSendResult{Error: transferkey.ErrWrongSender.Error()}
	}
	prep, ok := d.outboxEntry(p.PrepareID)
	if !ok {
		return protocol.TransferSendResult{Error: "nothing is prepared for this transfer"}
	}
	if prep.Bytes > g.MaxBytes {
		return protocol.TransferSendResult{Error: encoding.ErrTooLarge.Error()}
	}
	ctx, cancel := context.WithDeadline(ctx, g.NotAfter.Add(time.Hour))
	defer cancel()
	var directErr string
	if p.Direct != nil {
		res, accepted, err := d.sendDirect(ctx, prep, p.Grant, g, *p.Direct)
		if accepted || err == nil || !p.Relay {
			if err != nil {
				res.Error = err.Error()
			}
			return res
		}
		directErr = err.Error()
		d.logger.Info("transfer: direct path failed, relaying through the hub", "transfer_id", g.TransferID, "err", err)
	}
	if !p.Relay {
		return protocol.TransferSendResult{Error: "no path to the receiver"}
	}
	res, err := d.sendRelay(ctx, prep, g)
	res.DirectError = directErr
	if err != nil {
		res.Error = err.Error()
	}
	return res
}

// transferSSHConn is one ssh session to a peer's syred receive.
type transferSSHConn struct {
	stdin  io.WriteCloser
	stdout io.Reader
	wait   func() error
	stderr func() string
}

// dialTransferSSH starts ssh with args (tests replace it with an in-process receive).
var dialTransferSSH = func(ctx context.Context, args []string) (*transferSSHConn, error) {
	cmd := executil.CommandContext(ctx, "ssh", args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr tailWriter
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &transferSSHConn{stdin: stdin, stdout: stdout, wait: cmd.Wait, stderr: stderr.String}, nil
}

type tailWriter struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 4096 {
		t.buf = t.buf[len(t.buf)-4096:]
	}
	return len(p), nil
}

func (t *tailWriter) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// transferSSHArgs is the ssh argv to target's syred receive with this daemon's
// transfer key: the attach's hardening (only this key, no agent, no forwarding, strict
// host keys), a short connect timeout so a blocked path falls back quickly, and no ssh
// compression (the payload is already encoded per the grant).
func transferSSHArgs(t sshutil.Target, keyPath, knownHosts string) []string {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "PermitLocalCommand=no",
		"-o", "RemoteCommand=none",
		"-o", "RequestTTY=no",
		"-o", "Compression=no",
		"-o", "LogLevel=ERROR",
		"-T",
		"-i", keyPath,
	}
	if knownHosts != "" {
		args = append(args, "-o", `UserKnownHostsFile="`+knownHosts+`" ~/.ssh/known_hosts`)
	}
	if t.Port != "" {
		args = append(args, "-p", t.Port)
	}
	return append(args, "--", t.Destination(), "syred receive")
}

// openDirect starts ssh to direct's target and sends hello. The returned cleanup
// removes the temporary known_hosts file.
func (d *Daemon) openDirect(ctx context.Context, direct protocol.TransferDirect, hello receiveHello) (*transferSSHConn, func(), error) {
	t, err := sshutil.ParseTarget(direct.Target)
	if err != nil {
		return nil, func() {}, err
	}
	keyPath := transferkey.DaemonKeyPath(d.stateDir(), d.cfg.WorkerID)
	if _, err := os.Stat(keyPath); err != nil {
		return nil, func() {}, fmt.Errorf("no transfer key: %w", err)
	}
	cleanup := func() {}
	kh := ""
	if len(direct.KnownHosts) > 0 {
		f, err := os.CreateTemp(d.stateDir(), "transfer-known-hosts-")
		if err != nil {
			return nil, cleanup, err
		}
		for _, l := range direct.KnownHosts {
			if !strings.ContainsAny(l, "\r\n") {
				fmt.Fprintln(f, l)
			}
		}
		_ = f.Close()
		kh = f.Name()
		cleanup = func() { _ = os.Remove(kh) }
	}
	conn, err := dialTransferSSH(ctx, transferSSHArgs(t, keyPath, kh))
	if err != nil {
		return nil, cleanup, err
	}
	b, _ := json.Marshal(hello)
	if _, err := conn.stdin.Write(append(b, '\n')); err != nil {
		_ = conn.stdin.Close()
		_ = conn.wait()
		return nil, cleanup, sshError(conn, err)
	}
	return conn, cleanup, nil
}

// sshError prefers ssh's own message (stderr) over a broken pipe.
func sshError(conn *transferSSHConn, err error) error {
	if s := conn.stderr(); s != "" {
		return errors.New(s)
	}
	return err
}

// readReply reads one receiveReply line from r within timeout.
func readReply(ctx context.Context, br *bufio.Reader, timeout time.Duration) (receiveReply, error) {
	type res struct {
		r   receiveReply
		err error
	}
	ch := make(chan res, 1)
	go func() {
		line, err := br.ReadBytes('\n')
		if err != nil {
			ch <- res{err: err}
			return
		}
		var r receiveReply
		if err := json.Unmarshal(bytes.TrimSpace(line), &r); err != nil {
			ch <- res{err: fmt.Errorf("unexpected answer from the receiver: %q", truncate(string(line), 200))}
			return
		}
		ch <- res{r: r}
	}()
	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	select {
	case r := <-ch:
		return r.r, r.err
	case <-timer:
		return receiveReply{}, errors.New("the receiver did not answer in time")
	case <-ctx.Done():
		return receiveReply{}, ctx.Err()
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// sendDirect streams prep to the receiver's syred receive. accepted reports that the
// receiver spent the grant: after that, the transfer's fate is decided here (no relay).
func (d *Daemon) sendDirect(ctx context.Context, prep payload.Prepared, sg protocol.SignedTransferGrant, g protocol.TransferGrant, direct protocol.TransferDirect) (protocol.TransferSendResult, bool, error) {
	res := protocol.TransferSendResult{Path: protocol.TransferPathDirect, SHA256: prep.SHA256}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, cleanup, err := d.openDirect(sctx, direct, receiveHello{Grant: &sg})
	defer cleanup()
	if err != nil {
		return res, false, err
	}
	br := bufio.NewReader(conn.stdout)
	first, err := readReply(sctx, br, directHandshake)
	if err != nil || !first.Accepted {
		cancel()
		_ = conn.stdin.Close()
		_ = conn.wait()
		switch {
		case err == nil && first.Refused != "":
			err = fmt.Errorf("the receiver refused the grant: %s", first.Refused)
		case err == nil:
			err = errors.New("the receiver did not accept the grant")
		default:
			err = sshError(conn, err)
		}
		return res, false, err
	}
	res.Accepted = true
	enc, decoded, err := encodeFile(prep.File, g.Encoding, conn.stdin)
	res.EncodedBytes, res.DecodedBytes = enc, decoded
	if cerr := conn.stdin.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		cancel()
		_ = conn.wait()
		return res, true, sshError(conn, err)
	}
	last, rerr := readReply(sctx, br, 0)
	werr := conn.wait()
	switch {
	case rerr != nil:
		return res, true, sshError(conn, rerr)
	case last.Receipt == nil:
		return res, true, errors.New("the receiver sent no receipt")
	}
	res.Receipt = last.Receipt
	if !last.Receipt.OK {
		return res, true, fmt.Errorf("the receiver failed the transfer: %s", last.Receipt.Error)
	}
	if !strings.EqualFold(last.Receipt.SHA256, prep.SHA256) {
		return res, true, stage.ErrMismatch
	}
	_ = werr // receive exits 0 after a good receipt; anything else is already reported
	res.OK = true
	return res, true, nil
}

// encodeFile writes file to w through enc, returning the encoded and decoded counts.
func encodeFile(file, enc string, w io.Writer) (int64, int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	cw := &countingWriter{w: w}
	ew, err := encoding.NewWriter(cw, enc, 0)
	if err != nil {
		return 0, 0, err
	}
	n, err := io.Copy(ew, f)
	if cerr := ew.Close(); err == nil {
		err = cerr
	}
	return cw.n, n, err
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// transferProbe checks that this daemon can reach p.To's syred receive with its key.
func (d *Daemon) transferProbe(ctx context.Context, p protocol.TransferProbePayload) protocol.TransferProbeResult {
	start := time.Now()
	hubID := d.transferHubID()
	if hubID == "" {
		return protocol.TransferProbeResult{Error: "no hub grant key yet"}
	}
	sctx, cancel := context.WithTimeout(ctx, directHandshake)
	defer cancel()
	conn, cleanup, err := d.openDirect(sctx, p.Direct, receiveHello{Probe: true, HubID: hubID, To: p.To})
	defer cleanup()
	if err != nil {
		return protocol.TransferProbeResult{Error: err.Error(), Millis: time.Since(start).Milliseconds()}
	}
	r, err := readReply(sctx, bufio.NewReader(conn.stdout), directHandshake)
	_ = conn.stdin.Close()
	cancel()
	_ = conn.wait()
	ms := time.Since(start).Milliseconds()
	switch {
	case err != nil:
		return protocol.TransferProbeResult{Error: sshError(conn, err).Error(), Millis: ms}
	case !r.Probe:
		return protocol.TransferProbeResult{Error: "refused: " + r.Refused, Millis: ms}
	}
	return protocol.TransferProbeResult{OK: true, Millis: ms}
}

// transferHubID is the hub this daemon has a grant key from (the newest one).
func (d *Daemon) transferHubID() string {
	matches, _ := filepath.Glob(filepath.Join(d.stateDir(), "transfer-hub-*.pub"))
	var best string
	var bestT time.Time
	for _, m := range matches {
		id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), "transfer-hub-"), ".pub")
		if fi, err := os.Stat(m); err == nil && hubkey.ValidHubID(id) && fi.ModTime().After(bestT) {
			best, bestT = id, fi.ModTime()
		}
	}
	return best
}

// --- the relay, sender side ----------------------------------------------------------

type relaySource struct {
	id     string
	opened chan protocol.TransferRelayPayload
	done   chan protocol.TransferReceipt

	mu     sync.Mutex
	acked  uint64
	err    error
	signal chan struct{} // capacity 1: acked or err changed
}

func (s *relaySource) ack(seq uint64) {
	s.mu.Lock()
	if seq > s.acked {
		s.acked = seq
	}
	s.mu.Unlock()
	s.wake()
}

func (s *relaySource) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	s.wake()
}

func (s *relaySource) wake() {
	select {
	case s.signal <- struct{}{}:
	default:
	}
}

func (d *Daemon) relaySourceFor(id string) *relaySource {
	d.xfer.mu.Lock()
	defer d.xfer.mu.Unlock()
	d.xfer.init()
	return d.xfer.sources[id]
}

// relayWriter cuts the encoded stream into chunk frames, waiting for acks to keep at
// most relayWindow chunks in flight.
type relayWriter struct {
	ctx context.Context
	d   *Daemon
	s   *relaySource
	buf []byte
	seq uint64
	n   int64
}

func (w *relayWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		room := relayChunk - len(w.buf)
		take := min(room, len(p))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		if len(w.buf) == relayChunk {
			if err := w.flush(); err != nil {
				return total - len(p), err
			}
		}
	}
	return total, nil
}

func (w *relayWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	stall := time.NewTimer(relayStall)
	defer stall.Stop()
	for {
		w.s.mu.Lock()
		acked, err := w.s.acked, w.s.err
		w.s.mu.Unlock()
		if err != nil {
			return err
		}
		if w.seq-acked < relayWindow {
			break
		}
		select {
		case <-w.s.signal:
			stall.Reset(relayStall)
		case <-stall.C:
			return errors.New("the relay stalled: the receiver stopped acknowledging")
		case <-w.ctx.Done():
			return w.ctx.Err()
		}
	}
	w.seq++
	frame, err := protocol.EncodeTransferChunk(w.s.id, w.seq, w.buf)
	if err != nil {
		return err
	}
	w.d.enqueue(outboundMsg{msgType: websocket.MessageBinary, data: frame})
	w.n += int64(len(w.buf))
	w.buf = w.buf[:0]
	return nil
}

// sendRelay streams prep through the hub.
func (d *Daemon) sendRelay(ctx context.Context, prep payload.Prepared, g protocol.TransferGrant) (protocol.TransferSendResult, error) {
	res := protocol.TransferSendResult{Path: protocol.TransferPathRelay, SHA256: prep.SHA256}
	s := &relaySource{id: g.TransferID, opened: make(chan protocol.TransferRelayPayload, 1),
		done: make(chan protocol.TransferReceipt, 1), signal: make(chan struct{}, 1)}
	d.xfer.mu.Lock()
	d.xfer.init()
	if _, busy := d.xfer.sources[s.id]; busy {
		d.xfer.mu.Unlock()
		return res, errors.New("this transfer is already relaying")
	}
	d.xfer.sources[s.id] = s
	d.xfer.mu.Unlock()
	defer func() {
		d.xfer.mu.Lock()
		delete(d.xfer.sources, s.id)
		d.xfer.mu.Unlock()
	}()
	abort := func(err error) (protocol.TransferSendResult, error) {
		d.sendJSON(protocol.MsgTransferRelayAbort, protocol.TransferRelayPayload{TransferID: s.id, Error: err.Error()})
		return res, err
	}

	d.sendJSON(protocol.MsgTransferRelayOpen, protocol.TransferRelayPayload{TransferID: s.id})
	select {
	case o := <-s.opened:
		if !o.OK {
			return res, fmt.Errorf("the relay was refused: %s", o.Error)
		}
	case <-time.After(30 * time.Second):
		return abort(errors.New("the hub did not open the relay"))
	case <-ctx.Done():
		return abort(ctx.Err())
	}

	w := &relayWriter{ctx: ctx, d: d, s: s, buf: make([]byte, 0, relayChunk)}
	_, decoded, err := encodeFile(prep.File, g.Encoding, w)
	if err == nil {
		err = w.flush()
	}
	res.EncodedBytes, res.DecodedBytes = w.n, decoded
	if err != nil {
		return abort(err)
	}
	d.sendJSON(protocol.MsgTransferRelayClose, protocol.TransferRelayClose{TransferID: s.id, Chunks: w.seq, EncodedBytes: w.n})

	stall := time.NewTimer(relayStall + time.Duration(prep.Bytes/(1<<20))*time.Second)
	defer stall.Stop()
	for {
		select {
		case rec := <-s.done:
			res.Receipt = &rec
			if !rec.OK {
				return res, fmt.Errorf("the receiver failed the transfer: %s", rec.Error)
			}
			if !strings.EqualFold(rec.SHA256, prep.SHA256) {
				return res, stage.ErrMismatch
			}
			res.OK = true
			return res, nil
		case <-s.signal:
			s.mu.Lock()
			err := s.err
			s.mu.Unlock()
			if err != nil {
				return res, err
			}
		case <-stall.C:
			return abort(errors.New("the receiver did not confirm the transfer"))
		case <-ctx.Done():
			return abort(ctx.Err())
		}
	}
}

// --- the receiver ---------------------------------------------------------------------

// verifyExpected checks a grant the hub sent: signed by the hub key this daemon
// pinned, for this daemon, from the sender key the hub has on record.
func (d *Daemon) verifyExpected(sg protocol.SignedTransferGrant, senderKey string) (protocol.TransferGrant, error) {
	g, err := grantPayload(sg)
	if err != nil {
		return g, err
	}
	hubKey, err := transferkey.LoadHubKey(d.stateDir(), g.HubID)
	if err != nil {
		return g, transferkey.ErrBadSignature
	}
	return transferkey.Verify(sg, transferkey.Expect{HubKey: hubKey, To: d.cfg.WorkerID, From: g.From, SenderKey: senderKey, Now: d.hubNow()})
}

func (d *Daemon) transferExpect(p protocol.TransferExpectPayload) protocol.TransferExpectResult {
	g, err := d.verifyExpected(p.Grant, p.SenderPubKey)
	if err != nil {
		return protocol.TransferExpectResult{Error: err.Error()}
	}
	stage.Prune(d.stateDir(), stagingKeep)
	free, err := stage.CheckSpace(d.stateDir(), g.MaxBytes)
	if err != nil {
		return protocol.TransferExpectResult{Error: err.Error(), FreeBytes: free}
	}
	d.xfer.mu.Lock()
	d.xfer.init()
	now := d.hubNow() // grant times are the hub's
	for id, e := range d.xfer.expected {
		if now.After(e.grant.NotAfter) {
			delete(d.xfer.expected, id)
		}
	}
	d.xfer.expected[g.TransferID] = expectedTransfer{signed: p.Grant, grant: g, senderKey: p.SenderPubKey}
	d.xfer.mu.Unlock()
	return protocol.TransferExpectResult{OK: true, FreeBytes: free}
}

type relayItem struct {
	seq   uint64
	data  []byte
	close *protocol.TransferRelayClose
	abort error
}

type relaySink struct {
	id    string
	items chan relayItem
	once  sync.Once
	dead  chan struct{}
}

// push hands an item to the sink without blocking the link; a sender that overruns
// the window fails its transfer.
func (s *relaySink) push(it relayItem) {
	select {
	case <-s.dead:
	case s.items <- it:
	default:
		s.once.Do(func() { close(s.dead) })
	}
}

func (d *Daemon) relaySinkFor(id string) *relaySink {
	d.xfer.mu.Lock()
	defer d.xfer.mu.Unlock()
	d.xfer.init()
	return d.xfer.sinks[id]
}

// openRelaySink spends an expected grant and starts staging its relayed stream.
func (d *Daemon) openRelaySink(ctx context.Context, id string) error {
	d.xfer.mu.Lock()
	d.xfer.init()
	e, ok := d.xfer.expected[id]
	_, busy := d.xfer.sinks[id]
	d.xfer.mu.Unlock()
	if !ok {
		return errors.New("no such transfer is expected")
	}
	if busy {
		return transferkey.ErrUsed
	}
	// Re-verify (it may have expired since transfer.expect) and spend it.
	g, err := d.verifyExpected(e.signed, e.senderKey)
	if err != nil {
		return err
	}
	if err := transferkey.LedgerFor(d.stateDir()).Spend(g, time.Now()); err != nil {
		return err
	}
	s := &relaySink{id: id, items: make(chan relayItem, relayWindow+8), dead: make(chan struct{})}
	d.xfer.mu.Lock()
	delete(d.xfer.expected, id)
	d.xfer.sinks[id] = s
	d.xfer.mu.Unlock()
	go d.runRelaySink(ctx, s, g)
	return nil
}

func (d *Daemon) runRelaySink(ctx context.Context, s *relaySink, g protocol.TransferGrant) {
	defer func() {
		d.xfer.mu.Lock()
		delete(d.xfer.sinks, s.id)
		d.xfer.mu.Unlock()
		s.once.Do(func() { close(s.dead) })
	}()
	pr, pw := io.Pipe()
	type result struct {
		rec protocol.TransferReceipt
		err error
	}
	got := make(chan result, 1)
	go func() {
		rec, err := stage.Receive(ctx, d.stateDir(), g, protocol.TransferPathRelay, pr)
		_ = pr.CloseWithError(errors.New("the receiver stopped reading"))
		got <- result{rec, err}
	}()
	finish := func(r result) {
		rec := r.rec
		if r.err != nil {
			rec.OK, rec.Error = false, r.err.Error()
		}
		rec.TransferID = s.id
		d.sendJSON(protocol.MsgTransferRelayDone, rec)
	}
	fail := func(err error) {
		_ = pw.CloseWithError(err)
		r := <-got
		if r.err == nil {
			r.err = err
		}
		stage.Discard(d.stateDir(), g.Dest)
		finish(r)
	}
	var next uint64 = 1
	var wire int64
	idle := time.NewTimer(relayStall)
	defer idle.Stop()
	for {
		select {
		case it := <-s.items:
			idle.Reset(relayStall)
			switch {
			case it.abort != nil:
				fail(fmt.Errorf("the sender aborted: %w", it.abort))
				return
			case it.close != nil:
				if it.close.Chunks != next-1 || it.close.EncodedBytes != wire {
					fail(fmt.Errorf("%w: the relay lost chunks", encoding.ErrCorrupt))
					return
				}
				_ = pw.Close()
				finish(<-got)
				return
			case it.seq != next:
				fail(fmt.Errorf("%w: chunk %d arrived, expected %d", encoding.ErrCorrupt, it.seq, next))
				return
			}
			if _, err := pw.Write(it.data); err != nil {
				fail(err)
				return
			}
			wire += int64(len(it.data))
			if next%relayAckEvery == 0 {
				d.sendJSON(protocol.MsgTransferRelayAck, protocol.TransferRelayAck{TransferID: s.id, Seq: next})
			}
			next++
		case <-s.dead:
			fail(errors.New("the sender overran the relay window"))
			return
		case <-idle.C:
			fail(errors.New("the relay stalled: no data from the sender"))
			return
		case <-ctx.Done():
			fail(ctx.Err())
			return
		}
	}
}

func (d *Daemon) transferCommit(p protocol.TransferCommitPayload) protocol.TransferCommitResult {
	path, err := stage.Commit(d.stateDir(), p.Dest, p.SHA256)
	if err != nil {
		return protocol.TransferCommitResult{Error: err.Error()}
	}
	return protocol.TransferCommitResult{OK: true, Path: path}
}

func (d *Daemon) transferDiscard(p protocol.TransferDiscardPayload) {
	if p.Dest != "" {
		stage.Discard(d.stateDir(), p.Dest)
	}
	if hubkey.ValidWorkerID(p.TransferID) {
		d.xfer.mu.Lock()
		d.xfer.init()
		prep, ok := d.xfer.outbox[p.TransferID]
		delete(d.xfer.outbox, p.TransferID)
		d.xfer.mu.Unlock()
		if ok {
			_ = os.Remove(prep.File)
		}
	}
}

// --- the shared-remote path ---------------------------------------------------------

func (d *Daemon) transferRemotePush(ctx context.Context, p protocol.TransferRemotePushPayload) protocol.TransferRemoteResult {
	prep, ok := d.outboxEntry(p.TransferID)
	if !ok || len(prep.Refs) == 0 {
		return protocol.TransferRemoteResult{Error: "no bundle is prepared for this transfer"}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	refs, err := payload.Push(ctx, prep.Repo, p.RemoteURL, p.TransferID, prep.Refs)
	if err != nil {
		return protocol.TransferRemoteResult{Error: err.Error()}
	}
	return protocol.TransferRemoteResult{OK: true, Refs: refs}
}

func (d *Daemon) transferRemoteCleanup(ctx context.Context, p protocol.TransferRemotePushPayload, prep payload.Prepared) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := payload.Cleanup(ctx, prep.Repo, p.RemoteURL, p.TransferID, prep.Refs); err != nil {
		d.logger.Warn("transfer: remote refs not deleted", "transfer_id", p.TransferID, "err", err)
	}
}

func (d *Daemon) transferRemoteFetch(ctx context.Context, p protocol.TransferRemoteFetchPayload) protocol.TransferRemoteResult {
	g, err := d.verifyExpected(p.Grant, p.SenderPubKey)
	if err != nil {
		return protocol.TransferRemoteResult{Error: err.Error()}
	}
	repo, err := gitutil.ValidateWorkdir(p.Repo, d.cfg.AllowedRoots)
	if err != nil {
		return protocol.TransferRemoteResult{Error: err.Error()}
	}
	if err := transferkey.LedgerFor(d.stateDir()).Spend(g, time.Now()); err != nil {
		return protocol.TransferRemoteResult{Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	refs, err := payload.Fetch(ctx, repo, p.RemoteURL, prepIDFromRefs(p.Refs), p.Refs)
	if err != nil {
		return protocol.TransferRemoteResult{Error: err.Error()}
	}
	return protocol.TransferRemoteResult{OK: true, Refs: refs}
}

// prepIDFromRefs is the transfer namespace the pushed refs share
// (refs/syre/transfer/<id>/...), "" when they don't share one.
func prepIDFromRefs(refs map[string]string) string {
	id := ""
	for r := range refs {
		rest, ok := strings.CutPrefix(r, protocol.TransferRemoteRefPrefix)
		if !ok {
			return ""
		}
		this, _, _ := strings.Cut(rest, "/")
		if id != "" && this != id {
			return ""
		}
		id = this
	}
	if !hubkey.ValidWorkerID(id) {
		return ""
	}
	return id
}

// pruneDir removes files in dir older than maxAge.
func pruneDir(dir string, maxAge time.Duration) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > maxAge {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}
