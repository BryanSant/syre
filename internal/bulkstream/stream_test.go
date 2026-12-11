package bulkstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

type memPeer struct {
	key        string
	compresses bool
	remote     *Endpoint
	remotePeer *memPeer
	done       chan struct{}
	once       sync.Once
	wireBytes  atomic.Int64
}

func newPair(compresses bool) (aEP, bEP *Endpoint, aPeer, bPeer *memPeer) {
	aEP, bEP = New(), New()
	aPeer = &memPeer{key: "a->b", compresses: compresses, remote: bEP, done: make(chan struct{})}
	bPeer = &memPeer{key: "b->a", compresses: compresses, remote: aEP, done: make(chan struct{})}
	aPeer.remotePeer = bPeer
	bPeer.remotePeer = aPeer
	return
}

func (p *memPeer) Key() string      { return p.key }
func (p *memPeer) Compresses() bool { return p.compresses }
func (p *memPeer) Done() <-chan struct{} {
	return p.done
}

func (p *memPeer) close() {
	p.once.Do(func() {
		close(p.done)
		p.remote.PeerClosed(p.remotePeer.Key())
	})
}

func (p *memPeer) SendJSON(ctx context.Context, msgType string, payload any) error {
	select {
	case <-p.done:
		return errors.New("link closed")
	default:
	}
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return err
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		return err
	}
	go p.remote.HandleMessage(ctx, p.remotePeer, env)
	return nil
}

func (p *memPeer) SendBulk(_ context.Context, frame []byte) error {
	select {
	case <-p.done:
		return errors.New("link closed")
	default:
	}
	p.wireBytes.Add(int64(len(frame)))
	cp := append([]byte(nil), frame...)
	p.remote.HandleFrame(p.remotePeer, cp)
	return nil
}

func TestPullCompressibleAndIncompressible(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	text := bytes.Repeat([]byte("log line with repeated structured text for zstd compression\n"), 20000) // ~1.2 MB
	random := make([]byte, 800<<10)                                                                      // 800 KiB > 3 chunks
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"server.log": text,
		"video.mp4":  random,
		"empty.txt":  nil,
	}

	clientEP, serverEP, clientPeer, _ := newPair(true)
	serverEP.Handle(protocol.StreamKindFSRead, func(ctx context.Context, peer Peer, open protocol.StreamOpen) {
		data := files[open.Path]
		enc := ChooseEncoding(peer, open.Path, data, int64(len(data)))
		_ = serverEP.ServePull(ctx, peer, open.ID, protocol.StreamReady{
			Encoding: enc,
			Size:     int64(len(data)),
		}, bytes.NewReader(data))
	})

	// 1. Compressible log: uses zstd and shrinks dramatically on the wire.
	clientPeer.remotePeer.wireBytes.Store(0)
	ready, body, err := clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead, Path: "server.log"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if ready.Encoding != protocol.TransferEncodingZstd {
		t.Fatalf("server.log encoding = %q, want zstd", ready.Encoding)
	}
	if !bytes.Equal(got, text) {
		t.Fatalf("server.log mismatch: got %d bytes, want %d", len(got), len(text))
	}
	if wire := clientPeer.remotePeer.wireBytes.Load(); wire*10 > int64(len(text)) {
		t.Fatalf("expected >10x compression on repeated log, wire=%d raw=%d", wire, len(text))
	}

	// 2. Video: bypasses zstd (none) and delivers exact bytes across multiple chunks.
	ready, body, err = clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead, Path: "video.mp4"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if ready.Encoding != protocol.TransferEncodingNone {
		t.Fatalf("video.mp4 encoding = %q, want none", ready.Encoding)
	}
	if !bytes.Equal(got, random) {
		t.Fatalf("video.mp4 mismatch: got %d bytes, want %d", len(got), len(random))
	}

	// 3. Empty file (0 bytes).
	ready, body, err = clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead, Path: "empty.txt"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(body)
	_ = body.Close()
	if err != nil || len(got) != 0 || ready.Size != 0 {
		t.Fatalf("empty.txt: len=%d size=%d err=%v", len(got), ready.Size, err)
	}
}

