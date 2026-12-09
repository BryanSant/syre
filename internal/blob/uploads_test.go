package blob

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// replies is a fleet.Dispatcher that records the replies sent to machines.
type replies struct {
	fleet.Dispatcher
	mu   sync.Mutex
	sent []any
}

func (r *replies) Reply(_ context.Context, _ fleet.Link, _ string, payload any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, payload)
	return nil
}

func (r *replies) done() (protocol.BlobPutDone, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.sent {
		if d, ok := p.(protocol.BlobPutDone); ok {
			return d, true
		}
	}
	return protocol.BlobPutDone{}, false
}

type anyScope struct{}

func (anyScope) AcceptsUpload(context.Context, string, string) bool { return true }

// An upload the machine stops feeding ends after the idle time: the machine is told, and
// it no longer holds one of the link's uploads.
func TestIdleUploadEnds(t *testing.T) { synctest.Test(t, testIdleUploadEnds) }

func testIdleUploadEnds(t *testing.T) {
	disk, err := NewDisk(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	r := &replies{}
	s := &Service{store: disk, fleet: r, scope: anyScope{}, lifetime: context.Background(), idle: uploadIdle,
		uploads: map[string]*upload{}, gets: map[string]*download{}, recent: map[Digest]time.Time{}, now: time.Now}
	link := fleet.Link{Machine: "m1", Seq: 1}
	raw, err := protocol.NewEnvelope(protocol.MsgBlobPut, "", protocol.BlobPut{ID: strings.Repeat("u", protocol.FrameTaskIDSize),
		Scope: "run", Digest: string(DigestOf([]byte("hello"))), Size: 5})
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	s.onPut(context.Background(), link, env)
	if s.OpenUploads() != 1 {
		t.Fatalf("%d uploads open", s.OpenUploads())
	}
	time.Sleep(uploadIdle - time.Second)
	synctest.Wait()
	if s.OpenUploads() != 1 {
		t.Fatal("the upload ended before its idle time")
	}
	time.Sleep(2 * time.Second)
	synctest.Wait()
	d, ok := r.done()
	if s.OpenUploads() != 0 || !ok || d.OK || !strings.Contains(d.Error, "nothing arrived") {
		t.Fatalf("after the idle time: %d open, done %+v %v", s.OpenUploads(), d, ok)
	}
}
