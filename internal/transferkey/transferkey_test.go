package transferkey

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

const (
	idA = "01890a5d-ac96-774b-bcce-b302099a8057"
	idB = "01890a5d-ac96-774b-bcce-b302099a8058"
	idT = "01890a5d-ac96-774b-bcce-b302099a8059"
)

func TestDaemonKeyIsPrivateStableAndRotates(t *testing.T) {
	dir := t.TempDir()
	pub, err := LoadOrCreate(dir, idA)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pub, "ssh-ed25519 ") || !strings.HasSuffix(pub, KeyComment(idA)) {
		t.Fatalf("pub = %q", pub)
	}
	if again, _ := LoadOrCreate(dir, idA); again != pub {
		t.Fatal("the key changed on reload")
	}
	path := DaemonKeyPath(dir, idA)
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Fatalf("private key mode %o", fi.Mode().Perm())
		}
	}
	if kg, err := exec.LookPath("ssh-keygen"); err == nil {
		out, err := exec.Command(kg, "-l", "-f", path+".pub").Output()
		if err != nil || !strings.Contains(string(out), Fingerprint(pub)) {
			t.Fatalf("ssh-keygen -l = %q (%v), want %s", out, err, Fingerprint(pub))
		}
	}
	rot, err := Rotate(dir, idA)
	if err != nil || rot == pub || Fingerprint(rot) == Fingerprint(pub) {
		t.Fatalf("rotate: %q %v", rot, err)
	}
	if again, _ := LoadOrCreate(dir, idA); again != rot {
		t.Fatal("rotated key not kept")
	}
	// Another identity in the same state dir has its own key.
	if other, _ := LoadOrCreate(dir, idB); other == rot {
		t.Fatal("identities share a key")
	}
	if err := Remove(dir, idA); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private key left after Remove")
	}
	if _, err := LoadOrCreate(dir, "not-a-uuid"); err == nil {
		t.Fatal("invalid worker id accepted")
	}
}

func TestParsePublicKeyRejectsJunk(t *testing.T) {
	for _, bad := range []string{"", "ssh-rsa AAAA", "ssh-ed25519 !!!", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5", "ssh-ed25519 AAAAC3NzaC1yc2E="} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
		if Fingerprint(bad) != "" {
			t.Errorf("fingerprinted %q", bad)
		}
	}
}

type fixture struct {
	sk        ed25519.PrivateKey
	senderPub string
	now       time.Time
	grant     protocol.TransferGrant
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	_, sk, _ := ed25519.GenerateKey(nil)
	pub, err := LoadOrCreate(t.TempDir(), idA)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	return fixture{sk: sk, senderPub: pub, now: now, grant: protocol.TransferGrant{
		TransferID: idT, HubID: "hub1", From: idA, To: idB, SenderKey: Fingerprint(pub),
		Kind: protocol.TransferKindFiles, Encoding: protocol.TransferEncodingNone, Dest: "files-" + idT, MaxBytes: 1 << 20,
		IssuedAt: now, NotAfter: now.Add(MaxGrantTTL),
	}}
}

func (f fixture) expect() Expect {
	return Expect{HubKey: f.sk.Public().(ed25519.PublicKey), To: idB, From: idA, SenderKey: f.senderPub, Now: f.now.Add(time.Minute)}
}

func TestVerifyAcceptsTheGrantItWasIssuedFor(t *testing.T) {
	f := newFixture(t)
	sg, err := Sign(f.sk, f.grant)
	if err != nil {
		t.Fatal(err)
	}
	g, err := Verify(sg, f.expect())
	if err != nil || g.TransferID != idT || g.MaxBytes != 1<<20 {
		t.Fatalf("verify: %+v %v", g, err)
	}
}

func TestGrantExpires(t *testing.T) {
	f := newFixture(t)
	sg, _ := Sign(f.sk, f.grant)
	e := f.expect()
	e.Now = f.grant.NotAfter
	if _, err := Verify(sg, e); !errors.Is(err, ErrExpired) {
		t.Fatalf("at not_after: %v", err)
	}
	e.Now = f.grant.NotAfter.Add(-time.Nanosecond)
	if _, err := Verify(sg, e); err != nil {
		t.Fatalf("just before not_after: %v", err)
	}
	// A grant claiming a longer life than MaxGrantTTL is refused when signed and when
	// verified.
	long := f.grant
	long.NotAfter = long.IssuedAt.Add(MaxGrantTTL + time.Second)
	if _, err := Sign(f.sk, long); !errors.Is(err, ErrMalformed) {
		t.Fatalf("signing an 11-minute grant: %v", err)
	}
	e.Now = f.now.Add(-5 * time.Minute)
	if _, err := Verify(sg, e); !errors.Is(err, ErrNotYetValid) {
		t.Fatalf("issued in the future: %v", err)
	}
}

func TestWrongKeySenderReceiverOrHubRefused(t *testing.T) {
	f := newFixture(t)
	sg, _ := Sign(f.sk, f.grant)

	other, _ := LoadOrCreate(t.TempDir(), idA)
	e := f.expect()
	e.SenderKey = other
	if _, err := Verify(sg, e); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("another sender key: %v", err)
	}
	e = f.expect()
	e.From = idT
	if _, err := Verify(sg, e); !errors.Is(err, ErrWrongSender) {
		t.Fatalf("another sender: %v", err)
	}
	e = f.expect()
	e.To = idT
	if _, err := Verify(sg, e); !errors.Is(err, ErrWrongReceiver) {
		t.Fatalf("another receiver: %v", err)
	}
	pk, _, _ := ed25519.GenerateKey(nil)
	e = f.expect()
	e.HubKey = pk
	if _, err := Verify(sg, e); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("another hub: %v", err)
	}
	// A tampered payload (a bigger cap) breaks the signature.
	tampered := f.grant
	tampered.MaxBytes = 1 << 40
	sg2, _ := Sign(f.sk, tampered)
	forged := protocol.SignedTransferGrant{Payload: sg2.Payload, Signature: sg.Signature}
	if _, err := Verify(forged, f.expect()); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered payload: %v", err)
	}
}

