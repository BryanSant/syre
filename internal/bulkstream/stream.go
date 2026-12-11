// Package bulkstream implements Syre's unified binary stream protocol over the
// uncompressed bulk WebSocket channel (internal/protocol/stream.go). Both the hub and
// syred embed an Endpoint to pull (fs.read, worker.update) and push (file.upload) binary
// files with sliding-window flow control and selective zstd/none compression.
package bulkstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/worker/ackwindow"
)

const (
	// WindowSize is how many 256 KiB stream frames may be in flight unacknowledged
	// (2 MiB window keeps WAN pipes full without unbounded memory growth).
	WindowSize = 8
	// StallTimeout fails a stream when the peer stops acknowledging or sending data.
	StallTimeout = 60 * time.Second
	// ReadyTimeout bounds waiting for stream.ready after stream.open.
	ReadyTimeout = 30 * time.Second
	// ackTimeout bounds queueing a flow-control ack or done message on the control link.
	ackTimeout = 10 * time.Second
	// recvQueueCap bounds unread frames buffered per active stream receiver.
	recvQueueCap = WindowSize * 2
	// MaxServedPerPeer is how many streams one peer may have open on this endpoint at a
	// time (each holds a goroutine, a file and up to recvQueueCap frames); a stream.open
	// past it is refused.
	MaxServedPerPeer = 16
)

// streamKey names one stream: ids are scoped to the link they were opened on, so a peer
// can neither reach nor displace another peer's stream by reusing its id.
type streamKey struct {
	peer string
	id   string
}

// Peer is one live machine link as bulkstream sees it: JSON control messages ride the
// compressed control link, and FrameStreamData binary frames ride the uncompressed bulk
// WebSocket.
type Peer interface {
	// Key uniquely identifies this link instance so frames and disconnects match it.
	Key() string
	// SendJSON sends a control envelope on this link.
	SendJSON(ctx context.Context, msgType string, payload any) error
	// SendBulk sends a FrameStreamData binary frame on this link's uncompressed bulk
	// channel.
	SendBulk(ctx context.Context, frame []byte) error
	// Compresses reports whether app-level zstd compression is worthwhile on this link
	// (true for outbound/ssh WAN links, false for local sockets).
	Compresses() bool
	// Done is closed when the control link ends.
	Done() <-chan struct{}
}

// OpenHandler handles an incoming stream.open of a registered StreamKind. It runs in its
// own goroutine.
type OpenHandler func(ctx context.Context, peer Peer, open protocol.StreamOpen)

// ChooseEncoding picks TransferEncodingNone or TransferEncodingZstd for a stream over
// peer: local links never compress, and WAN/SSH links bypass zstd for already-compressed
// or tiny payloads.
func ChooseEncoding(peer Peer, name string, head []byte, totalSize int64) protocol.TransferEncoding {
	if peer == nil || !peer.Compresses() {
		return protocol.TransferEncodingNone
	}
	return encoding.Choose(name, head, totalSize)
}

// Endpoint routes stream control messages and FrameStreamData frames for one hub or
// daemon.
type Endpoint struct {
	mu       sync.Mutex
	handlers map[protocol.StreamKind]OpenHandler
	pulls    map[streamKey]*pullState
	pushes   map[streamKey]*pushState
	senders  map[streamKey]*sendState
	recvs    map[streamKey]*recvState
	// serving are the incoming streams whose handler runs; served counts them per peer.
	serving map[streamKey]struct{}
	served  map[string]int
}

// New returns a ready Endpoint.
func New() *Endpoint {
	return &Endpoint{
		handlers: map[protocol.StreamKind]OpenHandler{},
		pulls:    map[streamKey]*pullState{},
		pushes:   map[streamKey]*pushState{},
		senders:  map[streamKey]*sendState{},
		recvs:    map[streamKey]*recvState{},
		serving:  map[streamKey]struct{}{},
		served:   map[string]int{},
	}
}

// Handle registers h for incoming stream.open requests of kind.
func (e *Endpoint) Handle(kind protocol.StreamKind, h OpenHandler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, dup := e.handlers[kind]; dup {
		panic("bulkstream: duplicate handler for " + string(kind))
	}
	e.handlers[kind] = h
}

