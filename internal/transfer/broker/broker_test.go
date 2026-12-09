package broker

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleet/fleettest"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/BryanSant/syre/internal/transferkey"
)

const (
	xferA = "01890a5d-ac96-774b-bcce-b302099a8057"
	xferB = "01890a5d-ac96-774b-bcce-b302099a8058"
)

// fakeLinks is broker.Links over fleettest's fake: a send on a link, and a forward of
// JSON, is a Send to its machine; forwarded binary frames are recorded.
type fakeLinks struct {
	*fleettest.Fleet

	mu     sync.Mutex
	frames []forwarded
}

// forwarded is one binary frame forwarded to a machine.
type forwarded struct {
	machine string
	frame   []byte
}

func (l *fakeLinks) SendOn(link fleet.Link, msgType string, payload any) error {
	return l.Send(link.Machine, msgType, payload)
}

func (l *fakeLinks) Current() []fleet.Link { return nil }

func (l *fakeLinks) Forward(_ context.Context, machine string, frame []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.frames = append(l.frames, forwarded{machine: machine, frame: frame})
	return nil
}

func (l *fakeLinks) ForwardJSON(_ context.Context, machine, msgType string, payload any) error {
	return l.Send(machine, msgType, payload)
}

func (l *fakeLinks) Hostname(string) string { return "" }

// forwardedFrames is the binary frames forwarded so far.
func (l *fakeLinks) forwardedFrames() []forwarded {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.frames)
}

// recordingAudit records the audit rows the broker writes.
type recordingAudit struct {
	mu     sync.Mutex
	events []store.AuditEvent
}

func (a *recordingAudit) Record(_ context.Context, e store.AuditEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, e)
}

