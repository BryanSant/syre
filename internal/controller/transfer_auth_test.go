package controller

import (
	"context"
	"crypto/ed25519"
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
	"github.com/BryanSant/syre/internal/transfer/broker"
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
	// The hub signs with a key the test knows, so it can check no message carries it.
	_, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	th.h.transferSignerLoad = func() ed25519.PrivateKey { return signer }
	if !th.h.transfer.GrantKey().Equal(signer.Public()) {
		t.Fatal("the hub loaded its grant key before the test set it")
	}
	pubA, privA := daemonKey(t, xferA)
	pubB, _ := daemonKey(t, xferB)

	infoA := testWorkerInfo(xferA, "a")
	infoA.TransferPubKey = pubA
	a := th.connectWorker(t, infoA, nil, xferA)
	first := a.expect(protocol.MsgTransferPeers, 5*time.Second)
	p, _ := protocol.DecodePayload[protocol.TransferPeersPayload](first)
	if p.HubID == "" || p.GrantKey != transferkey.EncodeHubKey(th.h.transfer.GrantKey()) {
		t.Fatalf("peers payload %+v", p)
	}
	if k, err := th.st.GetTransferKey(ctx, xferA); err != nil || k.Fingerprint != transferkey.Fingerprint(pubA) || strings.Contains(k.PublicKey, "syre-peer") {
		t.Fatalf("stored key %+v %v", k, err)
	}
	if ev := transferAudits(t, th.st, broker.AuditKeyRegister); len(ev) != 1 || ev[0].WorkerID != xferA {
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
	_, g, err := th.h.transfer.Authorize(ctx, broker.GrantRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles})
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
	if ev := transferAudits(t, th.st, broker.AuditKeyRotate); len(ev) != 1 {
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
	if ev := transferAudits(t, th.st, broker.AuditKeyRotate); len(ev) != 1 {
		t.Fatalf("same key counted as a rotation: %d", len(ev))
	}

	// No hub message carries a private key.
	b64 := base64.StdEncoding.EncodeToString(privA)
	for _, env := range append(b.drain(protocol.MsgTransferPeers, 200*time.Millisecond), first) {
		raw := string(env.Payload)
		if strings.Contains(raw, "PRIVATE KEY") || strings.Contains(raw, b64) || strings.Contains(raw, base64.StdEncoding.EncodeToString(signer.Seed())) {
			t.Fatal("a hub message carries a private key")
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
	if _, err := h.transfer.RegisterKey(ctx, xferA, pubA); err != nil {
		t.Fatal(err)
	}
	if _, err := h.transfer.RegisterKey(ctx, xferB, pubB); err != nil {
		t.Fatal(err)
	}
	_, out, err := h.transfer.Authorize(ctx, broker.GrantRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles})
	if err != nil {
		t.Fatal(err)
	}
	_, in, err := h.transfer.Authorize(ctx, broker.GrantRequest{From: xferB, To: xferA, Kind: protocol.TransferKindFiles})
	if err != nil {
		t.Fatal(err)
	}
	// The grant key is kept next to the database, readable only by the hub's user
	// (Windows has no Unix permission bits: Go reports 0666 for any writable file).
	keyPath := filepath.Join(filepath.Dir(lt.srv.hubKeyFile), broker.GrantKeyFileName)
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
	if _, err := h.transfer.Redeem(ctx, out.TransferID, xferA, transferkey.Fingerprint(pubA)); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("redeem after removal: %v", err)
	}
	if ev := transferAudits(t, lt.st, broker.AuditKeyRevoke); len(ev) != 1 || ev[0].WorkerID != xferA {
		t.Fatalf("revoke audits %+v", ev)
	}
	if _, _, err := h.transfer.Authorize(ctx, broker.GrantRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles}); err == nil {
		t.Fatal("authorized a removed machine")
	}
	if p, _ := h.transfer.Peers(ctx); len(p.Peers) != 1 || p.Peers[0].WorkerID != xferB {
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
	th.h.transfer.Revoke(context.Background(), xferB, "")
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
	if _, err := th.h.transfer.RegisterKey(ctx, xferA, pubA); err != nil {
		t.Fatal(err)
	}
	b := th.connectWorker(t, testWorkerInfo(xferB, "b"), nil, xferB)
	errc := make(chan error, 1)
	go func() { errc <- th.h.transfer.EnsurePeerLine(ctx, xferB, xferA) }()
	req := b.expect(protocol.MsgTransferPeerAdd, 5*time.Second)
	p, _ := protocol.DecodePayload[protocol.TransferPeerAddPayload](req)
	if p.Peer.WorkerID != xferA || p.Peer.PublicKey != strings.Join(strings.Fields(pubA)[:2], " ") || p.GrantKey == "" {
		t.Fatalf("peer add %+v", p)
	}
	if pk, err := transferkey.DecodeHubKey(p.GrantKey); err != nil || !pk.Equal(th.h.transfer.GrantKey()) {
		t.Fatal("grant key mismatch")
	}
	b.sendWithID(protocol.MsgTransferPeerAddResult, req.ID, protocol.TransferPeerAddResult{OK: true, Changed: true})
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if ev := transferAudits(t, th.st, broker.AuditPeerAdd); len(ev) != 1 || ev[0].WorkerID != xferB {
		t.Fatalf("peer add audits %+v", ev)
	}
}