// HandleMessage dispatches one stream.* JSON envelope from peer.
func (e *Endpoint) HandleMessage(ctx context.Context, peer Peer, env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgStreamOpen:
		p, err := protocol.DecodePayload[protocol.StreamOpen](env)
		if err != nil {
			return true
		}
		e.onOpen(ctx, peer, p)
		return true
	case protocol.MsgStreamReady:
		p, err := protocol.DecodePayload[protocol.StreamReady](env)
		if err != nil {
			return true
		}
		e.onReady(peer.Key(), p)
		return true
	case protocol.MsgStreamAck:
		p, err := protocol.DecodePayload[protocol.StreamAck](env)
		if err != nil {
			return true
		}
		e.onAck(peer.Key(), p)
		return true
	case protocol.MsgStreamDone:
		p, err := protocol.DecodePayload[protocol.StreamDone](env)
		if err != nil {
			return true
		}
		e.onDone(peer.Key(), p)
		return true
	case protocol.MsgStreamAbort:
		p, err := protocol.DecodePayload[protocol.StreamAbort](env)
		if err != nil {
			return true
		}
		e.onAbort(peer.Key(), p)
		return true
	}
	return false
}

// HandleFrame dispatches one FrameStreamData binary frame from peer.
func (e *Endpoint) HandleFrame(peer Peer, raw []byte) {
	id, seq, flags, data, err := protocol.DecodeStreamData(raw)
	if err != nil {
		return
	}
	e.mu.Lock()
	r := e.recvs[streamKey{peer.Key(), id}]
	e.mu.Unlock()
	if r == nil {
		return
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	r.push(frameItem{seq: seq, flags: flags, data: cp})
}

// PeerClosed aborts every stream associated with peerKey when its link drops.
func (e *Endpoint) PeerClosed(peerKey string) {
	linkErr := errors.New("the link ended")
	e.mu.Lock()
	var pulls []*pullState
	for k, st := range e.pulls {
		if k.peer == peerKey {
			pulls = append(pulls, st)
			delete(e.pulls, k)
		}
	}
	var pushes []*pushState
	for k, st := range e.pushes {
		if k.peer == peerKey {
			pushes = append(pushes, st)
			delete(e.pushes, k)
		}
	}
	var senders []*sendState
	for k, st := range e.senders {
		if k.peer == peerKey {
			senders = append(senders, st)
			delete(e.senders, k)
		}
	}
	var recvs []*recvState
	for k, st := range e.recvs {
		if k.peer == peerKey {
			recvs = append(recvs, st)
			delete(e.recvs, k)
		}
	}
	e.mu.Unlock()

	for _, st := range pulls {
		trySend(st.ready, protocol.StreamReady{ID: st.id, Error: linkErr.Error()})
	}
	for _, st := range pushes {
		trySend(st.ready, protocol.StreamReady{ID: st.id, Error: linkErr.Error()})
		trySend(st.done, protocol.StreamDone{ID: st.id, Error: linkErr.Error()})
	}
	for _, st := range senders {
		st.win.Fail(linkErr)
	}
	for _, st := range recvs {
		st.fail(linkErr)
	}
}

func (e *Endpoint) onOpen(ctx context.Context, peer Peer, open protocol.StreamOpen) {
	if len(open.ID) != protocol.FrameTaskIDSize {
		_ = sendReady(ctx, peer, protocol.StreamReady{ID: open.ID, Error: "invalid stream id"})
		return
	}
	k := streamKey{peer.Key(), open.ID}
	e.mu.Lock()
	h := e.handlers[open.Kind]
	refusal := ""
	switch {
	case h == nil:
		refusal = fmt.Sprintf("unsupported stream kind %q", open.Kind)
	case e.inUse(k):
		// Refusing would answer the stream that already has this id: the opener broke
		// the protocol, so the second open is dropped.
		e.mu.Unlock()
		return
	case e.served[k.peer] >= MaxServedPerPeer:
		refusal = fmt.Sprintf("too many open streams (%d)", MaxServedPerPeer)
	default:
		e.serving[k] = struct{}{}
		e.served[k.peer]++
	}
	e.mu.Unlock()
	if refusal != "" {
		_ = sendReady(ctx, peer, protocol.StreamReady{ID: open.ID, Error: refusal})
		return
	}
	go func() {
		defer func() {
			e.mu.Lock()
			delete(e.serving, k)
			if e.served[k.peer]--; e.served[k.peer] <= 0 {
				delete(e.served, k.peer)
			}
			e.mu.Unlock()
		}()
		h(ctx, peer, open)
	}()
}

// inUse reports whether a stream named k is open in either direction. e.mu is held.
func (e *Endpoint) inUse(k streamKey) bool {
	_, serving := e.serving[k]
	return serving || e.pulls[k] != nil || e.pushes[k] != nil || e.senders[k] != nil || e.recvs[k] != nil
}

func (e *Endpoint) onReady(peerKey string, p protocol.StreamReady) {
	k := streamKey{peerKey, p.ID}
	e.mu.Lock()
	pull := e.pulls[k]
	push := e.pushes[k]
	e.mu.Unlock()
	if pull != nil {
		trySend(pull.ready, p)
	}
	if push != nil {
		trySend(push.ready, p)
	}
}

func (e *Endpoint) onAck(peerKey string, p protocol.StreamAck) {
	e.mu.Lock()
	s := e.senders[streamKey{peerKey, p.ID}]
	e.mu.Unlock()
	if s != nil {
		s.win.Ack(p.Seq)
	}
}

func (e *Endpoint) onDone(peerKey string, p protocol.StreamDone) {
	k := streamKey{peerKey, p.ID}
	e.mu.Lock()
	push := e.pushes[k]
	s := e.senders[k]
	e.mu.Unlock()
	if push != nil {
		trySend(push.done, p)
	}
	if !p.OK && s != nil {
		s.win.Fail(errors.New(p.Error))
	}
}

func (e *Endpoint) onAbort(peerKey string, p protocol.StreamAbort) {
	msg := p.Error
	if msg == "" {
		msg = "stream aborted by peer"
	}
	err := errors.New(msg)
	k := streamKey{peerKey, p.ID}
	e.mu.Lock()
	s := e.senders[k]
	r := e.recvs[k]
	push := e.pushes[k]
	pull := e.pulls[k]
	e.mu.Unlock()
	if s != nil {
		s.win.Fail(err)
	}
	if r != nil {
		r.fail(err)
	}
	if push != nil {
		trySend(push.ready, protocol.StreamReady{ID: p.ID, Error: msg})
		trySend(push.done, protocol.StreamDone{ID: p.ID, Error: msg})
	}
	if pull != nil {
		trySend(pull.ready, protocol.StreamReady{ID: p.ID, Error: msg})
	}
}

// --- Pull (opener reads bytes from responder) ----------------------------------------

type pullState struct {
	id    string
	ready chan protocol.StreamReady
}

// Pull opens a pull stream on peer and returns the responder's StreamReady metadata plus
// a decoded io.ReadCloser for the stream's bytes. Closing the returned reader aborts the
// stream if EOF has not been reached. maxBytes caps total decoded bytes (<= 0 uses
// ready.Size).
func (e *Endpoint) Pull(ctx context.Context, peer Peer, open protocol.StreamOpen, maxBytes int64) (protocol.StreamReady, io.ReadCloser, error) {
	if open.ID == "" {
		open.ID = ids.UUID()
	}
	ps := &pullState{id: open.ID, ready: make(chan protocol.StreamReady, 1)}
	// Register the receiver BEFORE sending stream.open so frames arriving on the bulk WS
	// immediately after stream.ready are never dropped.
	r := newRecvState(open.ID, peer)
	k := streamKey{peer.Key(), open.ID}
	e.mu.Lock()
	e.pulls[k] = ps
	e.recvs[k] = r
	e.mu.Unlock()
	cleanupAll := func() {
		e.mu.Lock()
		delete(e.pulls, k)
		delete(e.recvs, k)
		e.mu.Unlock()
	}
	if err := peer.SendJSON(ctx, protocol.MsgStreamOpen, open); err != nil {
		cleanupAll()
		r.closeLocal(err)
		return protocol.StreamReady{}, nil, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, ReadyTimeout)
	defer cancel()
	var ready protocol.StreamReady
	select {
	case ready = <-ps.ready:
	case <-peer.Done():
		cleanupAll()
		r.closeLocal(errors.New("the link ended"))
		return protocol.StreamReady{}, nil, errors.New("the link ended")
	case <-waitCtx.Done():
		cleanupAll()
		err := waitCtx.Err()
		if ctx.Err() == nil {
			err = errors.New("timed out waiting for stream.ready")
		}
		sendAbort(peer, open.ID, err.Error())
		r.closeLocal(err)
		return protocol.StreamReady{}, nil, err
	}
	e.mu.Lock()
	delete(e.pulls, k)
	e.mu.Unlock()
	if !ready.OK {
		e.mu.Lock()
		delete(e.recvs, k)
		e.mu.Unlock()
		r.closeLocal(errors.New(ready.Error))
		return ready, nil, errors.New(ready.Error)
	}
	enc := ready.Encoding
	if enc == "" {
		enc = protocol.TransferEncodingNone
	}
	capBytes := maxBytes
	if capBytes <= 0 {
		capBytes = ready.Size
	}
	body, err := r.startReader(ctx, enc, capBytes, func() {
		e.mu.Lock()
		delete(e.recvs, k)
		e.mu.Unlock()
	})
	if err != nil {
		e.mu.Lock()
		delete(e.recvs, k)
		e.mu.Unlock()
		sendAbort(peer, open.ID, err.Error())
		return ready, nil, err
	}
	return ready, body, nil
}

// ServePull answers an incoming pull stream.open with ready and streams src encoded with
// ready.Encoding over peer's bulk channel.
func (e *Endpoint) ServePull(ctx context.Context, peer Peer, id string, ready protocol.StreamReady, src io.Reader) error {
	ready.ID = id
	ready.OK = true
	if ready.Encoding == "" {
		ready.Encoding = protocol.TransferEncodingNone
	}
	s := &sendState{id: id, win: ackwindow.New()}
	k := streamKey{peer.Key(), id}
	e.mu.Lock()
	e.senders[k] = s
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.senders, k)
		e.mu.Unlock()
	}()
	if err := sendReady(ctx, peer, ready); err != nil {
		return err
	}
	err := sendAll(ctx, peer, s, ready.Encoding, src)
	if err != nil && s.win.Err() == nil {
		sendAbort(peer, id, err.Error())
	}
	return err
}

