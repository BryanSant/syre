package worker

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/transferkey"
)

// bindSpool records that workerID's spool in stateDir is bound to hubID, as the daemon's
// spool does at connect.
func bindSpool(t *testing.T, stateDir, workerID, hubID string) {
	t.Helper()
	mustWriteFile(t, filepath.Join(spoolDir(stateDir, workerID), "spool.json"), `{"epoch":"e1","hub_id":"`+hubID+`","acked":0,"reserved":0}`)
}

func hubKeyFile(t *testing.T, stateDir, hubID string) {
	t.Helper()
	mustWriteFile(t, transferkey.HubKeyPath(stateDir, hubID), "key\n")
}

// Linking to a hub keeps its key and the keys of hubs other identities in the state dir
// are linked to; the key of a hub nothing is linked to any more (one that was recreated
// with a new id) goes, as does the identity's own previous hub's.
func TestKeepHubKeysKeepsOnlyLinkedHubs(t *testing.T) {
	dir := t.TempDir()
	me, other := "01890a5d-ac96-774b-bcce-b302099a8057", "01890a5d-ac96-774b-bcce-b302099a8058"
	bindSpool(t, dir, me, "hubold")
	bindSpool(t, dir, other, "hubother")
	for _, h := range []string{"hubold", "hubother", "hubnew", "hubgone"} {
		hubKeyFile(t, dir, h)
	}
	removed, err := KeepHubKeys(dir, me, "hubnew")
	if err != nil {
		t.Fatal(err)
	}
	if got := transferkey.HubKeyIDs(dir); !slices.Equal(got, []string{"hubnew", "hubother"}) {
		t.Fatalf("kept %v, want hubnew and hubother", got)
	}
	if len(removed) != 2 || !strings.Contains(strings.Join(removed, " "), "transfer-hub-hubgone.pub") {
		t.Fatalf("removed %v", removed)
	}
	// Idempotent: nothing more goes.
	if removed, _ := KeepHubKeys(dir, me, "hubnew"); len(removed) != 0 {
		t.Fatalf("second run removed %v", removed)
	}
}

// `syred uninstall` of one identity removes the keys of hubs no remaining identity is
// linked to; removing the last identity removes every hub key, and the state an
// identity that no longer exists left behind (its spool, scrollback, credential).
func TestRemoveIdentityRemovesHubKeys(t *testing.T) {
	a := newSharedAccount(t)
	first := a.identity("first")
	a.service("", "first")
	second := a.identity("second")
	a.service("second", "second")
	bindSpool(t, a.state, first, "hubfirst")
	bindSpool(t, a.state, second, "hubsecond")
	for _, h := range []string{"hubfirst", "hubsecond", "hubrecreated"} {
		hubKeyFile(t, a.state, h)
	}
	gone := "01890a5d-ac96-774b-bcce-b302099a8099" // an identity whose record is gone
	ghost := populatePerIdentityFiles(t, a.state, gone)
	bindSpool(t, a.state, gone, "hubrecreated")

	rep, err := a.uninstaller(false).RemoveIdentity(context.Background(), first, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := transferkey.HubKeyIDs(a.state); !slices.Equal(got, []string{"hubrecreated", "hubsecond"}) {
		// hubrecreated stays while the gone identity's spool still names it.
		t.Fatalf("after removing first: keys %v\n%s", got, strings.Join(rep.Lines(), "\n"))
	}
	for _, p := range ghost {
		if !fileExists(p) {
			t.Fatalf("removed another identity's state while one remains: %s", p)
		}
	}

	rep, err = a.uninstaller(false).RemoveIdentity(context.Background(), second, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := transferkey.HubKeyIDs(a.state); len(got) != 0 {
		t.Fatalf("after removing the last identity: keys %v\n%s", got, strings.Join(rep.Lines(), "\n"))
	}
	for _, p := range ghost {
		if fileExists(p) {
			t.Errorf("left the state of a gone identity: %s\n%s", p, strings.Join(rep.Lines(), "\n"))
		}
	}
	if fileExists(a.state) {
		t.Errorf("state dir %s left", a.state)
	}
}