// of is the rows recorded with action.
func (a *recordingAudit) of(action string) []store.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []store.AuditEvent
	for _, e := range a.events {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

// inline runs background work at once, so a test sees its effects on return.
type inline struct{}

func (inline) Go(fn func(context.Context)) bool { fn(context.Background()); return true }

// rig is a broker over a real store, a fake fleet and a recording audit log.
type rig struct {
	s     *Service
	st    store.Store
	links *fakeLinks
	audit *recordingAudit
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r := &rig{st: st, links: &fakeLinks{Fleet: fleettest.New()}, audit: &recordingAudit{}}
	hubID := ids.UUID()
	r.s = New(Deps{
		Store: st, Links: r.links, Audit: r.audit, Background: inline{},
		HubID:      func(context.Context) (string, error) { return hubID, nil },
		KnownHosts: func(context.Context, string) []string { return nil },
	})
	return r
}

// daemonKey makes a daemon key pair like syred's and returns its public line.
func daemonKey(t *testing.T, id string) string {
	t.Helper()
	pub, err := transferkey.LoadOrCreate(t.TempDir(), id)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// authorizedPair records machines A and B and registers A's transfer key.
func authorizedPair(t *testing.T) (*rig, string) {
	t.Helper()
	r := newRig(t)
	ctx := context.Background()
	pubA := daemonKey(t, xferA)
	for _, id := range []string{xferA, xferB} {
		if _, err := r.st.EnsureWorker(ctx, store.Worker{ID: id, Name: id[len(id)-4:], Launch: store.LaunchManual}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.s.RegisterKey(ctx, xferA, pubA); err != nil {
		t.Fatal(err)
	}
	return r, pubA
}

// envelope is msgType carrying payload as a machine would send it.
func envelope(t *testing.T, msgType string, payload any) protocol.Envelope {
	t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// A grant is signed for one sender key and one receiver, expires, and is spent once.
func TestGrantExpiresAndIsSingleUse(t *testing.T) {
	t.Parallel()
	r, pubA := authorizedPair(t)
	ctx := context.Background()
	fp := transferkey.Fingerprint(pubA)

	sg, g, err := r.s.Authorize(ctx, GrantRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if g.NotAfter.Sub(g.IssuedAt) != transferkey.MaxGrantTTL {
		t.Fatalf("an hour's TTL was not capped: %s", g.NotAfter.Sub(g.IssuedAt))
	}
	if g.SenderKey != fp || g.Dest == "" || g.Encoding != protocol.TransferEncodingZstd {
		t.Fatalf("grant %+v", g)
	}
	// The receiver verifies it with the hub's grant key and the key on A's peer line.
	if _, err := transferkey.Verify(sg, transferkey.Expect{HubKey: r.s.GrantKey(), To: xferB, From: xferA, SenderKey: pubA}); err != nil {
		t.Fatalf("receiver verify: %v", err)
	}
	if ev := r.audit.of(AuditAuthorize); len(ev) != 1 || !strings.Contains(ev[0].MetaJSON, g.TransferID) {
		t.Fatalf("authorize audits %+v", ev)
	}

	// Wrong key, then wrong sender: refused, and the grant is still unspent.
	otherPub := daemonKey(t, xferA)
	if _, err := r.s.Redeem(ctx, g.TransferID, xferA, transferkey.Fingerprint(otherPub)); !errors.Is(err, transferkey.ErrWrongKey) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err := r.s.Redeem(ctx, g.TransferID, xferB, fp); !errors.Is(err, transferkey.ErrWrongSender) {
		t.Fatalf("wrong sender: %v", err)
	}
	if _, err := r.s.Redeem(ctx, g.TransferID, xferA, fp); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if _, err := r.s.Redeem(ctx, g.TransferID, xferA, fp); !errors.Is(err, transferkey.ErrUsed) {
		t.Fatalf("second use: %v", err)
	}
	if ev := r.audit.of(AuditRefused); len(ev) != 3 {
		t.Fatalf("refusal audits: %d", len(ev))
	}

	// An expired grant is refused.
	_, short, err := r.s.Authorize(ctx, GrantRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles, TTL: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if short.Encoding != protocol.TransferEncodingZstd {
		t.Fatalf("a checkout grant's encoding is %q, want zstd", short.Encoding)
	}
	// The broker reads expiry off the real clock (no seam): wait out the grant's own deadline.
	time.Sleep(time.Until(short.NotAfter) + time.Millisecond)
	if _, err := r.s.Redeem(ctx, short.TransferID, xferA, fp); !errors.Is(err, transferkey.ErrExpired) {
		t.Fatalf("expired: %v", err)
	}

	// No grant for a machine without a key, to itself, or with a path as its staging name.
	for name, req := range map[string]GrantRequest{
		"no key": {From: xferB, To: xferA, Kind: protocol.TransferKindFiles},
		"self":   {From: xferA, To: xferA, Kind: protocol.TransferKindFiles},
		"path":   {From: xferA, To: xferB, Kind: protocol.TransferKindFiles, Dest: "../x"},
		"kind":   {From: xferA, To: xferB, Kind: "shell"},
	} {
		if _, _, err := r.s.Authorize(ctx, req); err == nil {
			t.Errorf("%s: authorized", name)
		}
	}
}

// The grant key comes from LoadSigner once, and a broker without one signs with a key
// of its own.
func TestGrantKeyLoadsOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	loads := 0
	s := New(Deps{LoadSigner: func() ed25519.PrivateKey {
		loads++
		sk, err := transferkey.LoadOrCreateSigner(filepath.Join(dir, GrantKeyFileName))
		if err != nil {
			t.Fatal(err)
		}
		return sk
	}})
	first := s.GrantKey()
	if !s.GrantKey().Equal(first) || loads != 1 {
		t.Fatalf("the grant key was loaded %d times", loads)
	}
	if _, err := os.Stat(filepath.Join(dir, GrantKeyFileName)); err != nil {
		t.Fatal(err)
	}
	if own := New(Deps{}).GrantKey(); len(own) == 0 || own.Equal(first) {
		t.Fatal("a broker without a signer did not make its own key")
	}
}