// RefuseOpen answers an incoming stream.open with an error StreamReady.
func RefuseOpen(ctx context.Context, peer Peer, id, code, errMsg string) {
	_ = sendReady(ctx, peer, protocol.StreamReady{ID: id, OK: false, Code: code, Error: errMsg})
}

// --- Push (opener writes bytes to responder) -----------------------------------------

type pushState struct {
	id    string
	ready chan protocol.StreamReady
	done  chan protocol.StreamDone
}

// Push opens a push stream on peer, streams src encoded with open.Encoding over the
// uncompressed bulk channel, and waits for the responder's StreamDone result.
func (e *Endpoint) Push(ctx context.Context, peer Peer, open protocol.StreamOpen, src io.Reader) (protocol.StreamDone, error) {
	if open.ID == "" {
		open.ID = ids.UUID()
	}
	if open.Encoding == "" {
		open.Encoding = protocol.TransferEncodingNone
	}
	ps := &pushState{
		id:    open.ID,
		ready: make(chan protocol.StreamReady, 1),
		done:  make(chan protocol.StreamDone, 1),
	}
	s := &sendState{id: open.ID, win: ackwindow.New()}
	k := streamKey{peer.Key(), open.ID}
	e.mu.Lock()
	e.pushes[k] = ps
	e.senders[k] = s
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.pushes, k)
		delete(e.senders, k)
		e.mu.Unlock()
	}()
	if err := peer.SendJSON(ctx, protocol.MsgStreamOpen, open); err != nil {
		return protocol.StreamDone{}, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, ReadyTimeout)
	defer cancel()
	select {
	case ready := <-ps.ready:
		if !ready.OK {
			return protocol.StreamDone{}, errors.New(ready.Error)
		}
	case <-peer.Done():
		return protocol.StreamDone{}, errors.New("the link ended")
	case <-waitCtx.Done():
		err := waitCtx.Err()
		if ctx.Err() == nil {
			err = errors.New("timed out waiting for stream.ready")
		}
		sendAbort(peer, open.ID, err.Error())
		return protocol.StreamDone{}, err
	}
	if err := sendAll(ctx, peer, s, open.Encoding, src); err != nil {
		if s.win.Err() == nil {
			sendAbort(peer, open.ID, err.Error())
		}
		// Prefer the responder's done error if one arrived.
		select {
		case dn := <-ps.done:
			if dn.Error != "" {
				return dn, errors.New(dn.Error)
			}
		default:
		}
		return protocol.StreamDone{}, err
	}
	doneCtx, doneCancel := context.WithTimeout(ctx, StallTimeout)
	defer doneCancel()
	select {
	case dn := <-ps.done:
		if !dn.OK {
			return dn, errors.New(dn.Error)
		}
		return dn, nil
	case <-peer.Done():
		return protocol.StreamDone{}, errors.New("the link ended")
	case <-doneCtx.Done():
		err := doneCtx.Err()
		if ctx.Err() == nil {
			err = errors.New("timed out waiting for stream.done")
		}
		sendAbort(peer, open.ID, err.Error())
		return protocol.StreamDone{}, err
	}
}

