package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/worker/pipeline"
	"github.com/coder/websocket"
)

// fakeBlobSink answers blob uploads like the hub's blob store (internal/blob uploads.go).
type fakeBlobSink struct {
	mu      sync.Mutex
	blobs   map[string][]byte
	uploads map[string]*fakeUpload
	// refuse, when set, refuses every blob.put with it.
	refuse   string
	refusals int
	puts     int
	chunks   int
	// dropAfterChunk, when > 0, closes the connection after that many chunks (once).
	dropAfterChunk int
	// gets counts downloads; getScopes are the scopes the hub serves; corrupt, when set,
	// flips a byte of every download; dropGet, when set, closes the connection after the
	// first data frame of the next download (once).
	gets      int
	getScopes map[string]bool
	corrupt   bool
	dropGet   bool
	// sent are the downloads whose data frames are out: their blob.get.done goes once
	// the last frame is acked, as the hub's does (the frames are on the bulk socket).
	sent map[string]protocol.BlobGetDone
}

type fakeUpload struct {
	digest   string
	size     int64
	encoding protocol.TransferEncoding
	data     []byte
}

func newFakeBlobSink() *fakeBlobSink {
	return &fakeBlobSink{blobs: map[string][]byte{}, uploads: map[string]*fakeUpload{}}
}

func (s *fakeBlobSink) reply(c *websocket.Conn, msgType string, payload any) {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err == nil {
		_ = c.Write(context.Background(), websocket.MessageText, raw)
	}
}

func (s *fakeBlobSink) handle(hc *hubConn, env protocol.Envelope) bool {
	c := hc.conn
	s.mu.Lock()
	defer s.mu.Unlock()
	switch env.Type {
	case protocol.MsgBlobPut:
		p, _ := protocol.DecodePayload[protocol.BlobPut](env)
		s.puts++
		switch {
		case s.refuse != "":
			s.refusals++
			s.reply(c, protocol.MsgBlobPutReady, protocol.BlobPutReady{ID: p.ID, Error: s.refuse})
		case s.blobs[p.Digest] != nil:
			s.reply(c, protocol.MsgBlobPutReady, protocol.BlobPutReady{ID: p.ID, Have: true})
		default:
			enc := p.Encoding
			if enc == "" {
				enc = protocol.TransferEncodingNone
			}
			s.uploads[p.ID] = &fakeUpload{digest: p.Digest, size: p.Size, encoding: enc}
			s.reply(c, protocol.MsgBlobPutReady, protocol.BlobPutReady{ID: p.ID})
		}
	case protocol.MsgBlobPutClose:
		p, _ := protocol.DecodePayload[protocol.BlobPutClose](env)
		u := s.uploads[p.ID]
		delete(s.uploads, p.ID)
		if u == nil {
			return true
		}
		dec, derr := encoding.NewReader(bytes.NewReader(u.data), u.encoding, max(u.size, 1))
		if derr != nil {
			s.reply(c, protocol.MsgBlobPutDone, protocol.BlobPutDone{ID: p.ID, Error: derr.Error()})
			return true
		}
		decoded, rerr := io.ReadAll(dec)
		_ = dec.Close()
		if rerr != nil || string(blob.DigestOf(decoded)) != u.digest || int64(len(decoded)) != u.size {
			s.reply(c, protocol.MsgBlobPutDone, protocol.BlobPutDone{ID: p.ID, Error: "the bytes do not match the digest"})
			return true
		}
		s.blobs[u.digest] = decoded
		s.reply(c, protocol.MsgBlobPutDone, protocol.BlobPutDone{ID: p.ID, OK: true})
	case protocol.MsgBlobPutAbort:
		p, _ := protocol.DecodePayload[protocol.BlobPutAbort](env)
		delete(s.uploads, p.ID)
	case protocol.MsgBlobGet:
		p, _ := protocol.DecodePayload[protocol.BlobGet](env)
		s.gets++
		data, ok := s.blobs[p.Digest]
		switch {
		case !s.getScopes[p.Scope]:
			s.reply(c, protocol.MsgBlobGetReady, protocol.BlobGetReady{ID: p.ID, Error: "not a blob that work " + p.Scope + " on this machine needs"})
			return true
		case !ok:
			s.reply(c, protocol.MsgBlobGetReady, protocol.BlobGetReady{ID: p.ID, Error: "not in the hub's blob store"})
			return true
		}
		s.reply(c, protocol.MsgBlobGetReady, protocol.BlobGetReady{ID: p.ID, Size: int64(len(data))})
		if s.corrupt {
			data = append([]byte(nil), data...)
			data[len(data)/2] ^= 0xff
		}
		var seq uint64
		for off := 0; off < len(data); off += protocol.MaxBlobChunk {
			seq++
			frame, _ := protocol.EncodeBlobData(p.ID, seq, data[off:min(off+protocol.MaxBlobChunk, len(data))])
			_ = hc.writeBulk(frame)
			if s.dropGet {
				s.dropGet = false
				_ = c.Close(websocket.StatusGoingAway, "the hub went to sleep")
				return true
			}
		}
		done := protocol.BlobGetDone{ID: p.ID, Chunks: seq, Bytes: int64(len(data))}
		if seq == 0 {
			s.reply(c, protocol.MsgBlobGetDone, done)
			return true
		}
		if s.sent == nil {
			s.sent = map[string]protocol.BlobGetDone{}
		}
		s.sent[p.ID] = done
	case protocol.MsgBlobGetAck:
		p, _ := protocol.DecodePayload[protocol.BlobGetAck](env)
		if done, ok := s.sent[p.ID]; ok && p.Seq == done.Chunks {
			delete(s.sent, p.ID)
			s.reply(c, protocol.MsgBlobGetDone, done)
		}
	case protocol.MsgBlobGetAbort:
		p, _ := protocol.DecodePayload[protocol.BlobGetAbort](env)
		delete(s.sent, p.ID)
	default:
		return false
	}
	return true
}