func TestPushStreamAndLocalBypass(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Local peer (compresses=false) must choose TransferEncodingNone even for text.
	clientEP, serverEP, clientPeer, _ := newPair(false)
	var received []byte
	var gotEncoding protocol.TransferEncoding
	serverEP.Handle(protocol.StreamKindFileUpload, func(ctx context.Context, peer Peer, open protocol.StreamOpen) {
		gotEncoding = open.Encoding
		serverEP.ServePush(ctx, peer, open, 10<<20, func(r io.Reader) protocol.StreamDone {
			b, err := io.ReadAll(r)
			if err != nil {
				return protocol.StreamDone{Error: err.Error()}
			}
			received = b
			return protocol.StreamDone{OK: true, RemotePath: "/tmp/saved.txt", Filename: open.Filename, Size: int64(len(b))}
		})
	})

	payload := bytes.Repeat([]byte("hello local upload\n"), 20000)
	enc := ChooseEncoding(clientPeer, "notes.txt", payload, int64(len(payload)))
	if enc != protocol.TransferEncodingNone {
		t.Fatalf("local peer encoding = %q, want none", enc)
	}
	done, err := clientEP.Push(ctx, clientPeer, protocol.StreamOpen{
		Kind:     protocol.StreamKindFileUpload,
		Filename: "notes.txt",
		Encoding: enc,
		Size:     int64(len(payload)),
	}, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if !done.OK || done.RemotePath != "/tmp/saved.txt" || done.Size != int64(len(payload)) {
		t.Fatalf("unexpected done: %+v", done)
	}
	if gotEncoding != protocol.TransferEncodingNone || !bytes.Equal(received, payload) {
		t.Fatalf("received mismatch: enc=%q len=%d", gotEncoding, len(received))
	}
}

func TestPeerClosedAbortsActivePull(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clientEP, serverEP, clientPeer, serverPeer := newPair(true)
	block := make(chan struct{})
	defer close(block)
	serverEP.Handle(protocol.StreamKindFSRead, func(ctx context.Context, peer Peer, open protocol.StreamOpen) {
		pr, _ := io.Pipe()
		go func() {
			<-block
			_ = pr.Close()
		}()
		_ = serverEP.ServePull(ctx, peer, open.ID, protocol.StreamReady{Encoding: protocol.TransferEncodingNone, Size: 1024}, pr)
	})

	_, body, err := clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead, Path: "stall"}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		serverPeer.close()
	}()
	_, err = io.ReadAll(body)
	if err == nil {
		t.Fatal("expected read error after peer closed")
	}
}

// A push whose consumer stops early answers with the consumer's own error: the opener
// must see it, not the abort of a stream the consumer left unread.
func TestPushConsumerErrorReachesOpener(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clientEP, serverEP, clientPeer, _ := newPair(false)
	serverEP.Handle(protocol.StreamKindFileUpload, func(ctx context.Context, peer Peer, open protocol.StreamOpen) {
		serverEP.ServePush(ctx, peer, open, 0, func(r io.Reader) protocol.StreamDone {
			var b [1]byte
			_, _ = io.ReadFull(r, b[:])
			return protocol.StreamDone{Error: "the disk is full"}
		})
	})
	// More than a window of frames: the sender is waiting on acks when the result comes.
	payload := make([]byte, (WindowSize+4)*protocol.MaxStreamChunk)
	_, err := clientEP.Push(ctx, clientPeer, protocol.StreamOpen{
		Kind: protocol.StreamKindFileUpload, Filename: "big.bin", Size: int64(len(payload)),
	}, bytes.NewReader(payload))
	if err == nil || err.Error() != "the disk is full" {
		t.Fatalf("push error = %v, want the consumer's", err)
	}
}

// A receiver that does not read holds the sender at the window: no more than WindowSize
// frames are sent unacknowledged, and the stream completes once the receiver reads.
func TestSlowReceiverHoldsSenderAtWindow(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	payload := make([]byte, 4*WindowSize*protocol.MaxStreamChunk)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	clientEP, serverEP, clientPeer, serverPeer := newPair(false)
	serverEP.Handle(protocol.StreamKindFSRead, func(ctx context.Context, peer Peer, open protocol.StreamOpen) {
		_ = serverEP.ServePull(ctx, peer, open.ID, protocol.StreamReady{Size: int64(len(payload))}, bytes.NewReader(payload))
	})
	_, body, err := clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead, Path: "big"}, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()

	time.Sleep(300 * time.Millisecond)
	limit := int64(WindowSize * (protocol.MaxStreamChunk + protocol.StreamHeaderSize))
	if sent := serverPeer.wireBytes.Load(); sent > limit {
		t.Fatalf("the sender sent %d bytes to a receiver that reads nothing; the window is %d", sent, limit)
	}
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("received %d bytes, want %d intact", len(got), len(payload))
	}
}