// ServePush accepts an incoming push stream, sends stream.ready, hands the decoded stream
// reader to consume, and sends stream.done with the result.
func (e *Endpoint) ServePush(ctx context.Context, peer Peer, open protocol.StreamOpen, maxBytes int64, consume func(r io.Reader) protocol.StreamDone) {
	enc := open.Encoding
	if enc == "" {
		enc = protocol.TransferEncodingNone
	}
	if !encoding.Valid(enc) {
		RefuseOpen(ctx, peer, open.ID, "", fmt.Sprintf("unknown stream encoding %q", enc))
		return
	}
	if maxBytes > 0 && open.Size > maxBytes {
		RefuseOpen(ctx, peer, open.ID, "", fmt.Sprintf("stream exceeds %d byte limit", maxBytes))
		return
	}
	r := newRecvState(open.ID, peer)
	k := streamKey{peer.Key(), open.ID}
	e.mu.Lock()
	e.recvs[k] = r
	e.mu.Unlock()
	cleanup := func() {
		e.mu.Lock()
		delete(e.recvs, k)
		e.mu.Unlock()
	}
	capBytes := maxBytes
	if capBytes <= 0 {
		capBytes = open.Size
	}
	body, err := r.startReader(ctx, enc, capBytes, cleanup)
	if err != nil {
		cleanup()
		RefuseOpen(ctx, peer, open.ID, "", err.Error())
		return
	}
	if err := sendReady(ctx, peer, protocol.StreamReady{ID: open.ID, OK: true}); err != nil {
		_ = body.Close()
		return
	}
	done := consume(body)
	done.ID = open.ID
	// The result goes first and stands for the stream's end: an abort sent for a stream
	// the consumer left unread would reach the opener before it and hide why.
	body.ended.Store(true)
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ackTimeout)
	defer cancel()
	_ = peer.SendJSON(dctx, protocol.MsgStreamDone, done)
	_ = body.Close()
}

