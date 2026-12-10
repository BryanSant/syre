package blob

import (
	"context"
	"io"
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
	s := &Service{store: disk, fleet: r, scope: anyScope{}, bg: newGroup(t), idle: uploadIdle,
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

// group is the hub's background group in small: Go runs fn on a goroutine with the
// group's context; close (the test's cleanup) cancels that context and waits for every
// fn, and Go refuses from then on.
type group struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

func newGroup(t *testing.T) *group {
	ctx, cancel := context.WithCancel(context.Background())
	g := &group{ctx: ctx, cancel: cancel}
	t.Cleanup(g.close)
	return g
}

func (g *group) Go(fn func(ctx context.Context)) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		fn(g.ctx)
	}()
	return true
}

func (g *group) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.cancel()
	g.wg.Wait()
}

// puts is a Store that counts the Puts still running.
type puts struct {
	Store
	mu      sync.Mutex
	running int
	entered chan struct{}
}

func (p *puts) Put(ctx context.Context, d Digest, size int64, r io.Reader) (Info, error) {
	p.mu.Lock()
	p.running++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running--
		p.mu.Unlock()
	}()
	p.entered <- struct{}{}
	return p.Store.Put(ctx, d, size, r)
}

// putEnvelope is a blob.put of id for 5 bytes.
func putEnvelope(t *testing.T, id string) protocol.Envelope {
	t.Helper()
	raw, err := protocol.NewEnvelope(protocol.MsgBlobPut, "", protocol.BlobPut{ID: strings.Repeat(id, protocol.FrameTaskIDSize),
		Scope: "run", Digest: string(DigestOf([]byte("hello"))), Size: 5})
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// The hub's shutdown ends an upload's store write still waiting for chunks and waits
// for it, before the hub closes the store; an upload asked for during the shutdown is
// refused.
func TestShutdownWaitsForAnUploadsStoreWrite(t *testing.T) {
	disk, err := NewDisk(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	st := &puts{Store: disk, entered: make(chan struct{}, 2)}
	r := &replies{}
	bg := newGroup(t)
	s := &Service{store: st, fleet: r, scope: anyScope{}, bg: bg, idle: uploadIdle,
		uploads: map[string]*upload{}, gets: map[string]*download{}, recent: map[Digest]time.Time{}, now: time.Now}
	link := fleet.Link{Machine: "m1", Seq: 1}
	s.onPut(context.Background(), link, putEnvelope(t, "u"))
	select {
	case <-st.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the store write never started")
	}
	closed := make(chan struct{})
	go func() { bg.close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the shutdown never ended: the store write waits for chunks")
	}
	st.mu.Lock()
	running := st.running
	st.mu.Unlock()
	if running != 0 {
		t.Fatalf("%d store writes still run after the shutdown", running)
	}

	s.onPut(context.Background(), link, putEnvelope(t, "v"))
	select {
	case <-st.entered:
		t.Fatal("an upload asked for during the shutdown was written")
	default:
	}
	r.mu.Lock()
	last, _ := r.sent[len(r.sent)-1].(protocol.BlobPutReady)
	r.mu.Unlock()
	if !strings.Contains(last.Error, "shutting down") {
		t.Fatalf("the upload asked for during the shutdown was answered %+v", last)
	}
}
