package worker

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/transferkey"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// A daemon keeps the transfer grant key of the hub it is linked to
// (transferkey.HubKeyPath, from transfer.peers) to check the grants `syred receive` is
// shown. A state dir holds the keys of exactly the hubs an identity in it is linked to:
// when an identity links to a hub (`syred hub-key add` when a hub adds the machine,
// and every connect), the keys of hubs no identity here is linked to any more are
// removed, so a hub that was recreated (a new id) leaves nothing behind.
//
// Which hub an identity is linked to is what its outbound spool is bound to
// (<state dir>/spool/<worker id>/spool.json): the hub binds it at every connect
// (worker.spool.resume), and removing the identity removes its spool.

// KeepHubKeys removes the grant keys in stateDir ("" = the default) of every hub other
// than hubID (the hub workerID links to now; "" for none) and the hubs the other
// identities in stateDir are linked to. It returns the files it removed.
func KeepHubKeys(stateDir, workerID, hubID string) ([]string, error) {
	if stateDir == "" {
		stateDir = defaultStateDir()
	}
	if stateDir == "" {
		return nil, nil
	}
	keep := linkedHubs(stateDir, workerID)
	if hubkey.ValidHubID(hubID) {
		keep[hubID] = true
	}
	return transferkey.RemoveHubKeysExcept(stateDir, func(id string) bool { return keep[id] })
}

// linkedHubs are the hubs the spools in stateDir are bound to, but workerID's (that
// identity is linking to another hub now, or being removed).
func linkedHubs(stateDir, workerID string) map[string]bool {
	keep := map[string]bool{}
	root := filepath.Join(stateDir, "spool")
	ents, err := os.ReadDir(root)
	if err != nil {
		return keep
	}
	skip := ""
	if workerID != "" {
		skip = safeFileName(workerID)
	}
	for _, e := range ents {
		if !e.IsDir() || e.Name() == skip || strings.HasPrefix(e.Name(), "spool-orphaned-") {
			continue
		}
		if h := spool.BoundHub(filepath.Join(root, e.Name())); hubkey.ValidHubID(h) {
			keep[h] = true
		}
	}
	return keep
}

// keepHubKey is KeepHubKeys for this daemon linking to hubID.
func (d *Daemon) keepHubKey(hubID string) {
	if !hubkey.ValidHubID(hubID) {
		return
	}
	removed, err := KeepHubKeys(d.stateDir(), d.cfg.WorkerID, hubID)
	for _, p := range removed {
		d.logger.Info("transfer: removed the grant key of a hub this machine is no longer linked to", "path", p)
	}
	if err != nil {
		d.logger.Warn("transfer: could not remove the grant keys of other hubs", "err", err)
	}
}
