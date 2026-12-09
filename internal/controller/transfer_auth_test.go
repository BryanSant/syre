package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transferkey"
)

const (
	xferA = "01890a5d-ac96-774b-bcce-b302099a8057"
	xferB = "01890a5d-ac96-774b-bcce-b302099a8058"
)

// daemonKey makes a daemon key pair like syred's and returns its public line and the
// private key file's bytes.
func daemonKey(t *testing.T, id string) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	pub, err := transferkey.LoadOrCreate(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := os.ReadFile(transferkey.DaemonKeyPath(dir, id))
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func transferAudits(t *testing.T, st store.Store, action string) []store.AuditEvent {
	t.Helper()
	ev, err := st.ListAudit(context.Background(), store.AuditFilter{Action: action})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func peersOf(t *testing.T, env protocol.Envelope) map[string]string {
	t.Helper()
	p, err := protocol.DecodePayload[protocol.TransferPeersPayload](env)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, x := range p.Peers {
		out[x.WorkerID] = x.PublicKey
	}
	return out
}

// Registration at hello, the fleet's keys sent to every daemon, and rotation.
func TestTransferKeyRegistrationAndRotation(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	pubA, privA := daemonKey(t, xferA)
	pubB, _ := daemonKey(t, xferB)

	infoA := testWorkerInfo(xferA, "a")
	infoA.TransferPubKey = pubA
	a := th.connectWorker(t, infoA, nil, xferA)
	first := a.expect(protocol.MsgTransferPeers, 5*time.Second)
	p, _ := protocol.DecodePayload[protocol.TransferPeersPayload](first)
	if p.HubID == "" || p.GrantKey != transferkey.EncodeHubKey(th.h.TransferGrantKey()) {
		t.Fatalf("peers payload %+v", p)
	}
	if k, err := th.st.GetTransferKey(ctx, xferA); err != nil || k.Fingerprint != transferkey.Fingerprint(pubA) || strings.Contains(k.PublicKey, "syre-peer") {
		t.Fatalf("stored key %+v %v", k, err)
	}
	if ev := transferAudits(t, th.st, AuditTransferKeyRegister); len(ev) != 1 || ev[0].WorkerID != xferA {
		t.Fatalf("register audits %+v", ev)
	}

	// B joins: A hears about B's key.
	infoB := testWorkerInfo(xferB, "b")
	infoB.TransferPubKey = pubB
	b := th.connectWorker(t, infoB, nil, xferB)
	b.expect(protocol.MsgTransferPeers, 5*time.Second)
	if got := peersOf(t, a.expect(protocol.MsgTransferPeers, 5*time.Second)); got[xferB] == "" || got[xferA] == "" {
		t.Fatalf("A's peers after B joined: %v", got)
	}

	// A grant from A, then A rotates its key: the grant is revoked, B is told.
	_, g, err := th.h.AuthorizeTransfer(ctx, TransferRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles})
	if err != nil {
		t.Fatal(err)
	}
	a.close()
	waitFor(t, 5*time.Second, "A to disconnect", func() bool { return !th.h.IsWorkerConnected(xferA) })
	rotated, _ := daemonKey(t, xferA)
	infoA.TransferPubKey = rotated
	a2 := th.connectWorker(t, infoA, nil, xferA)
	a2.expect(protocol.MsgTransferPeers, 5*time.Second)
	if got := peersOf(t, b.expect(protocol.MsgTransferPeers, 5*time.Second)); got[xferA] != strings.Join(strings.Fields(rotated)[:2], " ") {
		t.Fatalf("B's view of A after rotation: %v", got)
	}
	if ev := transferAudits(t, th.st, AuditTransferKeyRotate); len(ev) != 1 {
		t.Fatalf("rotate audits %+v", ev)
	}
	if rec, _ := th.st.GetTransferGrant(ctx, g.TransferID); rec.RevokedAt == nil {
		t.Fatal("a grant for the old key survived rotation")
	}
	// Re-registering the same key is not a rotation.
	a2.close()
	waitFor(t, 5*time.Second, "A to disconnect", func() bool { return !th.h.IsWorkerConnected(xferA) })
	a3 := th.connectWorker(t, infoA, nil, xferA)
	a3.expect(protocol.MsgTransferPeers, 5*time.Second)
	if ev := transferAudits(t, th.st, AuditTransferKeyRotate); len(ev) != 1 {
		t.Fatalf("same key counted as a rotation: %d", len(ev))
	}

	// No hub message carries a private key.
	b64 := base64.StdEncoding.EncodeToString(privA)
	for _, env := range append(b.drain(protocol.MsgTransferPeers, 200*time.Millisecond), first) {
		raw := string(env.Payload)
		if strings.Contains(raw, "PRIVATE KEY") || strings.Contains(raw, b64) || strings.Contains(raw, base64.StdEncoding.EncodeToString(th.h.transferKey().Seed())) {
			t.Fatal("a hub message carries a private key")
		}
	}
}

func authorizedPair(t *testing.T) (*testHub, string) {
	t.Helper()
	th := newTestHub(t)
	ctx := context.Background()
	pubA, _ := daemonKey(t, xferA)
	for _, id := range []string{xferA, xferB} {
		if _, err := th.st.EnsureWorker(ctx, store.Worker{ID: id, Name: id[len(id)-4:], Launch: store.LaunchManual}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := th.h.registerTransferKey(ctx, xferA, pubA); err != nil {
		t.Fatal(err)
	}
	return th, pubA
}

// A grant is signed for one sender key and one receiver, expires, and is spent once.
func TestTransferGrantExpiresAndIsSingleUse(t *testing.T) {
	t.Parallel()
	th, pubA := authorizedPair(t)
	ctx := context.Background()
	fp := transferkey.Fingerprint(pubA)

	sg, g, err := th.h.AuthorizeTransfer(ctx, TransferRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles, TTL: time.Hour})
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
	if _, err := transferkey.Verify(sg, transferkey.Expect{HubKey: th.h.TransferGrantKey(), To: xferB, From: xferA, SenderKey: pubA}); err != nil {
		t.Fatalf("receiver verify: %v", err)
	}
	if ev := transferAudits(t, th.st, AuditTransferAuthorize); len(ev) != 1 || !strings.Contains(ev[0].MetaJSON, g.TransferID) {
		t.Fatalf("authorize audits %+v", ev)
	}

	// Wrong key, then wrong sender: refused, and the grant is still unspent.
	otherPub, _ := daemonKey(t, xferA)
	if _, err := th.h.RedeemTransfer(ctx, g.TransferID, xferA, transferkey.Fingerprint(otherPub)); !errors.Is(err, transferkey.ErrWrongKey) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err := th.h.RedeemTransfer(ctx, g.TransferID, xferB, fp); !errors.Is(err, transferkey.ErrWrongSender) {
		t.Fatalf("wrong sender: %v", err)
	}
	if _, err := th.h.RedeemTransfer(ctx, g.TransferID, xferA, fp); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if _, err := th.h.RedeemTransfer(ctx, g.TransferID, xferA, fp); !errors.Is(err, transferkey.ErrUsed) {
		t.Fatalf("second use: %v", err)
	}
	if ev := transferAudits(t, th.st, AuditTransferRefused); len(ev) != 3 {
		t.Fatalf("refusal audits: %d", len(ev))
	}

	// An expired grant is refused.
	_, short, err := th.h.AuthorizeTransfer(ctx, TransferRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles, TTL: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if short.Encoding != protocol.TransferEncodingZstd {
		t.Fatalf("a checkout grant's encoding is %q, want zstd", short.Encoding)
	}
	// The hub reads expiry off the real clock (no seam): wait out the grant's own deadline.
	waitFor(t, 10*time.Second, "the short grant's deadline", func() bool { return time.Now().After(short.NotAfter) })
	if _, err := th.h.RedeemTransfer(ctx, short.TransferID, xferA, fp); !errors.Is(err, transferkey.ErrExpired) {
		t.Fatalf("expired: %v", err)
	}

	// No grant for a machine without a key, to itself, or with a path as its staging name.
	for name, req := range map[string]TransferRequest{
		"no key": {From: xferB, To: xferA, Kind: protocol.TransferKindFiles},
		"self":   {From: xferA, To: xferA, Kind: protocol.TransferKindFiles},
		"path":   {From: xferA, To: xferB, Kind: protocol.TransferKindFiles, Dest: "../x"},
		"kind":   {From: xferA, To: xferB, Kind: "shell"},
	} {
		if _, _, err := th.h.AuthorizeTransfer(ctx, req); err == nil {
			t.Errorf("%s: authorized", name)
		}
	}
}

// Removing a machine revokes its key and its grants, and the other daemons are told.
func TestTransferKeyRevokedOnMachineRemoval(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	ctx := context.Background()
	h := lt.srv.hub
	pubA, _ := daemonKey(t, xferA)
	pubB, _ := daemonKey(t, xferB)
	for _, id := range []string{xferA, xferB} {
		if _, err := lt.st.EnsureWorker(ctx, store.Worker{ID: id, Name: id[len(id)-4:], Launch: store.LaunchManual}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.registerTransferKey(ctx, xferA, pubA); err != nil {
		t.Fatal(err)
	}
	if _, err := h.registerTransferKey(ctx, xferB, pubB); err != nil {
		t.Fatal(err)
	}
	_, out, err := h.AuthorizeTransfer(ctx, TransferRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles})
	if err != nil {
		t.Fatal(err)
	}
	_, in, err := h.AuthorizeTransfer(ctx, TransferRequest{From: xferB, To: xferA, Kind: protocol.TransferKindFiles})
	if err != nil {
		t.Fatal(err)
	}
	// The grant key is kept next to the database, readable only by the hub's user
	// (Windows has no Unix permission bits: Go reports 0666 for any writable file).
	keyPath := filepath.Join(filepath.Dir(lt.srv.hubKeyFile), TransferGrantKeyFileName)
	if fi, err := os.Stat(keyPath); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("grant key file: %v %v", fi, err)
	}

	if code, _ := lt.do(t, http.MethodDelete, "/api/workers/"+xferA); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if _, err := lt.st.GetTransferKey(ctx, xferA); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removed machine's key: %v", err)
	}
	for _, id := range []string{out.TransferID, in.TransferID} {
		if rec, _ := lt.st.GetTransferGrant(ctx, id); rec.RevokedAt == nil || rec.RevokedReason != "machine removed" {
			t.Fatalf("grant %s not revoked: %+v", id, rec)
		}
	}
	if _, err := h.RedeemTransfer(ctx, out.TransferID, xferA, transferkey.Fingerprint(pubA)); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("redeem after removal: %v", err)
	}
	if ev := transferAudits(t, lt.st, AuditTransferKeyRevoke); len(ev) != 1 || ev[0].WorkerID != xferA {
		t.Fatalf("revoke audits %+v", ev)
	}
	if _, _, err := h.AuthorizeTransfer(ctx, TransferRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles}); err == nil {
		t.Fatal("authorized a removed machine")
	}
	if p, _ := h.transferPeers(ctx); len(p.Peers) != 1 || p.Peers[0].WorkerID != xferB {
		t.Fatalf("peers after removal: %+v", p.Peers)
	}
}