// --- Sender mechanics ---------------------------------------------------------------

type sendState struct {
	id  string
	win *ackwindow.Window
}

type chunkWriter struct {
	ctx  context.Context
	peer Peer
	s    *sendState
	buf  []byte
	seq  uint64
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		room := protocol.MaxStreamChunk - len(w.buf)
		take := min(room, len(p))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		if len(w.buf) == protocol.MaxStreamChunk {
			if err := w.send(0); err != nil {
				return total - len(p), err
			}
		}
	}
	return total, nil
}

func (w *chunkWriter) send(flags byte) error {
	if err := w.s.win.Wait(w.ctx, w.seq, WindowSize, StallTimeout, w.peer.Done()); err != nil {
		return err
	}
	w.seq++
	frame, err := protocol.EncodeStreamData(w.s.id, w.seq, flags, w.buf)
	if err != nil {
		return err
	}
	if err := w.peer.SendBulk(w.ctx, frame); err != nil {
		return err
	}
	w.buf = w.buf[:0]
	return nil
}

func sendAll(ctx context.Context, peer Peer, s *sendState, enc protocol.TransferEncoding, src io.Reader) error {
	cw := &chunkWriter{ctx: ctx, peer: peer, s: s, buf: make([]byte, 0, protocol.MaxStreamChunk)}
	ew, err := encoding.NewWriter(cw, enc, 0)
	if err != nil {
		return err
	}
	if _, err := io.Copy(ew, src); err != nil {
		_ = ew.Close()
		return err
	}
	if err := ew.Close(); err != nil {
		return err
	}
	// Send the final buffered chunk (or a 0-byte frame) with StreamFlagEOF in-band on
	// the bulk socket so EOF is strictly ordered after every preceding data chunk.
	return cw.send(protocol.StreamFlagEOF)
}

// --- Receiver mechanics -------------------------------------------------------------

type frameItem struct {
	seq   uint64
	flags byte
	data  []byte
}

type recvState struct {
	id       string
	peer     Peer
	items    chan frameItem
	dead     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	abortErr error
}

