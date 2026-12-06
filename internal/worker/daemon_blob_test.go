package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/protocol"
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
}

type fakeUpload struct {
	digest string
	size   int64
	data   []byte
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

func (s *fakeBlobSink) handle(c *websocket.Conn, env protocol.Envelope) bool {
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
			s.uploads[p.ID] = &fakeUpload{digest: p.Digest, size: p.Size}
			s.reply(c, protocol.MsgBlobPutReady, protocol.BlobPutReady{ID: p.ID})
		}
	case protocol.MsgBlobPutClose:
		p, _ := protocol.DecodePayload[protocol.BlobPutClose](env)
		u := s.uploads[p.ID]
		delete(s.uploads, p.ID)
		if u == nil {
			return true
		}
		if string(blob.DigestOf(u.data)) != u.digest || int64(len(u.data)) != u.size {
			s.reply(c, protocol.MsgBlobPutDone, protocol.BlobPutDone{ID: p.ID, Error: "the bytes do not match the digest"})
			return true
		}
		s.blobs[u.digest] = u.data
		s.reply(c, protocol.MsgBlobPutDone, protocol.BlobPutDone{ID: p.ID, OK: true})
	case protocol.MsgBlobPutAbort:
		p, _ := protocol.DecodePayload[protocol.BlobPutAbort](env)
		delete(s.uploads, p.ID)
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

	// Refused every time: the upload fails after blobUploadAttempts tries.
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

	// A canceled run stops waiting.
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if err := (pipelineHost{d}).Upload(cctx, "run-5", []pipeline.Artifact{big}); err == nil {
		t.Fatal("a canceled upload succeeded")
	}
}