func (s *fakeBlobSink) chunk(c *websocket.Conn, raw []byte) {
	id, seq, data, err := protocol.DecodeBlobChunk(raw)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.uploads[id]
	if u == nil {
		return
	}
	u.data = append(u.data, data...)
	s.chunks++
	if s.dropAfterChunk > 0 && s.chunks == s.dropAfterChunk {
		s.dropAfterChunk = 0
		delete(s.uploads, id)
		_ = c.Close(websocket.StatusGoingAway, "the hub went to sleep")
		return
	}
	s.reply(c, protocol.MsgBlobPutAck, protocol.BlobPutAck{ID: id, Seq: seq})
}

func (s *fakeBlobSink) get(d blob.Digest) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blobs[string(d)]
}

func (s *fakeBlobSink) counts() (puts, chunks, refusals int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts, s.chunks, s.refusals
}

// testArtifact writes n random bytes to a file and returns it as a hashed artifact.
func testArtifact(t *testing.T, name string, n int) (pipeline.Artifact, []byte) {
	t.Helper()
	data := make([]byte, n)
	_, _ = rand.Read(data)
	f := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(f, data, 0o644); err != nil {
		t.Fatal(err)
	}
	a := pipeline.Artifact{Step: "build", Name: name, Path: "dist/" + name, File: f}
	if err := a.Hash(); err != nil {
		t.Fatal(err)
	}
	return a, data
}

// syred uploads an artifact over its link in chunks; one the hub has is skipped after
// blob.put; an upload whose link drops (the hub slept) waits for the next link and
// starts again; a hub that keeps refusing fails it after a few attempts.
func TestArtifactUploadOverTheLink(t *testing.T) {
	hub := newFakeHub(t)
	sink := newFakeBlobSink()
	hub.blobs = sink
	d, _ := startTestDaemon(t, hub, nil)
	c := hub.accept(t)
	c.waitFor(t, 10*time.Second, "worker.hello", isType(protocol.MsgWorkerHello))
	d.blobs.RetryMin = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	app, data := testArtifact(t, "app", 700<<10) // three chunks
	if err := (pipelineHost{d}).Upload(ctx, "run-1", []pipeline.Artifact{app}); err != nil {
		t.Fatal(err)
	}
	if got := sink.get(app.Digest); !bytes.Equal(got, data) {
		t.Fatalf("stored %d bytes, want %d", len(got), len(data))
	}
	if puts, chunks, _ := sink.counts(); puts != 1 || chunks != 3 {
		t.Fatalf("puts %d chunks %d", puts, chunks)
	}

	// The hub has it: blob.put is answered and nothing is sent.
	if err := (pipelineHost{d}).Upload(ctx, "run-2", []pipeline.Artifact{app}); err != nil {
		t.Fatal(err)
	}
	if puts, chunks, _ := sink.counts(); puts != 2 || chunks != 3 {
		t.Fatalf("a blob the hub has was sent again: puts %d chunks %d", puts, chunks)
	}

	// The link drops after the second chunk: the upload starts again on the next link.
	sink.mu.Lock()
	sink.dropAfterChunk = 5
	sink.mu.Unlock()
	lib, libData := testArtifact(t, "lib.so", 1<<20+17)
	if err := (pipelineHost{d}).Upload(ctx, "run-3", []pipeline.Artifact{lib}); err != nil {
		t.Fatal(err)
	}
	if got := sink.get(lib.Digest); !bytes.Equal(got, libData) {
		t.Fatalf("after the drop: stored %d bytes, want %d", len(got), len(libData))
	}

	// Refused every time: the upload fails after blobAttempts tries.
	sink.mu.Lock()
	sink.refuse = "the blob is larger than this hub accepts"
	sink.mu.Unlock()
	big, _ := testArtifact(t, "big", 10)
	err := (pipelineHost{d}).Upload(ctx, "run-4", []pipeline.Artifact{big})
	if err == nil || !strings.Contains(err.Error(), "larger than this hub accepts") || !strings.HasPrefix(err.Error(), "big: ") {
		t.Fatalf("refused upload: %v", err)
	}
	if _, _, refusals := sink.counts(); refusals != 5 /* the uploader's attempts */ {
		t.Fatalf("refusals %d", refusals)
	}

	// A file that changed since it was hashed fails after blobAttempts tries too, instead
	// of being sent again forever.
	sink.mu.Lock()
	sink.refuse = ""
	sink.mu.Unlock()
	changed, _ := testArtifact(t, "changed", 10)
	if err := os.WriteFile(changed.File, []byte("longer than it was"), 0o644); err != nil {
		t.Fatal(err)
	}
	puts, _, _ := sink.counts()
	if err := (pipelineHost{d}).Upload(ctx, "run-4b", []pipeline.Artifact{changed}); err == nil || !strings.Contains(err.Error(), "changed since it was hashed") {
		t.Fatalf("changed file: %v", err)
	}
	if after, _, _ := sink.counts(); after-puts != 5 {
		t.Fatalf("a changed file was tried %d times, want 5", after-puts)
	}

	// A canceled run stops waiting.
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if err := (pipelineHost{d}).Upload(cctx, "run-5", []pipeline.Artifact{big}); err == nil {
		t.Fatal("a canceled upload succeeded")
	}
}