func newRecvState(id string, peer Peer) *recvState {
	return &recvState{
		id:    id,
		peer:  peer,
		items: make(chan frameItem, recvQueueCap),
		dead:  make(chan struct{}),
	}
}

func (r *recvState) push(it frameItem) {
	select {
	case <-r.dead:
	case r.items <- it:
	default:
		r.fail(errors.New("sender overran stream window"))
	}
}

func (r *recvState) fail(err error) {
	r.mu.Lock()
	if r.abortErr == nil {
		r.abortErr = err
	}
	r.mu.Unlock()
	r.once.Do(func() { close(r.dead) })
}

func (r *recvState) err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.abortErr != nil {
		return r.abortErr
	}
	return errors.New("stream closed")
}

func (r *recvState) closeLocal(err error) {
	r.fail(err)
}

func (r *recvState) startReader(ctx context.Context, enc protocol.TransferEncoding, maxDecoded int64, onCleanup func()) (*streamReadCloser, error) {
	pr, pw := io.Pipe()
	decCap := maxDecoded
	if decCap <= 0 {
		decCap = 1 // allow empty (0-byte) streams through encoding.NewReader
	}
	dec, err := encoding.NewReader(pr, enc, decCap)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	rctx, cancel := context.WithCancel(ctx)
	eofReached := make(chan struct{})
	go func() {
		defer onCleanup()
		defer cancel()
		var next uint64 = 1
		stall := time.NewTimer(StallTimeout)
		defer stall.Stop()
		for {
			select {
			case it := <-r.items:
				stall.Reset(StallTimeout)
				if it.seq != next {
					_ = pw.CloseWithError(fmt.Errorf("stream frame %d arrived after %d", it.seq, next-1))
					return
				}
				if len(it.data) > 0 {
					if _, werr := pw.Write(it.data); werr != nil {
						return
					}
				}
				actx, acancel := context.WithTimeout(rctx, ackTimeout)
				_ = r.peer.SendJSON(actx, protocol.MsgStreamAck, protocol.StreamAck{ID: r.id, Seq: next})
				acancel()
				next++
				if it.flags&protocol.StreamFlagEOF != 0 {
					close(eofReached)
					_ = pw.Close()
					return
				}
			case <-r.dead:
				_ = pw.CloseWithError(r.err())
				return
			case <-r.peer.Done():
				_ = pw.CloseWithError(errors.New("the link ended"))
				return
			case <-stall.C:
				_ = pw.CloseWithError(errors.New("the peer stopped sending stream data"))
				return
			case <-rctx.Done():
				_ = pw.CloseWithError(rctx.Err())
				return
			}
		}
	}()
	return &streamReadCloser{
		dec:        dec,
		pr:         pr,
		cancel:     cancel,
		peer:       r.peer,
		id:         r.id,
		eofReached: eofReached,
		exactZero:  maxDecoded == 0,
	}, nil
}

type streamReadCloser struct {
	dec        io.ReadCloser
	pr         *io.PipeReader
	cancel     context.CancelFunc
	peer       Peer
	id         string
	eofReached <-chan struct{}
	exactZero  bool
	closeOnce  sync.Once
	// ended is set when the stream's end was told to the peer another way (a push's
	// stream.done): Close then sends no abort.
	ended atomic.Bool
}

func (s *streamReadCloser) Read(p []byte) (int, error) {
	if s.exactZero {
		var b [1]byte
		n, err := s.dec.Read(b[:])
		if n > 0 {
			return 0, encoding.ErrTooLarge
		}
		return 0, err
	}
	return s.dec.Read(p)
}

func (s *streamReadCloser) Close() error {
	var err error
	s.closeOnce.Do(func() {
		select {
		case <-s.eofReached:
		default:
			if !s.ended.Load() {
				sendAbort(s.peer, s.id, "receiver closed stream early")
			}
		}
		s.cancel()
		_ = s.pr.Close()
		err = s.dec.Close()
	})
	return err
}

func sendReady(ctx context.Context, peer Peer, r protocol.StreamReady) error {
	rctx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()
	return peer.SendJSON(rctx, protocol.MsgStreamReady, r)
}

func sendAbort(peer Peer, id, msg string) {
	actx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = peer.SendJSON(actx, protocol.MsgStreamAbort, protocol.StreamAbort{ID: id, Error: msg})
}

func trySend[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}