// A stream belongs to the link it was opened on: frames and control messages another
// peer sends under the same id do not reach it.
func TestStreamIDsAreScopedToThePeer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	payload := bytes.Repeat([]byte("owned by the first peer\n"), 4096)
	clientEP, serverEP, clientPeer, _ := newPair(false)
	release := make(chan struct{})
	serverEP.Handle(protocol.StreamKindFSRead, func(ctx context.Context, peer Peer, open protocol.StreamOpen) {
		ready := protocol.StreamReady{Size: int64(len(payload))}
		_ = serverEP.ServePull(ctx, peer, open.ID, ready, io.MultiReader(waitReader{release}, bytes.NewReader(payload)))
	})
	const id = "11111111-2222-3333-4444-555555555555"
	_, body, err := clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{ID: id, Kind: protocol.StreamKindFSRead, Path: "f"}, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()

	// The intruder is another link into the client's endpoint.
	// (what the endpoint answers it goes to an endpoint of its own).
	intruder := &memPeer{key: "intruder", remote: New(), done: make(chan struct{})}
	intruder.remotePeer = &memPeer{key: "client->intruder", remote: clientEP, done: make(chan struct{})}
	frame, err := protocol.EncodeStreamData(id, 1, protocol.StreamFlagEOF, []byte("forged"))
	if err != nil {
		t.Fatal(err)
	}
	clientEP.HandleFrame(intruder, frame)
	for msgType, p := range map[string]any{
		protocol.MsgStreamAbort: protocol.StreamAbort{ID: id, Error: "forged abort"},
		protocol.MsgStreamOpen:  protocol.StreamOpen{ID: id, Kind: protocol.StreamKindFileUpload},
	} {
		raw, err := protocol.NewEnvelope(msgType, "", p)
		if err != nil {
			t.Fatal(err)
		}
		env, err := protocol.DecodeEnvelope(raw)
		if err != nil {
			t.Fatal(err)
		}
		clientEP.HandleMessage(ctx, intruder, env)
	}
	close(release)
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("received %q..., want the first peer's bytes", got[:min(len(got), 32)])
	}
}

// waitReader reads nothing until its channel is closed, then ends.
type waitReader struct{ ch <-chan struct{} }

func (w waitReader) Read([]byte) (int, error) {
	<-w.ch
	return 0, io.EOF
}

// One peer may hold MaxServedPerPeer streams open on an endpoint; the next is refused.
func TestServedStreamsPerPeerAreCapped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clientEP, serverEP, clientPeer, _ := newPair(false)
	entered := make(chan struct{}, MaxServedPerPeer+1)
	release := make(chan struct{})
	serverEP.Handle(protocol.StreamKindFSRead, func(ctx context.Context, peer Peer, open protocol.StreamOpen) {
		entered <- struct{}{}
		<-release
		RefuseOpen(ctx, peer, open.ID, "", "released")
	})
	var wg sync.WaitGroup
	for range MaxServedPerPeer {
		wg.Go(func() {
			_, _, _ = clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead}, 0)
		})
	}
	for range MaxServedPerPeer {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("the streams under the cap were not served")
		}
	}
	_, _, err := clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead}, 0)
	if err == nil || !strings.Contains(err.Error(), "too many open streams") {
		t.Fatalf("stream past the cap: %v, want a refusal", err)
	}
	close(release)
	wg.Wait()
	// The served streams ended: there is room again.
	select {
	case <-entered:
		t.Fatal("the refused stream reached the handler")
	default:
	}
	release = make(chan struct{})
	close(release)
	if _, _, err := clientEP.Pull(ctx, clientPeer, protocol.StreamOpen{Kind: protocol.StreamKindFSRead}, 0); err == nil || err.Error() != "released" {
		t.Fatalf("stream after the others ended: %v, want the handler's answer", err)
	}
}