// A connected daemon hears that a removed machine's key is gone.
func TestTransferPeersDropRemovedMachine(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	pubA, _ := daemonKey(t, xferA)
	pubB, _ := daemonKey(t, xferB)
	infoA := testWorkerInfo(xferA, "a")
	infoA.TransferPubKey = pubA
	a := th.connectWorker(t, infoA, nil, xferA)
	infoB := testWorkerInfo(xferB, "b")
	infoB.TransferPubKey = pubB
	th.connectWorker(t, infoB, nil, xferB)
	waitFor(t, 5*time.Second, "B's key", func() bool {
		_, err := th.st.GetTransferKey(context.Background(), xferB)
		return err == nil
	})
	a.drain(protocol.MsgTransferPeers, 200*time.Millisecond)
	th.h.revokeMachineTransfer(context.Background(), xferB, "")
	if got := peersOf(t, a.expect(protocol.MsgTransferPeers, 5*time.Second)); got[xferB] != "" || got[xferA] == "" {
		t.Fatalf("A's peers after B's removal: %v", got)
	}
}

// EnsurePeerLine asks the receiver to allow the sender's current key.
func TestEnsurePeerLineAsksTheReceiver(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	pubA, _ := daemonKey(t, xferA)
	if _, err := th.st.EnsureWorker(ctx, store.Worker{ID: xferA, Name: "a", Launch: store.LaunchManual}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.h.registerTransferKey(ctx, xferA, pubA); err != nil {
		t.Fatal(err)
	}
	b := th.connectWorker(t, testWorkerInfo(xferB, "b"), nil, xferB)
	errc := make(chan error, 1)
	go func() { errc <- th.h.EnsurePeerLine(ctx, xferB, xferA) }()
	req := b.expect(protocol.MsgTransferPeerAdd, 5*time.Second)
	p, _ := protocol.DecodePayload[protocol.TransferPeerAddPayload](req)
	if p.Peer.WorkerID != xferA || p.Peer.PublicKey != strings.Join(strings.Fields(pubA)[:2], " ") || p.GrantKey == "" {
		t.Fatalf("peer add %+v", p)
	}
	if pk, err := transferkey.DecodeHubKey(p.GrantKey); err != nil || !pk.Equal(th.h.TransferGrantKey()) {
		t.Fatal("grant key mismatch")
	}
	b.sendWithID(protocol.MsgTransferPeerAddResult, req.ID, protocol.TransferPeerAddResult{OK: true, Changed: true})
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if ev := transferAudits(t, th.st, AuditTransferPeerAdd); len(ev) != 1 || ev[0].WorkerID != xferB {
		t.Fatalf("peer add audits %+v", ev)
	}
}
