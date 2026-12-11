package bulkstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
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
