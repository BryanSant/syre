package worker

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transferkey"
)

const transferTestID = "01890a5d-ac96-774b-bcce-b302099a8057"

// The daemon's public key rides worker.hello; its private key is in no message.
func TestHelloCarriesOnlyThePublicTransferKey(t *testing.T) {
	var mu sync.Mutex
	var adds []hubkey.PeerEntry
	var syncs []map[string]string
	oldAdd, oldSync := installPeerLine, syncPeerLines
	installPeerLine = func(e hubkey.PeerEntry) (string, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		adds = append(adds, e)
		return "authorized_keys", true, nil
	}
	syncPeerLines = func(hubID, exe, goos, stateDir string, keys map[string]string) (string, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		syncs = append(syncs, keys)
		return "authorized_keys", false, nil
	}
	t.Cleanup(func() { installPeerLine, syncPeerLines = oldAdd, oldSync })

	hub := newFakeHub(t)
	d, _ := startTestDaemon(t, hub, func(c *config.WorkerConfig) { c.WorkerID = transferTestID })
	c := hub.accept(t)
	env := c.waitFor(t, 10*time.Second, "worker.hello", isType(protocol.MsgWorkerHello))
	hello, err := protocol.DecodePayload[protocol.WorkerHelloPayload](env)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := transferkey.DaemonKeyPath(d.stateDir(), transferTestID)
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if hello.Worker.TransferPubKey != strings.TrimSpace(string(pub)) {
		t.Fatalf("hello key %q, file %q", hello.Worker.TransferPubKey, pub)
	}
	priv, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(priv)
	if block == nil {
		t.Fatal("private key is not PEM")
	}
	raw := string(env.Payload)
	for _, secret := range []string{string(priv), base64.StdEncoding.EncodeToString(block.Bytes), "PRIVATE KEY"} {
		if strings.Contains(raw, secret) {
			t.Fatal("worker.hello carries the private key")
		}
	}

	// transfer.peers: the hub's grant key is kept, the daemon's own key is not a peer.
	_, sk, _ := ed25519.GenerateKey(nil)
	grantKey := transferkey.EncodeHubKey(sk.Public().(ed25519.PublicKey))
	other, _ := transferkey.LoadOrCreate(t.TempDir(), "01890a5d-ac96-774b-bcce-b302099a8058")
	// The key of a hub this machine was linked to before (recreated since, a new id).
	stale := transferkey.HubKeyPath(d.stateDir(), "hubold")
	if err := os.WriteFile(stale, []byte(grantKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.send(t, protocol.MsgTransferPeers, "", protocol.TransferPeersPayload{HubID: "hub1", GrantKey: grantKey, Peers: []protocol.TransferPeer{
		{WorkerID: transferTestID, PublicKey: hello.Worker.TransferPubKey},
		{WorkerID: "01890a5d-ac96-774b-bcce-b302099a8058", PublicKey: other},
	}})
	waitUntil(t, 5*time.Second, "peer sync", func() bool { mu.Lock(); defer mu.Unlock(); return len(syncs) == 1 })
	mu.Lock()
	if _, self := syncs[0][transferTestID]; self || len(syncs[0]) != 1 {
		t.Fatalf("synced keys = %v", syncs[0])
	}
	mu.Unlock()
	if got, err := transferkey.LoadHubKey(d.stateDir(), "hub1"); err != nil || transferkey.EncodeHubKey(got) != grantKey {
		t.Fatalf("hub grant key not saved: %v", err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("the grant key of the hub it was linked to before stays")
	}

	// transfer.peer.add allows one peer and answers.
	c.send(t, protocol.MsgTransferPeerAdd, "req-1", protocol.TransferPeerAddPayload{HubID: "hub1", GrantKey: grantKey,
		Peer: protocol.TransferPeer{WorkerID: "01890a5d-ac96-774b-bcce-b302099a8058", PublicKey: other}})
	res := c.waitFor(t, 5*time.Second, "peer add result", func(e protocol.Envelope) bool { return e.Type == protocol.MsgTransferPeerAddResult && e.ID == "req-1" })
	if r, _ := protocol.DecodePayload[protocol.TransferPeerAddResult](res); !r.OK || !r.Changed {
		t.Fatalf("peer add result %+v", r)
	}
	mu.Lock()
	if len(adds) != 1 || adds[0].PeerID != "01890a5d-ac96-774b-bcce-b302099a8058" || adds[0].HubID != "hub1" {
		t.Fatalf("adds = %+v", adds)
	}
	mu.Unlock()
	// A peer line for itself, or with a junk key, is refused.
	c.send(t, protocol.MsgTransferPeerAdd, "req-2", protocol.TransferPeerAddPayload{HubID: "hub1", GrantKey: grantKey,
		Peer: protocol.TransferPeer{WorkerID: "01890a5d-ac96-774b-bcce-b302099a8058", PublicKey: "ssh-rsa AAAA"}})
	res = c.waitFor(t, 5*time.Second, "peer add refusal", func(e protocol.Envelope) bool { return e.ID == "req-2" })
	if r, _ := protocol.DecodePayload[protocol.TransferPeerAddResult](res); r.OK {
		t.Fatal("junk key accepted")
	}
}

// Peer lines name the daemon's state dir unless it is the home default: sshd runs
// syred receive without the daemon's environment ($SYRE_STATE_DIR).
func TestReceiveStateDirInPeerLines(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	own := t.TempDir()
	d := &Daemon{cfg: config.WorkerConfig{StateDir: own}}
	if got := d.receiveStateDir(); got != own {
		t.Fatalf("own state dir: %q", got)
	}
	d.cfg.StateDir = filepath.Join(home, ".syre")
	if got := d.receiveStateDir(); got != "" {
		t.Fatalf("home default: %q", got)
	}
	d.cfg.StateDir = ""
	t.Setenv(StateDirEnv, own)
	if got := d.receiveStateDir(); got != own {
		t.Fatalf("from the environment: %q", got)
	}
}