// syred fetches a blob from the hub over its link into a file that appears only once its
// bytes match the digest; a link that drops mid-download starts it again on the next
// link; bytes that do not match, and a hub that refuses the scope, fail it after a few
// attempts and leave no file.
func TestBlobDownloadOverTheLink(t *testing.T) {
	hub := newFakeHub(t)
	sink := newFakeBlobSink()
	sink.getScopes = map[string]bool{"deploy-1": true}
	hub.blobs = sink
	d, _ := startTestDaemon(t, hub, nil)
	c := hub.accept(t)
	c.waitFor(t, 10*time.Second, "worker.hello", isType(protocol.MsgWorkerHello))
	d.downloads.RetryMin = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	data := make([]byte, 700<<10+5) // three frames
	_, _ = rand.Read(data)
	dg := blob.DigestOf(data)
	sink.mu.Lock()
	sink.blobs[string(dg)] = data
	sink.mu.Unlock()
	dir := t.TempDir()
	dst := filepath.Join(dir, "releases", "rl1", "api")
	n, err := d.downloads.Download(ctx, "deploy-1", string(dg), dst)
	if err != nil || n != int64(len(data)) {
		t.Fatalf("download: %d %v", n, err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, data) {
		t.Fatalf("downloaded %d bytes, want %d", len(got), len(data))
	}

	// The link drops after the first frame: the download starts again on the next link.
	sink.mu.Lock()
	sink.dropGet = true
	sink.mu.Unlock()
	dst2 := filepath.Join(dir, "again")
	if _, err := d.downloads.Download(ctx, "deploy-1", string(dg), dst2); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst2); !bytes.Equal(got, data) {
		t.Fatal("after the drop: wrong bytes")
	}

	// Bytes that do not match the digest are never kept.
	sink.mu.Lock()
	sink.corrupt = true
	before := sink.gets
	sink.mu.Unlock()
	dst3 := filepath.Join(dir, "corrupt")
	if _, err := d.downloads.Download(ctx, "deploy-1", string(dg), dst3); err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("corrupt download: %v", err)
	}
	if _, err := os.Stat(dst3); !os.IsNotExist(err) {
		t.Fatalf("a corrupt download was kept: %v", err)
	}
	sink.mu.Lock()
	if sink.gets-before != 5 {
		t.Errorf("corrupt download tried %d times", sink.gets-before)
	}
	sink.corrupt = false
	sink.mu.Unlock()

	// A scope the hub does not serve is refused.
	if _, err := d.downloads.Download(ctx, "deploy-2", string(dg), filepath.Join(dir, "x")); err == nil || !strings.Contains(err.Error(), "deploy-2") {
		t.Fatalf("refused download: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part-") {
			t.Fatalf("a partial download was left: %s", e.Name())
		}
	}
}