// The encoding is part of what the hub signs: a sender can't switch a files grant
// to none and keep the signature.
func TestEncodingIsSigned(t *testing.T) {
	f := newFixture(t)
	f.grant.Kind, f.grant.Dest, f.grant.Encoding = protocol.TransferKindFiles, "files-"+idT, protocol.TransferEncodingZstd
	sg, err := Sign(f.sk, f.grant)
	if err != nil {
		t.Fatal(err)
	}
	if payload, _ := base64.StdEncoding.DecodeString(sg.Payload); !strings.Contains(string(payload), `"encoding":"zstd"`) {
		t.Fatalf("signed payload has no encoding: %s", payload)
	}
	g, err := Verify(sg, f.expect())
	if err != nil || g.Encoding != protocol.TransferEncodingZstd {
		t.Fatalf("verify: %q %v", g.Encoding, err)
	}
	switched := f.grant
	switched.Encoding = protocol.TransferEncodingNone
	sg2, _ := Sign(f.sk, switched)
	forged := protocol.SignedTransferGrant{Payload: sg2.Payload, Signature: sg.Signature}
	if _, err := Verify(forged, f.expect()); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("switched encoding: %v", err)
	}
}

func TestCheckRejectsPathsAndBadFields(t *testing.T) {
	f := newFixture(t)
	for name, mut := range map[string]func(*protocol.TransferGrant){
		"dest path":   func(g *protocol.TransferGrant) { g.Dest = "../../.ssh/authorized_keys" },
		"dest abs":    func(g *protocol.TransferGrant) { g.Dest = "/etc/passwd" },
		"dest dotdot": func(g *protocol.TransferGrant) { g.Dest = ".." },
		"kind":        func(g *protocol.TransferGrant) { g.Kind = "shell" },
		"no cap":      func(g *protocol.TransferGrant) { g.MaxBytes = 0 },
		"self":        func(g *protocol.TransferGrant) { g.To = g.From },
		"no key":      func(g *protocol.TransferGrant) { g.SenderKey = "" },
		"no encoding": func(g *protocol.TransferGrant) { g.Encoding = "" },
		"gzip":        func(g *protocol.TransferGrant) { g.Encoding = "gzip" },
		"bundle":      func(g *protocol.TransferGrant) { g.Kind = "bundle" },
	} {
		g := f.grant
		mut(&g)
		if _, err := Sign(f.sk, g); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLedgerSpendsAGrantOnce(t *testing.T) {
	f := newFixture(t)
	l := LedgerFor(t.TempDir())
	if err := l.Spend(f.grant, f.now); err != nil {
		t.Fatal(err)
	}
	if err := l.Spend(f.grant, f.now.Add(time.Second)); !errors.Is(err, ErrUsed) {
		t.Fatalf("second use: %v", err)
	}
	// Concurrent receivers racing on one grant: exactly one wins.
	g := f.grant
	g.TransferID = "01890a5d-ac96-774b-bcce-b302099a8060"
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 16 {
		wg.Go(func() {
			if l.Spend(g, f.now) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d receivers spent one grant", wins)
	}
	// Markers outlive every grant they could guard, then go.
	old := filepath.Join(l.Dir, idT)
	past := f.now.Add(-time.Hour)
	_ = os.Chtimes(old, past, past)
	_ = l.Spend(g, f.now) // prunes
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an expired marker was kept")
	}
}

func TestHubKeyFiles(t *testing.T) {
	dir := t.TempDir()
	sk, err := LoadOrCreateSigner(filepath.Join(dir, "grant-key"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadOrCreateSigner(filepath.Join(dir, "grant-key"))
	if err != nil || !again.Equal(sk) {
		t.Fatal("signer not kept")
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(dir, "grant-key")); fi.Mode().Perm() != 0o600 {
			t.Fatalf("grant key mode %o", fi.Mode().Perm())
		}
		// A key other users can read is refused, as the secrets key file is.
		if err := os.Chmod(filepath.Join(dir, "grant-key"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOrCreateSigner(filepath.Join(dir, "grant-key")); err == nil {
			t.Fatal("a world-readable grant key was used")
		}
		if err := os.Chmod(filepath.Join(dir, "grant-key"), 0o600); err != nil {
			t.Fatal(err)
		}
		daemonKey := DaemonKeyPath(dir, idA)
		if _, err := LoadOrCreate(dir, idA); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(daemonKey, 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOrCreate(dir, idA); err == nil {
			t.Fatal("a group-readable daemon key was used")
		}
	}
	pub := EncodeHubKey(sk.Public().(ed25519.PublicKey))
	if err := SaveHubKey(dir, "hub1", pub); err != nil {
		t.Fatal(err)
	}
	got, err := LoadHubKey(dir, "hub1")
	if err != nil || !got.Equal(sk.Public()) {
		t.Fatalf("load hub key: %v", err)
	}
	if SaveHubKey(dir, "../x", pub) == nil || SaveHubKey(dir, "hub1", "junk") == nil {
		t.Fatal("bad hub id or key accepted")
	}
}
