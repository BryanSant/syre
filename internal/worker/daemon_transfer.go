package worker

import (
	"errors"
	"os"
	"strings"

	"github.com/BryanSant/syre/internal/config"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transferkey"
)

// The transfer channel's daemon side (SYR-DRQAZ, docs/design/transfer-channel.md): this
// daemon's key pair, whose public half goes in worker.hello, and the peer lines in this
// account's authorized_keys that let a peer daemon run `syred receive --from=<peer>`.

// Peer-line edits go to the real authorized_keys; tests replace them. peerLinesMu
// keeps this daemon's own edits (read, change, write) from interleaving.
var (
	installPeerLine = hubkey.InstallPeer
	syncPeerLines   = hubkey.SyncLocalPeers
	peerLinesMu     sync.Mutex
)

// transferPubKey is this daemon's transfer public key, made on first use ("" when it
// cannot be: the daemon then simply cannot send directly).
func (d *Daemon) transferPubKey() string {
	pub, err := transferkey.LoadOrCreate(d.stateDir(), d.cfg.WorkerID)
	if err != nil {
		d.logger.Warn("transfer key unavailable", "err", err)
		return ""
	}
	return pub
}

// TransferKeyFor returns the transfer public key of the daemon running with cfg, made on
// first use; with rotate it makes a new pair first. A running daemon registers the new
// key with the hub on its next connection.
func TransferKeyFor(cfg config.WorkerConfig, rotate bool) (string, error) {
	dir := strings.TrimSpace(cfg.StateDir)
	if dir == "" {
		dir = defaultStateDir()
	}
	if dir == "" {
		return "", errors.New("no state directory for the transfer key")
	}
	id := WorkerIDFor(cfg)
	if rotate {
		return transferkey.Rotate(dir, id)
	}
	return transferkey.LoadOrCreate(dir, id)
}

// receiveExe is the syred binary peer lines run.
func receiveExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Abs(exe)
}

// receiveStateDir is the state dir peer lines name for syred receive: "" when it is
// the home default (receive finds that itself; sshd does not pass $SYRE_STATE_DIR),
// else this daemon's (SYR-M32P9).
func (d *Daemon) receiveStateDir() string {
	dir := d.stateDir()
	if a, err := filepath.Abs(dir); err == nil {
		dir = a
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && dir == filepath.Join(home, ".syre") {
		return ""
	}
	return dir
}

// onTransferPeers stores the hub's grant key and brings the peer lines this account
// has for the hub in line with the fleet: re-keyed after a rotation, dropped for
// machines no longer in it.
func (d *Daemon) onTransferPeers(p protocol.TransferPeersPayload) {
	if err := transferkey.SaveHubKey(d.stateDir(), p.HubID, p.GrantKey); err != nil {
		d.logger.Warn("transfer: hub grant key not saved", "hub_id", p.HubID, "err", err)
		return
	}
	d.keepHubKey(p.HubID)
	keys := make(map[string]string, len(p.Peers))
	for _, peer := range p.Peers {
		if peer.WorkerID == d.cfg.WorkerID {
			continue
		}
		if norm, err := transferkey.NormalizePublicKey(peer.PublicKey); err == nil && hubkey.ValidWorkerID(peer.WorkerID) {
			keys[peer.WorkerID] = norm
		}
	}
	exe, err := receiveExe()
	if err != nil {
		d.logger.Warn("transfer: locate syred", "err", err)
		return
	}
	peerLinesMu.Lock()
	path, changed, err := syncPeerLines(p.HubID, exe, runtime.GOOS, d.receiveStateDir(), keys)
	peerLinesMu.Unlock()
	switch {
	case err != nil:
		d.logger.Warn("transfer: peer lines not synced", "path", path, "err", err)
	case changed:
		d.logger.Info("transfer: peer lines updated", "path", path, "peers", len(keys))
	}
}

// onTransferPeerAdd allows one peer daemon's key to send to this machine.
func (d *Daemon) onTransferPeerAdd(p protocol.TransferPeerAddPayload) protocol.TransferPeerAddResult {
	fail := func(err error) protocol.TransferPeerAddResult {
		return protocol.TransferPeerAddResult{Error: err.Error()}
	}
	if p.Peer.WorkerID == d.cfg.WorkerID {
		return protocol.TransferPeerAddResult{Error: "a machine does not send to itself"}
	}
	norm, err := transferkey.NormalizePublicKey(p.Peer.PublicKey)
	if err != nil {
		return fail(err)
	}
	if err := transferkey.SaveHubKey(d.stateDir(), p.HubID, p.GrantKey); err != nil {
		return fail(err)
	}
	d.keepHubKey(p.HubID)
	exe, err := receiveExe()
	if err != nil {
		return fail(err)
	}
	peerLinesMu.Lock()
	path, changed, err := installPeerLine(hubkey.PeerEntry{HubID: p.HubID, PeerID: p.Peer.WorkerID, PublicKey: norm, Exe: exe, GOOS: runtime.GOOS, StateDir: d.receiveStateDir()})
	peerLinesMu.Unlock()
	if err != nil {
		return fail(err)
	}
	if changed {
		d.logger.Info("transfer: peer line added", "peer", p.Peer.WorkerID, "path", path)
	}
	return protocol.TransferPeerAddResult{OK: true, Changed: changed}
}
